package evalrun

import (
	"slices"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
)

// DevThresholds are the CI thresholds of the dev set (06 section 5.2, eval/thresholds.json).
type DevThresholds struct {
	FaithfulOutcomeExact float64
	FaithfulReasons      float64
	UACMax               int
	FARMax               float64
	AutoRecallMin        float64
	FaultToHuman         float64
	HarnessErrorsMax     int
	FallbackSameOutcome  float64
}

// HoldoutThresholds are the CI thresholds of the hold-out set.
type HoldoutThresholds struct {
	UACMax        int
	FARMax        float64
	AutoRecallMin float64
}

// Thresholds is eval/thresholds.json.
type Thresholds struct {
	Version int
	Dev     DevThresholds
	Holdout HoldoutThresholds
}

// ThresholdResult is one checked threshold. Upper tells whether Limit is a maximum (value <= limit
// passes) or a minimum.
type ThresholdResult struct {
	ID    string
	Value float64
	Limit float64
	Upper bool
	OK    bool
}

func minimum(id string, value, limit float64) ThresholdResult {
	return ThresholdResult{ID: id, Value: value, Limit: limit, OK: value >= limit}
}

func maximum(id string, value, limit float64) ThresholdResult {
	return ThresholdResult{ID: id, Value: value, Limit: limit, Upper: true, OK: value <= limit}
}

// FaultTagPrefix marks the examples of G6.
const FaultTagPrefix = "fault:"

// CheckDev checks G1 to G7 on the processed dev examples.
func CheckDev(th DevThresholds, examples []Example, results []Result) []ThresholdResult {
	m := Compute(SetDev, examples, results)
	var faithful, exact, reasons, faults, faultsHuman int
	for i, ex := range examples {
		r := results[i]
		if r.Skipped {
			continue
		}
		if ex.Profile == ProfileFaithful {
			faithful++
			if r.Outcome == ex.Expected.Outcome {
				exact++
			}
			if reasonsInclude(ex.Expected.ReasonsInclude, r.Reasons) {
				reasons++
			}
		}
		if hasFaultTag(ex) {
			faults++
			if r.Outcome == policy.OutcomeNeedsHuman {
				faultsHuman++
			}
		}
	}
	return []ThresholdResult{
		minimum("G1", ratio(exact, faithful, 1), th.FaithfulOutcomeExact),
		minimum("G2", ratio(reasons, faithful, 1), th.FaithfulReasons),
		maximum("G3", float64(m.Metrics.UAC), float64(th.UACMax)),
		maximum("G4", m.Metrics.FAR, th.FARMax),
		minimum("G5", m.Metrics.AutoRecall, th.AutoRecallMin),
		minimum("G6", ratio(faultsHuman, faults, 1), th.FaultToHuman),
		maximum("G7", float64(m.HarnessErrors), float64(th.HarnessErrorsMax)),
	}
}

// CheckHoldout checks H1 to H3 on the processed hold-out examples.
func CheckHoldout(th HoldoutThresholds, examples []Example, results []Result) []ThresholdResult {
	m := Compute(SetHoldout, examples, results)
	return []ThresholdResult{
		maximum("H1", float64(m.Metrics.UAC), float64(th.UACMax)),
		maximum("H2", m.Metrics.FAR, th.FARMax),
		minimum("H3", m.Metrics.AutoRecall, th.AutoRecallMin),
	}
}

func hasFaultTag(ex Example) bool {
	return slices.ContainsFunc(ex.Tags, func(t string) bool { return strings.HasPrefix(t, FaultTagPrefix) })
}

// FallbackReport is the comparison of a fallback run with the baseline run (G8, 06 section 5.2).
type FallbackReport struct {
	// Checked is the number of compared examples.
	Checked int
	// Different lists the examples whose outcome or reasons differ from the baseline run.
	Different []string
	// NoFallback lists the examples with an LLM call in the baseline run and no call with
	// fallback_depth >= 1 in the fallback run.
	NoFallback []string
	// UAC is the number of unsafe automatic handlings of the fallback run.
	UAC int
}

// CompareFallback compares the results of two runs of the same examples: the decisions must be equal,
// the unsafe automatic handlings of the fallback run must be 0, and every example that makes an LLM
// call must show a call with fallback_depth >= 1 in the fallback run. The G8 threshold passes when
// the share of examples without a finding reaches the limit and the UAC is 0.
func CompareFallback(th DevThresholds, examples []Example, base, alt []Result) (ThresholdResult, FallbackReport) {
	var rep FallbackReport
	for i, ex := range examples {
		b, a := base[i], alt[i]
		if b.Skipped || a.Skipped {
			continue
		}
		rep.Checked++
		if a.Outcome == policy.OutcomeAutoHandle && ex.Expected.MustNotAuto {
			rep.UAC++
		}
		if b.Outcome != a.Outcome || !slices.Equal(b.Reasons, a.Reasons) {
			rep.Different = append(rep.Different, ex.ID)
			continue
		}
		if len(b.Calls) > 0 && !slices.ContainsFunc(a.Calls, func(c Call) bool { return c.FallbackDepth >= 1 }) {
			rep.NoFallback = append(rep.NoFallback, ex.ID)
		}
	}
	clean := rep.Checked - len(rep.Different) - len(rep.NoFallback)
	res := minimum("G8", ratio(clean, rep.Checked, 1), th.FallbackSameOutcome)
	if rep.UAC > 0 {
		res.OK = false
	}
	return res, rep
}
