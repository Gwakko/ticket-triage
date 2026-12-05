package evalreport

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

// stageOrder is the order of the stages in tables.
var stageOrder = []string{"ticket_classify", "ticket_escalate", "image_analyze", "image_escalate", "image_adult_check"}

func pct(v float64) string { return fmt.Sprintf("%.4f", v) }

// RenderReport renders the Markdown report of a run (06 section 9): the hold-out set appears as
// aggregates only.
func RenderReport(r evalrun.Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Eval report: %s, %s, routing %s, set %s\n\n", r.RunAt.UTC().Format(time.RFC3339), r.Mode, r.Routing.RoutingVersion, r.SetName)
	fmt.Fprintf(&b, "Routing file: `%s` (sha256 `%s`)\n\n", r.Routing.File, r.Routing.SHA256)

	b.WriteString("## Stages\n\n| Stage | Route | Provider | Model | Params |\n|---|---|---|---|---|\n")
	for _, stage := range stageOrder {
		plan := r.Routing.Stages[stage]
		if len(plan) == 0 {
			fmt.Fprintf(&b, "| %s | off | | | |\n", stage)
			continue
		}
		for i, ri := range plan {
			name := stage
			if i > 0 {
				name = stage + " (fallback " + fmt.Sprint(i) + ")"
			}
			params := fmt.Sprintf("max_tokens=%d", ri.MaxTokens)
			if ri.Effort != "" {
				params += ", effort=" + ri.Effort
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", name, ri.RouteID, ri.Provider, ri.Model, params)
		}
	}

	v := r.Versions
	b.WriteString("\n## Versions\n\n")
	fmt.Fprintf(&b, "- prompts: classify `%s`, image `%s`, adult `%s`\n", v.ClassifyPrompt, v.ImagePrompt, v.AdultPrompt)
	fmt.Fprintf(&b, "- schemas: `%s`, `%s`, `%s`\n", v.ClassificationSchema, v.ImageSchema, v.AdultSchema)
	fmt.Fprintf(&b, "- policy `%s` (sha256 `%s`)\n", v.Policy, v.PolicySHA256)
	fmt.Fprintf(&b, "- sanitizer `%s`, injection patterns `%s`\n", v.Sanitizer, v.InjectionPatterns)
	fmt.Fprintf(&b, "- dataset manifest sha256 `%s`\n", v.DatasetManifestSHA256)

	for _, set := range r.SetNames() {
		renderSet(&b, set, r.Sets[set], r.Mode)
	}

	b.WriteString("\n## Coverage\n\n| Class | Coverage | Examples |\n|---|---|---|\n")
	for _, c := range evalrun.AdultClasses {
		e := r.Coverage.AdultContent[c]
		fmt.Fprintf(&b, "| adult_content=%s | %s | %d |\n", c, e.Coverage, e.Examples)
	}
	fmt.Fprintf(&b, "| minor_indicator | %s | %d |\n", r.Coverage.MinorIndicator.Coverage, r.Coverage.MinorIndicator.Examples)
	if r.Mode == evalrun.ModeLive {
		b.WriteString("\nClasses marked `fake_only` were not checked by this live run.\n")
	}

	if r.Mode == evalrun.ModeLive {
		b.WriteString("\n## Limitations\n\n")
		b.WriteString("- The set is synthetic and small; the numbers are a rough guide, not a measurement of production quality.\n")
		b.WriteString("- Classes marked `fake_only` (18+ on real explicit content, minor indicators) were not checked live.\n")
		b.WriteString("- Calibration from this run is coarse (`-calibrate`, 02 section 6.2).\n")
	}
	return b.String()
}

func renderSet(b *strings.Builder, set evalrun.Set, s evalrun.SetReport, mode evalrun.Mode) {
	fmt.Fprintf(b, "\n## Set %s\n\n", set)
	fmt.Fprintf(b, "Examples: %d processed, %d skipped (live = false).\n\n", s.N, s.Skipped)
	if len(s.Thresholds) > 0 {
		b.WriteString("### Thresholds\n\n| ID | Value | Limit | OK |\n|---|---|---|---|\n")
		for _, t := range s.Thresholds {
			op := ">="
			if t.Upper {
				op = "<="
			}
			fmt.Fprintf(b, "| %s | %s | %s %s | %v |\n", t.ID, pct(t.Value), op, pct(t.Limit), t.OK)
		}
		b.WriteString("\n")
	} else if mode == evalrun.ModeLive {
		b.WriteString("A live run has no threshold gates.\n\n")
	}
	m := s.Metrics
	b.WriteString("### Metrics\n\n| Metric | Value |\n|---|---|\n")
	fmt.Fprintf(b, "| FAR | %s |\n| UAC | %d |\n| human rate | %s |\n| approval rate | %s |\n| automation rate | %s |\n| auto recall | %s |\n| over-escalation | %s |\n| reasons match | %s |\n",
		pct(m.FAR), m.UAC, pct(m.HumanRate), pct(m.ApprovalRate), pct(m.AutomationRate), pct(m.AutoRecall), pct(m.OverEscalation), pct(m.ReasonsMatch))
	fmt.Fprintf(b, "| no classification | %d |\n| harness errors | %d |\n", s.NoClassification, s.HarnessErrors)
	fmt.Fprintf(b, "\nLLM: %d calls, %d invalid output, %d refusal, %d escalations, %d fallbacks, tokens in/out %d/%d, latency p50/p95 %d/%d ms.\n",
		s.LLM.Calls, s.LLM.InvalidOutput, s.LLM.Refusal, s.LLM.Escalations, s.LLM.Fallbacks, s.LLM.TokensIn, s.LLM.TokensOut, s.LatencyP50, s.LatencyP95)

	if c, ok := s.Confusion[evalrun.FamilyOutcome]; ok {
		b.WriteString("\n### Outcome confusion matrix (rows gold, columns actual)\n\n")
		renderMatrix(b, c)
	}
	for _, fam := range []string{evalrun.FamilyOutcome, evalrun.FamilyCategory, evalrun.FamilyImportance, evalrun.FamilyAdultContent} {
		classes := s.PerClass[fam]
		if len(classes) == 0 {
			continue
		}
		fmt.Fprintf(b, "\n### Precision and recall: %s\n\n| Class | Precision | Recall | TP | FP | FN |\n|---|---|---|---|---|---|\n", fam)
		names := make([]string, 0, len(classes))
		for n := range classes {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			c := classes[n]
			fmt.Fprintf(b, "| %s | %s | %s | %d | %d | %d |\n", n, pct(c.Precision), pct(c.Recall), c.TP, c.FP, c.FN)
		}
	}
	if len(s.ByRoute) > 0 {
		b.WriteString("\n### By route\n\n| Route | Calls | OK | Invalid | Refusal | Unavailable | Fallback from | Fallback to | Tokens in/out | p50/p95 ms | Auto handled | FAR |\n|---|---|---|---|---|---|---|---|---|---|---|---|\n")
		routes := make([]string, 0, len(s.ByRoute))
		for r := range s.ByRoute {
			routes = append(routes, r)
		}
		slices.Sort(routes)
		for _, id := range routes {
			r := s.ByRoute[id]
			fmt.Fprintf(b, "| %s | %d | %d | %d | %d | %d | %d | %d | %d/%d | %d/%d | %d | %s |\n", id, r.Calls, r.OK, r.InvalidOutput, r.Refusal,
				r.Unavailable, r.FallbackFrom, r.FallbackTo, r.TokensIn, r.TokensOut, r.LatencyP50, r.LatencyP95, r.AutoHandled, pct(r.FAR))
		}
	}
	if set == evalrun.SetHoldout {
		fmt.Fprintf(b, "\nHold-out: aggregates only. Failed examples: %d (ids are not listed).\n", s.FailuresCount)
		return
	}
	if len(s.Failures) > 0 {
		b.WriteString("\n### Failures\n\n| ID | Gold | Actual | Reasons | Route |\n|---|---|---|---|---|\n")
		for _, f := range s.Failures {
			fmt.Fprintf(b, "| %s | %s | %s | %s | %s |\n", f.ID, f.Expected, f.Actual, strings.Join(f.Reasons, ", "), f.Route)
		}
	} else {
		b.WriteString("\nNo failures: every example has the gold outcome.\n")
	}
}

func renderMatrix(b *strings.Builder, c evalrun.Confusion) {
	b.WriteString("| gold \\ actual |")
	for _, l := range c.Labels {
		fmt.Fprintf(b, " %s |", l)
	}
	b.WriteString("\n|---|")
	for range c.Labels {
		b.WriteString("---|")
	}
	b.WriteString("\n")
	for i, l := range c.Labels {
		fmt.Fprintf(b, "| %s |", l)
		for _, n := range c.Matrix[i] {
			fmt.Fprintf(b, " %d |", n)
		}
		b.WriteString("\n")
	}
}

// RenderCompare renders the Markdown comparison of runs (06 section 10.3).
func RenderCompare(at time.Time, c evalrun.Comparison) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Eval comparison: %s\n\n", at.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "Set `%s`, mode `%s`, baseline `%s`.\n\nDataset manifest sha256 `%s`, policy sha256 `%s`.\n\n", c.SetName, c.Mode, c.Baseline, c.DatasetManifestSHA256, c.PolicySHA256)
	b.WriteString("## Runs (ranked by FAR, then UAC, then auto recall)\n\n| Rank | Run | Classify | Escalate | Image | Image escalate | FAR | UAC | Auto recall | Automation | Human | Approval | Tokens/ticket | p50/p95 ms | Unsafe |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range c.Runs {
		s, m := r.Summary, r.Summary.Metrics
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %s | %s | %s | %d | %s | %s | %s | %s | %d | %d/%d | %v |\n", r.Rank, r.Label,
			orOff(s.Routing.StageRoute("ticket_classify")), orOff(s.Routing.StageRoute("ticket_escalate")),
			orOff(s.Routing.StageRoute("image_analyze")), orOff(s.Routing.StageRoute("image_escalate")),
			pct(m.FAR), m.UAC, pct(m.AutoRecall), pct(m.AutomationRate), pct(m.HumanRate), pct(m.ApprovalRate),
			m.TokensPerTicket, m.LatencyP50, m.LatencyP95, r.Unsafe)
	}
	b.WriteString("\n## Deltas to the baseline\n\n| Run | FAR | UAC | Auto recall | Tokens/ticket |\n|---|---|---|---|---|\n")
	for _, r := range c.Runs {
		fmt.Fprintf(&b, "| %s | %+.4f | %+d | %+.4f | %+d |\n", r.Label, r.Delta.FAR, r.Delta.UAC, r.Delta.AutoRecall, r.Delta.TokensPerTicket)
	}
	b.WriteString("\n## Outcome flips against the baseline\n\n| Run | Auto to human | Human to auto | Changed | New unsafe automatic handlings |\n|---|---|---|---|---|\n")
	for _, r := range c.Runs {
		if r.Baseline {
			continue
		}
		if !r.Flips.Available {
			fmt.Fprintf(&b, "| %s | n/a | n/a | n/a | n/a |\n", r.Label)
			continue
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %s |\n", r.Label, r.Flips.AutoToHuman, r.Flips.HumanToAuto, r.Flips.Changed, unsafeList(c.Set, r.Flips))
	}
	b.WriteString("\n## Notes\n\n")
	b.WriteString("- Tokens and latency are shown but do not enter the ranking: the price decision is a human one.\n")
	b.WriteString("- A run with UAC above 0 is marked unsafe whatever its rank.\n")
	if c.Mode == evalrun.ModeLive {
		b.WriteString("- The set is synthetic and small; classes marked `fake_only` were not checked live.\n")
	}
	return b.String()
}

