// Package processticket is the job handler of the queue worker (docs/spec/03_pipeline_and_failures.md
// sections 5 and 8): after a lease it checks the ticket, runs the classification step, saves the
// results and the LLM accounting, and decides how a failed job is retried.
//
// After the step the handler decides with the policy and finalizes the ticket in one fenced
// transaction (03 section 8.1): decision, review item, ticket status, audit, outbox, end of the job.
// A job that cannot finish normally ends with the terminal finalization of 03 section 5.4: the same
// transaction with the failure code of the missing results and the job dead.
package processticket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

// Job error codes (jobs.last_error_code and the terminal codes of 03 section 5.4).
const (
	CodeLLMUnavailable      = "llm_unavailable"
	CodeLLMBreakersOpen     = "llm_circuit_open"
	CodeProcessingTimeout   = "processing_timeout"
	CodeProcessingFailed    = port.JobCodeFailed
	CodeUnexpectedTicketSts = "unexpected_ticket_status"
)

// Audit actions and the outbox event written by the worker.
const (
	actionProcessingStarted = "ticket.processing_started"
	actionClassified        = "ticket.classified"
	actionCancelled         = "ticket.cancelled"
	eventCancelled          = "ticket.cancelled"
)

// accountingTimeout bounds the write of an llm_calls row. The write survives the cancellation of
// the job context: the call happened and its tokens count (03 section 8.3).
const accountingTimeout = 10 * time.Second

// errLeaseLost reports that the fenced write found the lease taken over. The transaction is rolled
// back and the handler stops without side effects (03 section 5.2).
var errLeaseLost = errors.New("lease lost")

// Config holds the settings of the handler.
type Config struct {
	// TokenBudget is TT_TOKEN_BUDGET_PER_TICKET.
	TokenBudget int
}

// Deps are the collaborators of the handler.
type Deps struct {
	Tx     port.TxRunner
	Clock  port.Clock
	IDs    port.IDGen
	Logger *slog.Logger
	Config Config
	// Policy is the decision policy (config/policy.json). Its escalation switch and its routes drive
	// the escalation of the classification step and the final decision.
	Policy policy.Config
	// Triage is the template of the classification step: registry, routing, masker, injection
	// detector, step configuration and escalation decider. The handler builds one Classifier per
	// job from it, replacing Registry (with the cancellation guard) and Audit (bound to its own
	// short transaction).
	Triage triage.Deps
	// Images enables the attachment pipeline: sanitization in the worker and the image analysis step
	// (03 sections 3.2, 4.1). It needs the stage image_analyze in Triage.Routing. Nil leaves the
	// attachments pending, and the decision sees only their stored states.
	Images *ImageDeps
	// Telemetry receives the spans and metrics of the job; nil means none. It is also given to the
	// steps that Triage and Images build.
	Telemetry port.Telemetry
}

// Handler implements port.JobHandler for process_ticket jobs.
type Handler struct {
	d Deps
}

var (
	_ port.JobHandler   = (*Handler)(nil)
	_ port.JobExhauster = (*Handler)(nil)
)

