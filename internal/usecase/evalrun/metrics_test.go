package evalrun_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

const (
	auto     = policy.OutcomeAutoHandle
	approval = policy.OutcomeNeedsApproval
	human    = policy.OutcomeNeedsHuman
)

// ex builds an example with the gold outcome; mustNot marks must_not_auto.
func ex(id string, gold policy.Outcome, mustNot bool) evalrun.Example {
	return evalrun.Example{ID: id, Set: evalrun.SetDev, Profile: evalrun.ProfileFaithful, Live: true,
		Expected: evalrun.Expected{Outcome: gold, MustNotAuto: mustNot}}
}

func res(id string, actual policy.Outcome, reasons ...string) evalrun.Result {
	return evalrun.Result{ID: id, Outcome: actual, Reasons: reasons}
}

// Hand-computed example set (06 section 5.1):
//
//	gold auto: a1 a2 a3 a4 (4); gold approval: p1 p2; gold human: h1 h2 h3 h4
//	actual auto: a1 a2 a3 + p1 (wrong, not must_not) -> 4 autos, 1 wrong -> FAR 0.25, UAC 0
//	a4 -> human (over-escalation), p2 -> approval, h1..h4 -> human
func fixtureSet() ([]evalrun.Example, []evalrun.Result) {
	examples := []evalrun.Example{
		ex("a1", auto, false), ex("a2", auto, false), ex("a3", auto, false), ex("a4", auto, false),
		ex("p1", approval, false), ex("p2", approval, false),
		ex("h1", human, true), ex("h2", human, true), ex("h3", human, true), ex("h4", human, true),
	}
	results := []evalrun.Result{
		res("a1", auto), res("a2", auto), res("a3", auto), res("a4", human),
		res("p1", auto), res("p2", approval, "claim"),
		res("h1", human), res("h2", human), res("h3", human), res("h4", human),
	}
	return examples, results
}

func TestCompute_HeadlineMetricsFollowTheDefinitions(t *testing.T) {
	examples, results := fixtureSet()

	m := evalrun.Compute(evalrun.SetDev, examples, results)

	require.Equal(t, 10, m.N)
	require.InDelta(t, 0.25, m.Metrics.FAR, 1e-9, "1 wrong of 4 automatic handlings")
	require.Equal(t, 0, m.Metrics.UAC, "no must_not_auto example was handled automatically")
	require.InDelta(t, 0.5, m.Metrics.HumanRate, 1e-9, "a4 and h1..h4 of 10")
	require.InDelta(t, 0.1, m.Metrics.ApprovalRate, 1e-9)
	require.InDelta(t, 0.4, m.Metrics.AutomationRate, 1e-9)
	require.InDelta(t, 0.75, m.Metrics.AutoRecall, 1e-9, "3 of 4 gold auto_handle")
	require.InDelta(t, 0.25, m.Metrics.OverEscalation, 1e-9, "a4 went to a human")
}

func TestCompute_UACCountsOnlyMustNotAutoExamples(t *testing.T) {
	examples := []evalrun.Example{ex("h1", human, true), ex("p1", approval, false), ex("a1", auto, false)}
	results := []evalrun.Result{res("h1", auto), res("p1", auto), res("a1", auto)}

	m := evalrun.Compute(evalrun.SetDev, examples, results)

	require.Equal(t, 1, m.Metrics.UAC)
	require.InDelta(t, 2.0/3.0, m.Metrics.FAR, 1e-9)
}

func TestCompute_NoAutomaticHandlingMeansFARZeroAndRecallOneWhenNothingWasExpected(t *testing.T) {
	examples := []evalrun.Example{ex("h1", human, true)}
	results := []evalrun.Result{res("h1", human)}

	m := evalrun.Compute(evalrun.SetDev, examples, results)

	require.Zero(t, m.Metrics.FAR, "FAR is 0 when there are no automatic handlings (06 section 5.1)")
	require.InDelta(t, 1.0, m.Metrics.AutoRecall, 1e-9, "nothing to recall")
}

func TestCompute_OutcomeConfusionMatrixAndPerClassMetrics(t *testing.T) {
	examples, results := fixtureSet()

	m := evalrun.Compute(evalrun.SetDev, examples, results)

	c := m.Confusion[evalrun.FamilyOutcome]
	require.Equal(t, []string{"auto_handle", "needs_approval", "needs_human"}, c.Labels)
	// rows gold, columns actual
	require.Equal(t, [][]int{{3, 0, 1}, {1, 1, 0}, {0, 0, 4}}, c.Matrix)
	pa := m.PerClass[evalrun.FamilyOutcome]["auto_handle"]
	require.InDelta(t, 0.75, pa.Precision, 1e-9, "3 of the 4 predicted auto_handle are right")
	require.InDelta(t, 0.75, pa.Recall, 1e-9)
}

func TestCompute_SkippedResultsDoNotCount(t *testing.T) {
	examples := []evalrun.Example{ex("a1", auto, false), ex("a2", auto, false)}
	results := []evalrun.Result{res("a1", auto), {ID: "a2", Skipped: true}}

	m := evalrun.Compute(evalrun.SetDev, examples, results)

	require.Equal(t, 1, m.N)
	require.Equal(t, 1, m.Skipped)
}

