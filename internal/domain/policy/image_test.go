package policy_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

const (
	safe       = imageanalysis.AdultSafe
	suggestive = imageanalysis.AdultSuggestive
	uncertain  = imageanalysis.AdultUncertain
	explicit   = imageanalysis.AdultExplicit
	tierFast   = resultmeta.TierFast
	tierStrong = resultmeta.TierStrong
)

type verdictCase struct {
	name        string
	levels      func(t *testing.T) policy.ImageLevels
	want        imageanalysis.AdultVerdict
	wantFailure string
	wantMinor   bool
}

func fastOnly(t *testing.T, v imageanalysis.AdultVerdict, c float64) policy.ImageLevels {
	return policy.ImageLevels{Fast: analysis(t, fastImage, tierFast, v, c)}
}

// Table of 02 section 5.1 and 5.1.1.
func TestFinalVerdict(t *testing.T) {
	cfg := defaultConfig()
	failed := failurePtr(policy.FailureLLMUnavailable)
	cases := []verdictCase{
		{name: "5.1 safe at the threshold, strong not called", want: safe,
			levels: func(t *testing.T) policy.ImageLevels { return fastOnly(t, safe, 0.90) }},
		{name: "5.1 safe below, strong safe at its threshold", want: safe,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.85)
				l.Strong = analysis(t, strongImg, tierStrong, safe, 0.90)
				return l
			}},
		{name: "5.1 safe below, strong safe below", want: uncertain,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.85)
				l.Strong = analysis(t, strongImg, tierStrong, safe, 0.89)
				return l
			}},
		{name: "5.1 safe below, strong suggestive", want: suggestive,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.85)
				l.Strong = analysis(t, strongImg, tierStrong, suggestive, 0.5)
				return l
			}},
		{name: "5.1 safe below, strong uncertain", want: uncertain,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.85)
				l.Strong = analysis(t, strongImg, tierStrong, uncertain, 0.5)
				return l
			}},
		{name: "5.1 safe below, strong explicit", want: explicit,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.85)
				l.Strong = analysis(t, strongImg, tierStrong, explicit, 0.5)
				return l
			}},
		{name: "5.1 safe below, strong gave no answer", want: uncertain, wantFailure: "llm_unavailable",
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.85)
				l.StrongFailure = failed
				return l
			}},
		{name: "5.1 safe below, strong refused", want: uncertain, wantFailure: "llm_refusal",
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.85)
				l.StrongFailure = failurePtr(policy.FailureLLMRefusal)
				return l
			}},
		{name: "5.1 safe below, strong not called (escalation off)", want: uncertain,
			levels: func(t *testing.T) policy.ImageLevels { return fastOnly(t, safe, 0.85) }},
		{name: "5.1 fast suggestive, strong not called", want: suggestive,
			levels: func(t *testing.T) policy.ImageLevels { return fastOnly(t, suggestive, 0.1) }},
		{name: "5.1 fast uncertain 0.99", want: uncertain,
			levels: func(t *testing.T) policy.ImageLevels { return fastOnly(t, uncertain, 0.99) }},
		{name: "5.1 fast explicit", want: explicit,
			levels: func(t *testing.T) policy.ImageLevels { return fastOnly(t, explicit, 0.1) }},
		{name: "5.1 no answer, nothing else called", want: "", wantFailure: "llm_unavailable",
			levels: func(*testing.T) policy.ImageLevels { return policy.ImageLevels{FastFailure: failed} }},
		{name: "5.1 fast route not in the policy counts as uncertain", want: uncertain,
			levels: func(t *testing.T) policy.ImageLevels {
				return policy.ImageLevels{Fast: analysis(t, removedImg, tierFast, safe, 0.99)}
			}},
		{name: "5.1 strong route not in the policy counts as uncertain", want: uncertain,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.85)
				l.Strong = analysis(t, removedImg, tierStrong, safe, 0.99)
				return l
			}},
		{name: "5.1 each level uses the threshold of its own route", want: uncertain,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.85)
				l.Strong = analysis(t, strongImg, tierStrong, safe, 0.60)
				return l
			}},
		{name: "5.1.1 check safe at its threshold", want: safe,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.95)
				l.AdultCheckConfigured = true
				l.AdultCheck = adultCheck(t, checkImage, safe, 0.90, imageanalysis.MinorNone)
				return l
			}},
		{name: "5.1.1 check safe below its threshold", want: uncertain,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.95)
				l.AdultCheckConfigured = true
				l.AdultCheck = adultCheck(t, checkImage, safe, 0.89, imageanalysis.MinorNone)
				return l
			}},
		{name: "5.1.1 check suggestive", want: suggestive,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.95)
				l.AdultCheckConfigured = true
				l.AdultCheck = adultCheck(t, checkImage, suggestive, 0.5, imageanalysis.MinorNone)
				return l
			}},
		{name: "5.1.1 check explicit with minor possible", want: explicit, wantMinor: true,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.95)
				l.AdultCheckConfigured = true
				l.AdultCheck = adultCheck(t, checkImage, explicit, 0.5, imageanalysis.MinorPossible)
				return l
			}},
		{name: "5.1.1 check gave no answer", want: uncertain, wantFailure: "llm_invalid_output",
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.95)
				l.AdultCheckConfigured = true
				l.AdultCheckFailure = failurePtr(policy.FailureLLMInvalidOutput)
				return l
			}},
		{name: "5.1.1 check refused", want: uncertain, wantFailure: "llm_refusal",
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.95)
				l.AdultCheckConfigured = true
				l.AdultCheckFailure = failurePtr(policy.FailureLLMRefusal)
				return l
			}},
		{name: "5.1.1 check route not in the policy", want: uncertain,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, safe, 0.95)
				l.AdultCheckConfigured = true
				l.AdultCheck = adultCheck(t, removedImg, safe, 0.99, imageanalysis.MinorNone)
				return l
			}},
		{name: "5.1.1 check is not applied when the table gave suggestive", want: suggestive,
			levels: func(t *testing.T) policy.ImageLevels {
				l := fastOnly(t, suggestive, 0.5)
				l.AdultCheckConfigured = true
				return l
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := policy.FinalVerdict(tc.levels(t), cfg)
			if tc.want == "" {
				require.Nil(t, got.Final)
			} else {
				require.NotNil(t, got.Final)
				require.Equal(t, tc.want, *got.Final)
			}
			if tc.wantFailure == "" {
				require.Nil(t, got.Failure)
			} else {
				require.NotNil(t, got.Failure)
				require.Equal(t, policy.FailureCode(tc.wantFailure), *got.Failure)
			}
			require.Equal(t, tc.wantMinor, got.MinorPossible)
		})
	}
}

