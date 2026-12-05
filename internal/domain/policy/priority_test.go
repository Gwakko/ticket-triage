package policy_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
)

// Table of 02 section 7, first matching row from the top.
func TestPriorityFor(t *testing.T) {
	feedback, delivery := classification.CategoryFeedback, classification.CategoryDelivery
	cases := []struct {
		name    string
		outcome policy.Outcome
		cat     *classification.Category
		reasons []policy.ReasonCode
		want    string
	}{
		{"auto_handle has no priority", policy.OutcomeAutoHandle, &delivery, nil, ""},
		{"critical explicit", policy.OutcomeNeedsHuman, &delivery, codes("image_explicit"), "critical"},
		{"critical minor", policy.OutcomeNeedsHuman, &delivery, codes("image_minor_indicator"), "critical"},
		{"critical safety", policy.OutcomeNeedsHuman, &delivery, codes("safety_risk"), "critical"},
		{"critical wins over high", policy.OutcomeNeedsHuman, &delivery, codes("claim", "legal_threat"), "critical"},
		{"high importance_critical", policy.OutcomeNeedsHuman, &delivery, codes("importance_critical"), "high"},
		{"high importance_high", policy.OutcomeNeedsApproval, &delivery, codes("importance_high"), "high"},
		{"high claim", policy.OutcomeNeedsApproval, &delivery, codes("claim"), "high"},
		{"high urgency_high", policy.OutcomeNeedsApproval, &delivery, codes("urgency_high"), "high"},
		{"high image_uncertain", policy.OutcomeNeedsHuman, &delivery, codes("image_uncertain"), "high"},
		{"high image_suggestive", policy.OutcomeNeedsHuman, &delivery, codes("image_suggestive"), "high"},
		{"high image_refused", policy.OutcomeNeedsHuman, &delivery, codes("image_refused"), "high"},
		{"high image_sensitive_content", policy.OutcomeNeedsHuman, &delivery, codes("image_sensitive_content"), "high"},
		{"high prompt_injection_suspected", policy.OutcomeNeedsHuman, &delivery, codes("prompt_injection_suspected"), "high"},
		{"high repeat_submission", policy.OutcomeNeedsHuman, &delivery, codes("repeat_submission"), "high"},
		{"low feedback with only low reasons", policy.OutcomeNeedsApproval, &feedback,
			codes("category_not_auto", "confidence_below_auto", "sarcasm", "language_not_auto", "mixed_language"), "low"},
		{"low needs needs_approval", policy.OutcomeNeedsHuman, &feedback, codes("sarcasm"), "normal"},
		{"not low for another category", policy.OutcomeNeedsApproval, &delivery, codes("sarcasm"), "normal"},
		{"not low with a foreign reason", policy.OutcomeNeedsApproval, &feedback, codes("sarcasm", "route_auto_disabled"), "normal"},
		{"normal for the rest", policy.OutcomeNeedsHuman, nil, codes("llm_unavailable"), "normal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := policy.PriorityFor(tc.outcome, tc.cat, tc.reasons)
			if tc.want == "" {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, policy.Priority(tc.want), *got)
		})
	}
}