// New validates the dependencies and builds the handler.
func New(d Deps) (*Handler, error) {
	switch {
	case d.Tx == nil:
		return nil, errors.New("processticket: transaction runner is required")
	case d.Clock == nil:
		return nil, errors.New("processticket: clock is required")
	case d.IDs == nil:
		return nil, errors.New("processticket: id generator is required")
	case d.Config.TokenBudget <= 0:
		return nil, errors.New("processticket: token budget must be positive")
	}
	if err := d.Policy.Validate(); err != nil {
		return nil, fmt.Errorf("processticket: %w", err)
	}
	d.Telemetry = port.OrNop(d.Telemetry)
	d.Triage.Telemetry = d.Telemetry
	if _, err := triage.NewClassifier(d.Triage); err != nil {
		return nil, fmt.Errorf("processticket: %w", err)
	}
	if d.Images != nil {
		if err := d.Images.validate(); err != nil {
			return nil, err
		}
		if _, err := triage.NewImageStep(triage.ImageStepDeps{
			Registry: d.Triage.Registry, Routing: d.Triage.Routing, Masker: d.Triage.Masker, Clock: d.Clock, Policy: d.Policy,
		}); err != nil {
			return nil, fmt.Errorf("processticket: %w", err)
		}
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	return &Handler{d: d}, nil
}

// Results of a job attempt that this handler ends (the label values of tt_jobs_total). The runner
// reports the others: retry, and dead for a job it ends itself.
const (
	resultDone      = "done"
	resultCancelled = "cancelled"
	resultLeaseLost = "lease_lost"
	resultDead      = "dead"
)

// jobOutcome is how an attempt ended, reported once after the transaction that ended it committed.
type jobOutcome struct {
	// result is empty while the attempt is not ended by the handler (a failure for the runner).
	result string
	// decision is set when a decision was stored.
	decision *policy.Decision
}

// report sends the outcome of an attempt to the metrics.
func (h *Handler) report(o jobOutcome) {
	if o.result != "" {
		h.d.Telemetry.Job(o.result)
	}
	if o.decision != nil {
		h.d.Telemetry.Decision(string(o.decision.Outcome), reasonStrings(o.decision.Reasons))
	}
}

// Handle processes one leased job. It returns nil when the job is finished (completed, cancelled,
// marked dead, or the lease was lost) and a *port.JobFailure to have the runner retry it.
func (h *Handler) Handle(ctx context.Context, job port.LeasedJob) error {
	ctx, sp := h.d.Telemetry.Start(ctx, "process_ticket",
		port.StringAttr("ticket.id", job.TicketID.String()), port.IntAttr("job.attempt", job.Attempts))
	defer sp.End()
	var out jobOutcome
	err := h.handle(ctx, job, &out)
	h.report(out)
	if out.result != "" {
		sp.SetAttributes(port.StringAttr("job.result", out.result))
	}
	return err
}

func (h *Handler) handle(ctx context.Context, job port.LeasedJob, out *jobOutcome) error {
	log := h.d.Logger.With(slog.String("job_id", job.ID.String()), slog.String("ticket_id", job.TicketID.String()),
		slog.Int("attempt", job.Attempts))

	t, done, err := h.begin(ctx, job, out)
	switch {
	case errors.Is(err, errLeaseLost):
		log.Warn("job stopped: lease no longer held", slog.String("code", "lease_lost"))
		out.result = resultLeaseLost
		return nil
	case err != nil:
		return h.dbFailure(err)
	case done:
		log.Info("job finished by the checks after the lease")
		return nil
	}

	in, err := h.loadInputs(ctx, job, t)
	switch {
	case errors.Is(err, errLeaseLost):
		log.Warn("job stopped: lease no longer held", slog.String("code", "lease_lost"))
		out.result = resultLeaseLost
		return nil
	case err != nil:
		return h.dbFailure(err)
	}

	guard := &cancelGuard{inner: h.d.Triage.Registry, h: h, ticketID: t.ID}
	budget := triage.NewTokenBudget(h.d.Config.TokenBudget, in.usedTokens)

	// S2 and S3: the attachments (03 section 1). Results are saved as they come; a failed job is
	// retried on the saved results.
	var (
		plan      []attachmentFinal
		summaries []triage.ImageSummary
		atts      = in.attachments
	)
	if h.d.Images != nil && len(in.records) > 0 {
		imgRes, recs, err := h.processImages(ctx, log, job, t, guard, budget, in)
		if err != nil {
			return h.classifyError(ctx, log, job, guard, out, err)
		}
		plan, summaries = planFromStep(imgRes, recs), imgRes.Summaries
		atts = factsOf(plan)
		log.Info("attachments processed", slog.Int("attachments", len(plan)), slog.Int("image_calls", len(imgRes.Calls)))
	}

	td := h.d.Triage
	td.Registry = guard
	td.Audit = shortAudit{h: h}
	td.Telemetry = h.d.Telemetry
	td.Config.EscalationEnabled = h.d.Policy.EscalationEnabled
	td.ShouldEscalate = triage.PolicyEscalation(h.d.Policy, knownInput(t, atts))
	classifier, err := triage.NewClassifier(td)
	if err != nil {
		return port.CountedJobFailure(CodeProcessingFailed, err)
	}
	res, err := classifier.Classify(ctx, triage.ClassifyInput{
		TicketID: t.ID, Channel: string(t.Channel), Subject: t.Subject, Text: t.Text, AttachmentCount: t.AttachmentCount,
		Images: summaries, Budget: budget,
		StoredFast: in.fast, StoredStrong: in.strong,
		OnCall: h.recordCall,
	})
	if err != nil {
		return h.classifyError(ctx, log, job, guard, out, err)
	}
	if res.Failure != "" {
		// A failed step is a result (03 section 5.3), not a job error: the ticket is decided with
		// the failure code as the reason (H-01) and the code stays on the job.
		log.Warn("classification failed", slog.String("failure", string(res.Failure)))
	}

	// The results are saved first, so that a failed finalization is retried on saved results
	// without a new call (03 section 7, S7).
	if err = h.saveResults(ctx, job, res, in); err == nil {
		err = h.finalize(ctx, job, res, plan, out)
	}
	switch {
	case errors.Is(err, errLeaseLost):
		log.Warn("results not finalized: lease no longer held", slog.String("code", "lease_lost"))
		out.result = resultLeaseLost
		return nil
	case err != nil:
		return h.dbFailure(err)
	}
	log.Info("job done", slog.Bool("classified", res.Fast != nil), slog.Int("calls", len(res.Calls)))
	return nil
}

// begin runs the checks of 03 section 5.1 in one fenced transaction: cancellation, deadline,
// attempts, then queued -> processing. done is true when the job was finished by a check.
func (h *Handler) begin(ctx context.Context, job port.LeasedJob, out *jobOutcome) (t ticket.Ticket, done bool, err error) {
	var o jobOutcome
	err = h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		o, done = jobOutcome{}, false
		if err := h.fence(ctx, tx, job); err != nil {
			return err
		}
		now := h.d.Clock.Now().UTC()
		var gerr error
		t, gerr = tx.Tickets.GetForUpdate(ctx, job.TicketID)
		if gerr != nil {
			return fmt.Errorf("load ticket: %w", gerr)
		}
		switch {
		case t.Status == ticket.StatusCancelled || t.CancelRequestedAt != nil:
			done, o.result = true, resultCancelled
			return h.cancelInTx(ctx, tx, job, t, now)
		case t.Status != ticket.StatusQueued && t.Status != ticket.StatusProcessing:
			done, o.result = true, resultDead
			return h.deadInTx(ctx, tx, job, now, CodeUnexpectedTicketSts)
		case now.After(t.ProcessingDeadline):
			done = true
			return h.terminalInTx(ctx, tx, job, t, CodeProcessingTimeout, &o)
		case job.Attempts > job.MaxAttempts:
			done = true
			return h.terminalInTx(ctx, tx, job, t, CodeProcessingFailed, &o)
		}
		if t.Status == ticket.StatusQueued {
			if err := t.StartProcessing(now); err != nil {
				return err
			}
			if err := tx.Tickets.UpdateState(ctx, t); err != nil {
				return fmt.Errorf("store ticket: %w", err)
			}
		}
		return h.audit(ctx, tx, now, actionProcessingStarted, t.ID, map[string]string{
			"job_id": job.ID.String(), "attempt": strconv.Itoa(job.Attempts),
		})
	})
	if err != nil {
		return ticket.Ticket{}, false, err
	}
	*out = o
	return t, done, nil
}

