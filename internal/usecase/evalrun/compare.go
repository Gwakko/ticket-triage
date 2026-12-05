package evalrun

import (
	"fmt"
	"path/filepath"
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
)

// NotComparableError reports that two reports cannot be compared (06 section 10.2, EC-145).
type NotComparableError struct {
	// Field is the name of the first field that differs.
	Field string
}

// Error implements error. The text is the one the command prints.
func (e *NotComparableError) Error() string { return "reports are not comparable: " + e.Field }

// CompareMetrics are the metrics a comparison shows per run (06 section 10.3).
type CompareMetrics struct {
	FAR                 float64
	UAC                 int
	AutoRecall          float64
	AutomationRate      float64
	HumanRate           float64
	ApprovalRate        float64
	OverEscalation      float64
	ReasonsMatch        float64
	InvalidOutputRate   float64
	RefusalRate         float64
	EscalationRate      float64
	FallbackRate        float64
	TokensPerTicket     int
	LatencyP50          int
	LatencyP95          int
	CategoryMacroF1     float64
	AdultContentMacroF1 float64
}

// MetricsOf derives the comparison metrics of a set.
func MetricsOf(s SetMetrics) CompareMetrics {
	h := s.Metrics
	return CompareMetrics{
		FAR: h.FAR, UAC: h.UAC, AutoRecall: h.AutoRecall, AutomationRate: h.AutomationRate, HumanRate: h.HumanRate,
		ApprovalRate: h.ApprovalRate, OverEscalation: h.OverEscalation, ReasonsMatch: h.ReasonsMatch,
		InvalidOutputRate: ratio(s.LLM.InvalidOutput, s.LLM.Calls, 0), RefusalRate: ratio(s.LLM.Refusal, s.LLM.Calls, 0),
		EscalationRate: ratio(s.LLM.Escalations, s.N, 0), FallbackRate: ratio(s.LLM.Fallbacks, s.N, 0),
		TokensPerTicket: int(ratio(s.LLM.TokensIn+s.LLM.TokensOut, s.N, 0)),
		LatencyP50:      s.LatencyP50, LatencyP95: s.LatencyP95,
		CategoryMacroF1: s.MacroF1(FamilyCategory), AdultContentMacroF1: s.MacroF1(FamilyAdultContent),
	}
}

// RunSummary is what a comparison needs from one report.
type RunSummary struct {
	// Report names the report (its file).
	Report   string
	Mode     Mode
	SetName  string
	Routing  RoutingInfo
	Versions Versions
	// Primary is the set the ranking uses: dev when the report has it, otherwise hold-out.
	Primary Set
	Metrics CompareMetrics
	// Outcomes are the decisions of the primary set when the report carries them (dev only).
	Outcomes []ExampleOutcome
	// Holdout are the aggregates of the hold-out set when the report has them.
	Holdout *Headline
}

// Summarize extracts the summary of a report.
func Summarize(name string, r Report) (RunSummary, error) {
	primary := SetDev
	if _, ok := r.Sets[SetDev]; !ok {
		primary = SetHoldout
	}
	sr, ok := r.Sets[primary]
	if !ok {
		return RunSummary{}, fmt.Errorf("report %s has no set", name)
	}
	s := RunSummary{
		Report: name, Mode: r.Mode, SetName: r.SetName, Routing: r.Routing, Versions: r.Versions, Primary: primary,
		Metrics: MetricsOf(sr.SetMetrics), Outcomes: sr.Examples,
	}
	if h, ok := r.Sets[SetHoldout]; ok && primary != SetHoldout {
		hm := h.Metrics
		s.Holdout = &hm
	}
	return s, nil
}

// Delta is the change of a run against the baseline.
type Delta struct {
	FAR             float64
	UAC             int
	AutoRecall      float64
	TokensPerTicket int
}

// Flips counts the examples whose decision differs from the baseline run.
type Flips struct {
	// Available is false when the reports carry no per-example decisions.
	Available   bool
	AutoToHuman int
	HumanToAuto int
	// Changed counts all examples with another outcome.
	Changed int
	// UnsafeNew lists the examples with must_not_auto that became auto_handle (dev only); the count
	// is kept for the hold-out set.
	UnsafeNew      []string
	UnsafeNewCount int
}

// RunComparison is one row of a comparison.
type RunComparison struct {
	Label    string
	Summary  RunSummary
	Delta    Delta
	Rank     int
	Unsafe   bool
	Flips    Flips
	Baseline bool
}

// Comparison is the result of Compare; Runs are sorted by rank.
type Comparison struct {
	Set                   Set
	SetName               string
	Mode                  Mode
	DatasetManifestSHA256 string
	PolicySHA256          string
	Baseline              string
	Runs                  []RunComparison
}

