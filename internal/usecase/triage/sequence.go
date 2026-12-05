package triage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/validate"
)

// maxStepAttempts is the number of attempts with an answer per step (03 section 6.4).
const maxStepAttempts = 3

// Causes of a transition to the next route (llm.fallback_used, 01 section 5.6).
const (
	causeUnavailable    = "unavailable"
	causeCircuitOpen    = "circuit_open"
	causeRateLimited    = "rate_limited"
	causeRequestReject  = "request_rejected"
	causeCapability     = "capability_unsupported"
	causeRouteBudget    = "route_budget_exceeded"
	causeInvalidOutput  = "invalid_output"
	auditFallbackUsed   = "llm.fallback_used"
	auditCallFailed     = "llm.call_failed"
	auditEscalated      = "ticket.escalated"
	triggerLowConf      = "low_confidence"
	auditFallbackStage  = "stage"
	auditFallbackFrom   = "from_route"
	auditFallbackTo     = "to_route"
	auditFallbackCause  = "cause"
	auditFallbackDepth  = "fallback_depth"
	baseOverheadTokens  = 64
	bytesPerTokenApprox = 3
)

// target is one route a step may call: the route, the stage whose chain it belongs to and its
// fallback depth (03 section 6.4: 1 for the routes of the escalation stage).
type target struct {
	id    resultmeta.RouteID
	stage routing.Stage
	depth int
}

// stepSpec describes one LLM step for runSequence. T is the validated result.
type stepSpec[T any] struct {
	ticketID uuid.UUID
	step     string
	tier     resultmeta.Tier
	// stage is the chain of the step; escalate is the stage whose primary route is the next
	// candidate of attempt 3 when the chain has none ("" = no such stage).
	stage    routing.Stage
	escalate routing.Stage
	prompt   prompts.Prompt
	userText string
	// attachmentID is set for the image steps.
	attachmentID *uuid.UUID
	// extraTokens is added to the estimate (image tiles).
	extraTokens int
	invoke      func(ctx context.Context, route routing.Route, req port.TextRequest) (port.ModelResponse, error)
	validate    func(resp port.ModelResponse, meta resultmeta.ResultMeta) (T, validate.Report, *validate.Failure)
}

// stepOutcome is the end of a step that is not an error of the job: a value or a failure code.
type stepOutcome[T any] struct {
	value   T
	ok      bool
	failure FailureCode
}

// engine is what the attempt engine needs from the step that owns it: the routing, the clock, the
// audit and whether escalation is on (the primary route of the escalation stage is the next
// candidate of attempt 3, 03 section 6.4).
type engine struct {
	Routing           routing.Config
	Clock             port.Clock
	Audit             port.AuditRepo
	EscalationEnabled bool
	// Tel receives the spans and metrics of the calls; never nil.
	Tel port.Telemetry
}

// runner holds what every step of one run shares.
type runner struct {
	e      engine
	budget port.BudgetMeter
	onCall func(context.Context, CallRecord) error
	calls  *[]CallRecord
	log    *slog.Logger
}

// exhaustion summarizes why a search over a list of routes found no answer (03 section 6.10).
type exhaustion struct {
	skipped     int
	circuit     int
	unavailable bool
	rejected    bool
	routeBudget bool
	tokenBudget bool
	retryAt     time.Time
}

// answer is a response together with the rows of the attempt, which are stored after validation
// (an "ok" row may become "invalid_output").
type answer struct {
	resp    port.ModelResponse
	t       target
	route   routing.Route
	pos     int
	records []CallRecord
}

