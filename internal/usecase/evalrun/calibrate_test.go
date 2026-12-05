package evalrun_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

// labelled builds n examples whose single classification of the route has the confidence conf and
// a right category when right is true.
func labelled(route string, n int, conf float64, right bool, prefix string) ([]evalrun.Example, []evalrun.Result) {
	var exs []evalrun.Example
	var rs []evalrun.Result
	for i := range n {
		id := fmt.Sprintf("%s-%d", prefix, i)
		e := ex(id, auto, false)
		e.Expected.Labels = &evalrun.Labels{Category: "delivery", Action: "reply_template", Importance: "low"}
		r := res(id, auto)
		cat := "delivery"
		if !right {
			cat = "billing"
		}
		r.Classes = []evalrun.ClassRecord{{Route: route, Tier: "fast", Category: cat, Action: "reply_template", Importance: "low", ConfCategory: conf, ConfAction: conf, ConfImportance: conf}}
		exs, rs = append(exs, e), append(rs, r)
	}
	return exs, rs
}

func TestCalibrate_ProposesTheSmallestBoundWithEnoughExamplesAtTheTargetAccuracy(t *testing.T) {
	// 40 right answers at 0.95 -> bucket 19 at accuracy 1.0 (>= 30 examples): auto threshold 0.95.
	// 10 wrong at 0.60 do not pull the auto bound down: from 0.60 the accuracy is 40/50 = 0.80 < 0.90.
	e1, r1 := labelled("fake.fast.classify", 40, 0.95, true, "hi")
	e2, r2 := labelled("fake.fast.classify", 10, 0.60, false, "lo")

	rep := evalrun.Calibrate("fake.fast.classify", append(e1, e2...), append(r1, r2...))

	require.Equal(t, 50, rep.Examples)
	require.Len(t, rep.Fields, 3)
	cat := rep.Fields[0]
	require.Equal(t, evalrun.FieldCategory, cat.Field)
	require.Equal(t, 50, cat.Samples)
	require.NotNil(t, cat.Auto)
	require.InDelta(t, 0.95, *cat.Auto, 1e-9)
	require.NotNil(t, cat.Approval)
	require.InDelta(t, 0.95, *cat.Approval, 1e-9)
	require.Equal(t, 40, cat.Buckets[19].N)
	require.Equal(t, 10, cat.Buckets[12].N)
	require.Zero(t, cat.Buckets[12].Correct)
}

func TestCalibrate_NoProposalWithFewerThan30ExamplesAboveTheBound(t *testing.T) {
	e, r := labelled("fake.fast.classify", 29, 0.97, true, "few")

	rep := evalrun.Calibrate("fake.fast.classify", e, r)

	for _, f := range rep.Fields {
		require.Nil(t, f.Auto, f.Field)
		require.Nil(t, f.Approval, f.Field)
	}
}

func TestCalibrate_AccuracyExactlyAtTheTargetCounts(t *testing.T) {
	// 98 right and 2 wrong at 0.90: accuracy 0.98 is enough for the auto threshold.
	e1, r1 := labelled("route", 98, 0.90, true, "ok")
	e2, r2 := labelled("route", 2, 0.90, false, "bad")

	rep := evalrun.Calibrate("route", append(e1, e2...), append(r1, r2...))

	require.NotNil(t, rep.Fields[0].Auto)
	require.InDelta(t, 0.90, *rep.Fields[0].Auto, 1e-9)
}

func TestCalibrate_IgnoresOtherRoutesSkippedResultsAndExamplesWithoutGold(t *testing.T) {
	e, r := labelled("other.route", 40, 0.95, true, "x")
	e2, r2 := labelled("route", 40, 0.95, true, "y")
	r2[0].Skipped = true
	e2[1].Expected.Labels = nil

	rep := evalrun.Calibrate("route", append(e, e2...), append(r, r2...))

	require.Equal(t, 38, rep.Fields[0].Samples)
}

func TestCalibrate_AdultConfidenceOfSafeVerdictsIsCheckedAgainstGoldSafe(t *testing.T) {
	var exs []evalrun.Example
	var rs []evalrun.Result
	for i := range 40 {
		e := ex(fmt.Sprintf("img-%d", i), auto, false)
		gold := "safe"
		if i == 0 {
			gold = "uncertain" // 39 of 40 safe: 0.975 < 0.99
		}
		e.Expected.Attachments = []evalrun.ExpectedAttachment{{AdultContent: gold, State: "clear"}}
		r := res(e.ID, auto)
		r.Images = []evalrun.ImageRecord{{Route: "img.route", Tier: "fast", Attachment: 0, Verdict: "safe", AdultConfidence: 0.96}}
		exs, rs = append(exs, e), append(rs, r)
	}

	rep := evalrun.Calibrate("img.route", exs, rs)

	require.Len(t, rep.Fields, 1)
	require.Equal(t, evalrun.FieldAdultSafe, rep.Fields[0].Field)
	require.Nil(t, rep.Fields[0].Safe, "0.975 of gold safe is below 0.99")

	exs[0].Expected.Attachments[0].AdultContent = "safe"
	rep = evalrun.Calibrate("img.route", exs, rs)
	require.NotNil(t, rep.Fields[0].Safe)
	require.InDelta(t, 0.95, *rep.Fields[0].Safe, 1e-9)
}

func TestRoutesOf_ListsTheRoutesOfClassificationsAndImages(t *testing.T) {
	a := res("a", auto)
	a.Classes = []evalrun.ClassRecord{{Route: "z.route"}, {Route: "a.route"}}
	a.Images = []evalrun.ImageRecord{{Route: "m.route"}}

	require.Equal(t, []string{"a.route", "m.route", "z.route"}, evalrun.RoutesOf([]evalrun.Result{a}))
}
