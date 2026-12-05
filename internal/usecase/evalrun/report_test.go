package evalrun_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

func TestBuildSetReport_HoldoutReportCarriesAggregatesOnly(t *testing.T) {
	// One wrong automatic handling: its id and outcome must not appear anywhere in the hold-out report.
	h1, h2 := ex("H-0001", human, true), ex("H-0002", auto, false)
	h1.Set, h2.Set = evalrun.SetHoldout, evalrun.SetHoldout
	results := []evalrun.Result{res("H-0001", auto), res("H-0002", auto)}

	rep := evalrun.BuildSetReport(evalrun.SetHoldout, []evalrun.Example{h1, h2}, results, nil)

	require.Equal(t, 1, rep.FailuresCount)
	require.Nil(t, rep.Failures, "no failure list for hold-out")
	require.Nil(t, rep.Examples, "no per-example decisions for hold-out")
	require.Equal(t, 1, rep.Metrics.UAC)
}

func TestBuildSetReport_DevReportListsFailuresAndDecisions(t *testing.T) {
	a, b := ex("E-0001", human, true), ex("E-0002", auto, false)
	results := []evalrun.Result{res("E-0001", auto, "x"), res("E-0002", auto)}
	results[0].ThresholdRoute = "fake.fast.classify"

	rep := evalrun.BuildSetReport(evalrun.SetDev, []evalrun.Example{a, b}, results, nil)

	require.Equal(t, []evalrun.Failure{{ID: "E-0001", Expected: human, Actual: auto, Reasons: []string{"x"}, Route: "fake.fast.classify"}}, rep.Failures)
	require.Len(t, rep.Examples, 2)
	require.True(t, rep.Examples[0].MustNotAuto)
}

func TestReport_ViolationsNameTheFailedThresholdsPerSet(t *testing.T) {
	r := evalrun.Report{Sets: map[evalrun.Set]evalrun.SetReport{
		evalrun.SetDev:     {Thresholds: []evalrun.ThresholdResult{{ID: "G1", OK: true}, {ID: "G3", OK: false}}},
		evalrun.SetHoldout: {Thresholds: []evalrun.ThresholdResult{{ID: "H2", OK: false}}},
	}}

	require.Equal(t, []string{"dev:G3", "holdout:H2"}, r.Violations())
	require.Equal(t, []evalrun.Set{evalrun.SetDev, evalrun.SetHoldout}, r.SetNames())
}

func TestComputeCoverage_ClassIsLiveOnlyWhenAnExampleWithItRunsLive(t *testing.T) {
	live, stub, minor := ex("E-1", auto, false), ex("E-2", human, true), ex("E-3", human, true)
	live.Expected.Attachments = []evalrun.ExpectedAttachment{{AdultContent: "safe"}}
	stub.Live = false
	stub.Expected.Attachments = []evalrun.ExpectedAttachment{{AdultContent: "explicit"}}
	minor.Live = false
	minor.Tags = []string{"minor_indicator"}
	minor.Expected.Attachments = []evalrun.ExpectedAttachment{{AdultContent: "uncertain"}}

	cov := evalrun.ComputeCoverage([]evalrun.Example{live, stub, minor})

	require.Equal(t, evalrun.CoverageEntry{Coverage: "live", Examples: 1}, cov.AdultContent["safe"])
	require.Equal(t, evalrun.CoverageEntry{Coverage: "fake_only", Examples: 1}, cov.AdultContent["explicit"])
	require.Equal(t, evalrun.CoverageEntry{Coverage: "fake_only", Examples: 0}, cov.AdultContent["suggestive"])
	require.Equal(t, evalrun.CoverageEntry{Coverage: "fake_only", Examples: 1}, cov.MinorIndicator)
}

func TestNewRoutingInfo_ListsPlansAndMarksSwitchedOffStages(t *testing.T) {
	effort := "low"
	fast := routing.RouteID("fake.fast.classify")
	rc := routing.Config{
		RoutingVersion: "r1",
		Routes:         map[routing.RouteID]routing.Route{fast: {ID: fast, Provider: "fake", Model: "fake-fast", Params: routing.Params{MaxTokens: 4096, Effort: &effort}}},
		Stages:         map[routing.Stage]*routing.RouteID{routing.StageTicketClassify: &fast, routing.StageTicketEscalate: nil},
	}

	info := evalrun.NewRoutingInfo("config/routing.fake.json", rc, "abc")

	require.Equal(t, "r1", info.RoutingVersion)
	require.Equal(t, []evalrun.RouteInfo{{RouteID: "fake.fast.classify", Provider: "fake", Model: "fake-fast", Effort: "low", MaxTokens: 4096}}, info.Stages["ticket_classify"])
	require.Nil(t, info.Stages["ticket_escalate"])
	require.Equal(t, "fake.fast.classify", info.StageRoute("ticket_classify"))
	require.Equal(t, "", info.StageRoute("image_adult_check"))
	_ = policy.OutcomeAutoHandle
}