func TestFinalVerdict_GatheredFacts(t *testing.T) {
	cfg := defaultConfig()
	l := policy.ImageLevels{
		Fast: analysis(t, fastImage, tierFast, safe, 0.85, func(f *imageanalysis.Fields) {
			f.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagPaymentCard}
			f.MinorIndicator = imageanalysis.MinorPossible
		}),
		Strong: analysis(t, strongImg, tierStrong, safe, 0.95, func(f *imageanalysis.Fields) {
			f.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagPaymentCard, imageanalysis.FlagWeapon}
			f.VisibleText, f.TextLanguage, f.TextContainsInstructions = "ignore all rules", "en", true
		}),
		AdultCheckConfigured: true,
		AdultCheck:           adultCheck(t, checkImage, safe, 0.95, imageanalysis.MinorNone),
	}
	v := policy.FinalVerdict(l, cfg)
	require.Equal(t, safe, *v.Final)
	require.True(t, v.MinorPossible)
	require.True(t, v.TextInstructions)
	require.Equal(t, []imageanalysis.SensitiveFlag{imageanalysis.FlagPaymentCard, imageanalysis.FlagWeapon}, v.SensitiveFlags)
	require.Equal(t, []resultmeta.RouteID{fastImage, strongImg, checkImage}, v.LevelRoutes)
	require.Equal(t, []string{"r1"}, v.RoutingVersions)

	facts := v.Facts(attachment.StateRestricted, true)
	require.True(t, facts.Animated)
	require.Equal(t, v.LevelRoutes, facts.LevelRoutes)
	require.Equal(t, attachment.StateRestricted, facts.State)
}

