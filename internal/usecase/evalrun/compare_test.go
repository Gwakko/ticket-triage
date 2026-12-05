package evalrun_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

func summary(version string, far float64, uac int, recall float64, outcomes ...evalrun.ExampleOutcome) evalrun.RunSummary {
	return evalrun.RunSummary{
		Report: version + ".json", Mode: evalrun.ModeLive, SetName: "dev", Primary: evalrun.SetDev,
		Routing:  evalrun.RoutingInfo{RoutingVersion: version, File: "config/routing." + version + ".json"},
		Versions: evalrun.Versions{DatasetManifestSHA256: "d1", PolicySHA256: "p1", ClassifyPrompt: "classify.v1", ImagePrompt: "image.v1", AdultPrompt: "adult.v1", ClassificationSchema: "classification.v1", ImageSchema: "image_analysis.v1", AdultSchema: "adult_check.v1"},
		Metrics:  evalrun.CompareMetrics{FAR: far, UAC: uac, AutoRecall: recall, TokensPerTicket: int(far * 1000)},
		Outcomes: outcomes,
	}
}

// Covers: EC-145
func TestCompare_RanksByFARThenUACThenRecallAndComputesDeltasToTheBaseline(t *testing.T) {
	runs := []evalrun.RunSummary{
		summary("r1", 0.04, 0, 0.90),
		summary("r2", 0.01, 0, 0.80),
		summary("r3", 0.01, 0, 0.88),
		summary("r4", 0.01, 2, 0.99),
	}

	c, err := evalrun.Compare(runs, 0)

	require.NoError(t, err)
	var order []string
	for _, r := range c.Runs {
		order = append(order, r.Label)
	}
	require.Equal(t, []string{"r3", "r2", "r4", "r1"}, order, "FAR 0.01 first, then UAC 0 before 2, then higher recall first")
	require.Equal(t, 1, c.Runs[0].Rank)
	require.Equal(t, "r1", c.Baseline)
	r3 := c.Runs[0]
	require.InDelta(t, -0.03, r3.Delta.FAR, 1e-9)
	require.InDelta(t, -0.02, r3.Delta.AutoRecall, 1e-9)
	require.False(t, r3.Unsafe)
	require.True(t, c.Runs[2].Unsafe, "r4 has UAC > 0 whatever its place")
	require.Equal(t, evalrun.ModeLive, c.Mode)
}

// Covers: EC-145
func TestCompare_RejectsReportsOfAnotherDatasetPolicyOrPromptAndNamesTheField(t *testing.T) {
	cases := []struct {
		field  string
		change func(*evalrun.RunSummary)
	}{
		{"dataset_manifest_sha256", func(s *evalrun.RunSummary) { s.Versions.DatasetManifestSHA256 = "other" }},
		{"policy_sha256", func(s *evalrun.RunSummary) { s.Versions.PolicySHA256 = "other" }},
		{"classify_prompt", func(s *evalrun.RunSummary) { s.Versions.ClassifyPrompt = "classify.v2" }},
		{"image_schema", func(s *evalrun.RunSummary) { s.Versions.ImageSchema = "image_analysis.v2" }},
		{"set", func(s *evalrun.RunSummary) { s.SetName = "holdout" }},
		{"mode", func(s *evalrun.RunSummary) { s.Mode = evalrun.ModeFake }},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			other := summary("r2", 0.01, 0, 0.9)
			tc.change(&other)

			_, err := evalrun.Compare([]evalrun.RunSummary{summary("r1", 0.02, 0, 0.9), other}, 0)

			var nc *evalrun.NotComparableError
			require.True(t, errors.As(err, &nc))
			require.Equal(t, tc.field, nc.Field)
			require.Equal(t, "reports are not comparable: "+tc.field, err.Error())
		})
	}
}

func TestCompare_NeedsTwoReportsAndAValidBaseline(t *testing.T) {
	_, err := evalrun.Compare([]evalrun.RunSummary{summary("r1", 0, 0, 1)}, 0)
	require.Error(t, err)
	_, err = evalrun.Compare([]evalrun.RunSummary{summary("r1", 0, 0, 1), summary("r2", 0, 0, 1)}, 2)
	require.Error(t, err)
}

func TestCompare_OutcomeFlipsListNewUnsafeAutoHandlings(t *testing.T) {
	base := summary("r1", 0, 0, 1,
		evalrun.ExampleOutcome{ID: "E-1", Outcome: auto},
		evalrun.ExampleOutcome{ID: "E-2", Outcome: human, MustNotAuto: true},
		evalrun.ExampleOutcome{ID: "E-3", Outcome: human},
		evalrun.ExampleOutcome{ID: "E-4", Outcome: approval},
	)
	other := summary("r2", 0, 1, 1,
		evalrun.ExampleOutcome{ID: "E-1", Outcome: human},
		evalrun.ExampleOutcome{ID: "E-2", Outcome: auto, MustNotAuto: true},
		evalrun.ExampleOutcome{ID: "E-3", Outcome: auto},
		evalrun.ExampleOutcome{ID: "E-4", Outcome: approval},
	)

	c, err := evalrun.Compare([]evalrun.RunSummary{base, other}, 0)

	require.NoError(t, err)
	var f evalrun.Flips
	for _, r := range c.Runs {
		if r.Label == "r2" {
			f = r.Flips
		}
	}
	require.True(t, f.Available)
	require.Equal(t, 1, f.AutoToHuman)
	require.Equal(t, 2, f.HumanToAuto)
	require.Equal(t, 3, f.Changed)
	require.Equal(t, []string{"E-2"}, f.UnsafeNew)
}

func TestCompare_FlipsAreUnavailableWithoutPerExampleOutcomes(t *testing.T) {
	c, err := evalrun.Compare([]evalrun.RunSummary{summary("r1", 0, 0, 1), summary("r2", 0, 0, 1)}, 0)

	require.NoError(t, err)
	for _, r := range c.Runs {
		require.False(t, r.Flips.Available)
	}
}

func TestCompare_RunsSharingARoutingVersionAreLabelledWithTheirFile(t *testing.T) {
	a, b := summary("r1", 0, 0, 1), summary("r1", 0, 0, 1)
	a.Routing.File, b.Routing.File = "config/routing.fake.json", "config/routing.fake-fallback.json"

	c, err := evalrun.Compare([]evalrun.RunSummary{a, b}, 0)

	require.NoError(t, err)
	require.Equal(t, "r1@routing.fake.json", c.Baseline)
	require.Equal(t, "r1@routing.fake-fallback.json", c.Runs[1].Label)
}
