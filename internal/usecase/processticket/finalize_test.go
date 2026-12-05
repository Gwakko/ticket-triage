package processticket_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// scripted is a spec with one provider answering by the script: a fast route, a strong route and
// the stage ticket_escalate.
func scripted(script fake.Script) llmSpec {
	return llmSpec{
		providers: []provSpec{{name: "fake", script: script}},
		routes: []routeSpec{
			{id: routeFast, provider: "fake", retries: 3},
			{id: routeStrong, provider: "fake", retries: 3},
		},
		classify: routeFast,
		escalate: routeStrong,
	}
}

// queuedScripted stores the ticket the scripts answer.
func (r *frig) queuedScripted() (ticket.Ticket, port.LeasedJob) {
	r.t.Helper()
	tk := r.store.AddTicket("intake-a", ticket.StatusQueued, r.clock.Now())
	tk.Subject, tk.Text = scriptSubject, scriptText
	r.store.SetTicket(tk)
	return tk, r.lease(tk, 1)
}

func reasonsOf(d policy.Decision) []string {
	out := make([]string, len(d.Reasons))
	for i, c := range d.Reasons {
		out[i] = string(c)
	}
	return out
}

func eventTypes(r *frig) []string {
	out := make([]string, len(r.store.Outbox))
	for i, e := range r.store.Outbox {
		out[i] = e.Type
	}
	return out
}

func TestFinalizationAutoHandlesAConfidentClassification(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()

	require.NoError(t, r.handle(job))

	d := r.onlyDecision(tk.ID)
	require.Equal(t, policy.OutcomeAutoHandle, d.Outcome)
	require.Empty(t, d.Reasons)
	require.Nil(t, d.Priority)
	require.Equal(t, routeFast, string(*d.ThresholdRoute))
	require.Equal(t, []string{"r1"}, d.RoutingVersions)
	require.Equal(t, "p1", d.PolicyVersion)
	got := r.ticket(tk.ID)
	require.Equal(t, ticket.StatusAutoHandled, got.Status)
	require.NotNil(t, got.DecidedAt)
	require.Empty(t, r.store.Reviews, "no review item for an automatic decision")
	require.Equal(t, []string{"ticket.classified", "ticket.auto_handled"}, eventTypes(r))
	require.Equal(t, "done", r.store.JobOf(tk.ID).Status)

	decided := auditOf(r, "ticket.decided")
	require.Len(t, decided, 1)
	require.Equal(t, "auto_handle", decided[0].Details["outcome"])
	require.Equal(t, routeFast, decided[0].Details["threshold_route"])
	require.Equal(t, "r1", decided[0].Details["routing_versions"])
	classified := r.store.Outbox[0].Payload
	require.Equal(t, "delivery", classified["category"])
	require.Equal(t, routeFast, classified["route_id"])
	require.Equal(t, "r1", classified["routing_version"])
	require.NotContains(t, classified, "reason", "the model's reason never leaves the system")
}

// Covers: EC-140
func TestFallbackRouteDecidesByItsOwnThresholdsAndFlag(t *testing.T) {
	// R0 is down; R1 answers with confidences above every threshold but has auto_allowed = false.
	r := newFRig(t, llmSpec{
		providers: []provSpec{{name: "down", failAll: "server_error"}, {name: "fake"}},
		routes: []routeSpec{
			{id: routeDown, provider: "down", retries: 1, fallback: []string{routeNoAuto}},
			{id: routeNoAuto, provider: "fake", retries: 1},
		},
		classify: routeDown,
	})
	tk, job := r.queued()

	require.NoError(t, r.handle(job))

	d := r.onlyDecision(tk.ID)
	require.Equal(t, policy.OutcomeNeedsApproval, d.Outcome)
	require.Equal(t, []string{"route_auto_disabled"}, reasonsOf(d))
	require.Equal(t, routeNoAuto, string(*d.ThresholdRoute))
	require.Equal(t, ticket.StatusInReview, r.ticket(tk.ID).Status)
	require.Len(t, r.store.Reviews, 1)
	review := r.store.Reviews[0]
	require.Equal(t, policy.OutcomeNeedsApproval, review.Kind)
	require.Equal(t, policy.PriorityNormal, review.Priority)
	require.Equal(t, "delivery", review.Proposed.Category)
	require.Equal(t, "reply_template", review.Proposed.Action)
	require.Equal(t, []string{"ticket.classified", "ticket.review_opened"}, eventTypes(r))
	opened := r.store.Outbox[1].Payload
	require.Equal(t, review.ID.String(), opened["review_id"])
	require.Equal(t, []string{"route_auto_disabled"}, opened["reasons"])
	require.Len(t, auditOf(r, "review.opened"), 1)
	require.Len(t, auditOf(r, "ticket.decided"), 1)
}

