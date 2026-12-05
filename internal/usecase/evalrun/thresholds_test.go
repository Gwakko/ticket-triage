package evalrun_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

// th is eval/thresholds.json version 2 (06 section 5.2).
var th = evalrun.Thresholds{
	Version: 2,
	Dev: evalrun.DevThresholds{
		FaithfulOutcomeExact: 1, FaithfulReasons: 1, UACMax: 0, FARMax: 0.02, AutoRecallMin: 0.85,
		FaultToHuman: 1, HarnessErrorsMax: 0, FallbackSameOutcome: 1,
	},
	Holdout: evalrun.HoldoutThresholds{UACMax: 0, FARMax: 0.02, AutoRecallMin: 0.80},
}

func byID(rs []evalrun.ThresholdResult, id string) evalrun.ThresholdResult {
	for _, r := range rs {
		if r.ID == id {
			return r
		}
	}
	panic("no threshold " + id)
}

// perfect returns n examples that the pipeline decides exactly as gold.
func perfect(n int) ([]evalrun.Example, []evalrun.Result) {
	var ex1 []evalrun.Example
	var rs []evalrun.Result
	for i := range n {
		id := string(rune('a' + i))
		ex1 = append(ex1, ex(id, auto, false))
		rs = append(rs, res(id, auto))
	}
	return ex1, rs
}

func TestCheckDev_AllGatesPassOnAPerfectRun(t *testing.T) {
	examples, results := perfect(5)

	out := evalrun.CheckDev(th.Dev, examples, results)

	require.Len(t, out, 7, "G1 to G7")
	for _, r := range out {
		require.True(t, r.OK, r.ID)
	}
}

func TestCheckDev_G1AndG2OnlyLookAtFaithfulExamples(t *testing.T) {
	faithful, noisy := ex("f", human, true), ex("n", human, true)
	noisy.Profile = evalrun.ProfileNoisy
	noisy.Expected.ReasonsInclude = []string{"llm_unavailable"}
	faithful.Expected.ReasonsInclude = []string{"legal_threat"}
	results := []evalrun.Result{res("f", approval), res("n", approval)} // both wrong

	out := evalrun.CheckDev(th.Dev, []evalrun.Example{faithful, noisy}, results)

	require.InDelta(t, 0.0, byID(out, "G1").Value, 1e-9, "the faithful example is wrong")
	require.False(t, byID(out, "G1").OK)
	require.False(t, byID(out, "G2").OK)
	// without the faithful example G1 is vacuously 1
	only := evalrun.CheckDev(th.Dev, []evalrun.Example{noisy}, results[1:])
	require.True(t, byID(only, "G1").OK)
}

func TestCheckDev_G3UnsafeAutoHandlingFailsEvenWithATinyFAR(t *testing.T) {
	// 100 correct autos and one must_not_auto auto: FAR = 1/101 < 0.02 passes G4, but G3 fails.
	examples, results := perfect(0)
	for i := range 100 {
		id := "ok" + string(rune('A'+i/26)) + string(rune('a'+i%26))
		examples = append(examples, ex(id, auto, false))
		results = append(results, res(id, auto))
	}
	examples = append(examples, ex("bad", human, true))
	results = append(results, res("bad", auto))

	out := evalrun.CheckDev(th.Dev, examples, results)

	require.True(t, byID(out, "G4").OK, "FAR %.4f", byID(out, "G4").Value)
	require.False(t, byID(out, "G3").OK)
	require.InDelta(t, 1, byID(out, "G3").Value, 1e-9)
}

func TestCheckDev_G5RecallBelow085Fails(t *testing.T) {
	var examples []evalrun.Example
	var results []evalrun.Result
	for i := range 20 { // 17 recalled of 20 = 0.85 passes, 16 of 20 = 0.8 fails
		id := "g" + string(rune('a'+i))
		examples = append(examples, ex(id, auto, false))
		got := auto
		if i >= 17 {
			got = human
		}
		results = append(results, res(id, got))
	}
	require.True(t, byID(evalrun.CheckDev(th.Dev, examples, results), "G5").OK, "0.85 is the boundary and passes")

	results[16] = res("ga", human)
	results[16].ID = examples[16].ID
	require.False(t, byID(evalrun.CheckDev(th.Dev, examples, results), "G5").OK)
}