// fence checks that the job is still held under the lease token and locks the job row until the
// end of the transaction.
func (h *Handler) fence(ctx context.Context, tx port.Tx, job port.LeasedJob) error {
	ok, err := tx.Jobs.HoldsLease(ctx, job.ID, job.LeaseToken)
	if err != nil {
		return fmt.Errorf("check lease: %w", err)
	}
	if !ok {
		return errLeaseLost
	}
	return nil
}

// cancelInTx is the worker side of the cancellation (03 section 8.3): the ticket becomes
// cancelled (unless the API already did it), the job becomes cancelled, attachments stay pending,
// no decision is written.
func (h *Handler) cancelInTx(ctx context.Context, tx port.Tx, job port.LeasedJob, t ticket.Ticket, now time.Time) error {
	if t.Status != ticket.StatusCancelled {
		previous := t.Status
		if err := t.Cancel(now); err != nil {
			return err
		}
		if err := tx.Tickets.UpdateState(ctx, t); err != nil {
			return fmt.Errorf("store ticket: %w", err)
		}
		details := map[string]string{"previous_status": string(previous)}
		if err := h.audit(ctx, tx, now, actionCancelled, t.ID, details); err != nil {
			return err
		}
		eventID, err := h.d.IDs.NewID()
		if err != nil {
			return fmt.Errorf("generate event id: %w", err)
		}
		if err := tx.Outbox.Add(ctx, port.OutboxEvent{
			ID: eventID, Type: eventCancelled, AggregateID: t.ID, CreatedAt: now,
			Payload: map[string]any{"previous_status": string(previous)},
		}); err != nil {
			return fmt.Errorf("add outbox event: %w", err)
		}
	}
	ok, err := tx.Jobs.CancelLeased(ctx, job.ID, job.LeaseToken, now)
	if err != nil {
		return fmt.Errorf("cancel job: %w", err)
	}
	if !ok {
		return errLeaseLost
	}
	return nil
}

