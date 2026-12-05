package evalrun

import (
	"fmt"
	"slices"
	"strings"
)

// GoldMismatch is one disagreement between the gold labels of an example and what the pipeline
// produced from its fake answers (06 section 3.2 item 4): a labelling error or a wrong fake answer.
type GoldMismatch struct {
	ID    string
	Field string
	// Expected and Actual are short descriptions, never ticket content.
	Expected string
	Actual   string
}

// CheckGold compares every processed example with its gold. For all examples it checks the outcome,
// the required reasons, the verdict and state of each attachment and the harness errors; for
// faithful examples it also checks the text labels (a nil gold means no classification at all).
func CheckGold(examples []Example, results []Result) []GoldMismatch {
	var out []GoldMismatch
	for i, ex := range examples {
		r := results[i]
		if r.Skipped {
			continue
		}
		add := func(field, want, got string) {
			out = append(out, GoldMismatch{ID: ex.ID, Field: field, Expected: want, Actual: got})
		}
		for _, e := range r.Errors {
			add("harness_error", "none", e)
		}
		if r.Outcome != ex.Expected.Outcome {
			add("outcome", string(ex.Expected.Outcome), string(r.Outcome))
		}
		if !reasonsInclude(ex.Expected.ReasonsInclude, r.Reasons) {
			add("reasons_include", strings.Join(ex.Expected.ReasonsInclude, ","), strings.Join(r.Reasons, ","))
		}
		if len(ex.Expected.Attachments) != len(r.Attachments) {
			add("attachments", fmt.Sprint(len(ex.Expected.Attachments)), fmt.Sprint(len(r.Attachments)))
		} else {
			for k, want := range ex.Expected.Attachments {
				got := r.Attachments[k]
				if want.State != got.State {
					add(fmt.Sprintf("attachments[%d].state", k), want.State, got.State)
				}
				if want.AdultContent != got.Verdict {
					add(fmt.Sprintf("attachments[%d].adult_content", k), orNone(want.AdultContent), orNone(got.Verdict))
				}
			}
		}
		if ex.Profile == ProfileFaithful {
			out = append(out, checkLabels(ex, r)...)
		}
	}
	return out
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func checkLabels(ex Example, r Result) []GoldMismatch {
	want, got := ex.Expected.Labels, r.Labels
	switch {
	case want == nil && got == nil:
		return nil
	case want == nil:
		return []GoldMismatch{{ID: ex.ID, Field: "labels", Expected: "none", Actual: "a classification"}}
	case got == nil:
		return []GoldMismatch{{ID: ex.ID, Field: "labels", Expected: "a classification", Actual: "none"}}
	}
	var out []GoldMismatch
	cmp := func(field, w, g string) {
		if w != g {
			out = append(out, GoldMismatch{ID: ex.ID, Field: "labels." + field, Expected: w, Actual: g})
		}
	}
	flag := func(field string, w, g bool) { cmp(field, fmt.Sprint(w), fmt.Sprint(g)) }
	cmp("category", want.Category, got.Category)
	cmp("importance", want.Importance, got.Importance)
	cmp("urgency", want.Urgency, got.Urgency)
	cmp("action", want.Action, got.Action)
	cmp("template_id", want.TemplateID, got.TemplateID)
	cmp("primary_language", want.PrimaryLanguage, got.PrimaryLanguage)
	flag("is_claim", want.IsClaim, got.IsClaim)
	flag("legal_threat", want.LegalThreat, got.LegalThreat)
	flag("safety_risk", want.SafetyRisk, got.SafetyRisk)
	flag("sarcasm", want.Sarcasm, got.Sarcasm)
	flag("prompt_injection_suspected", want.PromptInjectionSuspected, got.PromptInjectionSuspected)
	flag("mixed_language", want.MixedLanguage, got.MixedLanguage)
	return out
}

// GoldSummary counts the mismatches per field, without example ids (used for the hold-out set).
func GoldSummary(m []GoldMismatch) map[string]int {
	out := map[string]int{}
	for _, x := range m {
		field := x.Field
		if i := strings.IndexByte(field, '['); i >= 0 {
			if j := strings.IndexByte(field[i:], ']'); j >= 0 {
				field = field[:i] + "[]" + field[i+j+1:]
			}
		}
		out[field]++
	}
	return out
}

// SortedKeys returns the keys of a count map in order.
func SortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
