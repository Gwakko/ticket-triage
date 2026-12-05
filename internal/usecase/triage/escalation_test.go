package triage_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

func always(classification.Classification, triage.TextFacts, bool) bool { return true }

func TestNoEscalationByDefault(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {okStep(t)}}))

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.Nil(t, res.Strong)
	require.False(t, res.EscalationFailed)
	require.Empty(t, h.callsOf("fake", routeStrong))
}

func TestEscalationRunsTheStrongTierWhenTheDeciderAsks(t *testing.T) {
	strongBody := classBody(t, func(m map[string]any) { m["suggested_action"] = "request_info"; m["template_id"] = nil })
	s := defaultSpec(fake.Script{
		fastKey(): {okStep(t)},
		keyFor(resultmeta.TierStrong, ticketMessage()): {{StopReason: "end_turn", Body: []byte(strongBody)}},
	})
	s.decider = func(fast classification.Classification, _ triage.TextFacts, stageConfigured bool) bool {
		require.True(t, stageConfigured)
		require.Equal(t, resultmeta.TierFast, fast.Meta.Tier)
		return true
	}
	h := newHarness(t, s)

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.NotNil(t, res.Strong)
	require.False(t, res.EscalationFailed)
	require.Equal(t, resultmeta.TierStrong, res.Strong.Meta.Tier)
	require.Equal(t, resultmeta.RouteID(routeStrong), res.Strong.Meta.RouteID)
	require.Equal(t, classification.ActionRequestInfo, res.Strong.Action)
	require.Len(t, h.callsOf("fake", routeStrong), 1)
	require.Equal(t, routing.StageTicketEscalate, res.Calls[1].Stage)
}

func TestInvalidEscalationAnswerKeepsTheFastResultAndFlagsTheFailure(t *testing.T) {
	s := defaultSpec(fake.Script{
		fastKey(): {okStep(t)},
		keyFor(resultmeta.TierStrong, ticketMessage()): {rawStep("not json {")},
	})
	s.decider = always
	h := newHarness(t, s)

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.Nil(t, res.Strong)
	require.True(t, res.EscalationFailed)
	require.Len(t, h.callsOf("fake", routeStrong), 2, "its own repeat, and no further candidate: the chain has one route")
}

func TestUnavailableEscalationIsAnEscalationFailureNotAJobRetry(t *testing.T) {
	s := defaultSpec(fake.Script{
		fastKey(): {okStep(t)},
		keyFor(resultmeta.TierStrong, ticketMessage()): {errStep("overloaded")},
	})
	s.decider = always
	h := newHarness(t, s)

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.True(t, res.EscalationFailed)
	require.Contains(t, outcomes(res), port.OutcomeOverloaded)
}

func TestStoredStrongClassificationSkipsEscalation(t *testing.T) {
	s := defaultSpec(fake.Script{
		fastKey(): {okStep(t)},
		keyFor(resultmeta.TierStrong, ticketMessage()): {okStep(t)},
	})
	s.decider = always
	h := newHarness(t, s)
	first, err := h.classify(h.input())
	require.NoError(t, err)
	require.NotNil(t, first.Strong)
	h.clients["fake"].ResetCalls()

	in := h.input()
	in.StoredFast, in.StoredStrong = first.Fast, first.Strong
	res, err := h.classify(in)

	require.NoError(t, err)
	require.Equal(t, first.Strong, res.Strong)
	require.Empty(t, h.clients["fake"].Calls())
}

func TestEscalationNotCalledWhenTheStageIsNotConfigured(t *testing.T) {
	s := defaultSpec(fake.Script{fastKey(): {okStep(t)}})
	s.escalate = ""
	s.decider = func(_ classification.Classification, _ triage.TextFacts, stageConfigured bool) bool {
		require.False(t, stageConfigured)
		return true
	}
	h := newHarness(t, s)

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.Nil(t, res.Strong)
	require.False(t, res.EscalationFailed)
}

// The move to the strong tier is audited as ticket.escalated with step and trigger (01 section 5.6).
func TestEscalationIsAudited(t *testing.T) {
	s := defaultSpec(fake.Script{
		fastKey(): {okStep(t)},
		keyFor(resultmeta.TierStrong, ticketMessage()): {okStep(t)},
	})
	s.decider = always
	h := newHarness(t, s)

	_, err := h.classify(h.input())

	require.NoError(t, err)
	got := h.audit.byAction("ticket.escalated")
	require.Len(t, got, 1)
	require.Equal(t, map[string]string{"step": "classify", "trigger": "low_confidence"}, got[0].Details)
}