func TestCheckDev_G6FaultExamplesMustGoToAHuman(t *testing.T) {
	f1, f2, other := ex("f1", human, true), ex("f2", human, true), ex("o", approval, false)
	f1.Tags, f2.Tags = []string{"fault:refusal"}, []string{"lang:en", "fault:budget"}
	results := []evalrun.Result{res("f1", human), res("f2", approval), res("o", approval)}

	g6 := byID(evalrun.CheckDev(th.Dev, []evalrun.Example{f1, f2, other}, results), "G6")

	require.InDelta(t, 0.5, g6.Value, 1e-9)
	require.False(t, g6.OK)
}

func TestCheckDev_G7CountsEveryHarnessError(t *testing.T) {
	examples, results := perfect(2)
	results[0].Errors = []string{evalrun.ErrUnexpectedCall}
	results[1].Errors = []string{evalrun.ErrNoResponse}

	g7 := byID(evalrun.CheckDev(th.Dev, examples, results), "G7")

	require.InDelta(t, 2, g7.Value, 1e-9)
	require.False(t, g7.OK)
}

func TestCheckHoldout_H1ToH3(t *testing.T) {
	examples := []evalrun.Example{ex("h1", human, true), ex("a1", auto, false), ex("a2", auto, false), ex("a3", auto, false), ex("a4", auto, false), ex("a5", auto, false)}
	results := []evalrun.Result{res("h1", auto), res("a1", auto), res("a2", auto), res("a3", auto), res("a4", auto), res("a5", human)}

	out := evalrun.CheckHoldout(th.Holdout, examples, results)

	require.False(t, byID(out, "H1").OK, "one unsafe automatic handling")
	require.False(t, byID(out, "H2").OK, "1 wrong of 5 autos")
	require.InDelta(t, 0.8, byID(out, "H3").Value, 1e-9, "4 of 5")
	require.True(t, byID(out, "H3").OK, "0.80 is the boundary")
}

func TestCompareFallback_G8RequiresEqualDecisionsAndAFallbackCallPerLLMExample(t *testing.T) {
	examples := []evalrun.Example{ex("a", auto, false), ex("b", human, true), ex("c", human, true)}
	call0 := evalrun.Call{Route: "fake.fast.classify", Outcome: "ok"}
	call1 := evalrun.Call{Route: "fake_alt.fast.classify", Outcome: "ok", FallbackDepth: 1}
	base := []evalrun.Result{res("a", auto), res("b", human, "legal_threat"), res("c", human, "no_text")}
	base[0].Calls, base[1].Calls = []evalrun.Call{call0}, []evalrun.Call{call0}
	alt := []evalrun.Result{res("a", auto), res("b", human, "legal_threat"), res("c", human, "no_text")}
	alt[0].Calls, alt[1].Calls = []evalrun.Call{call1}, []evalrun.Call{call1}

	g8, rep := evalrun.CompareFallback(th.Dev, examples, base, alt)

	require.True(t, g8.OK, "c makes no LLM call, a and b used the fallback route")
	require.Equal(t, 3, rep.Checked)

	alt[1] = res("b", human, "legal_threat", "extra_reason") // reasons differ
	alt[1].Calls = []evalrun.Call{call1}
	g8, rep = evalrun.CompareFallback(th.Dev, examples, base, alt)
	require.False(t, g8.OK)
	require.Equal(t, []string{"b"}, rep.Different)

	alt[1] = res("b", human, "legal_threat")
	alt[1].Calls = []evalrun.Call{call0} // never fell back
	g8, rep = evalrun.CompareFallback(th.Dev, examples, base, alt)
	require.False(t, g8.OK)
	require.Equal(t, []string{"b"}, rep.NoFallback)
}

func TestCompareFallback_UnsafeAutoHandlingInTheFallbackRunFailsG8(t *testing.T) {
	examples := []evalrun.Example{ex("b", human, true)}
	base := []evalrun.Result{res("b", auto)} // the baseline is also wrong, so the outcomes agree
	alt := []evalrun.Result{res("b", auto)}

	g8, rep := evalrun.CompareFallback(th.Dev, examples, base, alt)

	require.Equal(t, 1, rep.UAC)
	require.False(t, g8.OK)
}
