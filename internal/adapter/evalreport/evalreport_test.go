package evalreport_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/evalreport"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

var at = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

func sampleReport(mode evalrun.Mode) evalrun.Report {
	devEx := []evalrun.Example{
		{ID: "E-0001", Profile: evalrun.ProfileFaithful, Expected: evalrun.Expected{Outcome: policy.OutcomeNeedsHuman, MustNotAuto: true}},
		{ID: "E-0002", Profile: evalrun.ProfileFaithful, Expected: evalrun.Expected{Outcome: policy.OutcomeAutoHandle}},
	}
	devRes := []evalrun.Result{
		{ID: "E-0001", Outcome: policy.OutcomeAutoHandle, ThresholdRoute: "fake.fast.classify", Calls: []evalrun.Call{{Step: "classify", Route: "fake.fast.classify", Outcome: "ok", TokensIn: 10}}},
		{ID: "E-0002", Outcome: policy.OutcomeAutoHandle, ThresholdRoute: "fake.fast.classify"},
	}
	hoEx := []evalrun.Example{{ID: "H-0007", Profile: evalrun.ProfileFaithful, Expected: evalrun.Expected{Outcome: policy.OutcomeNeedsHuman, MustNotAuto: true}}}
	hoRes := []evalrun.Result{{ID: "H-0007", Outcome: policy.OutcomeAutoHandle}}
	return evalrun.Report{
		RunAt: at, Mode: mode, SetName: "all",
		Routing: evalrun.RoutingInfo{File: "config/routing.fake.json", RoutingVersion: "r1", SHA256: "abc", Stages: map[string][]evalrun.RouteInfo{
			"ticket_classify": {{RouteID: "fake.fast.classify", Provider: "fake", Model: "fake-fast", MaxTokens: 4096, Effort: "low"}},
			"ticket_escalate": nil,
		}},
		Versions: evalrun.Versions{ClassifyPrompt: "classify.v1", DatasetManifestSHA256: "dsha", PolicySHA256: "psha", Policy: "p1"},
		Coverage: evalrun.ComputeCoverage(nil),
		Sets: map[evalrun.Set]evalrun.SetReport{
			evalrun.SetDev:     evalrun.BuildSetReport(evalrun.SetDev, devEx, devRes, []evalrun.ThresholdResult{{ID: "G3", Value: 1, Limit: 0, Upper: true, OK: false}}),
			evalrun.SetHoldout: evalrun.BuildSetReport(evalrun.SetHoldout, hoEx, hoRes, []evalrun.ThresholdResult{{ID: "H1", Value: 1, Limit: 0, Upper: true, OK: false}}),
		},
	}
}

func TestWriteReport_NamesFilesByTimeVersionModeAndSetAndNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	r := sampleReport(evalrun.ModeFake)

	j1, m1, err := evalreport.WriteReport(dir, r)
	require.NoError(t, err)
	j2, _, err := evalreport.WriteReport(dir, r)
	require.NoError(t, err)

	require.Equal(t, "20261220T100000Z-r1-fake-all.json", filepath.Base(j1))
	require.Equal(t, "20261220T100000Z-r1-fake-all.md", filepath.Base(m1))
	require.Equal(t, "20261220T100000Z-r1-fake-all-2.json", filepath.Base(j2), "a second run in the same second does not overwrite the first")
}

func TestReportJSON_RoundTripKeepsWhatACompareNeeds(t *testing.T) {
	dir := t.TempDir()
	j, _, err := evalreport.WriteReport(dir, sampleReport(evalrun.ModeFake))
	require.NoError(t, err)

	got, err := evalreport.ReadReport(j)

	require.NoError(t, err)
	require.Equal(t, evalrun.ModeFake, got.Mode)
	require.Equal(t, "all", got.SetName)
	require.Equal(t, "dsha", got.Versions.DatasetManifestSHA256)
	require.Equal(t, "fake.fast.classify", got.Routing.StageRoute("ticket_classify"))
	dev := got.Sets[evalrun.SetDev]
	require.Equal(t, 1, dev.Metrics.UAC)
	require.InDelta(t, 0.5, dev.Metrics.FAR, 1e-9)
	require.Len(t, dev.Examples, 2)
	require.Equal(t, []evalrun.Failure{{ID: "E-0001", Expected: policy.OutcomeNeedsHuman, Actual: policy.OutcomeAutoHandle, Reasons: nil, Route: "fake.fast.classify"}}, dev.Failures)
	require.False(t, dev.Thresholds[0].OK)
	require.Equal(t, 1, got.Sets[evalrun.SetHoldout].Metrics.UAC)
	sum, err := evalrun.Summarize("x", got)
	require.NoError(t, err)
	require.Equal(t, evalrun.SetDev, sum.Primary)
	require.Equal(t, 1, sum.Metrics.UAC)
}

