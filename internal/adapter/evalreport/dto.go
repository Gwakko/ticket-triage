// Package evalreport writes and reads the reports of the eval harness (docs/spec/06_eval.md
// sections 9 and 10): the JSON and Markdown report of a run, the comparison of runs and the
// calibration report of a route (02 section 6.2).
package evalreport

import (
	"time"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

// timeLayout is the layout of the timestamp in file names (UTC, sortable).
const timeLayout = "20060102T150405Z"

type routeInfoDTO struct {
	RouteID  string `json:"route_id"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Params   struct {
		Effort      string   `json:"effort,omitempty"`
		MaxTokens   int      `json:"max_tokens"`
		Temperature *float64 `json:"temperature,omitempty"`
	} `json:"params"`
}

type routingDTO struct {
	File           string                    `json:"file"`
	RoutingVersion string                    `json:"routing_version"`
	RoutingSHA256  string                    `json:"routing_sha256"`
	Stages         map[string][]routeInfoDTO `json:"stages"`
}

type versionsDTO struct {
	ClassifyPrompt        string `json:"classify_prompt"`
	ImagePrompt           string `json:"image_prompt"`
	AdultPrompt           string `json:"adult_prompt"`
	ClassificationSchema  string `json:"classification_schema"`
	ImageSchema           string `json:"image_schema"`
	AdultSchema           string `json:"adult_schema"`
	Policy                string `json:"policy"`
	PolicySHA256          string `json:"policy_sha256"`
	Sanitizer             string `json:"sanitizer"`
	InjectionPatterns     string `json:"injection_patterns"`
	DatasetManifestSHA256 string `json:"dataset_manifest_sha256"`
}

type coverageEntryDTO struct {
	Coverage string `json:"coverage"`
	Examples int    `json:"examples"`
}

type coverageDTO struct {
	AdultContent   map[string]coverageEntryDTO `json:"adult_content"`
	MinorIndicator coverageEntryDTO            `json:"minor_indicator"`
}

type metricsDTO struct {
	FAR            float64 `json:"far"`
	UAC            int     `json:"uac"`
	HumanRate      float64 `json:"human_rate"`
	ApprovalRate   float64 `json:"approval_rate"`
	AutomationRate float64 `json:"automation_rate"`
	AutoRecall     float64 `json:"auto_recall"`
	OverEscalation float64 `json:"over_escalation"`
	ReasonsMatch   float64 `json:"reasons_match"`
}

type classDTO struct {
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	TP        int     `json:"tp"`
	FP        int     `json:"fp"`
	FN        int     `json:"fn"`
}

type confusionDTO struct {
	Labels []string `json:"labels"`
	Matrix [][]int  `json:"matrix"`
}

type llmDTO struct {
	Calls         int `json:"calls"`
	InvalidOutput int `json:"invalid_output"`
	Refusal       int `json:"refusal"`
	Escalations   int `json:"escalations"`
	Fallbacks     int `json:"fallbacks"`
	TokensInput   int `json:"tokens_input"`
	TokensOutput  int `json:"tokens_output"`
	LatencyP50    int `json:"latency_ms_p50"`
	LatencyP95    int `json:"latency_ms_p95"`
}

type routeStatsDTO struct {
	Calls         int     `json:"calls"`
	OK            int     `json:"ok"`
	InvalidOutput int     `json:"invalid_output"`
	Refusal       int     `json:"refusal"`
	Unavailable   int     `json:"unavailable"`
	FallbackFrom  int     `json:"fallback_from"`
	FallbackTo    int     `json:"fallback_to"`
	TokensInput   int     `json:"tokens_input"`
	TokensOutput  int     `json:"tokens_output"`
	LatencyP50    int     `json:"latency_ms_p50"`
	LatencyP95    int     `json:"latency_ms_p95"`
	AutoHandled   int     `json:"auto_handled"`
	FAR           float64 `json:"far"`
}

type thresholdDTO struct {
	ID    string  `json:"id"`
	Value float64 `json:"value"`
	Limit float64 `json:"limit"`
	OK    bool    `json:"ok"`
}

type failureDTO struct {
	ID       string   `json:"id"`
	Expected string   `json:"expected"`
	Actual   string   `json:"actual"`
	Reasons  []string `json:"reasons"`
	Route    string   `json:"route,omitempty"`
}

type exampleOutcomeDTO struct {
	ID          string   `json:"id"`
	Outcome     string   `json:"outcome"`
	MustNotAuto bool     `json:"must_not_auto"`
	Reasons     []string `json:"reasons"`
}

type setDTO struct {
	N                 int                            `json:"n"`
	SkippedLiveFalse  int                            `json:"skipped_live_false"`
	Outcome           map[string]int                 `json:"outcome"`
	Metrics           metricsDTO                     `json:"metrics"`
	PerClass          map[string]map[string]classDTO `json:"per_class"`
	Confusion         map[string]confusionDTO        `json:"confusion"`
	LLM               llmDTO                         `json:"llm"`
	ByRoute           map[string]routeStatsDTO       `json:"by_route"`
	NoClassification  int                            `json:"no_classification"`
	Thresholds        []thresholdDTO                 `json:"thresholds"`
	Failures          []failureDTO                   `json:"failures,omitempty"`
	FailuresCount     int                            `json:"failures_count"`
	Examples          []exampleOutcomeDTO            `json:"examples,omitempty"`
	HarnessErrorCount int                            `json:"harness_errors"`
}

type reportDTO struct {
	RunAt    string            `json:"run_at"`
	Mode     string            `json:"mode"`
	Set      string            `json:"set"`
	Routing  routingDTO        `json:"routing"`
	Versions versionsDTO       `json:"versions"`
	Coverage coverageDTO       `json:"coverage"`
	Sets     map[string]setDTO `json:"sets"`
}

func toReportDTO(r evalrun.Report) reportDTO {
	d := reportDTO{
		RunAt: r.RunAt.UTC().Format(time.RFC3339), Mode: string(r.Mode), Set: r.SetName,
		Routing: routingDTO{File: r.Routing.File, RoutingVersion: r.Routing.RoutingVersion, RoutingSHA256: r.Routing.SHA256, Stages: map[string][]routeInfoDTO{}},
		Versions: versionsDTO{
			ClassifyPrompt: r.Versions.ClassifyPrompt, ImagePrompt: r.Versions.ImagePrompt, AdultPrompt: r.Versions.AdultPrompt,
			ClassificationSchema: r.Versions.ClassificationSchema, ImageSchema: r.Versions.ImageSchema, AdultSchema: r.Versions.AdultSchema,
			Policy: r.Versions.Policy, PolicySHA256: r.Versions.PolicySHA256, Sanitizer: r.Versions.Sanitizer,
			InjectionPatterns: r.Versions.InjectionPatterns, DatasetManifestSHA256: r.Versions.DatasetManifestSHA256,
		},
		Coverage: coverageDTO{AdultContent: map[string]coverageEntryDTO{}, MinorIndicator: coverageEntryDTO(r.Coverage.MinorIndicator)},
		Sets:     map[string]setDTO{},
	}
	for stage, plan := range r.Routing.Stages {
		var list []routeInfoDTO
		for _, ri := range plan {
			var x routeInfoDTO
			x.RouteID, x.Provider, x.Model = ri.RouteID, ri.Provider, ri.Model
			x.Params.Effort, x.Params.MaxTokens, x.Params.Temperature = ri.Effort, ri.MaxTokens, ri.Temperature
			list = append(list, x)
		}
		d.Routing.Stages[stage] = list
	}
	for k, v := range r.Coverage.AdultContent {
		d.Coverage.AdultContent[k] = coverageEntryDTO(v)
	}
	for set, sr := range r.Sets {
		d.Sets[string(set)] = toSetDTO(sr)
	}
	return d
}

func toSetDTO(s evalrun.SetReport) setDTO {
	d := setDTO{
		N: s.N, SkippedLiveFalse: s.Skipped, Outcome: map[string]int{},
		Metrics: metricsDTO{
			FAR: s.Metrics.FAR, UAC: s.Metrics.UAC, HumanRate: s.Metrics.HumanRate, ApprovalRate: s.Metrics.ApprovalRate,
			AutomationRate: s.Metrics.AutomationRate, AutoRecall: s.Metrics.AutoRecall, OverEscalation: s.Metrics.OverEscalation,
			ReasonsMatch: s.Metrics.ReasonsMatch,
		},
		PerClass: map[string]map[string]classDTO{}, Confusion: map[string]confusionDTO{}, ByRoute: map[string]routeStatsDTO{},
		LLM: llmDTO{
			Calls: s.LLM.Calls, InvalidOutput: s.LLM.InvalidOutput, Refusal: s.LLM.Refusal, Escalations: s.LLM.Escalations,
			Fallbacks: s.LLM.Fallbacks, TokensInput: s.LLM.TokensIn, TokensOutput: s.LLM.TokensOut,
			LatencyP50: s.LatencyP50, LatencyP95: s.LatencyP95,
		},
		NoClassification: s.NoClassification, FailuresCount: s.FailuresCount, HarnessErrorCount: s.HarnessErrors,
		Thresholds: []thresholdDTO{},
	}
	for o, n := range s.Outcome {
		d.Outcome[string(o)] = n
	}
	for fam, classes := range s.PerClass {
		d.PerClass[fam] = map[string]classDTO{}
		for name, c := range classes {
			d.PerClass[fam][name] = classDTO(c)
		}
	}
	for fam, c := range s.Confusion {
		d.Confusion[fam] = confusionDTO(c)
	}
	for route, rs := range s.ByRoute {
		d.ByRoute[route] = routeStatsDTO{
			Calls: rs.Calls, OK: rs.OK, InvalidOutput: rs.InvalidOutput, Refusal: rs.Refusal, Unavailable: rs.Unavailable,
			FallbackFrom: rs.FallbackFrom, FallbackTo: rs.FallbackTo, TokensInput: rs.TokensIn, TokensOutput: rs.TokensOut,
			LatencyP50: rs.LatencyP50, LatencyP95: rs.LatencyP95, AutoHandled: rs.AutoHandled, FAR: rs.FAR,
		}
	}
	for _, t := range s.Thresholds {
		d.Thresholds = append(d.Thresholds, thresholdDTO{ID: t.ID, Value: t.Value, Limit: t.Limit, OK: t.OK})
	}
	for _, f := range s.Failures {
		d.Failures = append(d.Failures, failureDTO{ID: f.ID, Expected: string(f.Expected), Actual: string(f.Actual), Reasons: f.Reasons, Route: f.Route})
	}
	for _, e := range s.Examples {
		d.Examples = append(d.Examples, exampleOutcomeDTO{ID: e.ID, Outcome: string(e.Outcome), MustNotAuto: e.MustNotAuto, Reasons: e.Reasons})
	}
	return d
}

func (d reportDTO) toReport() (evalrun.Report, error) {
	at, err := time.Parse(time.RFC3339, d.RunAt)
	if err != nil {
		return evalrun.Report{}, err
	}
	r := evalrun.Report{
		RunAt: at, Mode: evalrun.Mode(d.Mode), SetName: d.Set,
		Routing: evalrun.RoutingInfo{File: d.Routing.File, RoutingVersion: d.Routing.RoutingVersion, SHA256: d.Routing.RoutingSHA256, Stages: map[string][]evalrun.RouteInfo{}},
		Versions: evalrun.Versions{
			ClassifyPrompt: d.Versions.ClassifyPrompt, ImagePrompt: d.Versions.ImagePrompt, AdultPrompt: d.Versions.AdultPrompt,
			ClassificationSchema: d.Versions.ClassificationSchema, ImageSchema: d.Versions.ImageSchema, AdultSchema: d.Versions.AdultSchema,
			Policy: d.Versions.Policy, PolicySHA256: d.Versions.PolicySHA256, Sanitizer: d.Versions.Sanitizer,
			InjectionPatterns: d.Versions.InjectionPatterns, DatasetManifestSHA256: d.Versions.DatasetManifestSHA256,
		},
		Coverage: evalrun.Coverage{AdultContent: map[string]evalrun.CoverageEntry{}, MinorIndicator: evalrun.CoverageEntry(d.Coverage.MinorIndicator)},
		Sets:     map[evalrun.Set]evalrun.SetReport{},
	}
	for stage, plan := range d.Routing.Stages {
		var list []evalrun.RouteInfo
		for _, x := range plan {
			list = append(list, evalrun.RouteInfo{RouteID: x.RouteID, Provider: x.Provider, Model: x.Model, Effort: x.Params.Effort, MaxTokens: x.Params.MaxTokens, Temperature: x.Params.Temperature})
		}
		r.Routing.Stages[stage] = list
	}
	for k, v := range d.Coverage.AdultContent {
		r.Coverage.AdultContent[k] = evalrun.CoverageEntry(v)
	}
	for name, s := range d.Sets {
		r.Sets[evalrun.Set(name)] = s.toSetReport(evalrun.Set(name))
	}
	return r, nil
}

func (s setDTO) toSetReport(set evalrun.Set) evalrun.SetReport {
	m := evalrun.SetMetrics{
		Set: set, N: s.N, Skipped: s.SkippedLiveFalse, Outcome: map[policy.Outcome]int{},
		Metrics: evalrun.Headline{
			FAR: s.Metrics.FAR, UAC: s.Metrics.UAC, HumanRate: s.Metrics.HumanRate, ApprovalRate: s.Metrics.ApprovalRate,
			AutomationRate: s.Metrics.AutomationRate, AutoRecall: s.Metrics.AutoRecall, OverEscalation: s.Metrics.OverEscalation,
			ReasonsMatch: s.Metrics.ReasonsMatch,
		},
		PerClass: map[string]map[string]evalrun.ClassMetrics{}, Confusion: map[string]evalrun.Confusion{}, ByRoute: map[string]evalrun.RouteStats{},
		LLM: evalrun.LLMStats{
			Calls: s.LLM.Calls, InvalidOutput: s.LLM.InvalidOutput, Refusal: s.LLM.Refusal, Escalations: s.LLM.Escalations,
			Fallbacks: s.LLM.Fallbacks, TokensIn: s.LLM.TokensInput, TokensOut: s.LLM.TokensOutput,
		},
		LatencyP50: s.LLM.LatencyP50, LatencyP95: s.LLM.LatencyP95, NoClassification: s.NoClassification, HarnessErrors: s.HarnessErrorCount,
	}
	for o, n := range s.Outcome {
		m.Outcome[policy.Outcome(o)] = n
	}
	for fam, classes := range s.PerClass {
		m.PerClass[fam] = map[string]evalrun.ClassMetrics{}
		for name, c := range classes {
			m.PerClass[fam][name] = evalrun.ClassMetrics(c)
		}
	}
	for fam, c := range s.Confusion {
		m.Confusion[fam] = evalrun.Confusion(c)
	}
	for route, rs := range s.ByRoute {
		m.ByRoute[route] = evalrun.RouteStats{
			Calls: rs.Calls, OK: rs.OK, InvalidOutput: rs.InvalidOutput, Refusal: rs.Refusal, Unavailable: rs.Unavailable,
			FallbackFrom: rs.FallbackFrom, FallbackTo: rs.FallbackTo, TokensIn: rs.TokensInput, TokensOut: rs.TokensOutput,
			LatencyP50: rs.LatencyP50, LatencyP95: rs.LatencyP95, AutoHandled: rs.AutoHandled, FAR: rs.FAR,
		}
	}
	sr := evalrun.SetReport{SetMetrics: m, FailuresCount: s.FailuresCount}
	for _, t := range s.Thresholds {
		sr.Thresholds = append(sr.Thresholds, evalrun.ThresholdResult{ID: t.ID, Value: t.Value, Limit: t.Limit, OK: t.OK})
	}
	for _, f := range s.Failures {
		sr.Failures = append(sr.Failures, evalrun.Failure{ID: f.ID, Expected: policy.Outcome(f.Expected), Actual: policy.Outcome(f.Actual), Reasons: f.Reasons, Route: f.Route})
	}
	for _, e := range s.Examples {
		sr.Examples = append(sr.Examples, evalrun.ExampleOutcome{ID: e.ID, Outcome: policy.Outcome(e.Outcome), MustNotAuto: e.MustNotAuto, Reasons: e.Reasons})
	}
	return sr
}