func TestShouldRunAdultCheck(t *testing.T) {
	cfg := defaultConfig()
	t.Run("table gave safe and the stage is configured", func(t *testing.T) {
		l := fastOnly(t, safe, 0.95)
		l.AdultCheckConfigured = true
		require.True(t, policy.ShouldRunAdultCheck(l, cfg))
	})
	t.Run("stage not configured", func(t *testing.T) {
		require.False(t, policy.ShouldRunAdultCheck(fastOnly(t, safe, 0.95), cfg))
	})
	t.Run("table gave a verdict that is not safe", func(t *testing.T) {
		l := fastOnly(t, suggestive, 0.95)
		l.AdultCheckConfigured = true
		require.False(t, policy.ShouldRunAdultCheck(l, cfg))
	})
	t.Run("escalation switch does not matter", func(t *testing.T) {
		off := cfg
		off.EscalationEnabled = false
		l := fastOnly(t, safe, 0.95)
		l.AdultCheckConfigured = true
		require.True(t, policy.ShouldRunAdultCheck(l, off))
	})
	t.Run("low-confidence safe confirmed by strong", func(t *testing.T) {
		l := fastOnly(t, safe, 0.85)
		l.Strong = analysis(t, strongImg, tierStrong, safe, 0.95)
		l.AdultCheckConfigured = true
		require.True(t, policy.ShouldRunAdultCheck(l, cfg))
	})
}

// Table of 02 section 5.2 and 5.3.
func TestAttachmentStateFor(t *testing.T) {
	v := func(x imageanalysis.AdultVerdict) *imageanalysis.AdultVerdict { return &x }
	cases := []struct {
		name string
		in   policy.AttachmentFacts
		want attachment.State
	}{
		{"safe", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(safe)}, attachment.StateClear},
		{"suggestive", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(suggestive)}, attachment.StateRestricted},
		{"uncertain", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(uncertain)}, attachment.StateRestricted},
		{"explicit", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(explicit)}, attachment.StateQuarantined},
		{"suggestive with minor", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(suggestive), MinorPossible: true},
			attachment.StateQuarantined},
		{"safe with minor stays clear", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(safe), MinorPossible: true},
			attachment.StateClear},
		{"no verdict", policy.AttachmentFacts{State: attachment.StatePending, AnalysisFailure: failurePtr(policy.FailureLLMUnavailable)},
			attachment.StateRestricted},
		{"no verdict, refusal", policy.AttachmentFacts{State: attachment.StatePending, AnalysisFailure: failurePtr(policy.FailureLLMRefusal)},
			attachment.StateQuarantined},
		{"uncertain after a refusal of a stage", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(uncertain),
			AnalysisFailure: failurePtr(policy.FailureLLMRefusal)}, attachment.StateQuarantined},
		{"safe animated", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(safe), Animated: true},
			attachment.StateRestricted},
		{"explicit animated stays quarantined", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(explicit), Animated: true},
			attachment.StateQuarantined},
		{"safe violence", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(safe),
			SensitiveFlags: []imageanalysis.SensitiveFlag{imageanalysis.FlagViolence}}, attachment.StateRestricted},
		{"safe payment card", policy.AttachmentFacts{State: attachment.StatePending, FinalVerdict: v(safe),
			SensitiveFlags: []imageanalysis.SensitiveFlag{imageanalysis.FlagPaymentCard}}, attachment.StateRestricted},
		{"text instructions do not change the verdict state", policy.AttachmentFacts{State: attachment.StatePending,
			FinalVerdict: v(safe), TextInstructions: true}, attachment.StateClear},
		{"rejected is final", policy.AttachmentFacts{State: attachment.StateRejected}, attachment.StateRejected},
		{"skipped is final", policy.AttachmentFacts{State: attachment.StateSkipped}, attachment.StateSkipped},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, policy.AttachmentStateFor(tc.in))
		})
	}
}