// Covers: EC-77
func TestModelsThatDisagreeSendTheTicketToAHuman(t *testing.T) {
	script := fake.Script{
		scriptKey(resultmeta.TierFast):   {answer(t, withConfidence(0.95, 0.95, 0.80))},
		scriptKey(resultmeta.TierStrong): {answer(t, func(m map[string]any) { m["suggested_action"] = "request_info"; m["template_id"] = nil })},
	}
	r := newFRig(t, scripted(script))
	tk, job := r.queuedScripted()

	require.NoError(t, r.handle(job))

	d := r.onlyDecision(tk.ID)
	require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	require.Equal(t, []string{"model_disagreement"}, reasonsOf(d))
	require.Equal(t, policy.PriorityNormal, *d.Priority)
	require.Equal(t, resultmeta.TierStrong, *d.EffectiveTier)
	require.Equal(t, routeStrong, string(*d.ThresholdRoute), "thresholds of the route that gave the effective result")
	require.Len(t, r.store.Classifications, 2)
}

// Covers: EC-87
func TestAFailedEscalationSendsTheTicketToAHuman(t *testing.T) {
	fast := answer(t, withConfidence(0.75, 0.95, 0.95)) // below auto, above approval: escalation is due
	for name, strong := range map[string]fake.Step{
		"strong overloaded until the retries are used up": failing("overloaded"),
		"strong invalid twice":                            rawAnswer("not json {"),
	} {
		t.Run(name, func(t *testing.T) {
			r := newFRig(t, scripted(fake.Script{
				scriptKey(resultmeta.TierFast):   {fast},
				scriptKey(resultmeta.TierStrong): {strong},
			}))
			tk, job := r.queuedScripted()

			require.NoError(t, r.handle(job))

			require.Positive(t, r.llm.callsOf("fake", routeStrong), "the strong model was asked")
			d := r.onlyDecision(tk.ID)
			require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
			require.Contains(t, reasonsOf(d), "escalation_failed")
			require.Equal(t, ticket.StatusInReview, r.ticket(tk.ID).Status)
			require.Equal(t, "done", r.store.JobOf(tk.ID).Status, "an unavailable strong tier is not a job retry")
			require.Len(t, r.store.Classifications, 1, "the valid fast result is kept")
		})
	}
}

// Covers: EC-119
func TestWithEscalationDisabledTheStrongModelIsNeverCalled(t *testing.T) {
	pc := testPolicy()
	pc.EscalationEnabled = false

	t.Run("low action confidence goes to approval", func(t *testing.T) {
		r := newFRigWith(t, scripted(fake.Script{
			scriptKey(resultmeta.TierFast): {answer(t, withConfidence(0.95, 0.95, 0.80))},
		}), pc)
		tk, job := r.queuedScripted()

		require.NoError(t, r.handle(job))

		require.Zero(t, r.llm.callsOf("fake", routeStrong))
		d := r.onlyDecision(tk.ID)
		require.Equal(t, policy.OutcomeNeedsApproval, d.Outcome)
		require.Equal(t, []string{"confidence_below_auto"}, reasonsOf(d))
	})

	t.Run("an invalid answer is tried twice on the fast route and not on the strong one", func(t *testing.T) {
		r := newFRigWith(t, scripted(fake.Script{
			scriptKey(resultmeta.TierFast): {rawAnswer("not json {")},
		}), pc)
		tk, job := r.queuedScripted()

		require.NoError(t, r.handle(job))

		require.Equal(t, 2, r.llm.callsOf("fake", routeFast))
		require.Zero(t, r.llm.callsOf("fake", routeStrong))
		d := r.onlyDecision(tk.ID)
		require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
		require.Equal(t, []string{"llm_invalid_output"}, reasonsOf(d))
	})
}