// runSequence runs the attempt sequence of 03 section 6.4 with the fallback rules of 03 section
// 6.10. It returns an error for everything that is not a step result: *RetryError (the job must be
// retried), ErrCancelled, and failures of the audit or the call recorder.
func runSequence[T any](ctx context.Context, r *runner, s stepSpec[T]) (stepOutcome[T], error) {
	var zero stepOutcome[T]
	primary := r.targets(s.stage, 0)
	if len(primary) == 0 {
		return zero, fmt.Errorf("triage: stage %s has no route plan", s.stage)
	}

	idx := 0 // position in primary of the route that answered last (R0)
	doubled := false
	for attempt := 1; attempt <= maxStepAttempts; attempt++ {
		list, offset := primary, 0
		switch attempt {
		case 2:
			list, offset = primary[idx:], idx
		case maxStepAttempts:
			list = primary[idx+1:]
			if len(list) == 0 && s.escalate != "" && r.escalationAllowed(s.escalate) {
				list = r.targets(s.escalate, 1)
			}
			if len(list) == 0 {
				return stepOutcome[T]{failure: FailureInvalidOutput}, nil
			}
			if err := r.audit(ctx, s.ticketID, primary[idx], list[0], causeInvalidOutput); err != nil {
				return zero, err
			}
		}

		ans, ex, err := r.callFrom(ctx, s.callParams(attempt, doubled), list)
		if err != nil {
			return zero, err
		}
		if ans == nil {
			return exhausted[T](ex, s.stage)
		}
		if attempt < maxStepAttempts {
			idx = offset + ans.pos
		}

		meta := ans.meta(r.e.Routing.RoutingVersion, s.tier, s.prompt)
		value, report, fail := s.validate(ans.resp, meta)
		if fail == nil {
			if err := r.flush(ctx, ans.records); err != nil {
				return zero, err
			}
			for _, n := range report.Normalized {
				r.log.Info("response normalized", slog.String("what", n), slog.String("stage", string(ans.t.stage)))
			}
			return stepOutcome[T]{value: value, ok: true}, nil
		}
		if fail.Kind == validate.FailureRefused {
			if err := r.flush(ctx, ans.records); err != nil {
				return zero, err
			}
			return stepOutcome[T]{failure: FailureRefusal}, nil
		}
		ans.markInvalid()
		if err := r.flush(ctx, ans.records); err != nil {
			return zero, err
		}
		r.log.Warn("model response invalid",
			slog.String("stage", string(ans.t.stage)), slog.String("route_id", string(ans.t.id)),
			slog.Int("attempt", attempt), slog.String("code", string(fail.Code)), slog.String("path", fail.Path))
		doubled = fail.Retryable()
	}
	return stepOutcome[T]{failure: FailureInvalidOutput}, nil
}

// exhausted turns the exhaustion of a chain into a step result or a job retry (03 section 6.10).
func exhausted[T any](ex exhaustion, stage routing.Stage) (stepOutcome[T], error) {
	var zero stepOutcome[T]
	switch {
	case ex.tokenBudget:
		return stepOutcome[T]{failure: FailureTokenBudget}, nil
	case ex.skipped > 0 && ex.circuit == ex.skipped:
		return zero, &RetryError{Counted: false, RetryAt: ex.retryAt, Stage: stage}
	case ex.unavailable:
		return zero, &RetryError{Counted: true, Stage: stage}
	case ex.rejected:
		return stepOutcome[T]{failure: FailureRequestRejected}, nil
	case ex.routeBudget:
		return stepOutcome[T]{failure: FailureTokenBudget}, nil
	}
	return stepOutcome[T]{failure: FailureRequestRejected}, nil
}

// callParams is what one search over routes needs to build its requests.
type callParams struct {
	ticketID uuid.UUID
	step     string
	tier     resultmeta.Tier
	prompt   prompts.Prompt
	userText string
	extra    int
	attID    *uuid.UUID
	attempt  int
	doubled  bool
	invoke   func(ctx context.Context, route routing.Route, req port.TextRequest) (port.ModelResponse, error)
}

func (s stepSpec[T]) callParams(attempt int, doubled bool) callParams {
	return callParams{
		ticketID: s.ticketID, step: s.step, tier: s.tier, prompt: s.prompt, userText: s.userText,
		extra: s.extraTokens, attID: s.attachmentID, attempt: attempt, doubled: doubled, invoke: s.invoke,
	}
}

// targets lists the routes of the plan of the stage; depthBase is added to the position in the
// chain (0 for the chain of the step, 1 for the escalation stage taken as the next candidate).
func (r *runner) targets(stage routing.Stage, depthBase int) []target {
	plan := r.e.Routing.Plan(stage)
	out := make([]target, 0, len(plan))
	for i, id := range plan {
		out = append(out, target{id: id, stage: stage, depth: depthBase + i})
	}
	return out
}

func (r *runner) escalationAllowed(stage routing.Stage) bool {
	return r.e.EscalationEnabled && r.e.Routing.StageConfigured(stage)
}

