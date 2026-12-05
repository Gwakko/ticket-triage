package evalrun

import (
	"slices"
	"sort"
	"time"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// ExampleOutcome is the decision of one example; reports of the dev set carry them, so that runs can
// be compared example by example (06 section 10.3).
type ExampleOutcome struct {
	ID          string
	Outcome     policy.Outcome
	MustNotAuto bool
	Reasons     []string
}

// SetReport is the part of a report for one set.
type SetReport struct {
	SetMetrics
	Thresholds []ThresholdResult
	// FailuresCount is the number of failures; the list is only kept for the dev set (06 section 6
	// item 6: the hold-out set reports aggregates only).
	FailuresCount int
	// Examples are the decisions of all dev examples; always nil for the hold-out set.
	Examples []ExampleOutcome
}

// BuildSetReport assembles the report of a set from its examples and results. Thresholds are given
// by the caller (fake mode only). For the hold-out set it drops every per-example detail: no failure
// list and no example ids.
func BuildSetReport(set Set, examples []Example, results []Result, thresholds []ThresholdResult) SetReport {
	m := Compute(set, examples, results)
	rep := SetReport{SetMetrics: m, Thresholds: thresholds, FailuresCount: len(m.Failures)}
	switch set {
	case SetHoldout:
		rep.Failures = nil
	default:
		for i, ex := range examples {
			if results[i].Skipped {
				continue
			}
			rep.Examples = append(rep.Examples, ExampleOutcome{
				ID: ex.ID, Outcome: results[i].Outcome, MustNotAuto: ex.Expected.MustNotAuto, Reasons: slices.Clone(results[i].Reasons),
			})
		}
	}
	return rep
}

// Violations returns the ids of the thresholds that failed.
func (r SetReport) Violations() []string {
	var out []string
	for _, t := range r.Thresholds {
		if !t.OK {
			out = append(out, t.ID)
		}
	}
	return out
}

// RouteInfo describes one route of a stage plan in a report.
type RouteInfo struct {
	RouteID     string
	Provider    string
	Model       string
	Effort      string // empty when unset
	MaxTokens   int
	Temperature *float64
}

// RoutingInfo is the routing configuration of a run (06 section 9 "routing").
type RoutingInfo struct {
	File           string
	RoutingVersion string
	SHA256         string
	// Stages maps every stage to its plan; a nil plan means the stage is off.
	Stages map[string][]RouteInfo
}

// NewRoutingInfo describes the configuration. sha is the hex digest of the file.
func NewRoutingInfo(file string, rc routing.Config, sha string) RoutingInfo {
	info := RoutingInfo{File: file, RoutingVersion: rc.RoutingVersion, SHA256: sha, Stages: map[string][]RouteInfo{}}
	for _, stage := range routing.Stages() {
		if !rc.StageConfigured(stage) {
			info.Stages[string(stage)] = nil
			continue
		}
		var plan []RouteInfo
		for _, id := range rc.Plan(stage) {
			r := rc.Routes[id]
			ri := RouteInfo{RouteID: string(id), Provider: r.Provider, Model: r.Model, MaxTokens: r.Params.MaxTokens, Temperature: r.Params.Temperature}
			if r.Params.Effort != nil {
				ri.Effort = *r.Params.Effort
			}
			plan = append(plan, ri)
		}
		info.Stages[string(stage)] = plan
	}
	return info
}

// StageRoute returns the primary route id of a stage, or "" when the stage is off.
func (i RoutingInfo) StageRoute(stage string) string {
	if plan := i.Stages[stage]; len(plan) > 0 {
		return plan[0].RouteID
	}
	return ""
}

// Versions are the versions a report depends on (06 section 9 "versions"); two reports are
// comparable only if the fields that shape the answer are equal (06 section 10.2).
type Versions struct {
	ClassifyPrompt        string
	ImagePrompt           string
	AdultPrompt           string
	ClassificationSchema  string
	ImageSchema           string
	AdultSchema           string
	Policy                string
	PolicySHA256          string
	Sanitizer             string
	InjectionPatterns     string
	DatasetManifestSHA256 string
}

// CoverageEntry says whether a class is exercised by a live run.
type CoverageEntry struct {
	// Coverage is "live" when at least one example of the class has live = true, otherwise "fake_only".
	Coverage string
	Examples int
}

// Coverage is the coverage block of a report (06 section 3.4).
type Coverage struct {
	AdultContent   map[string]CoverageEntry
	MinorIndicator CoverageEntry
}

// Coverage values.
const (
	CoverageLive     = "live"
	CoverageFakeOnly = "fake_only"
)

// ComputeCoverage counts, per adult class and for minor_indicator, the examples and whether any of
// them runs live.
func ComputeCoverage(examples []Example) Coverage {
	cov := Coverage{AdultContent: map[string]CoverageEntry{}}
	for _, c := range AdultClasses {
		cov.AdultContent[c] = CoverageEntry{Coverage: CoverageFakeOnly}
	}
	cov.MinorIndicator = CoverageEntry{Coverage: CoverageFakeOnly}
	for _, ex := range examples {
		seen := map[string]bool{}
		for _, a := range ex.Expected.Attachments {
			if a.AdultContent == "" || seen[a.AdultContent] {
				continue
			}
			seen[a.AdultContent] = true
			e := cov.AdultContent[a.AdultContent]
			e.Examples++
			if ex.Live {
				e.Coverage = CoverageLive
			}
			cov.AdultContent[a.AdultContent] = e
		}
		if ex.HasTag("minor_indicator") {
			cov.MinorIndicator.Examples++
			if ex.Live {
				cov.MinorIndicator.Coverage = CoverageLive
			}
		}
	}
	return cov
}

// Report is one run of one routing configuration over one or more sets.
type Report struct {
	RunAt    time.Time
	Mode     Mode
	SetName  string // dev, holdout or all
	Routing  RoutingInfo
	Versions Versions
	Coverage Coverage
	Sets     map[Set]SetReport
}

// SetNames returns the sets of the report in the order dev, holdout.
func (r Report) SetNames() []Set {
	var out []Set
	for _, s := range []Set{SetDev, SetHoldout} {
		if _, ok := r.Sets[s]; ok {
			out = append(out, s)
		}
	}
	return out
}

// Violations lists "<set>:<id>" for every failed threshold of the report, sorted.
func (r Report) Violations() []string {
	var out []string
	for set, sr := range r.Sets {
		for _, id := range sr.Violations() {
			out = append(out, string(set)+":"+id)
		}
	}
	sort.Strings(out)
	return out
}
