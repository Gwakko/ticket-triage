package policy_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// Rules of 02 section 3 that no row of the section 8 table isolates. Expectations are the
// reason codes of the rule table.
func TestEvaluate_SingleRules(t *testing.T) {
	flag := func(mut func(*classification.Fields)) func(*testing.T) policy.Input {
		return func(t *testing.T) policy.Input { return policy.Input{Fast: fast(t, mut)} }
	}
	att := func(mut func(*policy.AttachmentFacts)) func(*testing.T) policy.Input {
		return func(t *testing.T) policy.Input {
			a := safe97()
			mut(&a)
			return policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{a}}
		}
	}
	cases := []struct {
		name    string
		in      func(t *testing.T) policy.Input
		outcome policy.Outcome
		reasons []policy.ReasonCode
	}{
		{"H-01 each failure code", func(*testing.T) policy.Input {
			return policy.Input{ClassifyFailure: failurePtr(policy.FailureTokenBudgetExceeded)}
		}, policy.OutcomeNeedsHuman, codes("token_budget_exceeded")},
		{"H-02 analysis failure", att(func(a *policy.AttachmentFacts) {
			a.FinalVerdict, a.AnalysisFailure = nil, failurePtr(policy.FailureLLMUnavailable)
			a.State = attachment.StateRestricted
		}), policy.OutcomeNeedsHuman, codes("image_analysis_failed")},
		{"H-02a refusal", att(func(a *policy.AttachmentFacts) {
			a.FinalVerdict, a.AnalysisFailure = nil, failurePtr(policy.FailureLLMRefusal)
			a.State = attachment.StateQuarantined
		}), policy.OutcomeNeedsHuman, codes("image_refused")},
		{"H-03 escalation failed", func(t *testing.T) policy.Input {
			return policy.Input{Fast: fast(t, conf(0.95, 0.80, 0.95)), EscalationFailed: true}
		}, policy.OutcomeNeedsHuman, codes("confidence_below_auto", "escalation_failed")},
		{"H-05 safety_risk", flag(func(f *classification.Fields) { f.SafetyRisk = true }),
			policy.OutcomeNeedsHuman, codes("safety_risk")},
		{"H-06 model flag", flag(func(f *classification.Fields) { f.PromptInjectionSuspected = true }),
			policy.OutcomeNeedsHuman, codes("prompt_injection_suspected")},
		{"H-06 text instructions on an image", att(func(a *policy.AttachmentFacts) { a.TextInstructions = true }),
			policy.OutcomeNeedsHuman, codes("prompt_injection_suspected")},
		{"H-10 not fired for a safe verdict", att(func(a *policy.AttachmentFacts) { a.MinorPossible = true }),
			policy.OutcomeAutoHandle, nil},
		{"H-12 violence", att(func(a *policy.AttachmentFacts) {
			a.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagViolence}
		}), policy.OutcomeNeedsHuman, codes("image_sensitive_content")},
		{"H-12 weapon", att(func(a *policy.AttachmentFacts) {
			a.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagWeapon}
		}), policy.OutcomeNeedsHuman, codes("image_sensitive_content")},
		{"H-12 self_harm", att(func(a *policy.AttachmentFacts) {
			a.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagSelfHarm}
		}), policy.OutcomeNeedsHuman, codes("image_sensitive_content")},
		{"H-13 identity_document", att(func(a *policy.AttachmentFacts) {
			a.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagIdentityDocument}
		}), policy.OutcomeNeedsHuman, codes("image_contains_pii")},
		{"H-13 payment_card", att(func(a *policy.AttachmentFacts) {
			a.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagPaymentCard}
		}), policy.OutcomeNeedsHuman, codes("image_contains_pii")},
		{"H-25 language und", flag(func(f *classification.Fields) { f.PrimaryLanguage = classification.Und }),
			policy.OutcomeNeedsHuman, codes("language_undetermined")},
		{"A-03 importance high", flag(func(f *classification.Fields) { f.Importance = classification.ImportanceHigh }),
			policy.OutcomeNeedsApproval, codes("importance_high")},
		{"A-04 urgency high", flag(func(f *classification.Fields) { f.Urgency = classification.UrgencyHigh }),
			policy.OutcomeNeedsApproval, codes("urgency_high")},
		{"A-05 billing is not auto", flag(func(f *classification.Fields) {
			f.Category, f.TemplateID = classification.CategoryBilling, tmpl(classification.TemplateRefundPolicy)
		}), policy.OutcomeNeedsApproval, codes("category_not_auto")},
		{"A-06 category and importance confidence", flag(conf(0.84, 0.95, 0.79)),
			policy.OutcomeNeedsApproval, codes("confidence_below_auto")},
		{"A-08 mixed language", flag(func(f *classification.Fields) { f.MixedLanguage = true }),
			policy.OutcomeNeedsApproval, codes("mixed_language")},
	}
	cfg := defaultConfig()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := policy.Evaluate(tc.in(t), cfg)
			require.Equal(t, tc.outcome, got.Outcome)
			require.ElementsMatch(t, tc.reasons, got.Reasons)
		})
	}
}