func TestAFailedClassificationStepIsDecidedWithItsFailureCode(t *testing.T) {
	r := newFRig(t, scripted(fake.Script{
		scriptKey(resultmeta.TierFast): {rawAnswer("not json {")},
	}))
	tk, job := r.queuedScripted()

	require.NoError(t, r.handle(job))

	d := r.onlyDecision(tk.ID)
	require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	require.Equal(t, []string{"llm_invalid_output"}, reasonsOf(d))
	require.Nil(t, d.EffectiveTier)
	require.Nil(t, d.ThresholdRoute)
	require.Equal(t, "none", string(d.Action))
	require.Equal(t, ticket.StatusInReview, r.ticket(tk.ID).Status, "the ticket does not stay in processing")
	j := r.store.JobOf(tk.ID)
	require.Equal(t, "done", j.Status)
	require.Equal(t, "llm_invalid_output", j.LastErrorCode, "the failure code is stored")
	require.Empty(t, r.store.Classifications)
	require.Len(t, r.store.Reviews, 1)
	require.Equal(t, policy.OutcomeNeedsHuman, r.store.Reviews[0].Kind)
	require.Empty(t, r.store.Reviews[0].Proposed.Category, "no classification: empty proposal")
	require.Equal(t, []string{"ticket.review_opened"}, eventTypes(r), "no ticket.classified without a classification")
}

func TestARepeatedSubmissionIsSentToAHumanWithHighPriority(t *testing.T) {
	r := newFRig(t, healthy())
	source, sjob := r.queued()
	require.NoError(t, r.handle(sjob))
	dup, djob := r.queued()
	dup.DuplicateOf = &source.ID
	r.store.SetTicket(dup)

	require.NoError(t, r.handle(djob))

	d := r.onlyDecision(dup.ID)
	require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	require.Equal(t, []string{"repeat_submission"}, reasonsOf(d))
	require.Equal(t, policy.PriorityHigh, *d.Priority)
}

func TestTheTerminalFinalizationAfterTheLastAttemptDecidesOnTheSavedResults(t *testing.T) {
	t.Run("no classification: the last failure is the reason", func(t *testing.T) {
		r := newFRig(t, healthy())
		tk, job := r.queued()
		job.Attempts = job.MaxAttempts

		require.NoError(t, r.h.Exhausted(context.Background(), job, "llm_unavailable"))

		d := r.onlyDecision(tk.ID)
		require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
		require.Equal(t, []string{"llm_unavailable"}, reasonsOf(d))
		require.Equal(t, ticket.StatusInReview, r.ticket(tk.ID).Status)
		j := r.store.JobOf(tk.ID)
		require.Equal(t, "dead", j.Status)
		require.Equal(t, "llm_unavailable", j.LastErrorCode)
		require.Zero(t, r.llm.totalCalls(), "the terminal finalization makes no call")
	})

	t.Run("a saved fast result whose escalation is due and missing counts as a failed escalation", func(t *testing.T) {
		r := newFRig(t, scripted(fake.Script{
			scriptKey(resultmeta.TierFast):   {answer(t, withConfidence(0.75, 0.95, 0.95))},
			scriptKey(resultmeta.TierStrong): {failing("overloaded")},
		}))
		tk, job := r.queuedScripted()
		r.failDecisionInsertOnce()
		require.Error(t, r.handle(job), "the first finalization fails after the fast result was saved")
		callsBefore := r.llm.totalCalls()

		require.NoError(t, r.h.Exhausted(context.Background(), job, "processing_failed"))

		d := r.onlyDecision(tk.ID)
		require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
		require.Contains(t, reasonsOf(d), "escalation_failed")
		require.Equal(t, "dead", r.store.JobOf(tk.ID).Status)
		require.Equal(t, callsBefore, r.llm.totalCalls())
	})

	t.Run("a cancel request wins over the terminal finalization", func(t *testing.T) {
		r := newFRig(t, healthy())
		tk, job := r.queued()
		cur := r.ticket(tk.ID)
		cur.Status = ticket.StatusProcessing
		require.NoError(t, cur.RequestCancel(t0))
		r.store.SetTicket(cur)

		require.NoError(t, r.h.Exhausted(context.Background(), job, "processing_failed"))

		require.Empty(t, r.store.Decisions)
		require.Equal(t, ticket.StatusCancelled, r.ticket(tk.ID).Status)
		require.Equal(t, "cancelled", r.store.JobOf(tk.ID).Status)
	})
}

