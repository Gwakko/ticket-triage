package triage_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/prepare"
)

func TestClassifyValidAnswerCarriesResultMeta(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {okStep(t)}}))

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.Empty(t, res.Failure)
	require.Nil(t, res.Strong)
	m := res.Fast.Meta
	require.Equal(t, resultmeta.TierFast, m.Tier)
	require.Equal(t, resultmeta.RouteID(routeFast), m.RouteID)
	require.Equal(t, "fake", m.Provider)
	require.Equal(t, "fake-fast", m.ModelID)
	require.Equal(t, "classify.v1", m.PromptVersion)
	require.Equal(t, "classification.v1", m.SchemaVersion)
	require.Equal(t, "r1", m.RoutingVersion)
	require.Equal(t, 0, m.FallbackDepth)
	require.NoError(t, m.Validate())
	require.Equal(t, classification.CategoryDelivery, res.Fast.Category)

	// One row for the one call; the budget meter is charged with its usage.
	require.Len(t, res.Calls, 1)
	row := res.Calls[0]
	require.Equal(t, triage.StepClassify, row.Step)
	require.Equal(t, routing.StageTicketClassify, row.Stage)
	require.Equal(t, port.OutcomeOK, row.Outcome)
	require.Equal(t, 1, row.StepAttempt)
	require.Positive(t, row.Usage.Input)
}

func TestClassifyChargesTokenBudgetWithActualUsage(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {okStep(t)}}))
	in := h.input()
	budget := triage.NewTokenBudget(100000, 500)
	in.Budget = budget

	res, err := h.classify(in)

	require.NoError(t, err)
	require.Equal(t, 500+res.Calls[0].Usage.Input+res.Calls[0].Usage.Output, budget.Used())
}

// Covers: EC-65
func TestInvalidJSONThenValidUsesSecondAnswer(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {rawStep("not json {"), okStep(t)}}))

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.Equal(t, []port.CallOutcome{triage.OutcomeInvalidOutput, port.OutcomeOK}, outcomes(res))
	require.Equal(t, []int{1, 2}, []int{res.Calls[0].StepAttempt, res.Calls[1].StepAttempt})
	require.Len(t, h.callsOf("fake", routeFast), 2)
}

// Covers: EC-66
func TestInvalidJSONOnAllAttemptsEndsWithInvalidOutputAfterThreeCalls(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {rawStep("not json {")}}))

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.Nil(t, res.Fast)
	require.Equal(t, triage.FailureInvalidOutput, res.Failure)
	require.Len(t, h.clients["fake"].Calls(), 3, "exactly three calls")
	// Attempts 1 and 2 on the primary route, attempt 3 on the primary route of the escalation stage.
	require.Len(t, h.callsOf("fake", routeFast), 2)
	require.Len(t, h.callsOf("fake", routeStrong), 1)
	third := res.Calls[2]
	require.Equal(t, routing.StageTicketEscalate, third.Stage)
	require.Equal(t, resultmeta.RouteID(routeStrong), third.RouteID)
	require.Equal(t, 1, third.FallbackDepth)
	require.Equal(t, resultmeta.TierFast, third.Tier, "the tier is the tier of the step, not of the escalation stage")
	require.Equal(t, 3, third.StepAttempt)

	fb := h.audit.fallbacks()
	require.Len(t, fb, 1)
	require.Equal(t, "invalid_output", fb[0].Details["cause"])
	require.Equal(t, routeFast, fb[0].Details["from_route"])
	require.Equal(t, routeStrong, fb[0].Details["to_route"])
}

// Covers: EC-68
func TestUnknownCategoryOnAllAttemptsIsInvalidOutput(t *testing.T) {
	body := classBody(t, func(m map[string]any) { m["category"] = "shipping" })
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {{StopReason: "end_turn", Body: []byte(body)}}}))

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.Nil(t, res.Fast)
	require.Equal(t, triage.FailureInvalidOutput, res.Failure)
	require.Len(t, h.clients["fake"].Calls(), 3)
	require.Equal(t, []port.CallOutcome{triage.OutcomeInvalidOutput, triage.OutcomeInvalidOutput, triage.OutcomeInvalidOutput}, outcomes(res))
}

// Covers: EC-71
func TestTruncatedAnswerIsRepeatedWithDoubledMaxTokens(t *testing.T) {
	trunc := fake.Step{StopReason: "max_tokens", Raw: `{"category": "deliv`}
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {trunc, okStep(t)}}))

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	calls := h.callsOf("fake", routeFast)
	require.Len(t, calls, 2)
	require.Equal(t, 4096, calls[0].MaxTokens)
	require.Equal(t, 8192, calls[1].MaxTokens)
	require.Equal(t, []port.CallOutcome{port.OutcomeMaxTokens, port.OutcomeOK}, outcomes(res))
}