// Covers: EC-17
func TestEvaluate_MixedLanguage(t *testing.T) {
	got := policy.Evaluate(policy.Input{Fast: fast(t, func(f *classification.Fields) {
		f.PrimaryLanguage, f.MixedLanguage = "uk", true
	})}, defaultConfig())
	require.Equal(t, policy.OutcomeNeedsApproval, got.Outcome)
	require.Equal(t, codes(policy.ReasonMixedLanguage), got.Reasons)
}

// Covers: EC-19
func TestEvaluate_LanguageUndetermined(t *testing.T) {
	got := policy.Evaluate(policy.Input{Fast: fast(t, func(f *classification.Fields) {
		f.PrimaryLanguage = classification.Und
	})}, defaultConfig())
	require.Equal(t, policy.OutcomeNeedsHuman, got.Outcome)
	require.Contains(t, got.Reasons, policy.ReasonLanguageUndetermined)
}

// Covers: EC-118
func TestEvaluate_ConfidenceExactlyOnThreshold(t *testing.T) {
	got := policy.Evaluate(policy.Input{Fast: fast(t, conf(0.85, 0.85, 0.80))}, defaultConfig())
	require.Equal(t, policy.OutcomeAutoHandle, got.Outcome)
	require.Empty(t, got.Reasons)
	require.Nil(t, got.Priority)
}

// Covers: EC-119
func TestEvaluate_EscalationDisabled(t *testing.T) {
	cfg := defaultConfig()
	cfg.EscalationEnabled = false
	f := fast(t, conf(0.95, 0.80, 0.95))
	d := policy.Evaluate(policy.Input{Fast: f}, cfg)
	require.False(t, policy.ShouldEscalateClassification(d, *f, cfg, true))
	require.Equal(t, policy.OutcomeNeedsApproval, d.Outcome)
	require.Equal(t, codes(policy.ReasonConfidenceBelowAuto), d.Reasons)
}

func TestEvaluate_EffectiveClassification(t *testing.T) {
	cfg := defaultConfig()
	t.Run("labels from strong, importance and urgency as maximum, flags as OR", func(t *testing.T) {
		f := fast(t, func(f *classification.Fields) {
			f.Importance, f.Urgency, f.Sarcasm = classification.ImportanceHigh, classification.UrgencyLow, true
			f.Confidence.Action = 0.1
		})
		s := strong(t, func(f *classification.Fields) {
			f.Importance, f.Urgency = classification.ImportanceLow, classification.UrgencyHigh
			f.Sentiment = classification.SentimentMixed
		})
		d := policy.Evaluate(policy.Input{Fast: f, Strong: s}, cfg)
		// The weak fast confidence is not used: the confidences of the strong result decide.
		require.Equal(t, policy.OutcomeNeedsApproval, d.Outcome)
		require.Equal(t, codes(policy.ReasonImportanceHigh, policy.ReasonSarcasm, policy.ReasonUrgencyHigh), d.Reasons)
		require.NotNil(t, d.EffectiveTier)
		require.Equal(t, resultmeta.TierStrong, *d.EffectiveTier)
		require.NotNil(t, d.ThresholdRoute)
		require.Equal(t, strongText, *d.ThresholdRoute)
	})
	t.Run("sanitized fields from fast count", func(t *testing.T) {
		f := fast(t, func(f *classification.Fields) { f.SanitizedFields = []string{classification.FieldTemplateID} })
		d := policy.Evaluate(policy.Input{Fast: f, Strong: strong(t)}, cfg)
		require.Equal(t, codes(policy.ReasonOutputSanitized), d.Reasons)
	})
	t.Run("thresholds of the strong route apply to the strong result", func(t *testing.T) {
		s := cls(t, strictText, resultmeta.TierStrong, conf(0.88, 0.88, 0.88))
		d := policy.Evaluate(policy.Input{Fast: fast(t), Strong: s}, cfg)
		require.Equal(t, codes(policy.ReasonConfidenceBelowAuto), d.Reasons)
		require.Equal(t, strictText, *d.ThresholdRoute)
	})
	t.Run("unknown strong route", func(t *testing.T) {
		s := cls(t, removedTxt, resultmeta.TierStrong)
		d := policy.Evaluate(policy.Input{Fast: fast(t), Strong: s}, cfg)
		require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
		require.Equal(t, codes(policy.ReasonRouteUnknown), d.Reasons)
	})
	t.Run("route of the wrong kind counts as unknown", func(t *testing.T) {
		f := cls(t, fastImage, resultmeta.TierFast)
		d := policy.Evaluate(policy.Input{Fast: f}, cfg)
		require.Equal(t, codes(policy.ReasonRouteUnknown), d.Reasons)
	})
}

