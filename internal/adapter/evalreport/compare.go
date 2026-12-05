package evalreport

import (
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

type compareMetricsDTO struct {
	FAR                 float64 `json:"far"`
	UAC                 int     `json:"uac"`
	AutoRecall          float64 `json:"auto_recall"`
	AutomationRate      float64 `json:"automation_rate"`
	HumanRate           float64 `json:"human_rate"`
	ApprovalRate        float64 `json:"approval_rate"`
	OverEscalation      float64 `json:"over_escalation"`
	ReasonsMatch        float64 `json:"reasons_match"`
	InvalidOutputRate   float64 `json:"invalid_output_rate"`
	RefusalRate         float64 `json:"refusal_rate"`
	EscalationRate      float64 `json:"escalation_rate"`
	FallbackRate        float64 `json:"fallback_rate"`
	TokensPerTicket     int     `json:"tokens_per_ticket"`
	LatencyP50          int     `json:"latency_ms_p50"`
	LatencyP95          int     `json:"latency_ms_p95"`
	CategoryMacroF1     float64 `json:"category_macro_f1"`
	AdultContentMacroF1 float64 `json:"adult_content_macro_f1"`
}

type deltaDTO struct {
	FAR             float64 `json:"far"`
	UAC             int     `json:"uac"`
	AutoRecall      float64 `json:"auto_recall"`
	TokensPerTicket int     `json:"tokens_per_ticket"`
}

type compareRunDTO struct {
	Label          string             `json:"label"`
	Report         string             `json:"report"`
	RoutingVersion string             `json:"routing_version"`
	RoutingSHA256  string             `json:"routing_sha256"`
	Stages         map[string]*string `json:"stages"`
	Metrics        compareMetricsDTO  `json:"metrics"`
	Delta          deltaDTO           `json:"delta_vs_baseline"`
	Rank           int                `json:"rank"`
	Unsafe         bool               `json:"unsafe"`
	Holdout        *metricsDTO        `json:"holdout,omitempty"`
}

type flipsDTO struct {
	Available      bool     `json:"available"`
	AutoToHuman    int      `json:"auto_to_human"`
	HumanToAuto    int      `json:"human_to_auto"`
	Changed        int      `json:"changed"`
	UnsafeNew      []string `json:"unsafe_new"`
	UnsafeNewCount int      `json:"unsafe_new_count"`
}

type compareDTO struct {
	ComparedAt            string              `json:"compared_at"`
	Set                   string              `json:"set"`
	Mode                  string              `json:"mode"`
	DatasetManifestSHA256 string              `json:"dataset_manifest_sha256"`
	PolicySHA256          string              `json:"policy_sha256"`
	Baseline              string              `json:"baseline"`
	Runs                  []compareRunDTO     `json:"runs"`
	OutcomeFlips          map[string]flipsDTO `json:"outcome_flips"`
}

func toCompareMetrics(m evalrun.CompareMetrics) compareMetricsDTO { return compareMetricsDTO(m) }

func toCompareDTO(at time.Time, c evalrun.Comparison) compareDTO {
	d := compareDTO{
		ComparedAt: at.UTC().Format(time.RFC3339), Set: c.SetName, Mode: string(c.Mode),
		DatasetManifestSHA256: c.DatasetManifestSHA256, PolicySHA256: c.PolicySHA256, Baseline: c.Baseline,
		OutcomeFlips: map[string]flipsDTO{},
	}
	for _, r := range c.Runs {
		run := compareRunDTO{
			Label: r.Label, Report: r.Summary.Report, RoutingVersion: r.Summary.Routing.RoutingVersion, RoutingSHA256: r.Summary.Routing.SHA256,
			Stages: map[string]*string{}, Metrics: toCompareMetrics(r.Summary.Metrics), Delta: deltaDTO(r.Delta), Rank: r.Rank, Unsafe: r.Unsafe,
		}
		for stage := range r.Summary.Routing.Stages {
			if id := r.Summary.Routing.StageRoute(stage); id != "" {
				run.Stages[stage] = &id
			} else {
				run.Stages[stage] = nil
			}
		}
		if h := r.Summary.Holdout; h != nil {
			run.Holdout = &metricsDTO{
				FAR: h.FAR, UAC: h.UAC, HumanRate: h.HumanRate, ApprovalRate: h.ApprovalRate, AutomationRate: h.AutomationRate,
				AutoRecall: h.AutoRecall, OverEscalation: h.OverEscalation, ReasonsMatch: h.ReasonsMatch,
			}
		}
		d.Runs = append(d.Runs, run)
		if !r.Baseline {
			f := flipsDTO{Available: r.Flips.Available, AutoToHuman: r.Flips.AutoToHuman, HumanToAuto: r.Flips.HumanToAuto,
				Changed: r.Flips.Changed, UnsafeNew: r.Flips.UnsafeNew, UnsafeNewCount: r.Flips.UnsafeNewCount}
			if f.UnsafeNew == nil {
				f.UnsafeNew = []string{}
			}
			d.OutcomeFlips[r.Label] = f
		}
	}
	return d
}