func TestAnswerAfterInvalidOneKeepsBaseMaxTokens(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {rawStep("not json {"), okStep(t)}}))

	_, err := h.classify(h.input())

	require.NoError(t, err)
	calls := h.callsOf("fake", routeFast)
	require.Equal(t, []int{4096, 4096}, []int{calls[0].MaxTokens, calls[1].MaxTokens})
}

// Covers: EC-72
func TestRefusalEndsTheStepWithoutRepeats(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {{StopReason: "refusal"}}}))

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.Nil(t, res.Fast)
	require.Equal(t, triage.FailureRefusal, res.Failure)
	require.Len(t, h.clients["fake"].Calls(), 1)
	require.Equal(t, []port.CallOutcome{port.OutcomeRefusal}, outcomes(res))
}

// Covers: EC-85
func TestProviderRejectionIsFinalWithoutRepeatsOrJobRetry(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {errStep("client_error")}}))

	res, err := h.classify(h.input())

	require.NoError(t, err, "no job retry")
	require.Nil(t, res.Fast)
	require.Equal(t, triage.FailureRequestRejected, res.Failure)
	require.Len(t, h.clients["fake"].Calls(), 1)
	require.Equal(t, []port.CallOutcome{port.OutcomeClientError}, outcomes(res))
	require.Equal(t, 400, res.Calls[0].HTTPStatus)
}

// Covers: EC-25
func TestHallucinatedOrderRefIsRemovedAndFlagged(t *testing.T) {
	body := classBody(t, func(m map[string]any) { m["order_refs"] = []string{"A-999999"} })
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {{StopReason: "end_turn", Body: []byte(body)}}}))

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.Empty(t, res.Fast.OrderRefs)
	require.Equal(t, []string{classification.FieldOrderRefs}, res.Fast.SanitizedFields)
	require.Len(t, h.clients["fake"].Calls(), 1, "a sanitized answer is not an invalid one")
}

func TestOrderRefFoundInImageVisibleTextIsKept(t *testing.T) {
	body := classBody(t, func(m map[string]any) {
		m["order_refs"] = []string{"B-777001"}
		m["image_text_consistency"] = "consistent"
	})
	msg := "<meta channel=\"email\" attachments=\"1\"/>\n<subject>" + subject + "</subject>\n<ticket_text>\n" + ticketText + "\n</ticket_text>\n" +
		"<images>\n<image index=\"1\" content_type=\"screenshot\" adult=\"safe\">\ndescription: An order page.\nvisible_text: Order B-777001\n</image>\n</images>"
	h := newHarness(t, defaultSpec(fake.Script{keyFor(resultmeta.TierFast, msg): {{StopReason: "end_turn", Body: []byte(body)}}}))

	in := h.input()
	in.AttachmentCount = 1
	in.Images = []triage.ImageSummary{{
		Index: 1, Kind: prepare.KindDescribed, ContentType: imageanalysis.ContentScreenshot,
		Adult: imageanalysis.AdultSafe, Description: "An order page.", VisibleText: "Order B-777001",
	}}

	res, err := h.classify(in)

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.Equal(t, []string{"B-777001"}, res.Fast.OrderRefs)
	require.Empty(t, res.Fast.SanitizedFields)
}

func TestStoredFastClassificationSkipsTheCall(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {okStep(t)}}))
	first, err := h.classify(h.input())
	require.NoError(t, err)
	h.clients["fake"].ResetCalls()

	in := h.input()
	in.StoredFast = first.Fast
	res, err := h.classify(in)

	require.NoError(t, err)
	require.Equal(t, first.Fast, res.Fast)
	require.Empty(t, h.clients["fake"].Calls())
	require.Empty(t, res.Calls)
}

func TestRecorderReceivesEveryRowInOrder(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {rawStep("not json {"), okStep(t)}}))
	in := h.input()
	var got []port.CallOutcome
	in.OnCall = func(_ context.Context, rec triage.CallRecord) error {
		got = append(got, rec.Outcome)
		return nil
	}

	_, err := h.classify(in)

	require.NoError(t, err)
	require.Equal(t, []port.CallOutcome{triage.OutcomeInvalidOutput, port.OutcomeOK}, got)
}