func TestEvaluate_DecisionFields(t *testing.T) {
	cfg := defaultConfig()
	cfg.PolicySHA256 = [32]byte{1, 2, 3}
	t.Run("auto_handle", func(t *testing.T) {
		d := policy.Evaluate(policy.Input{Fast: fast(t)}, cfg)
		require.Equal(t, "p1", d.PolicyVersion)
		require.Equal(t, cfg.PolicySHA256, d.PolicySHA256)
		require.Equal(t, classification.ActionReplyTemplate, d.Action)
		require.Equal(t, classification.TemplateOrderStatus, *d.TemplateID)
		require.Equal(t, resultmeta.TierFast, *d.EffectiveTier)
		require.Equal(t, fastText, *d.ThresholdRoute)
		require.Equal(t, []string{"r1"}, d.RoutingVersions)
	})
	t.Run("no classification", func(t *testing.T) {
		d := policy.Evaluate(policy.Input{ClassifyFailure: failurePtr(policy.FailureLLMUnavailable)}, cfg)
		require.Equal(t, classification.ActionNone, d.Action)
		require.Nil(t, d.TemplateID)
		require.Nil(t, d.EffectiveTier)
		require.Nil(t, d.ThresholdRoute)
		require.Empty(t, d.RoutingVersions)
	})
	t.Run("missing classification without a failure goes to a human", func(t *testing.T) {
		d := policy.Evaluate(policy.Input{}, cfg)
		require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
		require.Equal(t, codes("processing_failed"), d.Reasons)
	})
	t.Run("routing versions of image levels", func(t *testing.T) {
		a := safe97()
		a.RoutingVersions = []string{"r2", "r1"}
		s := cls(t, strongText, resultmeta.TierStrong)
		s.Meta.RoutingVersion = "r3"
		d := policy.Evaluate(policy.Input{Fast: fast(t), Strong: s, Attachments: []policy.AttachmentFacts{a}}, cfg)
		require.Equal(t, []string{"r1", "r2", "r3"}, d.RoutingVersions)
	})
	t.Run("reasons of hard and approval rules together", func(t *testing.T) {
		f := fast(t, func(f *classification.Fields) { f.Sarcasm = true })
		d := policy.Evaluate(policy.Input{Fast: f, TextTruncated: true}, cfg)
		require.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
		require.Equal(t, codes(policy.ReasonSarcasm, policy.ReasonTextTruncated), d.Reasons)
	})
}

// The result does not depend on the order of the attachments.
func TestEvaluate_AttachmentOrderDoesNotMatter(t *testing.T) {
	cfg := defaultConfig()
	minor := facts(attachment.StateQuarantined, imageanalysis.AdultSuggestive, fastImage)
	minor.MinorPossible = true
	animated := safe97()
	animated.State, animated.Animated = attachment.StateRestricted, true
	cards := []policy.AttachmentFacts{
		safe97(),
		facts(attachment.StateRestricted, imageanalysis.AdultUncertain, strongImg),
		minor,
		animated,
		{State: attachment.StateRejected},
		{State: attachment.StateRestricted, AnalysisFailure: failurePtr(policy.FailureLLMRefusal)},
	}
	in := policy.Input{Fast: fast(t, conf(0.95, 0.80, 0.95))}
	in.Attachments = slices.Clone(cards)
	want := policy.Evaluate(in, cfg)
	require.Equal(t, policy.OutcomeNeedsHuman, want.Outcome)

	permute(len(cards), func(order []int) {
		in.Attachments = make([]policy.AttachmentFacts, 0, len(cards))
		for _, i := range order {
			in.Attachments = append(in.Attachments, cards[i])
		}
		require.Equal(t, want, policy.Evaluate(in, cfg), "order %v", order)
	})
}

func TestEvaluate_Deterministic(t *testing.T) {
	cfg := defaultConfig()
	in := policy.Input{Fast: fast(t, conf(0.95, 0.80, 0.95)), Attachments: []policy.AttachmentFacts{safe97()}}
	want := policy.Evaluate(in, cfg)
	for range 20 {
		require.Equal(t, want, policy.Evaluate(in, cfg))
	}
}

func TestEvaluate_DoesNotChangeInput(t *testing.T) {
	cfg := defaultConfig()
	a := safe97()
	a.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagWeapon, imageanalysis.FlagViolence}
	in := policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{a}}
	policy.Evaluate(in, cfg)
	require.Equal(t, []imageanalysis.SensitiveFlag{imageanalysis.FlagWeapon, imageanalysis.FlagViolence}, in.Attachments[0].SensitiveFlags)
}

// permute calls f with every permutation of 0..n-1 (Heap's algorithm).
func permute(n int, f func([]int)) {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	var rec func(k int)
	rec = func(k int) {
		if k == 1 {
			f(slices.Clone(idx))
			return
		}
		rec(k - 1)
		for i := 0; i < k-1; i++ {
			if k%2 == 0 {
				idx[i], idx[k-1] = idx[k-1], idx[i]
			} else {
				idx[0], idx[k-1] = idx[k-1], idx[0]
			}
			rec(k - 1)
		}
	}
	rec(n)
}
