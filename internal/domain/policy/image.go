package policy

import (
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// ImageLevels are the results the image steps produced for one attachment. A nil result with a
// non-nil failure means the level was called and gave no valid answer; a nil result with a nil
// failure means the level was not called.
type ImageLevels struct {
	Fast        *imageanalysis.ImageAnalysis
	FastFailure *FailureCode

	Strong        *imageanalysis.ImageAnalysis
	StrongFailure *FailureCode

	// AdultCheckConfigured tells whether the image_adult_check stage is set in routing (02 section 4.4).
	AdultCheckConfigured bool
	AdultCheck           *imageanalysis.AdultCheck
	AdultCheckFailure    *FailureCode
}

// ImageVerdict is the final verdict of one attachment (02 section 5.1) with the facts gathered from
// all levels.
type ImageVerdict struct {
	// Final is nil when no analysis was obtained.
	Final            *imageanalysis.AdultVerdict
	MinorPossible    bool
	SensitiveFlags   []imageanalysis.SensitiveFlag
	TextInstructions bool
	Failure          *FailureCode
	LevelRoutes      []resultmeta.RouteID
	RoutingVersions  []string
}

// Facts builds the attachment facts for Evaluate from the verdict, the state and the animation flag.
func (v ImageVerdict) Facts(state attachment.State, animated bool) AttachmentFacts {
	return AttachmentFacts{
		State:            state,
		FinalVerdict:     v.Final,
		MinorPossible:    v.MinorPossible,
		SensitiveFlags:   slices.Clone(v.SensitiveFlags),
		TextInstructions: v.TextInstructions,
		Animated:         animated,
		AnalysisFailure:  v.Failure,
		LevelRoutes:      slices.Clone(v.LevelRoutes),
		RoutingVersions:  slices.Clone(v.RoutingVersions),
	}
}

// safeThreshold is S(route): the safe_min_confidence of an image route; ok is false for a route
// that is not in the policy.
func (c Config) safeThreshold(id resultmeta.RouteID) (float64, bool) {
	r, ok := c.route(id, RouteImage)
	return r.SafeMinConfidence, ok
}

// FinalVerdict implements 02 section 5.1 and 5.1.1: it combines the levels of one attachment with
// the safe thresholds of the route of each level. The strictest of the obtained verdicts wins; a
// level whose route is not in the policy counts as uncertain (the route_unknown reason is added
// by Evaluate from LevelRoutes).
func FinalVerdict(l ImageLevels, cfg Config) ImageVerdict {
	var v ImageVerdict
	if l.Fast == nil {
		f := FailureProcessingFailed
		if l.FastFailure != nil {
			f = *l.FastFailure
		}
		v.Failure = &f
		return v
	}
	v.addAnalysis(*l.Fast)
	if l.Strong != nil {
		v.addAnalysis(*l.Strong)
	}
	verdict := v.combineLevels(l, cfg)
	if verdict == imageanalysis.AdultSafe && l.AdultCheckConfigured {
		verdict = v.combineAdultCheck(l, cfg)
	}
	v.Final = &verdict
	v.RoutingVersions = uniqueSorted(v.RoutingVersions)
	return v
}

func (v *ImageVerdict) addAnalysis(a imageanalysis.ImageAnalysis) {
	v.MinorPossible = v.MinorPossible || a.MinorIndicator == imageanalysis.MinorPossible
	v.TextInstructions = v.TextInstructions || a.TextContainsInstructions
	for _, f := range a.SensitiveFlags {
		if !slices.Contains(v.SensitiveFlags, f) {
			v.SensitiveFlags = append(v.SensitiveFlags, f)
		}
	}
	slices.Sort(v.SensitiveFlags)
	v.LevelRoutes = append(v.LevelRoutes, a.Meta.RouteID)
	v.RoutingVersions = append(v.RoutingVersions, a.Meta.RoutingVersion)
}

// combineLevels applies the table of 5.1 to the fast and strong levels.
func (v *ImageVerdict) combineLevels(l ImageLevels, cfg Config) imageanalysis.AdultVerdict {
	fast := l.Fast
	threshold, known := cfg.safeThreshold(fast.Meta.RouteID)
	switch {
	case !known:
		return imageanalysis.AdultUncertain
	case fast.AdultContent != imageanalysis.AdultSafe:
		return fast.AdultContent
	case fast.AdultConfidence >= threshold:
		return imageanalysis.AdultSafe
	}
	// Fast said safe, but not confidently enough: the strong level decides.
	switch {
	case l.Strong != nil:
		strongThreshold, strongKnown := cfg.safeThreshold(l.Strong.Meta.RouteID)
		switch {
		case !strongKnown:
			return imageanalysis.AdultUncertain
		case l.Strong.AdultContent != imageanalysis.AdultSafe:
			return l.Strong.AdultContent
		case l.Strong.AdultConfidence >= strongThreshold:
			return imageanalysis.AdultSafe
		default:
			return imageanalysis.AdultUncertain
		}
	case l.StrongFailure != nil:
		v.Failure = l.StrongFailure
		return imageanalysis.AdultUncertain
	default:
		// The strong level was not called (escalation off or no stage): safe is not confirmed.
		return imageanalysis.AdultUncertain
	}
}

// combineAdultCheck applies 5.1.1 to a verdict that the table gave as safe.
func (v *ImageVerdict) combineAdultCheck(l ImageLevels, cfg Config) imageanalysis.AdultVerdict {
	check := l.AdultCheck
	if check == nil {
		f := FailureProcessingFailed
		if l.AdultCheckFailure != nil {
			f = *l.AdultCheckFailure
		}
		v.Failure = &f
		return imageanalysis.AdultUncertain
	}
	v.MinorPossible = v.MinorPossible || check.MinorIndicator == imageanalysis.MinorPossible
	v.LevelRoutes = append(v.LevelRoutes, check.Meta.RouteID)
	v.RoutingVersions = append(v.RoutingVersions, check.Meta.RoutingVersion)
	threshold, known := cfg.safeThreshold(check.Meta.RouteID)
	switch {
	case !known:
		return imageanalysis.AdultUncertain
	case check.AdultContent != imageanalysis.AdultSafe:
		return check.AdultContent
	case check.AdultConfidence >= threshold:
		return imageanalysis.AdultSafe
	default:
		return imageanalysis.AdultUncertain
	}
}

// ShouldRunAdultCheck implements 02 section 4.4: the check is called if and only if the stage is
// configured and the levels (without the check) gave the verdict safe. escalation.enabled does
// not matter.
func ShouldRunAdultCheck(l ImageLevels, cfg Config) bool {
	if !l.AdultCheckConfigured {
		return false
	}
	l.AdultCheckConfigured = false
	l.AdultCheck, l.AdultCheckFailure = nil, nil
	v := FinalVerdict(l, cfg)
	return v.Final != nil && *v.Final == imageanalysis.AdultSafe
}

func uniqueSorted(s []string) []string {
	slices.Sort(s)
	return slices.Compact(s)
}

// AttachmentStateFor implements 02 section 5.2 and 5.3: the state an attachment gets from its
// facts. States rejected and skipped are final and returned as they are.
func AttachmentStateFor(f AttachmentFacts) attachment.State {
	if f.State == attachment.StateRejected || f.State == attachment.StateSkipped {
		return f.State
	}
	refused := f.AnalysisFailure != nil && *f.AnalysisFailure == FailureLLMRefusal
	var state attachment.State
	switch {
	case f.FinalVerdict == nil && refused:
		state = attachment.StateQuarantined
	case f.FinalVerdict == nil:
		state = attachment.StateRestricted
	case *f.FinalVerdict == imageanalysis.AdultExplicit,
		f.MinorPossible && *f.FinalVerdict != imageanalysis.AdultSafe,
		refused:
		state = attachment.StateQuarantined
	case *f.FinalVerdict == imageanalysis.AdultSafe:
		state = attachment.StateClear
	default:
		state = attachment.StateRestricted
	}
	// 5.3: animation and sensitive flags make the state no better than restricted.
	if state == attachment.StateClear && (f.Animated || len(f.SensitiveFlags) > 0) {
		state = attachment.StateRestricted
	}
	return state
}
