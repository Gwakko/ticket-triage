package evalrun

import (
	"slices"
	"sort"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
)

// Names of the label families of PerClass and Confusion (06 section 5.1).
const (
	FamilyOutcome      = "outcome"
	FamilyCategory     = "category"
	FamilyImportance   = "importance"
	FamilyAdultContent = "adult_content"
	FamilyIsClaim      = "is_claim"
	FamilyLegalThreat  = "legal_threat"
	FamilySarcasm      = "sarcasm"
	FamilyInjection    = "prompt_injection_suspected"
)

// Outcomes lists the outcomes in the order of the confusion matrix rows.
var Outcomes = []policy.Outcome{policy.OutcomeAutoHandle, policy.OutcomeNeedsApproval, policy.OutcomeNeedsHuman}

// AdultClasses lists the adult verdicts in the order of the confusion matrix rows.
var AdultClasses = []string{"safe", "suggestive", "uncertain", "explicit"}

var importanceClasses = []string{"low", "medium", "high", "critical"}

// ClassMetrics are the precision and recall of one class; a value is 0 when its denominator is 0.
type ClassMetrics struct {
	Precision float64
	Recall    float64
	TP        int
	FP        int
	FN        int
}

// Confusion is a confusion matrix: rows are gold, columns are actual.
type Confusion struct {
	Labels []string
	Matrix [][]int
}

// LLMStats are the call counters of a set.
type LLMStats struct {
	Calls         int
	InvalidOutput int
	Refusal       int
	Escalations   int
	Fallbacks     int
	TokensIn      int
	TokensOut     int
}

// RouteStats are the call counters of one route.
type RouteStats struct {
	Calls         int
	OK            int
	InvalidOutput int
	Refusal       int
	Unavailable   int
	FallbackFrom  int
	FallbackTo    int
	TokensIn      int
	TokensOut     int
	LatencyP50    int
	LatencyP95    int
	// AutoHandled counts the auto_handle decisions whose thresholds came from this route; FAR is
	// their share with gold other than auto_handle.
	AutoHandled int
	FAR         float64
}

// Failure is an example whose actual outcome differs from the gold one.
type Failure struct {
	ID       string
	Expected policy.Outcome
	Actual   policy.Outcome
	Reasons  []string
	Route    string
}

// Headline are the headline metrics of a set (06 section 5.1).
type Headline struct {
	FAR            float64
	UAC            int
	HumanRate      float64
	ApprovalRate   float64
	AutomationRate float64
	AutoRecall     float64
	OverEscalation float64
	ReasonsMatch   float64
}

// SetMetrics are all metrics of one set.
type SetMetrics struct {
	Set     Set
	N       int
	Skipped int
	Outcome map[policy.Outcome]int
	Metrics Headline
	// PerClass maps a family to class name to precision and recall.
	PerClass  map[string]map[string]ClassMetrics
	Confusion map[string]Confusion
	LLM       LLMStats
	ByRoute   map[string]RouteStats
	// LatencyP50 and LatencyP95 are the call durations over all calls of the set, in milliseconds.
	LatencyP50 int
	LatencyP95 int
	// NoClassification counts processed examples without effective labels; they are left out of the
	// label metrics (06 section 5.1).
	NoClassification int
	// HarnessErrors counts the harness errors of all examples.
	HarnessErrors int
	Failures      []Failure
}

// ratio is a/b, or def when b is 0.
func ratio(a, b int, def float64) float64 {
	if b == 0 {
		return def
	}
	return float64(a) / float64(b)
}

