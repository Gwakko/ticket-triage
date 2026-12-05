package policy

import (
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
)

var (
	criticalReasons = []ReasonCode{
		ReasonImageExplicit, ReasonImageMinorIndicator, ReasonSafetyRisk, ReasonLegalThreat,
	}
	highReasons = []ReasonCode{
		ReasonImportanceCritical, ReasonImportanceHigh, ReasonClaim, ReasonUrgencyHigh, ReasonImageUncertain,
		ReasonImageSuggestive, ReasonImageRefused, ReasonImageSensitiveContent, ReasonPromptInjectionSuspected,
		ReasonRepeatSubmission,
	}
	lowReasons = []ReasonCode{
		ReasonCategoryNotAuto, ReasonConfidenceBelowAuto, ReasonActionRequiresApproval, ReasonSarcasm,
		ReasonLanguageNotAuto, ReasonMixedLanguage,
	}
)

// PriorityFor computes the review priority of 02 section 7 from the reasons (first matching row
// from the top). It returns nil for auto_handle. category is the category of the effective
// classification, nil when there is none.
func PriorityFor(outcome Outcome, category *classification.Category, reasons []ReasonCode) *Priority {
	if outcome == OutcomeAutoHandle {
		return nil
	}
	p := PriorityNormal
	switch {
	case anyOf(reasons, criticalReasons):
		p = PriorityCritical
	case anyOf(reasons, highReasons):
		p = PriorityHigh
	case outcome == OutcomeNeedsApproval && category != nil &&
		(*category == classification.CategoryFeedback || *category == classification.CategorySpam) &&
		allOf(reasons, lowReasons):
		p = PriorityLow
	}
	return &p
}

func anyOf(reasons, set []ReasonCode) bool {
	return slices.ContainsFunc(reasons, func(r ReasonCode) bool { return slices.Contains(set, r) })
}

func allOf(reasons, set []ReasonCode) bool {
	return len(reasons) > 0 && !slices.ContainsFunc(reasons, func(r ReasonCode) bool { return !slices.Contains(set, r) })
}