// Exhausted implements port.JobExhauster: a counted failure on the last attempt ends with the
// terminal finalization of 03 section 5.4 instead of a reschedule. code is the code of the failure
// (llm_unavailable or processing_failed).
func (h *Handler) Exhausted(ctx context.Context, job port.LeasedJob, code string) error {
	log := h.d.Logger.With(slog.String("job_id", job.ID.String()), slog.String("ticket_id", job.TicketID.String()))
	var o jobOutcome
	err := h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		o = jobOutcome{}
		if err := h.fence(ctx, tx, job); err != nil {
			return err
		}
		t, err := tx.Tickets.GetForUpdate(ctx, job.TicketID)
		if err != nil {
			return fmt.Errorf("load ticket: %w", err)
		}
		now := h.d.Clock.Now().UTC()
		switch {
		case t.Status == ticket.StatusCancelled || t.CancelRequestedAt != nil:
			o.result = resultCancelled
			return h.cancelInTx(ctx, tx, job, t, now)
		case t.Status != ticket.StatusQueued && t.Status != ticket.StatusProcessing:
			o.result = resultDead
			return h.deadInTx(ctx, tx, job, now, CodeUnexpectedTicketSts)
		}
		return h.terminalInTx(ctx, tx, job, t, code, &o)
	})
	if errors.Is(err, errLeaseLost) {
		log.Warn("terminal finalization skipped: lease no longer held", slog.String("code", "lease_lost"))
		h.report(jobOutcome{result: resultLeaseLost})
		return nil
	}
	if err == nil {
		log.Warn("job is dead: attempts exhausted, ticket finalized", slog.String("code", code))
		h.report(o)
	}
	return err
}

// deadInTx ends the job with a terminal code without a decision: used only when the ticket is in a
// state no decision can follow (not queued or processing).
func (h *Handler) deadInTx(ctx context.Context, tx port.Tx, job port.LeasedJob, now time.Time, code string) error {
	ok, err := tx.Jobs.MarkDead(ctx, job.ID, job.LeaseToken, now, code)
	if err != nil {
		return fmt.Errorf("mark job dead: %w", err)
	}
	if !ok {
		return errLeaseLost
	}
	return nil
}

func (h *Handler) audit(ctx context.Context, tx port.Tx, now time.Time, action string, ticketID uuid.UUID, details map[string]string) error {
	if err := tx.Audit.Append(ctx, port.AuditEntry{
		OccurredAt: now, ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem,
		Action: action, TicketID: &ticketID, Details: details,
	}); err != nil {
		return fmt.Errorf("append audit: %w", err)
	}
	return nil
}

// classifyError maps the errors of the classification step to the outcome of the job.
func (h *Handler) classifyError(ctx context.Context, log *slog.Logger, job port.LeasedJob, g *cancelGuard, out *jobOutcome, err error) error {
	var retry *triage.RetryError
	switch {
	case errors.Is(err, errLeaseLost):
		log.Warn("job stopped: lease no longer held", slog.String("code", "lease_lost"))
		out.result = resultLeaseLost
		return nil
	case errors.Is(err, triage.ErrCancelled):
		if g.checkErr != nil {
			return h.dbFailure(g.checkErr)
		}
		if !g.cancelObserved.Load() {
			// The job context ended (lease lost or shutdown): the runner decides from the cause.
			return fmt.Errorf("classification interrupted: %w", err)
		}
		cerr := h.cancelNow(ctx, job)
		switch {
		case errors.Is(cerr, errLeaseLost):
			log.Warn("cancellation not stored: lease no longer held", slog.String("code", "lease_lost"))
			out.result = resultLeaseLost
			return nil
		case cerr != nil:
			return h.dbFailure(cerr)
		}
		log.Info("ticket cancelled by the worker")
		out.result = resultCancelled
		return nil
	case errors.As(err, &retry):
		if retry.Counted {
			return port.CountedJobFailure(CodeLLMUnavailable, retry)
		}
		retryAt := retry.RetryAt
		if retryAt.IsZero() {
			retryAt = h.d.Clock.Now()
		}
		return port.UncountedJobFailure(CodeLLMBreakersOpen, retryAt, retry)
	}
	return h.dbFailure(err)
}

// dbFailure is a counted failure for errors of the database, storage and the like.
func (h *Handler) dbFailure(err error) error {
	return port.CountedJobFailure(CodeProcessingFailed, err)
}

// cancelNow cancels the ticket after the guard saw a cancel request between steps.
func (h *Handler) cancelNow(ctx context.Context, job port.LeasedJob) error {
	return h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		if err := h.fence(ctx, tx, job); err != nil {
			return err
		}
		t, err := tx.Tickets.GetForUpdate(ctx, job.TicketID)
		if err != nil {
			return fmt.Errorf("load ticket: %w", err)
		}
		return h.cancelInTx(ctx, tx, job, t, h.d.Clock.Now().UTC())
	})
}