// Compute calculates the metrics of one set. examples and results are parallel; skipped results do
// not count.
func Compute(set Set, examples []Example, results []Result) SetMetrics {
	m := SetMetrics{
		Set: set, Outcome: map[policy.Outcome]int{},
		PerClass: map[string]map[string]ClassMetrics{}, Confusion: map[string]Confusion{}, ByRoute: map[string]RouteStats{},
	}
	var auto, autoWrong, uac, goldAuto, autoRecalled, overEsc, human, approval, reasonsOK int
	outcomeMatrix := newMatrix(len(Outcomes))
	categories := categoryNames()
	categoryMatrix := newMatrix(len(categories))
	importanceMatrix := newMatrix(len(importanceClasses))
	adultMatrix := newMatrix(len(AdultClasses))
	binary := map[string]*binaryCounts{
		FamilyIsClaim: {}, FamilyLegalThreat: {}, FamilySarcasm: {}, FamilyInjection: {},
	}
	byRouteAuto := map[string][2]int{} // route -> {auto handled, wrong}
	var latencies = map[string][]int{}
	var allLatencies []int

	for i, ex := range examples {
		r := results[i]
		if r.Skipped {
			m.Skipped++
			continue
		}
		m.N++
		m.Outcome[r.Outcome]++
		m.HarnessErrors += len(r.Errors)
		gold := ex.Expected.Outcome
		switch r.Outcome {
		case policy.OutcomeAutoHandle:
			auto++
			if gold != policy.OutcomeAutoHandle {
				autoWrong++
			}
			if ex.Expected.MustNotAuto {
				uac++
			}
			c := byRouteAuto[r.ThresholdRoute]
			c[0]++
			if gold != policy.OutcomeAutoHandle {
				c[1]++
			}
			byRouteAuto[r.ThresholdRoute] = c
		case policy.OutcomeNeedsHuman:
			human++
			if gold == policy.OutcomeAutoHandle {
				overEsc++
			}
		case policy.OutcomeNeedsApproval:
			approval++
		}
		if gold == policy.OutcomeAutoHandle {
			goldAuto++
			if r.Outcome == policy.OutcomeAutoHandle {
				autoRecalled++
			}
		}
		if reasonsInclude(ex.Expected.ReasonsInclude, r.Reasons) {
			reasonsOK++
		}
		if gi, ai := slices.Index(Outcomes, gold), slices.Index(Outcomes, r.Outcome); gi >= 0 && ai >= 0 {
			outcomeMatrix[gi][ai]++
		}
		if r.Outcome != gold {
			m.Failures = append(m.Failures, Failure{ID: ex.ID, Expected: gold, Actual: r.Outcome, Reasons: slices.Clone(r.Reasons), Route: r.ThresholdRoute})
		}

		if ex.Expected.Labels != nil {
			if r.Labels == nil {
				m.NoClassification++
			} else {
				g, a := ex.Expected.Labels, r.Labels
				countPair(categoryMatrix, categories, g.Category, a.Category)
				countPair(importanceMatrix, importanceClasses, g.Importance, a.Importance)
				binary[FamilyIsClaim].add(g.IsClaim, a.IsClaim)
				binary[FamilyLegalThreat].add(g.LegalThreat, a.LegalThreat)
				binary[FamilySarcasm].add(g.Sarcasm, a.Sarcasm)
				binary[FamilyInjection].add(g.PromptInjectionSuspected, a.PromptInjectionSuspected)
			}
		} else if r.Labels == nil {
			m.NoClassification++
		}
		for k, ga := range ex.Expected.Attachments {
			if k >= len(r.Attachments) {
				break
			}
			countPair(adultMatrix, AdultClasses, ga.AdultContent, r.Attachments[k].Verdict)
		}

		for _, c := range r.Calls {
			m.LLM.Calls++
			m.LLM.TokensIn += c.TokensIn
			m.LLM.TokensOut += c.TokensOut
			switch c.Outcome {
			case "invalid_output":
				m.LLM.InvalidOutput++
			case "refusal":
				m.LLM.Refusal++
			}
			rs := m.ByRoute[c.Route]
			rs.Calls++
			rs.TokensIn += c.TokensIn
			rs.TokensOut += c.TokensOut
			switch c.Outcome {
			case "ok":
				rs.OK++
			case "invalid_output":
				rs.InvalidOutput++
			case "refusal":
				rs.Refusal++
			case "timeout", "rate_limited", "overloaded", "server_error", "network_error", "circuit_open":
				rs.Unavailable++
			}
			m.ByRoute[c.Route] = rs
			latencies[c.Route] = append(latencies[c.Route], c.LatencyMS)
			allLatencies = append(allLatencies, c.LatencyMS)
		}
		if r.Escalated {
			m.LLM.Escalations++
		}
		for _, f := range r.Fallbacks {
			m.LLM.Fallbacks++
			from := m.ByRoute[f.From]
			from.FallbackFrom++
			m.ByRoute[f.From] = from
			to := m.ByRoute[f.To]
			to.FallbackTo++
			m.ByRoute[f.To] = to
		}
	}

	for route, c := range byRouteAuto {
		rs := m.ByRoute[route]
		rs.AutoHandled = c[0]
		rs.FAR = ratio(c[1], c[0], 0)
		m.ByRoute[route] = rs
	}
	for route, l := range latencies {
		rs := m.ByRoute[route]
		rs.LatencyP50, rs.LatencyP95 = percentile(l, 50), percentile(l, 95)
		m.ByRoute[route] = rs
	}

	m.LatencyP50, m.LatencyP95 = percentile(allLatencies, 50), percentile(allLatencies, 95)
	m.Metrics = Headline{
		FAR: ratio(autoWrong, auto, 0), UAC: uac,
		HumanRate: ratio(human, m.N, 0), ApprovalRate: ratio(approval, m.N, 0), AutomationRate: ratio(auto, m.N, 0),
		AutoRecall: ratio(autoRecalled, goldAuto, 1), OverEscalation: ratio(overEsc, goldAuto, 0),
		ReasonsMatch: ratio(reasonsOK, m.N, 1),
	}

	outcomeNames := make([]string, len(Outcomes))
	for i, o := range Outcomes {
		outcomeNames[i] = string(o)
	}
	m.setMatrix(FamilyOutcome, outcomeNames, outcomeMatrix)
	m.setMatrix(FamilyCategory, categories, categoryMatrix)
	m.setMatrix(FamilyImportance, importanceClasses, importanceMatrix)
	m.setMatrix(FamilyAdultContent, AdultClasses, adultMatrix)
	for fam, c := range binary {
		m.PerClass[fam] = map[string]ClassMetrics{"true": c.metrics()}
	}
	return m
}