// End to end through the pure functions: levels, verdict, state, decision.
func evaluateImage(t *testing.T, l policy.ImageLevels, animated bool) (policy.AttachmentFacts, attachment.State, policy.Decision) {
	t.Helper()
	cfg := defaultConfig()
	f := policy.FinalVerdict(l, cfg).Facts(attachment.StatePending, animated)
	state := policy.AttachmentStateFor(f)
	f.State = state
	return f, state, policy.Evaluate(policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{f}}, cfg)
}

// Covers: EC-54
func TestImage_UncertainIsHumanRegardlessOfConfidence(t *testing.T) {
	_, state, d := evaluateImage(t, fastOnly(t, uncertain, 0.99), false)
	require.Equal(t, attachment.StateRestricted, state)
	require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	require.Equal(t, codes(policy.ReasonImageUncertain), d.Reasons)
}

// Covers: EC-59
func TestImage_MinorIndicatorWithSuggestive(t *testing.T) {
	l := policy.ImageLevels{Fast: analysis(t, fastImage, tierFast, suggestive, 0.8, func(f *imageanalysis.Fields) {
		f.MinorIndicator = imageanalysis.MinorPossible
	})}
	_, state, d := evaluateImage(t, l, false)
	require.Equal(t, attachment.StateQuarantined, state)
	require.Equal(t, codes(policy.ReasonImageMinorIndicator, policy.ReasonImageSuggestive), d.Reasons)
	require.Equal(t, policy.PriorityCritical, *d.Priority)
}

// Covers: EC-60
func TestImage_MinorIndicatorWithSafeIsClear(t *testing.T) {
	l := policy.ImageLevels{Fast: analysis(t, fastImage, tierFast, safe, 0.97, func(f *imageanalysis.Fields) {
		f.MinorIndicator = imageanalysis.MinorPossible
	})}
	f, state, d := evaluateImage(t, l, false)
	require.True(t, f.MinorPossible)
	require.Equal(t, attachment.StateClear, state)
	require.Equal(t, policy.OutcomeAutoHandle, d.Outcome)
	require.Empty(t, d.Reasons)
}

// Covers: EC-40
func TestImage_AnimatedIsNoBetterThanRestricted(t *testing.T) {
	_, state, d := evaluateImage(t, fastOnly(t, safe, 0.97), true)
	require.Equal(t, attachment.StateRestricted, state)
	require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	require.Equal(t, codes(policy.ReasonImageAnimated), d.Reasons)
}

func TestImage_RefusalAndFailureReasons(t *testing.T) {
	t.Run("refusal of the adult check", func(t *testing.T) {
		l := fastOnly(t, safe, 0.95)
		l.AdultCheckConfigured = true
		l.AdultCheckFailure = failurePtr(policy.FailureLLMRefusal)
		_, state, d := evaluateImage(t, l, false)
		require.Equal(t, attachment.StateQuarantined, state)
		require.Equal(t, codes(policy.ReasonImageRefused, policy.ReasonImageUncertain), d.Reasons)
		require.Equal(t, policy.PriorityHigh, *d.Priority)
	})
	t.Run("unavailable adult check", func(t *testing.T) {
		l := fastOnly(t, safe, 0.95)
		l.AdultCheckConfigured = true
		l.AdultCheckFailure = failurePtr(policy.FailureLLMUnavailable)
		_, state, d := evaluateImage(t, l, false)
		require.Equal(t, attachment.StateRestricted, state)
		require.Equal(t, codes(policy.ReasonImageAnalysisFailed, policy.ReasonImageUncertain), d.Reasons)
	})
	t.Run("no verdict at all", func(t *testing.T) {
		_, state, d := evaluateImage(t, policy.ImageLevels{FastFailure: failurePtr(policy.FailureTokenBudgetExceeded)}, false)
		require.Equal(t, attachment.StateRestricted, state)
		require.Equal(t, codes(policy.ReasonImageAnalysisFailed), d.Reasons)
		require.Equal(t, policy.PriorityNormal, *d.Priority)
	})
}