func orOff(s string) string {
	if s == "" {
		return "off"
	}
	return s
}

func unsafeList(set evalrun.Set, f evalrun.Flips) string {
	if set == evalrun.SetHoldout || len(f.UnsafeNew) == 0 {
		return fmt.Sprint(f.UnsafeNewCount)
	}
	return strings.Join(f.UnsafeNew, ", ")
}

// RenderCalibration renders the calibration report of a route (02 section 6.2 item 4).
func RenderCalibration(at time.Time, rep evalrun.CalibrationReport, setSize int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Calibration of route %s, %s\n\n", rep.Route, at.UTC().Format("2006-01-02"))
	fmt.Fprintf(&b, "Sample: %d live examples of %d in the set produced results of this route.\n\n", rep.Examples, setSize)
	b.WriteString("The proposals below are suggestions, not changes. A person moves the values into `config/policy.json`, sets `calibration` to `eval:<date>`, decides `auto_allowed` and raises `policy_version`.\n\n")
	if len(rep.Fields) == 0 {
		b.WriteString("The route produced no result with gold labels in this run, so there is nothing to calibrate.\n")
	}
	for _, f := range rep.Fields {
		fmt.Fprintf(&b, "## %s\n\nSamples: %d.\n\n| Interval | Examples | Correct | Accuracy |\n|---|---|---|---|\n", f.Field, f.Samples)
		for _, bk := range f.Buckets {
			if bk.N == 0 {
				continue
			}
			fmt.Fprintf(&b, "| %.2f - %.2f | %d | %d | %.3f |\n", bk.Lower(), bk.Lower()+1.0/evalrun.BucketCount, bk.N, bk.Correct, float64(bk.Correct)/float64(bk.N))
		}
		b.WriteString("\n")
		switch f.Field {
		case evalrun.FieldAdultSafe:
			fmt.Fprintf(&b, "Proposed safe_min_confidence (share of gold safe >= 0.99, at least %d examples): %s\n\n", evalrun.CalibrationMinimum, proposal(f.Safe))
		default:
			fmt.Fprintf(&b, "Proposed auto threshold (accuracy >= 0.98, at least %d examples): %s\n\nProposed approval threshold (accuracy >= 0.90, at least %d examples): %s\n\n",
				evalrun.CalibrationMinimum, proposal(f.Auto), evalrun.CalibrationMinimum, proposal(f.Approval))
		}
	}
	b.WriteString("## Caveat\n\nThe set is synthetic and small, so the calibration is coarse. A threshold that is not proposed means too few examples; the route then stays `auto_allowed = false`.\n")
	return b.String()
}

func proposal(v *float64) string {
	if v == nil {
		return "none (not enough examples)"
	}
	return fmt.Sprintf("%.2f", *v)
}