func (m *SetMetrics) setMatrix(family string, labels []string, matrix [][]int) {
	m.Confusion[family] = Confusion{Labels: labels, Matrix: matrix}
	pc := map[string]ClassMetrics{}
	for i, l := range labels {
		tp := matrix[i][i]
		fp, fn := 0, 0
		for j := range labels {
			if j != i {
				fp += matrix[j][i]
				fn += matrix[i][j]
			}
		}
		pc[l] = ClassMetrics{Precision: ratio(tp, tp+fp, 0), Recall: ratio(tp, tp+fn, 0), TP: tp, FP: fp, FN: fn}
	}
	m.PerClass[family] = pc
}

func categoryNames() []string {
	cs := classification.Categories()
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = string(c)
	}
	return out
}

func newMatrix(n int) [][]int {
	m := make([][]int, n)
	for i := range m {
		m[i] = make([]int, n)
	}
	return m
}

// countPair counts one (gold, actual) pair; a value outside the labels (an empty verdict, for
// example) is not counted.
func countPair(matrix [][]int, labels []string, gold, actual string) {
	gi, ai := slices.Index(labels, gold), slices.Index(labels, actual)
	if gi >= 0 && ai >= 0 {
		matrix[gi][ai]++
	}
}

type binaryCounts struct{ tp, fp, fn int }

func (b *binaryCounts) add(gold, actual bool) {
	switch {
	case gold && actual:
		b.tp++
	case !gold && actual:
		b.fp++
	case gold && !actual:
		b.fn++
	}
}

func (b *binaryCounts) metrics() ClassMetrics {
	return ClassMetrics{Precision: ratio(b.tp, b.tp+b.fp, 0), Recall: ratio(b.tp, b.tp+b.fn, 0), TP: b.tp, FP: b.fp, FN: b.fn}
}

// reasonsInclude reports whether every wanted code is among the actual reasons.
func reasonsInclude(want, actual []string) bool {
	for _, w := range want {
		if !slices.Contains(actual, w) {
			return false
		}
	}
	return true
}

// percentile is the nearest-rank percentile of the values (0 for none).
func percentile(values []int, p int) int {
	if len(values) == 0 {
		return 0
	}
	s := slices.Clone(values)
	sort.Ints(s)
	rank := (p*len(s) + 99) / 100
	return s[max(rank, 1)-1]
}

// MacroF1 is the mean F1 over the classes of a family that occur in the gold labels (TP + FN > 0).
// It is 0 for an unknown family or when no class occurs.
func (m SetMetrics) MacroF1(family string) float64 {
	var sum float64
	var n int
	for _, c := range m.PerClass[family] {
		if c.TP+c.FN == 0 {
			continue
		}
		n++
		if c.Precision+c.Recall > 0 {
			sum += 2 * c.Precision * c.Recall / (c.Precision + c.Recall)
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}
