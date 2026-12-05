// Package policy holds the decision policy of 02_decision_policy.md as pure functions: it has no
// input and output, no clock and no randomness. Thresholds are never written in code; they come
// from Config, per route (02 section 6.1). The package does not look at provider or model names:
// the only link to routing is the route id of a result.
package policy

import (
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// Outcome is the result class of a decision, ordered by strictness.
type Outcome string

// Outcome values.
const (
	OutcomeAutoHandle    Outcome = "auto_handle"
	OutcomeNeedsApproval Outcome = "needs_approval"
	OutcomeNeedsHuman    Outcome = "needs_human"
)

var outcomes = []Outcome{OutcomeAutoHandle, OutcomeNeedsApproval, OutcomeNeedsHuman}

// Valid reports whether o is a known outcome.
func (o Outcome) Valid() bool { return slices.Contains(outcomes, o) }

// Rank returns the position in the strictness order (auto_handle = 1 ... needs_human = 3).
func (o Outcome) Rank() int { return slices.Index(outcomes, o) + 1 }

// Priority is the review priority (01 section 1, review.Priority). The review package does not
// exist yet; policy owns the type until it does.
type Priority string

// Priority values.
const (
	PriorityCritical Priority = "critical"
	PriorityHigh     Priority = "high"
	PriorityNormal   Priority = "normal"
	PriorityLow      Priority = "low"
)

var priorities = []Priority{PriorityLow, PriorityNormal, PriorityHigh, PriorityCritical}

// Valid reports whether p is a known priority.
func (p Priority) Valid() bool { return slices.Contains(priorities, p) }

// Rank returns 4 for critical, 3 for high, 2 for normal and 1 for low.
func (p Priority) Rank() int { return slices.Index(priorities, p) + 1 }

// FailureCode explains why a classification or an image analysis was not obtained (02 section 1).
type FailureCode string

// FailureCode values.
const (
	FailureLLMUnavailable      FailureCode = "llm_unavailable"
	FailureLLMRequestRejected  FailureCode = "llm_request_rejected"
	FailureLLMInvalidOutput    FailureCode = "llm_invalid_output"
	FailureLLMRefusal          FailureCode = "llm_refusal"
	FailureTokenBudgetExceeded FailureCode = "token_budget_exceeded"
	FailureProcessingTimeout   FailureCode = "processing_timeout"
	FailureProcessingFailed    FailureCode = "processing_failed"
)

var failureCodes = []FailureCode{
	FailureLLMUnavailable, FailureLLMRequestRejected, FailureLLMInvalidOutput, FailureLLMRefusal,
	FailureTokenBudgetExceeded, FailureProcessingTimeout, FailureProcessingFailed,
}

// Valid reports whether c is a known failure code.
func (c FailureCode) Valid() bool { return slices.Contains(failureCodes, c) }

// ReasonCode is a code of a fired rule (02 section 3).
type ReasonCode string

// Reason codes of the hard rules H (02 section 3.1). H-01 uses the FailureCode value as its code.
const (
	ReasonImageAnalysisFailed      ReasonCode = "image_analysis_failed"
	ReasonImageRefused             ReasonCode = "image_refused"
	ReasonEscalationFailed         ReasonCode = "escalation_failed"
	ReasonLegalThreat              ReasonCode = "legal_threat"
	ReasonSafetyRisk               ReasonCode = "safety_risk"
	ReasonPromptInjectionSuspected ReasonCode = "prompt_injection_suspected"
	ReasonImageExplicit            ReasonCode = "image_explicit"
	ReasonImageUncertain           ReasonCode = "image_uncertain"
	ReasonImageSuggestive          ReasonCode = "image_suggestive"
	ReasonImageMinorIndicator      ReasonCode = "image_minor_indicator"
	ReasonImageAnimated            ReasonCode = "image_animated"
	ReasonImageSensitiveContent    ReasonCode = "image_sensitive_content"
	ReasonImageContainsPII         ReasonCode = "image_contains_pii"
	ReasonOutputSanitized          ReasonCode = "output_sanitized"
	ReasonAttachmentUnprocessable  ReasonCode = "attachment_unprocessable"
	ReasonImageTextInconsistent    ReasonCode = "image_text_inconsistent"
	ReasonModelDisagreement        ReasonCode = "model_disagreement"
	ReasonImportanceCritical       ReasonCode = "importance_critical"
	ReasonTextTruncated            ReasonCode = "text_truncated"
	ReasonNoText                   ReasonCode = "no_text"
	ReasonRepeatSubmission         ReasonCode = "repeat_submission"
	ReasonActionRequiresHuman      ReasonCode = "action_requires_human"
	ReasonCategoryRequiresHuman    ReasonCode = "category_requires_human"
	ReasonLowConfidence            ReasonCode = "low_confidence"
	ReasonLanguageUndetermined     ReasonCode = "language_undetermined"
	ReasonRouteUnknown             ReasonCode = "route_unknown"
)

// Reason codes of the approval rules A (02 section 3.2).
const (
	ReasonActionRequiresApproval   ReasonCode = "action_requires_approval"
	ReasonClaim                    ReasonCode = "claim"
	ReasonImportanceHigh           ReasonCode = "importance_high"
	ReasonUrgencyHigh              ReasonCode = "urgency_high"
	ReasonCategoryNotAuto          ReasonCode = "category_not_auto"
	ReasonConfidenceBelowAuto      ReasonCode = "confidence_below_auto"
	ReasonLanguageNotAuto          ReasonCode = "language_not_auto"
	ReasonMixedLanguage            ReasonCode = "mixed_language"
	ReasonSarcasm                  ReasonCode = "sarcasm"
	ReasonTemplateCategoryMismatch ReasonCode = "template_category_mismatch"
	ReasonRouteAutoDisabled        ReasonCode = "route_auto_disabled"
)

// hardReasons are the codes of the rules H other than H-01 (whose codes are failure codes).
var hardReasons = []ReasonCode{
	ReasonImageAnalysisFailed, ReasonImageRefused, ReasonEscalationFailed, ReasonLegalThreat,
	ReasonSafetyRisk, ReasonPromptInjectionSuspected, ReasonImageExplicit, ReasonImageUncertain,
	ReasonImageSuggestive, ReasonImageMinorIndicator, ReasonImageAnimated, ReasonImageSensitiveContent,
	ReasonImageContainsPII, ReasonOutputSanitized, ReasonAttachmentUnprocessable, ReasonImageTextInconsistent,
	ReasonModelDisagreement, ReasonImportanceCritical, ReasonTextTruncated, ReasonNoText,
	ReasonRepeatSubmission, ReasonActionRequiresHuman, ReasonCategoryRequiresHuman, ReasonLowConfidence,
	ReasonLanguageUndetermined, ReasonRouteUnknown,
}

// IsHard reports whether the code belongs to a hard rule H (needs_human).
func (r ReasonCode) IsHard() bool {
	return slices.Contains(hardReasons, r) || FailureCode(r).Valid()
}

// AttachmentFacts are the policy-relevant facts about one attachment (02 section 1).
type AttachmentFacts struct {
	State attachment.State
	// FinalVerdict is the verdict of FinalVerdict (02 section 5.1); nil when no analysis was obtained.
	FinalVerdict *imageanalysis.AdultVerdict
	// MinorPossible is true when at least one level returned minor_indicator = possible.
	MinorPossible bool
	// SensitiveFlags is the union of the flags of all levels.
	SensitiveFlags []imageanalysis.SensitiveFlag
	// TextInstructions is true when at least one level returned text_contains_instructions = true.
	TextInstructions bool
	Animated         bool
	// AnalysisFailure is set when the analysis was not obtained (or, for a low-confidence safe
	// verdict, when the stronger level did not answer).
	AnalysisFailure *FailureCode
	// LevelRoutes are the routes of all obtained levels (fast, strong, adult check), for H-26.
	LevelRoutes []resultmeta.RouteID
	// RoutingVersions are the routing versions of the obtained levels, for Decision.RoutingVersions.
	RoutingVersions []string
}

// Input is the input of Evaluate (02 section 1).
type Input struct {
	// Fast and Strong are the classifications; Strong is nil when no escalation took place or it failed.
	Fast, Strong *classification.Classification
	// ClassifyFailure is set when no classification was obtained (Fast is nil then).
	ClassifyFailure *FailureCode
	// EscalationFailed is true when an escalation was required but the strong model gave no valid answer.
	EscalationFailed   bool
	Attachments        []AttachmentFacts
	TextEmpty          bool
	TextTruncated      bool
	InjectionHeuristic bool
	RepeatSubmission   bool
}

// Decision is the result of Evaluate (01 section 2.5).
type Decision struct {
	Outcome Outcome
	// Reasons are unique and sorted by string; empty if and only if Outcome is auto_handle.
	Reasons []ReasonCode
	// Priority is nil if and only if Outcome is auto_handle.
	Priority *Priority
	// EffectiveTier is the tier of the classification that was used; nil when there is none.
	EffectiveTier *resultmeta.Tier
	// Action and TemplateID are the proposed action; none and nil when there is no classification.
	Action     classification.Action
	TemplateID *classification.TemplateID
	// PolicyVersion and PolicySHA256 are copied from Config.
	PolicyVersion string
	PolicySHA256  [32]byte
	// ThresholdRoute is the route whose thresholds were applied; nil when there is no classification.
	ThresholdRoute *resultmeta.RouteID
	// RoutingVersions are the distinct routing versions of the results, sorted.
	RoutingVersions []string
}
