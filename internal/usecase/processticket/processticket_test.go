package processticket_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/processticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// frig is the T-F rig: the handler on the in-memory store, the real resilient decorators over the
// fake provider, and a fake clock.
type frig struct {
	t      *testing.T
	clock  *testkit.FakeClock
	store  *memstore.Store
	faulty *faultyTx
	llm    *llm
	lg     *logs
	pc     policy.Config
	h      *processticket.Handler
}

func newFRig(t *testing.T, s llmSpec) *frig { return newFRigWith(t, s, testPolicy()) }

func newFRigWith(t *testing.T, s llmSpec, pc policy.Config) *frig {
	t.Helper()
	r := &frig{t: t, clock: testkit.NewFakeClock(t0), store: memstore.New(), lg: &logs{}, pc: pc}
	r.faulty = &faultyTx{inner: r.store}
	r.llm = newLLM(t, r.clock, s)
	r.h = newHandlerWith(t, pc, r.faulty, r.clock, r.llm.reg, r.llm.rc, 100000, r.lg)
	return r
}

// failDecisionInsertOnce makes the next INSERT of a decision fail (EC-92).
func (r *frig) failDecisionInsertOnce() { r.faulty.armed = true }

// onlyDecision returns the decision of the ticket and checks that it is the only one.
func (r *frig) onlyDecision(id uuid.UUID) policy.Decision {
	r.t.Helper()
	var found []port.NewDecision
	for _, d := range r.store.Decisions {
		if d.TicketID == id {
			found = append(found, d)
		}
	}
	require.Len(r.t, found, 1, "exactly one decision for the ticket")
	return found[0].Decision
}

// with replaces the handler by one whose registry is wrapped by hook.
func (r *frig) with(hook func()) {
	r.h = newHandlerWith(r.t, r.pc, r.faulty, r.clock, hookRegistry{AnalyzerRegistry: r.llm.reg, onText: hook}, r.llm.rc, 100000, r.lg)
}

// queued stores a queued ticket with distinctive content and leases its job under a new token.
func (r *frig) queued() (ticket.Ticket, port.LeasedJob) {
	r.t.Helper()
	tk := r.store.AddTicket("intake-a", ticket.StatusQueued, r.clock.Now())
	tk.Subject, tk.Text = secretSubject, secretText
	r.store.SetTicket(tk)
	return tk, r.lease(tk, 1)
}

func (r *frig) lease(tk ticket.Ticket, attempts int) port.LeasedJob {
	token, err := uuid.NewV7()
	require.NoError(r.t, err)
	j := r.store.LeaseJob(tk.ID, token)
	return port.LeasedJob{ID: j.ID, Kind: "process_ticket", TicketID: tk.ID, Attempts: attempts, MaxAttempts: 5, LeaseToken: token}
}

func (r *frig) handle(job port.LeasedJob) error {
	r.t.Helper()
	return r.h.Handle(context.Background(), job)
}

func (r *frig) ticket(id uuid.UUID) ticket.Ticket {
	tk, ok := r.store.Ticket(id)
	require.True(r.t, ok)
	return tk
}