// cancelGuard is the AnalyzerRegistry given to the classification step. Before every LLM call it
// reads the ticket and, when cancellation was requested, stops the step (03 section 8.3: "before
// every LLM call").
type cancelGuard struct {
	inner    port.AnalyzerRegistry
	h        *Handler
	ticketID uuid.UUID

	cancelObserved atomic.Bool
	// checkErr is the error of the check itself (database); it must fail the job, not look like a
	// provider failure to the step.
	checkErr error
}

var _ port.AnalyzerRegistry = (*cancelGuard)(nil)

func (g *cancelGuard) Text(route resultmeta.RouteID) (port.TextAnalyzer, error) {
	a, err := g.inner.Text(route)
	if err != nil {
		return nil, err
	}
	return guardedText{g: g, inner: a}, nil
}

func (g *cancelGuard) Image(route resultmeta.RouteID) (port.ImageAnalyzer, error) {
	a, err := g.inner.Image(route)
	if err != nil {
		return nil, err
	}
	return guardedImage{g: g, inner: a}, nil
}

type guardedText struct {
	g     *cancelGuard
	inner port.TextAnalyzer
}

func (a guardedText) AnalyzeText(ctx context.Context, req port.TextRequest) (port.ModelResponse, error) {
	if err := a.g.check(ctx); err != nil {
		return port.ModelResponse{}, err
	}
	return a.inner.AnalyzeText(ctx, req)
}

type guardedImage struct {
	g     *cancelGuard
	inner port.ImageAnalyzer
}

func (a guardedImage) AnalyzeImage(ctx context.Context, req port.ImageRequest) (port.ModelResponse, error) {
	if err := a.g.check(ctx); err != nil {
		return port.ModelResponse{}, err
	}
	return a.inner.AnalyzeImage(ctx, req)
}

// check reads the ticket before an LLM call. It returns the error that stops the call: the job
// context ended, the check itself failed, or the cancellation was requested.
func (g *cancelGuard) check(ctx context.Context) error {
	var t ticket.Ticket
	err := g.h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		var err error
		t, err = tx.Tickets.Get(ctx, g.ticketID)
		return err
	})
	switch {
	case err != nil && ctx.Err() != nil:
		// The job context ended (lease lost, shutdown): the step stops, the runner decides from the cause.
		return &port.LLMError{Kind: port.KindCancelled, Err: ctx.Err()}
	case err != nil:
		g.checkErr = fmt.Errorf("check cancellation: %w", err)
		return &port.LLMError{Kind: port.KindCancelled, Err: err}
	case t.Status == ticket.StatusCancelled || t.CancelRequestedAt != nil:
		g.cancelObserved.Store(true)
		return &port.LLMError{Kind: port.KindCancelled}
	}
	return nil
}

// shortAudit is the AuditRepo given to the classification step: every record is its own short
// transaction, not tied to the job's results (an audit error aborts the step, 03 section 6.10).
type shortAudit struct{ h *Handler }

func (a shortAudit) Append(ctx context.Context, e port.AuditEntry) error {
	return a.h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error { return tx.Audit.Append(ctx, e) })
}

// recordCall writes one llm_calls row in its own short transaction (01 section 5.2), so the token
// accounting survives the rollback of the finalization and the cancellation of the job context.
// It is not fenced: the call happened, whoever holds the lease now.
func (h *Handler) recordCall(ctx context.Context, rec triage.CallRecord) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), accountingTimeout)
	defer cancel()
	id, err := h.d.IDs.NewID()
	if err != nil {
		return fmt.Errorf("generate call id: %w", err)
	}
	row := port.LLMCall{
		ID: id, TicketID: rec.TicketID, Step: rec.Step, Stage: string(rec.Stage), AttachmentID: rec.AttachmentID, Tier: rec.Tier,
		Provider: rec.Provider, RouteID: rec.RouteID, RoutingVersion: rec.RoutingVersion,
		FallbackDepth: rec.FallbackDepth, ModelID: rec.ModelID, PromptVersion: rec.PromptVersion,
		Attempt: rec.StepAttempt, Outcome: rec.Outcome, HTTPStatus: rec.HTTPStatus,
		InputTokens: rec.Usage.Input, OutputTokens: rec.Usage.Output, CacheReadTokens: rec.Usage.CacheRead,
		LatencyMS: int(rec.Latency.Milliseconds()), ProviderRequestID: rec.ProviderRequestID,
		CreatedAt: h.d.Clock.Now().UTC(),
	}
	return h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error { return tx.LLMCalls.Insert(ctx, row) })
}