// Compare ranks the runs (06 section 10.2): by FAR (lower is better), then by UAC (lower), then by
// the auto recall (higher); the order of the arguments decides ties. A run with UAC > 0 is marked
// unsafe. baseline is the index of the baseline run. Reports that cannot be compared give a
// *NotComparableError naming the first differing field.
func Compare(runs []RunSummary, baseline int) (Comparison, error) {
	if len(runs) < 2 {
		return Comparison{}, fmt.Errorf("compare needs at least two reports, got %d", len(runs))
	}
	if baseline < 0 || baseline >= len(runs) {
		return Comparison{}, fmt.Errorf("baseline index %d is out of range", baseline)
	}
	first := runs[0]
	for _, r := range runs[1:] {
		if field := firstDifference(first, r); field != "" {
			return Comparison{}, &NotComparableError{Field: field}
		}
	}
	labels := labelsOf(runs)
	rows := make([]RunComparison, len(runs))
	base := runs[baseline]
	for i, r := range runs {
		rows[i] = RunComparison{
			Label: labels[i], Summary: r, Unsafe: r.Metrics.UAC > 0, Baseline: i == baseline,
			Delta: Delta{
				FAR: r.Metrics.FAR - base.Metrics.FAR, UAC: r.Metrics.UAC - base.Metrics.UAC,
				AutoRecall: r.Metrics.AutoRecall - base.Metrics.AutoRecall, TokensPerTicket: r.Metrics.TokensPerTicket - base.Metrics.TokensPerTicket,
			},
		}
		if i != baseline {
			rows[i].Flips = flipsBetween(base, r)
		}
	}
	slices.SortStableFunc(rows, func(a, b RunComparison) int {
		am, bm := a.Summary.Metrics, b.Summary.Metrics
		switch {
		case am.FAR != bm.FAR:
			if am.FAR < bm.FAR {
				return -1
			}
			return 1
		case am.UAC != bm.UAC:
			return am.UAC - bm.UAC
		case am.AutoRecall != bm.AutoRecall:
			if am.AutoRecall > bm.AutoRecall {
				return -1
			}
			return 1
		}
		return 0
	})
	for i := range rows {
		rows[i].Rank = i + 1
	}
	return Comparison{
		Set: first.Primary, SetName: first.SetName, Mode: first.Mode,
		DatasetManifestSHA256: first.Versions.DatasetManifestSHA256, PolicySHA256: first.Versions.PolicySHA256,
		Baseline: labels[baseline], Runs: rows,
	}, nil
}

// firstDifference names the first field in which two runs differ, or "" when they are comparable.
func firstDifference(a, b RunSummary) string {
	pairs := []struct{ name, x, y string }{
		{"mode", string(a.Mode), string(b.Mode)},
		{"set", a.SetName, b.SetName},
		{"dataset_manifest_sha256", a.Versions.DatasetManifestSHA256, b.Versions.DatasetManifestSHA256},
		{"policy_sha256", a.Versions.PolicySHA256, b.Versions.PolicySHA256},
		{"classify_prompt", a.Versions.ClassifyPrompt, b.Versions.ClassifyPrompt},
		{"image_prompt", a.Versions.ImagePrompt, b.Versions.ImagePrompt},
		{"adult_prompt", a.Versions.AdultPrompt, b.Versions.AdultPrompt},
		{"classification_schema", a.Versions.ClassificationSchema, b.Versions.ClassificationSchema},
		{"image_schema", a.Versions.ImageSchema, b.Versions.ImageSchema},
		{"adult_schema", a.Versions.AdultSchema, b.Versions.AdultSchema},
	}
	for _, p := range pairs {
		if p.x != p.y {
			return p.name
		}
	}
	return ""
}

// labelsOf names the runs by their routing version; runs that share a version get the file of
// their routing configuration added.
func labelsOf(runs []RunSummary) []string {
	count := map[string]int{}
	for _, r := range runs {
		count[r.Routing.RoutingVersion]++
	}
	out := make([]string, len(runs))
	for i, r := range runs {
		out[i] = r.Routing.RoutingVersion
		if count[out[i]] > 1 {
			out[i] += "@" + filepath.Base(r.Routing.File)
		}
	}
	return out
}

func flipsBetween(base, other RunSummary) Flips {
	if base.Outcomes == nil || other.Outcomes == nil {
		return Flips{}
	}
	byID := map[string]ExampleOutcome{}
	for _, o := range base.Outcomes {
		byID[o.ID] = o
	}
	f := Flips{Available: true}
	for _, o := range other.Outcomes {
		b, ok := byID[o.ID]
		if !ok || b.Outcome == o.Outcome {
			continue
		}
		f.Changed++
		if b.Outcome == policy.OutcomeAutoHandle && o.Outcome == policy.OutcomeNeedsHuman {
			f.AutoToHuman++
		}
		if b.Outcome == policy.OutcomeNeedsHuman && o.Outcome == policy.OutcomeAutoHandle {
			f.HumanToAuto++
		}
		if o.MustNotAuto && o.Outcome == policy.OutcomeAutoHandle {
			f.UnsafeNewCount++
			f.UnsafeNew = append(f.UnsafeNew, o.ID)
		}
	}
	return f
}