// callFrom walks the routes of list in order (03 section 6.10) and returns the first answer.
// When no route answers it returns the exhaustion summary instead.
func (r *runner) callFrom(ctx context.Context, p callParams, list []target) (*answer, exhaustion, error) {
	var ex exhaustion
	for i, t := range list {
		route, found := r.e.Routing.Routes[t.id]
		if !found {
			r.log.Error("route of the plan is not configured", slog.String("route_id", string(t.id)))
			rec := r.row(p, t, route)
			rec.Outcome, rec.StartedAt = port.OutcomeCapabilityUnsupported, r.e.Clock.Now()
			if err := r.flush(ctx, []CallRecord{rec}); err != nil {
				return nil, ex, err
			}
			ex.skipped++
			ex.rejected = true
			if err := r.next(ctx, p, list, i, causeCapability); err != nil {
				return nil, ex, err
			}
			continue
		}

		maxOut := 0
		effective := route.Params.MaxTokens
		if p.doubled {
			maxOut = 2 * route.Params.MaxTokens
			effective = maxOut
		}
		estimate := (len(p.prompt.System)+len(p.userText)+bytesPerTokenApprox-1)/bytesPerTokenApprox +
			p.extra + baseOverheadTokens + effective

		// The ticket budget is checked before the route budget and never leads to a fallback.
		if !r.budget.Allow(estimate) {
			rec := r.row(p, t, route)
			rec.Outcome, rec.StartedAt = OutcomeBudgetExceeded, r.e.Clock.Now()
			ex.tokenBudget = true
			return nil, ex, r.flush(ctx, []CallRecord{rec})
		}
		if route.TokenBudget > 0 && estimate > route.TokenBudget {
			rec := r.row(p, t, route)
			rec.Outcome, rec.StartedAt = port.OutcomeRouteBudgetExceeded, r.e.Clock.Now()
			if err := r.flush(ctx, []CallRecord{rec}); err != nil {
				return nil, ex, err
			}
			ex.skipped++
			ex.routeBudget = true
			if err := r.next(ctx, p, list, i, causeRouteBudget); err != nil {
				return nil, ex, err
			}
			continue
		}

		callLog := &port.CallLog{}
		req := port.TextRequest{
			PromptVersion: p.prompt.Version, SystemPrompt: p.prompt.System,
			SchemaName: p.prompt.SchemaName, Schema: p.prompt.Schema,
			UserText: p.userText, MaxOutputTokens: maxOut,
			Trace: port.CallTrace{
				TicketID: p.ticketID, Stage: string(t.stage), Tier: p.tier, Attempt: p.attempt,
				FallbackDepth: t.depth, AttachmentID: p.attID, Log: callLog,
			},
		}
		started := r.e.Clock.Now()
		callCtx, sp := r.e.Tel.Start(ctx, spanLLMCall,
			port.StringAttr("stage", string(t.stage)), port.StringAttr("tier", string(p.tier)),
			port.StringAttr("provider", route.Provider), port.StringAttr("route", string(t.id)),
			port.StringAttr("model", route.Model), port.StringAttr("routing_version", r.e.Routing.RoutingVersion),
			port.IntAttr("fallback_depth", t.depth), port.StringAttr("prompt_version", p.prompt.Version))
		resp, err := p.invoke(callCtx, route, req)
		cause, kind := classifyFailure(err)
		events := callLog.Events()
		if err != nil && (ctx.Err() != nil || kind == failCancelled) {
			// A cancelled attempt has no outcome row; rows of earlier attempts of the call are kept.
			rows := r.fromEvents(p, t, route, events, started, resp, nil, false)
			endCallSpan(sp, rows, "cancelled")
			if herr := r.flush(ctx, rows); herr != nil {
				return nil, ex, herr
			}
			return nil, ex, fmt.Errorf("%w: %w", ErrCancelled, ctxOrErr(ctx, err))
		}
		records := r.fromEvents(p, t, route, events, started, resp, err, true)
		endCallSpan(sp, records, "")

		if err == nil {
			for _, rec := range records {
				r.budget.Spend(rec.Usage.Input + rec.Usage.Output)
			}
			return &answer{resp: resp, t: t, route: route, pos: i, records: records}, ex, nil
		}

		if herr := r.flush(ctx, records); herr != nil {
			return nil, ex, herr
		}
		ex.skipped++
		switch kind {
		case failCircuit:
			ex.circuit++
			var co port.ErrCircuitOpen
			if errors.As(err, &co) && (ex.retryAt.IsZero() || co.RetryAt.Before(ex.retryAt)) {
				ex.retryAt = co.RetryAt
			}
		case failUnavailable:
			ex.unavailable = true
		case failRejected, failCapability:
			ex.rejected = true
		case failRouteBudget:
			ex.routeBudget = true
		}
		if kind == failCapability {
			r.log.Error("route cannot serve the stage capability", slog.String("route_id", string(t.id)),
				slog.String("stage", string(t.stage)))
		}
		if err := r.next(ctx, p, list, i, cause); err != nil {
			return nil, ex, err
		}
	}
	return nil, ex, nil
}

func ctxOrErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// next records the transition from list[i] to list[i+1] (audit llm.fallback_used) when there is one.
func (r *runner) next(ctx context.Context, p callParams, list []target, i int, cause string) error {
	if i+1 >= len(list) {
		return nil
	}
	return r.audit(ctx, p.ticketID, list[i], list[i+1], cause)
}

func (r *runner) audit(ctx context.Context, ticket uuid.UUID, from, to target, cause string) error {
	r.e.Tel.Fallback(string(to.stage), string(from.id), string(to.id), cause)
	r.log.Info("llm fallback", slog.String("stage", string(to.stage)), slog.String("from_route", string(from.id)),
		slog.String("to_route", string(to.id)), slog.String("cause", cause))
	if r.e.Audit == nil {
		return nil
	}
	err := r.e.Audit.Append(ctx, port.AuditEntry{
		OccurredAt: r.e.Clock.Now(), ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem,
		Action: auditFallbackUsed, TicketID: &ticket,
		Details: map[string]string{
			auditFallbackStage: string(to.stage), auditFallbackFrom: string(from.id), auditFallbackTo: string(to.id),
			auditFallbackCause: cause, auditFallbackDepth: strconv.Itoa(to.depth),
		},
	})
	if err != nil {
		return fmt.Errorf("audit %s: %w", auditFallbackUsed, err)
	}
	return nil
}

// flush stores rows in the result and passes them to the recorder. A failed attempt is also audited
// (llm.call_failed, 03 section 6.2).
func (r *runner) flush(ctx context.Context, recs []CallRecord) error {
	for _, rec := range recs {
		*r.calls = append(*r.calls, rec)
		r.e.Tel.LLMCall(callMetric(rec))
		if r.onCall != nil {
			if err := r.onCall(ctx, rec); err != nil {
				return fmt.Errorf("record llm call: %w", err)
			}
		}
		if err := r.auditCallFailed(ctx, rec); err != nil {
			return err
		}
	}
	return nil
}

// failedOutcome reports whether the outcome is a failure of the attempt (not an answer, a refusal
// or a cut-off answer, which are judged by the validation of the step).
func failedOutcome(o port.CallOutcome) bool {
	switch o {
	case port.OutcomeOK, port.OutcomeRefusal, port.OutcomeMaxTokens, "":
		return false
	}
	return true
}

func (r *runner) auditCallFailed(ctx context.Context, rec CallRecord) error {
	if r.e.Audit == nil || !failedOutcome(rec.Outcome) {
		return nil
	}
	details := map[string]string{
		"step": rec.Step, "stage": string(rec.Stage), "tier": string(rec.Tier), "provider": rec.Provider,
		"route_id": string(rec.RouteID), "outcome": string(rec.Outcome), "attempt": strconv.Itoa(rec.CallAttempt),
	}
	if rec.HTTPStatus > 0 {
		details["http_status"] = strconv.Itoa(rec.HTTPStatus)
	}
	ticket := rec.TicketID
	err := r.e.Audit.Append(ctx, port.AuditEntry{
		OccurredAt: r.e.Clock.Now(), ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem,
		Action: auditCallFailed, TicketID: &ticket, AttachmentID: rec.AttachmentID, Details: details,
	})
	if err != nil {
		return fmt.Errorf("audit %s: %w", auditCallFailed, err)
	}
	return nil
}