func TestTheTerminalFinalizationOfAQueuedTicketMovesItThroughProcessing(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	r.clock.Advance(3 * time.Hour) // past the 2 h deadline

	require.NoError(t, r.handle(job))

	got := r.ticket(tk.ID)
	require.Equal(t, ticket.StatusInReview, got.Status)
	require.NotNil(t, got.DecidedAt)
	require.Equal(t, []string{"processing_timeout"}, reasonsOf(r.onlyDecision(tk.ID)))
}

func TestARetryAfterAFailedFinalizationLeavesExactlyOneDecision(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	r.failDecisionInsertOnce()

	require.Error(t, r.handle(job))
	require.Empty(t, r.store.Decisions)
	require.Empty(t, r.store.Reviews)
	require.Equal(t, ticket.StatusProcessing, r.ticket(tk.ID).Status, "the ticket stays processing until the finalization commits")
	require.Equal(t, "running", r.store.JobOf(tk.ID).Status)

	require.NoError(t, r.handle(job))
	require.Len(t, r.store.Decisions, 1)
	require.Equal(t, 1, r.llm.totalCalls(), "the retry made no new call")
}

// A second finalization of the same ticket cannot add a decision: the store refuses it.
func TestADecisionIsNeverWrittenTwice(t *testing.T) {
	r := newFRig(t, healthy())
	tk, job := r.queued()
	require.NoError(t, r.handle(job))
	// A stale worker still holding a lease token of an old job tries to finalize the decided ticket.
	stale := r.leaseAgain(tk)

	require.NoError(t, r.handle(stale), "the unexpected status ends the job dead, it does not decide again")

	require.Len(t, r.store.Decisions, 1)
	for _, j := range r.store.Jobs {
		if j.ID == stale.ID {
			require.Equal(t, "dead", j.Status)
		}
	}
}

// 03 section 5.4: the decision of a terminal finalization is always needs_human, even when the
// saved results alone would be decided automatically.
func TestTheTerminalFinalizationIsNeverAutomaticWhateverThePolicySays(t *testing.T) {
	cases := map[string]struct {
		finish func(r *frig, job port.LeasedJob) error
		code   string
	}{
		"attempts exhausted": {code: "processing_failed", finish: func(r *frig, job port.LeasedJob) error {
			return r.h.Exhausted(context.Background(), job, "processing_failed")
		}},
		"provider unavailable on the last attempt": {code: "llm_unavailable", finish: func(r *frig, job port.LeasedJob) error {
			return r.h.Exhausted(context.Background(), job, "llm_unavailable")
		}},
		"deadline passed": {code: "processing_timeout", finish: func(r *frig, job port.LeasedJob) error {
			r.clock.Advance(3 * time.Hour)
			return r.handle(job)
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newFRig(t, healthy())
			tk, job := r.queued()
			r.failDecisionInsertOnce()
			require.Error(t, r.handle(job), "the finalization fails after the confident result was saved")
			require.Len(t, r.store.Classifications, 1)

			require.NoError(t, c.finish(r, job))

			d := r.onlyDecision(tk.ID)
			require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome, "the policy alone would auto-handle this result")
			require.Equal(t, []string{c.code}, reasonsOf(d))
			require.NotNil(t, d.Priority)
			require.Equal(t, ticket.StatusInReview, r.ticket(tk.ID).Status)
			require.Len(t, r.store.Reviews, 1)
			require.Equal(t, policy.OutcomeNeedsHuman, r.store.Reviews[0].Kind)
			require.Equal(t, "dead", r.store.JobOf(tk.ID).Status)
			require.Equal(t, 1, r.llm.totalCalls(), "no call in the terminal finalization")
		})
	}
}
