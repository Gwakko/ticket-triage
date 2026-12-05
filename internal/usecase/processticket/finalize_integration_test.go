//go:build integration

package processticket_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/jobrunner"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// decisionRow is a decisions row as the database holds it.
type decisionRow struct {
	Outcome        string
	Reasons        []string
	Priority       *string
	ThresholdRoute *string
	Versions       []string
	PolicyVersion  string
}

func (r *irig) decision(id uuid.UUID) decisionRow {
	r.t.Helper()
	require.Equal(r.t, 1, r.count(`SELECT count(*) FROM decisions WHERE ticket_id = $1`, id), "exactly one decision")
	var d decisionRow
	require.NoError(r.t, r.pool.QueryRow(context.Background(),
		`SELECT outcome, reasons, priority, threshold_route, routing_versions, policy_version FROM decisions WHERE ticket_id = $1`, id).
		Scan(&d.Outcome, &d.Reasons, &d.Priority, &d.ThresholdRoute, &d.Versions, &d.PolicyVersion))
	return d
}

// runJobs drives the real job runner until cond holds.
func (r *irig) runJobs(t *testing.T, h port.JobHandler, cond func() bool) {
	t.Helper()
	run := jobrunner.New(jobrunner.Deps{
		Queue: r.queue, Handler: h, Clock: r.clock, IDs: memstore.IDs{}, Rand: fixedRandom(0.5),
	}, jobrunner.Config{Owner: "test", Concurrency: 1, Lease: time.Hour, ShutdownGrace: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run.Run(ctx) }()
	require.Eventually(t, cond, 20*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
}

func (r *irig) makeDue(id uuid.UUID) {
	r.t.Helper()
	_, err := r.pool.Exec(context.Background(), `UPDATE jobs SET run_at = $1 WHERE ticket_id = $2 AND status = 'queued'`, r.clock.Now(), id)
	require.NoError(r.t, err)
}

// Covers: EC-82
func TestIntegrationTheProviderDownLongerThanTheAttemptsEndsWithTheTerminalFinalization(t *testing.T) {
	// The breaker never opens: every attempt of the job counts.
	r := newIRig(t, llmSpec{
		providers: []provSpec{{name: "down", failAll: "server_error", breaker: routing.Breaker{Failures: 1000, Open: time.Second, OpenMax: time.Minute}}},
		routes:    []routeSpec{{id: routeFast, provider: "down", retries: 3}},
		classify:  routeFast,
	})
	// The provider is down, the policy still knows the route.
	out := r.send(secretText)

	for attempt := 1; attempt <= 4; attempt++ {
		r.runJobs(t, r.h, func() bool {
			return r.count(`SELECT count(*) FROM jobs WHERE status = 'queued' AND attempts = $1 AND last_error_code = 'llm_unavailable'`, attempt) == 1
		})
		require.Equal(t, "processing", r.status(out.TicketID), "a retry leaves the status alone")
		r.makeDue(out.TicketID)
	}
	r.runJobs(t, r.h, func() bool { return r.jobStatus(out.TicketID) == "dead" })

	d := r.decision(out.TicketID)
	require.Equal(t, "needs_human", d.Outcome)
	require.Equal(t, []string{"llm_unavailable"}, d.Reasons)
	require.Equal(t, "in_review", r.status(out.TicketID))
	require.Equal(t, 5, r.job(out.TicketID).Attempts)
	require.Equal(t, "llm_unavailable", r.job(out.TicketID).Code)
	require.Equal(t, 1, r.count(`SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'job.dead'`, out.TicketID))
	require.Equal(t, 4, r.count(`SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'job.retry_scheduled'`, out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM review_items WHERE ticket_id = $1 AND kind = 'needs_human' AND status = 'open'`, out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.review_opened'`, out.TicketID))
	require.Zero(t, r.count(`SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.classified'`, out.TicketID), "no classification")
	require.Equal(t, 15, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1`, out.TicketID), "five attempts of three calls, all accounted")
}

// Covers: EC-83
func TestIntegrationAProviderDownPastTheTicketDeadlineEndsWithProcessingTimeout(t *testing.T) {
	// One failing call opens the breaker for three hours: every later run skips the chain.
	r := newIRig(t, llmSpec{
		providers: []provSpec{{name: "down", failAll: "server_error", breaker: routing.Breaker{Failures: 1, Open: 3 * time.Hour, OpenMax: 3 * time.Hour}}},
		routes:    []routeSpec{{id: routeFast, provider: "down", retries: 1}},
		classify:  routeFast,
	})
	out := r.send(secretText)
	r.runJobs(t, r.h, func() bool {
		return r.count(`SELECT count(*) FROM jobs WHERE status = 'queued' AND last_error_code = 'llm_unavailable'`) == 1
	})
	r.makeDue(out.TicketID)
	r.runJobs(t, r.h, func() bool {
		return r.count(`SELECT count(*) FROM jobs WHERE status = 'queued' AND last_error_code = 'llm_circuit_open'`) == 1
	})
	require.Equal(t, 1, r.llm.totalCalls(), "the second run made no call")

	r.clock.Advance(2*time.Hour + time.Second) // past ProcessingDeadline, the breaker is still open
	r.makeDue(out.TicketID)
	require.NoError(t, r.h.Handle(context.Background(), r.lease()))

	d := r.decision(out.TicketID)
	require.Equal(t, "needs_human", d.Outcome)
	require.Equal(t, []string{"processing_timeout"}, d.Reasons)
	require.Equal(t, "dead", r.jobStatus(out.TicketID))
	require.Equal(t, "in_review", r.status(out.TicketID))
	require.Equal(t, 1, r.llm.totalCalls(), "the terminal finalization makes no call")
}

// Covers: EC-91
func TestIntegrationAWorkerThatLostItsLeaseCannotAddASecondDecision(t *testing.T) {
	r := newIRig(t, healthy())
	out := r.send(secretText)
	jobA := r.lease()
	workerB := r.h // the same handler without the hook
	taken := false
	r.h = newHandler(t, r.store, r.clock, hookRegistry{AnalyzerRegistry: r.llm.reg, onText: func() {
		if taken {
			return
		}
		taken = true
		// A is slow: its lease expires, B takes the job over and finalizes the ticket.
		r.clock.Advance(10 * time.Minute)
		jobB := r.lease()
		require.NotEqual(t, jobA.LeaseToken, jobB.LeaseToken)
		require.NoError(t, workerB.Handle(context.Background(), jobB))
		require.Equal(t, "done", r.jobStatus(out.TicketID))
	}}, r.llm.rc, 100000, r.lg)

	require.NoError(t, r.h.Handle(context.Background(), jobA), "not an error: the job belongs to the other worker")

	d := r.decision(out.TicketID) // exactly one row
	require.Equal(t, "auto_handle", d.Outcome)
	require.Equal(t, "auto_handled", r.status(out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.decided'`, out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.auto_handled'`, out.TicketID))
	require.Equal(t, 2, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1`, out.TicketID), "both workers paid for their call and both calls are accounted")
	require.Len(t, r.classifications(out.TicketID), 1)
}

// Covers: EC-92
func TestIntegrationAFailedFinalizationRollsBackAndTheRetryEndsWithOneDecision(t *testing.T) {
	r := newIRig(t, healthy())
	out := r.send(secretText)
	job := r.lease()
	faulty := &faultyTx{inner: r.store, armed: true}
	h := newHandlerWith(t, testPolicy(), faulty, r.clock, r.llm.reg, r.llm.rc, 100000, r.lg)

	err := h.Handle(context.Background(), job)

	var failure *port.JobFailure
	require.ErrorAs(t, err, &failure, "the job is retried")
	require.False(t, failure.Uncounted, "the attempt counts")
	require.Zero(t, r.count(`SELECT count(*) FROM decisions`), "the finalization rolled back as a whole")
	require.Zero(t, r.count(`SELECT count(*) FROM review_items`))
	require.Zero(t, r.count(`SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type IN ('ticket.auto_handled', 'ticket.review_opened')`, out.TicketID))
	require.Zero(t, r.count(`SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.decided'`, out.TicketID))
	require.Equal(t, "processing", r.status(out.TicketID))
	require.Equal(t, "running", r.jobStatus(out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1`, out.TicketID), "the accounting survives the rollback")
	require.Len(t, r.classifications(out.TicketID), 1, "the result was saved before the finalization")

	// The retry (the same lease stands in for the next one) finalizes on the saved result.
	require.NoError(t, h.Handle(context.Background(), job))

	require.Equal(t, "auto_handle", r.decision(out.TicketID).Outcome)
	require.Equal(t, "done", r.jobStatus(out.TicketID))
	require.Equal(t, 1, r.llm.totalCalls(), "no second call")
	require.Equal(t, 1, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1`, out.TicketID))
}

// Covers: EC-138
func TestIntegrationAResultOfARemovedRouteIsSentToAHuman(t *testing.T) {
	r := newIRig(t, healthy())
	out := r.send(secretText)
	// A classification saved under a route that the current policy does not know.
	removed := resultmeta.RouteID("removed.classify")
	c, err := classification.New(classification.Fields{
		PrimaryLanguage: "en", Category: classification.CategoryDelivery, Sentiment: classification.SentimentNeutral,
		Importance: classification.ImportanceMedium, Urgency: classification.UrgencyNormal,
		Action: classification.ActionReplyTemplate, TemplateID: ptr(classification.TemplateOrderStatus),
		ImageTextConsistency: classification.ConsistencyNotApplicable,
		Confidence:           classification.Confidence{Category: 0.99, Importance: 0.99, Action: 0.99}, Reason: "stored",
	}, resultmeta.ResultMeta{
		Tier: resultmeta.TierFast, RouteID: removed, Provider: "fake", ModelID: "fake-fast",
		PromptVersion: prompts.ClassifyVersion, SchemaVersion: prompts.ClassificationSchemaName, RoutingVersion: "r0",
	})
	require.NoError(t, err)
	require.NoError(t, r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		_, err := tx.Classifications.Insert(ctx, port.NewClassification{ID: uuid.New(), TicketID: out.TicketID, Classification: c, CreatedAt: t0})
		return err
	}))

	require.NoError(t, r.h.Handle(context.Background(), r.lease()))

	require.Zero(t, r.llm.totalCalls(), "the saved result is used, whatever its route")
	d := r.decision(out.TicketID)
	require.Equal(t, "needs_human", d.Outcome)
	require.Equal(t, []string{"route_unknown"}, d.Reasons)
	require.Equal(t, "normal", *d.Priority)
	require.Equal(t, "in_review", r.status(out.TicketID))
	require.Equal(t, []string{"r0"}, d.Versions)
}

// Covers: EC-137
//
// Only the classification half of the row exists: there is no image analysis before M6, so the
// mixed versions come from the classification of attempt 1 (under r1, saved) and the escalation of
// attempt 2 (under r2).
func TestIntegrationResultsOfTwoRoutingVersionsAreAllRecordedInTheDecision(t *testing.T) {
	script := fake.Script{
		scriptKey(resultmeta.TierFast):   {answer(t, withConfidence(0.75, 0.95, 0.95))},
		scriptKey(resultmeta.TierStrong): {answer(t, nil)},
	}
	// Routing r1: the fast stage only. Routing r2: the fast stage and the escalation.
	r1 := scripted(script)
	r1.escalate = ""
	r2 := scripted(script)
	r2.version = "r2"

	r := newIRig(t, r1)
	out := r.sendWith(scriptSubject, scriptText)
	job := r.lease()
	faulty := &faultyTx{inner: r.store, armed: true}
	h1 := newHandlerWith(t, testPolicy(), faulty, r.clock, r.llm.reg, r.llm.rc, 100000, r.lg)
	require.Error(t, h1.Handle(context.Background(), job), "attempt 1: the fast result is saved, the finalization fails")
	require.Len(t, r.classifications(out.TicketID), 1)

	// The worker restarts with routing r2; attempt 2 takes the same job again.
	llm2 := newLLM(t, r.clock, r2)
	h2 := newHandler(t, r.store, r.clock, llm2.reg, llm2.rc, 100000, r.lg)
	require.NoError(t, h2.Handle(context.Background(), job))

	require.Equal(t, 1, r.llm.callsOf("fake", routeFast), "the saved fast result was not asked for again")
	require.Zero(t, llm2.callsOf("fake", routeFast))
	require.Equal(t, 1, llm2.callsOf("fake", routeStrong), "the escalation ran under r2")
	d := r.decision(out.TicketID)
	require.Equal(t, []string{"r1", "r2"}, d.Versions)
	require.Equal(t, routeStrong, *d.ThresholdRoute)
	var versions string
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT details->>'routing_versions' FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.decided'`, out.TicketID).Scan(&versions))
	require.Equal(t, "r1,r2", versions)
}

func ptr[T any](v T) *T { return &v }