// escalated records that a step goes to the strong tier (audit ticket.escalated).
func (r *runner) escalated(ctx context.Context, ticket uuid.UUID, step, trigger string) error {
	if r.e.Audit == nil {
		return nil
	}
	err := r.e.Audit.Append(ctx, port.AuditEntry{
		OccurredAt: r.e.Clock.Now(), ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem,
		Action: auditEscalated, TicketID: &ticket, Details: map[string]string{"step": step, "trigger": trigger},
	})
	if err != nil {
		return fmt.Errorf("audit %s: %w", auditEscalated, err)
	}
	return nil
}

// row is a llm_calls row of the target before the outcome is known.
func (r *runner) row(p callParams, t target, route routing.Route) CallRecord {
	return CallRecord{
		TicketID: p.ticketID, AttachmentID: p.attID, Step: p.step, Stage: t.stage, Tier: p.tier,
		Provider: route.Provider, RouteID: t.id, RoutingVersion: r.e.Routing.RoutingVersion,
		FallbackDepth: t.depth, ModelID: route.Model, PromptVersion: p.prompt.Version,
		StepAttempt: p.attempt, CallAttempt: 1,
	}
}

// fromEvents builds the rows of one call from the events of the transport decorator. A call with
// no events (an analyzer without the decorator, or a registry refusal) gets one synthesized row.
func (r *runner) fromEvents(p callParams, t target, route routing.Route, events []port.CallEvent,
	started time.Time, resp port.ModelResponse, err error, synthesize bool) []CallRecord {
	base := r.row(p, t, route)
	if len(events) == 0 {
		if !synthesize {
			return nil
		}
		rec := base
		rec.StartedAt = started
		rec.Latency = r.e.Clock.Now().Sub(started)
		if err != nil {
			rec.Outcome, rec.Scope, rec.HTTPStatus = outcomeOfError(err)
		} else {
			rec.Outcome = transportOutcome(resp.StopReason)
			rec.Usage, rec.ProviderRequestID = resp.Usage, resp.ProviderRequestID
			rec.Provider = nonEmpty(resp.Provider, rec.Provider)
			rec.ModelID = nonEmpty(resp.ModelID, rec.ModelID)
		}
		return []CallRecord{rec}
	}
	out := make([]CallRecord, 0, len(events))
	for _, e := range events {
		rec := base
		rec.Provider = nonEmpty(e.Provider, rec.Provider)
		rec.ModelID = nonEmpty(e.ModelID, nonEmpty(e.Model, rec.ModelID))
		rec.CallAttempt, rec.Outcome, rec.Scope, rec.HTTPStatus = e.Attempt, e.Outcome, e.Scope, e.HTTPStatus
		rec.Usage, rec.StartedAt, rec.Latency, rec.ProviderRequestID = e.Usage, e.StartedAt, e.Duration, e.ProviderRequestID
		out = append(out, rec)
	}
	return out
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// meta composes the result meta of an answered attempt (01 section 2.3.1).
func (a *answer) meta(routingVersion string, tier resultmeta.Tier, p prompts.Prompt) resultmeta.ResultMeta {
	return resultmeta.ResultMeta{
		Tier: tier, RouteID: a.t.id,
		Provider:       nonEmpty(a.resp.Provider, a.route.Provider),
		ModelID:        nonEmpty(a.resp.ModelID, a.route.Model),
		PromptVersion:  p.Version,
		SchemaVersion:  p.SchemaName,
		RoutingVersion: routingVersion,
		FallbackDepth:  a.t.depth,
	}
}

// markInvalid turns the row of the answered call from ok to invalid_output (the response was
// received but failed validation). Rows with another outcome (max_tokens, refusal) are kept.
func (a *answer) markInvalid() {
	last := &a.records[len(a.records)-1]
	if last.Outcome == port.OutcomeOK {
		last.Outcome = OutcomeInvalidOutput
	}
}

type failKind int

const (
	failUnavailable failKind = iota
	failCircuit
	failRejected
	failCapability
	failRouteBudget
	failCancelled
)

// classifyFailure maps a call error to the cause of the transition and the exhaustion kind
// (03 section 6.10). An unknown error counts as unavailability, like a server error (03 section 6.1).
func classifyFailure(err error) (string, failKind) {
	var co port.ErrCircuitOpen
	if errors.As(err, &co) {
		return causeCircuitOpen, failCircuit
	}
	if errors.Is(err, port.ErrCapabilityUnsupported) || errors.Is(err, port.ErrRouteNotFound) {
		return causeCapability, failCapability
	}
	var le *port.LLMError
	if errors.As(err, &le) {
		switch le.Kind {
		case port.KindCancelled:
			return "", failCancelled
		case port.KindCapabilityUnsupported:
			return causeCapability, failCapability
		case port.KindRouteBudgetExceeded:
			return causeRouteBudget, failRouteBudget
		case port.KindClientError:
			return causeRequestReject, failRejected
		case port.KindRateLimited:
			return causeRateLimited, failUnavailable
		}
	}
	return causeUnavailable, failUnavailable
}

func outcomeOfError(err error) (port.CallOutcome, port.Scope, int) {
	var co port.ErrCircuitOpen
	if errors.As(err, &co) {
		return port.OutcomeCircuitOpen, co.Scope, 0
	}
	if errors.Is(err, port.ErrCapabilityUnsupported) || errors.Is(err, port.ErrRouteNotFound) {
		return port.OutcomeCapabilityUnsupported, "", 0
	}
	var le *port.LLMError
	if errors.As(err, &le) {
		return outcomeOfKind(le.Kind), "", le.HTTPStatus
	}
	return port.OutcomeServerError, "", 0
}

func outcomeOfKind(k port.LLMErrorKind) port.CallOutcome {
	switch k {
	case port.KindTimeout:
		return port.OutcomeTimeout
	case port.KindNetworkError:
		return port.OutcomeNetworkError
	case port.KindRateLimited:
		return port.OutcomeRateLimited
	case port.KindOverloaded:
		return port.OutcomeOverloaded
	case port.KindAuthError:
		return port.OutcomeAuthError
	case port.KindClientError:
		return port.OutcomeClientError
	case port.KindCapabilityUnsupported:
		return port.OutcomeCapabilityUnsupported
	case port.KindRouteBudgetExceeded:
		return port.OutcomeRouteBudgetExceeded
	}
	return port.OutcomeServerError
}

func transportOutcome(s port.StopReason) port.CallOutcome {
	switch s {
	case port.StopRefusal:
		return port.OutcomeRefusal
	case port.StopMaxTokens:
		return port.OutcomeMaxTokens
	}
	return port.OutcomeOK
}

// spanLLMCall is the span of one model call, with its retries inside the call.
const spanLLMCall = "llm.call"

// callMetric is the metric event of one llm_calls row.
func callMetric(rec CallRecord) port.LLMCallMetric {
	return port.LLMCallMetric{
		Stage: string(rec.Stage), Provider: rec.Provider, Route: string(rec.RouteID), Outcome: string(rec.Outcome),
		Timed: reachedProvider(rec.Outcome), Duration: rec.Latency,
		Input: rec.Usage.Input, Output: rec.Usage.Output, CacheRead: rec.Usage.CacheRead,
	}
}

// reachedProvider reports whether the attempt with the outcome sent a request: an open breaker, a
// budget or a missing capability refuse before any request.
func reachedProvider(o port.CallOutcome) bool {
	switch o {
	case port.OutcomeCircuitOpen, port.OutcomeRouteBudgetExceeded, port.OutcomeCapabilityUnsupported,
		OutcomeBudgetExceeded, "":
		return false
	}
	return true
}

// endCallSpan puts the outcome and the tokens of the attempts of a call on its span and ends it.
// The outcome is the one of the last row, or the given one for a cancelled call.
func endCallSpan(sp port.Span, rows []CallRecord, cancelled string) {
	var in, out, cached int
	for _, rec := range rows {
		in, out, cached = in+rec.Usage.Input, out+rec.Usage.Output, cached+rec.Usage.CacheRead
	}
	outcome := cancelled
	if outcome == "" && len(rows) > 0 {
		outcome = string(rows[len(rows)-1].Outcome)
	}
	sp.SetAttributes(port.StringAttr("outcome", outcome), port.IntAttr("attempts", len(rows)),
		port.IntAttr("tokens_input", in), port.IntAttr("tokens_output", out), port.IntAttr("tokens_cache_read", cached))
	sp.End()
}
