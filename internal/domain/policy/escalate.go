package policy

import (
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
)

// ShouldEscalateClassification implements 02 section 4.1. fastOnly is Evaluate with Strong = nil
// for the same input; stageConfigured tells whether the ticket_escalate stage is set in routing.
// It returns true if and only if
//  1. escalation is enabled and the stage is configured;
//  2. the route of fast is in the policy;
//  3. at least one confidence of fast is below the auto threshold of its own route;
//  4. fastOnly has no hard reason other than low_confidence.
func ShouldEscalateClassification(
	fastOnly Decision, fast classification.Classification, cfg Config, stageConfigured bool,
) bool {
	if !cfg.EscalationEnabled || !stageConfigured {
		return false
	}
	r, ok := cfg.route(fast.Meta.RouteID, RouteText)
	if !ok || !belowThresholds(fast.Confidence, r.Auto) {
		return false
	}
	for _, code := range fastOnly.Reasons {
		if code.IsHard() && code != ReasonLowConfidence {
			return false
		}
	}
	return true
}

// ShouldEscalateImage implements 02 section 4.2: the strong level is called for an attachment
// if and only if escalation is enabled, the image_escalate stage is configured and the fast level
// said safe with an adult confidence below the safe threshold of its own route.
func ShouldEscalateImage(fast imageanalysis.ImageAnalysis, cfg Config, stageConfigured bool) bool {
	if !cfg.EscalationEnabled || !stageConfigured || fast.AdultContent != imageanalysis.AdultSafe {
		return false
	}
	r, ok := cfg.route(fast.Meta.RouteID, RouteImage)
	return ok && fast.AdultConfidence < r.SafeMinConfidence
}