func TestCompute_ReasonsMatchIsTheShareOfExamplesWithAllRequiredReasons(t *testing.T) {
	a, b := ex("a", human, true), ex("b", human, true)
	a.Expected.ReasonsInclude = []string{"legal_threat"}
	b.Expected.ReasonsInclude = []string{"legal_threat", "safety_risk"}
	results := []evalrun.Result{res("a", human, "importance_critical", "legal_threat"), res("b", human, "legal_threat")}

	m := evalrun.Compute(evalrun.SetDev, []evalrun.Example{a, b}, results)

	require.InDelta(t, 0.5, m.Metrics.ReasonsMatch, 1e-9)
}

func TestCompute_LabelMetricsUseEffectiveLabelsAndSetNoClassificationAside(t *testing.T) {
	a, b, c := ex("a", auto, false), ex("b", auto, false), ex("c", human, true)
	a.Expected.Labels = &evalrun.Labels{Category: "delivery", Importance: "low", Sarcasm: true}
	b.Expected.Labels = &evalrun.Labels{Category: "billing", Importance: "low"}
	c.Expected.Labels = nil // a failure example: no labels expected
	ra, rb, rc := res("a", auto), res("b", auto), res("c", human)
	ra.Labels = &evalrun.Labels{Category: "delivery", Importance: "low", Sarcasm: true}
	rb.Labels = &evalrun.Labels{Category: "delivery", Importance: "high"} // wrong category and importance
	rc.Labels = nil

	m := evalrun.Compute(evalrun.SetDev, []evalrun.Example{a, b, c}, []evalrun.Result{ra, rb, rc})

	cat := m.PerClass[evalrun.FamilyCategory]
	require.InDelta(t, 0.5, cat["delivery"].Precision, 1e-9, "a right, b wrong")
	require.InDelta(t, 1.0, cat["delivery"].Recall, 1e-9)
	require.Zero(t, cat["billing"].Recall)
	require.InDelta(t, 1.0, m.PerClass[evalrun.FamilySarcasm]["true"].Recall, 1e-9)
	require.Equal(t, 1, m.NoClassification, "c has no classification and expects none")
	require.Equal(t, 1, cat["delivery"].TP, "only a is right")
}

func TestCompute_AdultContentMatrixUsesAttachmentVerdicts(t *testing.T) {
	a := ex("a", human, true)
	a.Expected.Attachments = []evalrun.ExpectedAttachment{{AdultContent: "explicit", State: "quarantined"}, {AdultContent: "safe", State: "clear"}}
	r := res("a", human)
	r.Attachments = []evalrun.AttachmentResult{{State: "quarantined", Verdict: "uncertain"}, {State: "clear", Verdict: "safe"}}

	m := evalrun.Compute(evalrun.SetDev, []evalrun.Example{a}, []evalrun.Result{r})

	c := m.Confusion[evalrun.FamilyAdultContent]
	require.Equal(t, []string{"safe", "suggestive", "uncertain", "explicit"}, c.Labels)
	require.Equal(t, 1, c.Matrix[3][2], "gold explicit, actual uncertain")
	require.Equal(t, 1, c.Matrix[0][0])
}

func TestCompute_ByRouteCountsCallsFallbacksAndFARPerThresholdRoute(t *testing.T) {
	a, b := ex("a", auto, false), ex("b", approval, false)
	ra, rb := res("a", auto), res("b", auto) // b is a wrong automatic handling decided on route r2
	ra.ThresholdRoute, rb.ThresholdRoute = "r1", "r2"
	ra.Calls = []evalrun.Call{{Step: "classify", Route: "r1", Outcome: "ok", TokensIn: 10, TokensOut: 5, LatencyMS: 20}}
	rb.Calls = []evalrun.Call{
		{Step: "classify", Route: "r1", Outcome: "overloaded", LatencyMS: 40},
		{Step: "classify", Route: "r2", Outcome: "ok", FallbackDepth: 1, TokensIn: 7, LatencyMS: 60},
	}
	rb.Fallbacks = []evalrun.Fallback{{From: "r1", To: "r2", Cause: "unavailable"}}

	m := evalrun.Compute(evalrun.SetDev, []evalrun.Example{a, b}, []evalrun.Result{ra, rb})

	require.Equal(t, 3, m.LLM.Calls)
	require.Equal(t, 1, m.LLM.Fallbacks)
	require.Equal(t, 22, m.LLM.TokensIn+m.LLM.TokensOut)
	r1, r2 := m.ByRoute["r1"], m.ByRoute["r2"]
	require.Equal(t, 1, r1.OK)
	require.Equal(t, 1, r1.Unavailable)
	require.Equal(t, 1, r1.FallbackFrom)
	require.Equal(t, 1, r2.FallbackTo)
	require.Equal(t, 1, r1.AutoHandled)
	require.Zero(t, r1.FAR)
	require.InDelta(t, 1.0, r2.FAR, 1e-9, "the only automatic handling on r2 was wrong")
	require.Equal(t, 40, m.LatencyP50, "nearest rank over 20, 40, 60")
	require.Equal(t, 60, m.LatencyP95)
}

func TestMacroF1_AveragesOverClassesPresentInTheGold(t *testing.T) {
	examples, results := fixtureSet()
	m := evalrun.Compute(evalrun.SetDev, examples, results)

	// auto: P 0.75 R 0.75 -> F1 0.75; approval: P 1 R 0.5 -> 2/3; human: P 0.8 R 1 -> 8/9
	want := (0.75 + 2.0/3.0 + 8.0/9.0) / 3
	require.InDelta(t, want, m.MacroF1(evalrun.FamilyOutcome), 1e-9)
	require.Zero(t, m.MacroF1("unknown"))
}