func auditOf(r *frig, action string) []port.AuditEntry {
	var out []port.AuditEntry
	for _, e := range r.store.Audit {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

func TestHandleClassifiesAndSavesTheResultsWithTheirMeta(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()

	require.NoError(t, r.handle(job))

	require.Equal(t, ticket.StatusAutoHandled, r.ticket(tk.ID).Status)
	require.Equal(t, "done", r.store.JobOf(tk.ID).Status)
	require.Len(t, r.store.Classifications, 1)
	saved := r.store.Classifications[0]
	require.Equal(t, tk.ID, saved.TicketID)
	require.Nil(t, saved.CopiedFrom)
	m := saved.Classification.Meta
	require.Equal(t, resultmeta.TierFast, m.Tier)
	require.Equal(t, resultmeta.RouteID(routeFast), m.RouteID)
	require.Equal(t, "fake", m.Provider)
	require.Equal(t, "r1", m.RoutingVersion)
	require.Equal(t, 0, m.FallbackDepth)
	require.Equal(t, prompts.ClassifyVersion, m.PromptVersion)
	require.Equal(t, prompts.ClassificationSchemaName, m.SchemaVersion)
	require.Equal(t, classification.CategoryDelivery, saved.Classification.Category)

	require.Len(t, r.store.LLMCalls, 1)
	c := r.store.LLMCalls[0]
	require.Equal(t, tk.ID, c.TicketID)
	require.Equal(t, "classify", c.Step)
	require.Equal(t, string(routing.StageTicketClassify), c.Stage)
	require.Equal(t, resultmeta.TierFast, c.Tier)
	require.Equal(t, "fake", c.Provider)
	require.Equal(t, resultmeta.RouteID(routeFast), c.RouteID)
	require.Equal(t, "r1", c.RoutingVersion)
	require.Equal(t, 0, c.FallbackDepth)
	require.Equal(t, prompts.ClassifyVersion, c.PromptVersion)
	require.Equal(t, 1, c.Attempt, "attempt is the number of the attempt with an answer within the step")
	require.Equal(t, port.OutcomeOK, c.Outcome)
	require.Positive(t, c.InputTokens)
	require.Equal(t, t0, c.CreatedAt)

	require.Equal(t, []string{"ticket.processing_started", "ticket.classified", "ticket.decided"}, actions(r.store.Audit))
	started := auditOf(r, "ticket.processing_started")[0]
	require.Equal(t, "1", started.Details["attempt"])
	require.Equal(t, job.ID.String(), started.Details["job_id"])
	require.Equal(t, port.ActorTypeSystem, started.ActorType)
	classified := auditOf(r, "ticket.classified")[0]
	require.Equal(t, "fast", classified.Details["tier"])
	require.Equal(t, routeFast, classified.Details["route_id"])
	require.NotContains(t, classified.Details, "copied_from")
}

func TestHandleKeepsTicketContentOutOfTheLogs(t *testing.T) {
	r := newFRig(t, healthy())
	_, job := r.queued()

	require.NoError(t, r.handle(job))

	require.NotEmpty(t, r.lg.String())
	require.NotContains(t, r.lg.String(), "Zq-")
	require.NotContains(t, r.lg.String(), "A-100234")
}

func TestHandleOnAProcessingTicketOnlyAuditsTheAttempt(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	tk.Status = ticket.StatusProcessing
	r.store.SetTicket(tk)
	job.Attempts = 2

	require.NoError(t, r.handle(job))

	require.Equal(t, ticket.StatusAutoHandled, r.ticket(tk.ID).Status)
	require.Equal(t, int64(2), r.ticket(tk.ID).Version, "only the decision changed the state: the status was already processing")
	require.Equal(t, "2", auditOf(r, "ticket.processing_started")[0].Details["attempt"])
}

func TestHandleSkipsTheCallForAStoredClassification(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	r.failDecisionInsertOnce()
	require.Error(t, r.handle(job), "the finalization failed: the job is retried")
	require.Equal(t, 1, r.llm.totalCalls())
	require.Len(t, r.store.Classifications, 1, "the results were saved before the finalization")
	require.Empty(t, r.store.Decisions, "the finalization rolled back")

	// The retry finalizes on the saved results.
	job = r.leaseAgain(tk)
	require.NoError(t, r.handle(job))

	require.Equal(t, 1, r.llm.totalCalls(), "no second call for the saved classification")
	require.Len(t, r.store.Classifications, 1)
	require.Len(t, r.store.LLMCalls, 1)
	require.Len(t, r.store.Decisions, 1)
	require.Equal(t, ticket.StatusAutoHandled, r.ticket(tk.ID).Status)
}

// leaseAgain leases a new job for a ticket whose first job is over (the ticket is processed again).
func (r *frig) leaseAgain(tk ticket.Ticket) port.LeasedJob {
	r.t.Helper()
	r.store.Jobs = append(r.store.Jobs, memstore.Job{ID: uuid.New(), TicketID: tk.ID, Status: "queued"})
	token, err := uuid.NewV7()
	require.NoError(r.t, err)
	j := r.store.LeaseJob(tk.ID, token)
	return port.LeasedJob{ID: j.ID, Kind: "process_ticket", TicketID: tk.ID, Attempts: 2, MaxAttempts: 5, LeaseToken: token}
}

func TestHandleCountsTokensOfEarlierRunsAgainstTheTicketBudget(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	r.store.LLMCalls = append(r.store.LLMCalls, port.LLMCall{
		TicketID: tk.ID, Step: "classify", Stage: "ticket_classify", Tier: resultmeta.TierFast, Provider: "fake",
		RouteID: routeFast, RoutingVersion: "r1", ModelID: "fake-fast", PromptVersion: prompts.ClassifyVersion,
		Attempt: 1, Outcome: port.OutcomeServerError, InputTokens: 60000, OutputTokens: 39990, CreatedAt: t0,
	})

	require.NoError(t, r.handle(job))

	require.Zero(t, r.llm.totalCalls(), "the estimate does not fit into what is left of the budget")
	require.Empty(t, r.store.Classifications)
	require.Len(t, r.store.LLMCalls, 2)
	last := r.store.LLMCalls[1]
	require.Equal(t, port.CallOutcome("budget_exceeded"), last.Outcome)
	require.Zero(t, last.InputTokens+last.OutputTokens)
	j := r.store.JobOf(tk.ID)
	require.Equal(t, "done", j.Status, "a failed step is a result, not a job error")
	require.Equal(t, "token_budget_exceeded", j.LastErrorCode, "the failure code stays on the job")
	require.Equal(t, ticket.StatusInReview, r.ticket(tk.ID).Status)
	d := r.onlyDecision(tk.ID)
	require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	require.Equal(t, []policy.ReasonCode{policy.ReasonCode(policy.FailureTokenBudgetExceeded)}, d.Reasons)
}

func TestHandleCopiesTheClassificationOfTheSourceTicket(t *testing.T) {
	r := newFRig(t, healthy())
	source, sjob := r.queued()
	require.NoError(t, r.handle(sjob))
	callsBefore := r.llm.totalCalls()
	srcRow := r.store.Classifications[0]

	dup, djob := r.queued()
	dup.DuplicateOf = &source.ID
	r.store.SetTicket(dup)
	require.NoError(t, r.handle(djob))

	require.Equal(t, callsBefore, r.llm.totalCalls(), "no classification call for a duplicate")
	require.Len(t, r.store.Classifications, 2)
	cp := r.store.Classifications[1]
	require.Equal(t, dup.ID, cp.TicketID)
	require.NotNil(t, cp.CopiedFrom)
	require.Equal(t, srcRow.ID, *cp.CopiedFrom)
	require.Equal(t, srcRow.Classification, cp.Classification, "result and meta are copied")
	require.Len(t, r.store.LLMCalls, 1, "a copy makes no call and spends no tokens")
	classified := auditOf(r, "ticket.classified")
	require.Equal(t, srcRow.ID.String(), classified[len(classified)-1].Details["copied_from"])
	require.Equal(t, "done", r.store.JobOf(dup.ID).Status)
}

func TestHandleClassifiesADuplicateWhoseSourceHasNoClassificationYet(t *testing.T) {
	r := newFRig(t, healthy())
	source, _ := r.queued() // still queued: nothing classified
	dup, djob := r.queued()
	dup.DuplicateOf = &source.ID
	r.store.SetTicket(dup)

	require.NoError(t, r.handle(djob))

	require.Equal(t, 1, r.llm.totalCalls())
	require.Len(t, r.store.Classifications, 1)
	require.Nil(t, r.store.Classifications[0].CopiedFrom)
	require.Equal(t, dup.ID, r.store.Classifications[0].TicketID)
}

func TestHandleCancelsATicketTheAPICancelledAfterTheLease(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	// The API cancelled the queued ticket while the worker had leased the job: ticket cancelled, job running.
	require.NoError(t, tk.RequestCancel(t0))
	require.NoError(t, tk.Cancel(t0))
	r.store.SetTicket(tk)
	auditBefore, outboxBefore := len(r.store.Audit), len(r.store.Outbox)

	require.NoError(t, r.handle(job))

	require.Zero(t, r.llm.totalCalls())
	require.Equal(t, "cancelled", r.store.JobOf(tk.ID).Status)
	require.Equal(t, ticket.StatusCancelled, r.ticket(tk.ID).Status)
	require.Equal(t, auditBefore, len(r.store.Audit), "the API already wrote the audit and the event")
	require.Equal(t, outboxBefore, len(r.store.Outbox))
	require.Empty(t, r.store.Classifications)
}

func TestHandleCancelsAProcessingTicketWithACancelRequest(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	tk.Status = ticket.StatusProcessing
	require.NoError(t, tk.RequestCancel(t0))
	r.store.SetTicket(tk)
	r.clock.Advance(time.Minute)

	require.NoError(t, r.handle(job))

	got := r.ticket(tk.ID)
	require.Equal(t, ticket.StatusCancelled, got.Status)
	require.Zero(t, r.llm.totalCalls())
	require.Equal(t, "cancelled", r.store.JobOf(tk.ID).Status)
	require.Empty(t, r.store.Classifications)
	cancelled := auditOf(r, "ticket.cancelled")
	require.Len(t, cancelled, 1)
	require.Equal(t, port.ActorTypeSystem, cancelled[0].ActorType)
	require.Equal(t, "processing", cancelled[0].Details["previous_status"])
	require.Len(t, r.store.Outbox, 1)
	require.Equal(t, "ticket.cancelled", r.store.Outbox[0].Type)
	require.Equal(t, tk.ID, r.store.Outbox[0].AggregateID)
	require.Equal(t, t0.Add(time.Minute), r.store.Outbox[0].CreatedAt)
}

func TestHandleSeesACancelRequestMadeBetweenTheChecksAndTheCall(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	r.with(func() {
		cur := r.ticket(tk.ID)
		require.NoError(t, cur.RequestCancel(r.clock.Now()))
		r.store.SetTicket(cur)
	})

	require.NoError(t, r.handle(job))

	require.Zero(t, r.llm.totalCalls(), "the classification is not called")
	require.Equal(t, ticket.StatusCancelled, r.ticket(tk.ID).Status)
	require.Equal(t, "cancelled", r.store.JobOf(tk.ID).Status)
	require.Empty(t, r.store.Classifications)
	require.Empty(t, r.store.Decisions)
	require.Empty(t, r.store.LLMCalls)
	require.Len(t, auditOf(r, "ticket.cancelled"), 1)
}

func TestHandleKeepsTheResultOfACallThatWasUnderwayWhenCancelArrives(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	// The request arrives after the pre-call check: the call completes, its result and accounting are
	// kept, and the ticket is cancelled at the end (03 section 8.3).
	cancelAfter := &cancelAfterCall{r: r, id: tk.ID}
	r.h = newHandler(t, r.store, r.clock, cancelAfter.wrap(r.llm.reg), r.llm.rc, 100000, r.lg)

	require.NoError(t, r.handle(job))

	require.Equal(t, 1, r.llm.totalCalls())
	require.Len(t, r.store.LLMCalls, 1)
	require.Len(t, r.store.Classifications, 1)
	require.Equal(t, ticket.StatusCancelled, r.ticket(tk.ID).Status)
	require.Equal(t, "cancelled", r.store.JobOf(tk.ID).Status)
	require.Empty(t, r.store.Decisions, "a cancelled ticket gets no decision (03 section 8.3)")
	require.Empty(t, r.store.Reviews)
	require.Len(t, auditOf(r, "ticket.cancelled"), 1)
}

// cancelAfterCall requests the cancellation of the ticket right after the provider answered.
type cancelAfterCall struct {
	r  *frig
	id uuid.UUID
}

type afterCallRegistry struct {
	port.AnalyzerRegistry
	c *cancelAfterCall
}

func (c *cancelAfterCall) wrap(inner port.AnalyzerRegistry) port.AnalyzerRegistry {
	return afterCallRegistry{AnalyzerRegistry: inner, c: c}
}

func (a afterCallRegistry) Text(route resultmeta.RouteID) (port.TextAnalyzer, error) {
	inner, err := a.AnalyzerRegistry.Text(route)
	if err != nil {
		return nil, err
	}
	return afterCallAnalyzer{inner: inner, c: a.c}, nil
}

type afterCallAnalyzer struct {
	inner port.TextAnalyzer
	c     *cancelAfterCall
}

func (a afterCallAnalyzer) AnalyzeText(ctx context.Context, req port.TextRequest) (port.ModelResponse, error) {
	resp, err := a.inner.AnalyzeText(ctx, req)
	cur := a.c.r.ticket(a.c.id)
	if rerr := cur.RequestCancel(a.c.r.clock.Now()); rerr != nil {
		panic(rerr)
	}
	a.c.r.store.SetTicket(cur)
	return resp, err
}

func TestHandleWithALostLeaseAfterTheLeaseChecksWritesNothing(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	r.store.SetLeaseToken(tk.ID, uuid.New()) // another worker holds the job now

	require.NoError(t, r.handle(job), "not an error: the other worker owns the job")

	require.Zero(t, r.llm.totalCalls())
	require.Equal(t, ticket.StatusQueued, r.ticket(tk.ID).Status, "no side effects")
	require.Empty(t, r.store.Audit)
	require.Empty(t, r.store.Classifications)
	require.Equal(t, "running", r.store.JobOf(tk.ID).Status)
}

func TestHandleWithALeaseLostDuringTheCallSavesAccountingButNoResult(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	takeover := func() { r.store.SetLeaseToken(tk.ID, uuid.New()) }
	r.h = newHandler(t, r.store, r.clock, afterTakeover{AnalyzerRegistry: r.llm.reg, take: takeover}, r.llm.rc, 100000, r.lg)

	require.NoError(t, r.handle(job))

	require.Equal(t, 1, r.llm.totalCalls())
	require.Len(t, r.store.LLMCalls, 1, "the tokens were spent: the accounting is kept")
	require.Empty(t, r.store.Classifications, "the fenced write rolled back")
	require.Equal(t, "running", r.store.JobOf(tk.ID).Status, "the job belongs to the other worker")
	require.Empty(t, r.store.Decisions)
}

type afterTakeover struct {
	port.AnalyzerRegistry
	take func()
}

func (a afterTakeover) Text(route resultmeta.RouteID) (port.TextAnalyzer, error) {
	inner, err := a.AnalyzerRegistry.Text(route)
	if err != nil {
		return nil, err
	}
	return takeoverAnalyzer{inner: inner, take: a.take}, nil
}

type takeoverAnalyzer struct {
	inner port.TextAnalyzer
	take  func()
}

func (a takeoverAnalyzer) AnalyzeText(ctx context.Context, req port.TextRequest) (port.ModelResponse, error) {
	resp, err := a.inner.AnalyzeText(ctx, req)
	a.take()
	return resp, err
}

func TestHandleEndsTheJobWhenTheProcessingDeadlineHasPassed(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	r.clock.Advance(2*time.Hour + time.Second)

	require.NoError(t, r.handle(job))

	require.Zero(t, r.llm.totalCalls())
	j := r.store.JobOf(tk.ID)
	require.Equal(t, "dead", j.Status)
	require.Equal(t, "processing_timeout", j.LastErrorCode)
	require.Equal(t, ticket.StatusInReview, r.ticket(tk.ID).Status, "the terminal finalization decided the ticket")
	d := r.onlyDecision(tk.ID)
	require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	require.Equal(t, []policy.ReasonCode{policy.ReasonCode(policy.FailureProcessingTimeout)}, d.Reasons)
}

func TestHandleEndsTheJobWhenTheAttemptsAreExceeded(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	job.Attempts = job.MaxAttempts + 1

	require.NoError(t, r.handle(job))

	require.Zero(t, r.llm.totalCalls())
	j := r.store.JobOf(tk.ID)
	require.Equal(t, "dead", j.Status)
	require.Equal(t, "processing_failed", j.LastErrorCode)
	require.Equal(t, ticket.StatusInReview, r.ticket(tk.ID).Status)
	d := r.onlyDecision(tk.ID)
	require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	require.Equal(t, []policy.ReasonCode{policy.ReasonCode(policy.FailureProcessingFailed)}, d.Reasons)
}

func TestHandleChecksCancellationBeforeTheDeadline(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	tk.Status = ticket.StatusProcessing
	require.NoError(t, tk.RequestCancel(t0))
	r.store.SetTicket(tk)
	r.clock.Advance(3 * time.Hour)

	require.NoError(t, r.handle(job))

	require.Equal(t, ticket.StatusCancelled, r.ticket(tk.ID).Status, "03 section 5.1: cancellation is check number one")
	require.Equal(t, "cancelled", r.store.JobOf(tk.ID).Status)
}

func TestHandleAskForACountedRetryWhenEveryProviderIsUnavailable(t *testing.T) {
	s := llmSpec{
		providers: []provSpec{{name: "down", failAll: "server_error"}},
		routes:    []routeSpec{{id: routeDown, provider: "down", retries: 3}},
		classify:  routeDown,
	}
	r := newFRig(t, s)
	tk, job := r.queued()

	err := r.handle(job)

	var jf *port.JobFailure
	require.ErrorAs(t, err, &jf)
	require.False(t, jf.Uncounted)
	require.Equal(t, processticket.CodeLLMUnavailable, jf.Code)
	require.Equal(t, []port.CallOutcome{port.OutcomeServerError, port.OutcomeServerError, port.OutcomeServerError}, outcomes(r.store.LLMCalls),
		"the three attempts of the call are accounted")
	require.Equal(t, "running", r.store.JobOf(tk.ID).Status, "the runner reschedules it")
	require.Equal(t, ticket.StatusProcessing, r.ticket(tk.ID).Status)
	require.Empty(t, r.store.Classifications)
}

func TestHandleAsksForAnUncountedRetryAtTheEarliestBreakerTimeWhenAllBreakersAreOpen(t *testing.T) {
	open := func(d time.Duration) routing.Breaker {
		return routing.Breaker{Failures: 1, Open: d, OpenMax: time.Hour}
	}
	s := llmSpec{
		providers: []provSpec{
			{name: "down", failAll: "server_error", breaker: open(20 * time.Second)},
			{name: "alt", failAll: "server_error", breaker: open(50 * time.Second)},
		},
		routes: []routeSpec{
			{id: routeDown, provider: "down", retries: 1, fallback: []string{routeAlt}},
			{id: routeAlt, provider: "alt", retries: 1},
		},
		classify: routeDown,
	}
	r := newFRig(t, s)
	_, job := r.queued()
	var jf *port.JobFailure
	require.ErrorAs(t, r.handle(job), &jf)
	require.False(t, jf.Uncounted, "the first run fails on the network: counted, and it opens both breakers")
	calls := r.llm.totalCalls()
	require.Equal(t, 2, calls)

	err := r.handle(job)

	require.ErrorAs(t, err, &jf)
	require.True(t, jf.Uncounted)
	require.Equal(t, processticket.CodeLLMBreakersOpen, jf.Code)
	require.Equal(t, t0.Add(20*time.Second), jf.RetryAt, "the earliest RetryAt; the runner adds the jitter")
	require.Equal(t, calls, r.llm.totalCalls(), "no calls while the breakers are open")
	tail := r.store.LLMCalls[len(r.store.LLMCalls)-2:]
	require.Equal(t, []port.CallOutcome{port.OutcomeCircuitOpen, port.OutcomeCircuitOpen}, outcomes(tail))
	require.Equal(t, []int{0, 1}, []int{tail[0].FallbackDepth, tail[1].FallbackDepth})
}

func TestHandleStoresTheFallbackRouteAndAuditsItInItsOwnTransaction(t *testing.T) {
	s := llmSpec{
		providers: []provSpec{{name: "down", failAll: "overloaded"}, {name: "alt"}},
		routes: []routeSpec{
			{id: routeDown, provider: "down", retries: 1, fallback: []string{routeAlt}},
			{id: routeAlt, provider: "alt", retries: 1},
		},
		classify: routeDown,
	}
	r := newFRig(t, s)
	tk, job := r.queued()

	require.NoError(t, r.handle(job))

	require.Len(t, r.store.Classifications, 1)
	m := r.store.Classifications[0].Classification.Meta
	require.Equal(t, resultmeta.RouteID(routeAlt), m.RouteID)
	require.Equal(t, "alt", m.Provider)
	require.Equal(t, 1, m.FallbackDepth)
	require.Len(t, r.store.LLMCalls, 2)
	require.Equal(t, port.OutcomeOverloaded, r.store.LLMCalls[0].Outcome)
	require.Equal(t, 0, r.store.LLMCalls[0].FallbackDepth)
	require.Equal(t, port.OutcomeOK, r.store.LLMCalls[1].Outcome)
	require.Equal(t, 1, r.store.LLMCalls[1].FallbackDepth)
	require.Equal(t, resultmeta.RouteID(routeAlt), r.store.LLMCalls[1].RouteID)
	fb := auditOf(r, "llm.fallback_used")
	require.Len(t, fb, 1)
	require.Equal(t, routeDown, fb[0].Details["from_route"])
	require.Equal(t, routeAlt, fb[0].Details["to_route"])
	require.Equal(t, tk.ID, *fb[0].TicketID)
}