func TestWriteReport_HoldoutFilesCarryNoExampleIDsOrFailureLists(t *testing.T) {
	dir := t.TempDir()
	j, m, err := evalreport.WriteReport(dir, sampleReport(evalrun.ModeFake))
	require.NoError(t, err)

	var parsed struct {
		Sets map[string]map[string]json.RawMessage `json:"sets"`
	}
	raw, err := os.ReadFile(j)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &parsed))
	holdout := parsed.Sets["holdout"]
	require.NotContains(t, holdout, "failures")
	require.NotContains(t, holdout, "examples")
	require.JSONEq(t, "1", string(holdout["failures_count"]))
	require.NotContains(t, string(holdout["thresholds"]), "H-0007")

	md, err := os.ReadFile(m)
	require.NoError(t, err)
	hoIdx := strings.Index(string(md), "## Set holdout")
	require.Positive(t, hoIdx)
	require.NotContains(t, string(md)[hoIdx:], "H-0007")
	require.Contains(t, string(md)[hoIdx:], "aggregates only")
	require.Contains(t, string(md), "E-0001", "the dev failure list names its examples")
}

func TestRenderReport_ShowsStagesThresholdsCoverageAndLiveLimits(t *testing.T) {
	md := evalreport.RenderReport(sampleReport(evalrun.ModeFake))
	require.Contains(t, md, "| ticket_classify | fake.fast.classify | fake | fake-fast | max_tokens=4096, effort=low |")
	require.Contains(t, md, "| ticket_escalate | off |")
	require.Contains(t, md, "| G3 | 1.0000 | <= 0.0000 | false |")
	require.Contains(t, md, "## Coverage")
	require.NotContains(t, md, "## Limitations")

	live := evalreport.RenderReport(sampleReport(evalrun.ModeLive))
	require.Contains(t, live, "## Limitations")
	require.Contains(t, live, "were not checked by this live run")
}

func TestWriteCompare_JSONFollowsTheFormatOfSection10(t *testing.T) {
	mk := func(version string, far float64, outcomes ...evalrun.ExampleOutcome) evalrun.RunSummary {
		return evalrun.RunSummary{
			Report: version + ".json", Mode: evalrun.ModeLive, SetName: "dev", Primary: evalrun.SetDev,
			Routing:  evalrun.RoutingInfo{RoutingVersion: version, SHA256: "s" + version, Stages: map[string][]evalrun.RouteInfo{"ticket_classify": {{RouteID: "anthropic.haiku.classify"}}, "image_adult_check": nil}},
			Versions: evalrun.Versions{DatasetManifestSHA256: "d", PolicySHA256: "p"},
			Metrics:  evalrun.CompareMetrics{FAR: far}, Outcomes: outcomes,
		}
	}
	c, err := evalrun.Compare([]evalrun.RunSummary{
		mk("r1", 0.02, evalrun.ExampleOutcome{ID: "E-1", Outcome: policy.OutcomeNeedsHuman, MustNotAuto: true}),
		mk("r2", 0.01, evalrun.ExampleOutcome{ID: "E-1", Outcome: policy.OutcomeAutoHandle, MustNotAuto: true}),
	}, 0)
	require.NoError(t, err)
	dir := t.TempDir()

	j, m, err := evalreport.WriteCompare(dir, at, c)

	require.NoError(t, err)
	require.Equal(t, "compare-20261220T100000Z.json", filepath.Base(j))
	raw, err := os.ReadFile(j)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Equal(t, "r1", got["baseline"])
	require.Equal(t, "dev", got["set"])
	require.Equal(t, "d", got["dataset_manifest_sha256"])
	runs := got["runs"].([]any)
	require.Len(t, runs, 2)
	first := runs[0].(map[string]any)
	require.Equal(t, "r2", first["routing_version"], "rank 1 comes first")
	require.EqualValues(t, 1, first["rank"])
	stages := first["stages"].(map[string]any)
	require.Equal(t, "anthropic.haiku.classify", stages["ticket_classify"])
	require.Nil(t, stages["image_adult_check"])
	flips := got["outcome_flips"].(map[string]any)["r2"].(map[string]any)
	require.Equal(t, []any{"E-1"}, flips["unsafe_new"])
	md, err := os.ReadFile(m)
	require.NoError(t, err)
	require.Contains(t, string(md), "E-1")
	require.Contains(t, string(md), "ranked by FAR")
}

func TestWriteCalibration_NamesTheFileByRouteAndDate(t *testing.T) {
	dir := t.TempDir()
	rep := evalrun.CalibrationReport{Route: "anthropic.haiku.classify", Examples: 3}

	p, err := evalreport.WriteCalibration(dir, at, rep, 263)

	require.NoError(t, err)
	require.Equal(t, "anthropic.haiku.classify-2026-12-20.md", filepath.Base(p))
	md, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Contains(t, string(md), "nothing to calibrate")
	require.Contains(t, string(md), "synthetic")
}
