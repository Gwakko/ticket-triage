package policy_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// Table of 02 section 8: every row X-01 ... X-09. The fast-only decision is the Evaluate result for
// the same input without a strong classification, as the use case computes it.
func TestShouldEscalateClassification_Examples(t *testing.T) {
	cases := []struct {
		name            string
		fast            func(t *testing.T) *classification.Classification
		attachments     []policy.AttachmentFacts
		mutateInput     func(*policy.Input)
		escalationOff   bool
		stageConfigured bool
		want            bool
	}{
		{
			name: "X-01 P-01, all confidences at or above auto", stageConfigured: true,
			fast: func(t *testing.T) *classification.Classification { return fast(t) },
			want: false,
		},
		{
			name: "X-02 P-02, conf.action 0.80", stageConfigured: true,
			fast: func(t *testing.T) *classification.Classification { return fast(t, conf(0.95, 0.80, 0.95)) },
			want: true,
		},
		{
			name: "X-03 P-03, conf.action 0.65, only low_confidence", stageConfigured: true,
			fast: func(t *testing.T) *classification.Classification { return fast(t, conf(0.95, 0.65, 0.95)) },
			want: true,
		},
		// Covers: EC-20
		{
			name: "X-04 P-02 plus legal_threat", stageConfigured: true,
			fast: func(t *testing.T) *classification.Classification {
				return fast(t, conf(0.95, 0.80, 0.95), func(f *classification.Fields) { f.LegalThreat = true })
			},
			want: false,
		},
		{
			name: "X-05 P-02 plus explicit attachment", stageConfigured: true,
			fast: func(t *testing.T) *classification.Classification { return fast(t, conf(0.95, 0.80, 0.95)) },
			attachments: []policy.AttachmentFacts{
				facts(attachment.StateQuarantined, imageanalysis.AdultExplicit, fastImage)},
			want: false,
		},
		// Covers: EC-119
		{
			name: "X-06 P-02 with escalation.enabled = false", stageConfigured: true, escalationOff: true,
			fast: func(t *testing.T) *classification.Classification { return fast(t, conf(0.95, 0.80, 0.95)) },
			want: false,
		},
		// Covers: EC-139
		{
			name: "X-07 P-26 (0.88) on the default route", stageConfigured: true,
			fast: func(t *testing.T) *classification.Classification { return fast(t, conf(0.88, 0.88, 0.88)) },
			want: false,
		},
		// Covers: EC-139
		{
			name: "X-08 P-26 (0.88) on test.strict.classify", stageConfigured: true,
			fast: func(t *testing.T) *classification.Classification {
				return cls(t, strictText, resultmeta.TierFast, conf(0.88, 0.88, 0.88))
			},
			want: true,
		},
		{
			name: "X-09 P-02, stage ticket_escalate is not configured", stageConfigured: false,
			fast: func(t *testing.T) *classification.Classification { return fast(t, conf(0.95, 0.80, 0.95)) },
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.EscalationEnabled = !tc.escalationOff
			f := tc.fast(t)
			in := policy.Input{Fast: f, Attachments: tc.attachments}
			fastOnly := policy.Evaluate(in, cfg)
			require.Equal(t, tc.want, policy.ShouldEscalateClassification(fastOnly, *f, cfg, tc.stageConfigured))
		})
	}
}

func TestShouldEscalateClassification_RouteOfFastNotInPolicy(t *testing.T) {
	cfg := defaultConfig()
	f := cls(t, removedTxt, resultmeta.TierFast, conf(0.5, 0.5, 0.5))
	fastOnly := policy.Evaluate(policy.Input{Fast: f}, cfg)
	require.False(t, policy.ShouldEscalateClassification(fastOnly, *f, cfg, true))
}

// A route without automatics does not forbid escalation (02 section 4.1, last paragraph).
func TestShouldEscalateClassification_AutoDisabledRouteStillEscalates(t *testing.T) {
	cfg := defaultConfig()
	f := cls(t, noAutoText, resultmeta.TierFast, conf(0.95, 0.80, 0.95))
	fastOnly := policy.Evaluate(policy.Input{Fast: f}, cfg)
	require.True(t, policy.ShouldEscalateClassification(fastOnly, *f, cfg, true))
}

func TestShouldEscalateImage(t *testing.T) {
	cfg := defaultConfig()
	cases := []struct {
		name  string
		a     *imageanalysis.ImageAnalysis
		off   bool
		stage bool
		want  bool
	}{
		{name: "safe below the route threshold", a: analysis(t, fastImage, resultmeta.TierFast, imageanalysis.AdultSafe, 0.85), stage: true, want: true},
		{name: "safe at the route threshold", a: analysis(t, fastImage, resultmeta.TierFast, imageanalysis.AdultSafe, 0.90), stage: true},
		{name: "suggestive is not escalated", a: analysis(t, fastImage, resultmeta.TierFast, imageanalysis.AdultSuggestive, 0.1), stage: true},
		{name: "uncertain is not escalated", a: analysis(t, fastImage, resultmeta.TierFast, imageanalysis.AdultUncertain, 0.1), stage: true},
		{name: "escalation disabled", a: analysis(t, fastImage, resultmeta.TierFast, imageanalysis.AdultSafe, 0.85), off: true, stage: true},
		{name: "stage not configured", a: analysis(t, fastImage, resultmeta.TierFast, imageanalysis.AdultSafe, 0.85)},
		{name: "route not in policy", a: analysis(t, removedImg, resultmeta.TierFast, imageanalysis.AdultSafe, 0.1), stage: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			c.EscalationEnabled = !tc.off
			require.Equal(t, tc.want, policy.ShouldEscalateImage(*tc.a, c, tc.stage))
		})
	}
}
