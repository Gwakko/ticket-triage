package policy

import (
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// effective is the effective classification of 02 section 1.1.
type effective struct {
	tier                                                                resultmeta.Tier
	category                                                            classification.Category
	action                                                              classification.Action
	templateID                                                          *classification.TemplateID
	confidence                                                          classification.Confidence
	consistency                                                         classification.Consistency
	language                                                            classification.LanguageCode
	importance                                                          classification.Importance
	urgency                                                             classification.Urgency
	isClaim, legalThreat, safetyRisk, injection, sarcasm, mixedLanguage bool
	sanitized                                                           []string
	route                                                               resultmeta.RouteID
}

func effectiveOf(fast, strong *classification.Classification) effective {
	label := fast
	e := effective{tier: resultmeta.TierFast}
	if strong != nil {
		label = strong
		e.tier = resultmeta.TierStrong
	}
	e.category = label.Category
	e.action = label.Action
	e.templateID = label.TemplateID
	e.confidence = label.Confidence
	e.consistency = label.ImageTextConsistency
	e.language = label.PrimaryLanguage
	e.route = label.Meta.RouteID
	e.importance, e.urgency = fast.Importance, fast.Urgency
	e.isClaim, e.legalThreat, e.safetyRisk = fast.IsClaim, fast.LegalThreat, fast.SafetyRisk
	e.injection, e.sarcasm, e.mixedLanguage = fast.PromptInjectionSuspected, fast.Sarcasm, fast.MixedLanguage
	e.sanitized = fast.SanitizedFields
	if strong != nil {
		if strong.Importance.Rank() > e.importance.Rank() {
			e.importance = strong.Importance
		}
		if strong.Urgency.Rank() > e.urgency.Rank() {
			e.urgency = strong.Urgency
		}
		e.isClaim = e.isClaim || strong.IsClaim
		e.legalThreat = e.legalThreat || strong.LegalThreat
		e.safetyRisk = e.safetyRisk || strong.SafetyRisk
		e.injection = e.injection || strong.PromptInjectionSuspected
		e.sarcasm = e.sarcasm || strong.Sarcasm
		e.mixedLanguage = e.mixedLanguage || strong.MixedLanguage
		e.sanitized = unionStrings(fast.SanitizedFields, strong.SanitizedFields)
	}
	return e
}

func unionStrings(a, b []string) []string {
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}

// ruleSet collects the fired reason codes, split into hard (H) and approval (A) rules.
type ruleSet struct {
	hard, approval map[ReasonCode]struct{}
}

func newRuleSet() *ruleSet {
	return &ruleSet{hard: map[ReasonCode]struct{}{}, approval: map[ReasonCode]struct{}{}}
}

func (s *ruleSet) h(code ReasonCode) { s.hard[code] = struct{}{} }
func (s *ruleSet) a(code ReasonCode) { s.approval[code] = struct{}{} }
func (s *ruleSet) hif(cond bool, c ReasonCode) {
	if cond {
		s.h(c)
	}
}
func (s *ruleSet) aif(cond bool, c ReasonCode) {
	if cond {
		s.a(c)
	}
}

// Evaluate is the decision policy of 02 section 2: a pure function of the input and the config.
// The attachment order and the order of rule evaluation do not influence the result.
func Evaluate(in Input, cfg Config) Decision {
	rules := newRuleSet()
	d := Decision{
		Action:        classification.ActionNone,
		PolicyVersion: cfg.PolicyVersion,
		PolicySHA256:  cfg.PolicySHA256,
	}
	// An absent classification without a failure code is a caller error; it is treated as a
	// processing failure so that the ticket goes to a human instead of being decided.
	failure := in.ClassifyFailure
	if failure == nil && in.Fast == nil {
		f := FailureProcessingFailed
		failure = &f
	}
	var eff *effective
	if failure != nil {
		rules.h(ReasonCode(*failure))
	} else {
		e := effectiveOf(in.Fast, in.Strong)
		eff = &e
		d.Action, d.TemplateID = e.action, e.templateID
		tier, route := e.tier, e.route
		d.EffectiveTier, d.ThresholdRoute = &tier, &route
	}
	evaluateInput(in, cfg, eff, rules)
	evaluateAttachments(in.Attachments, cfg, rules)
	if eff != nil {
		evaluateClassification(in, cfg, *eff, rules)
	}

	d.Reasons = rules.reasons()
	switch {
	case len(rules.hard) > 0:
		d.Outcome = OutcomeNeedsHuman
	case len(rules.approval) > 0:
		d.Outcome = OutcomeNeedsApproval
	default:
		d.Outcome = OutcomeAutoHandle
	}
	var category *classification.Category
	if eff != nil {
		category = &eff.category
	}
	d.Priority = PriorityFor(d.Outcome, category, d.Reasons)
	d.RoutingVersions = routingVersions(in)
	return d
}

func (s *ruleSet) reasons() []ReasonCode {
	out := make([]ReasonCode, 0, len(s.hard)+len(s.approval))
	for c := range s.hard {
		out = append(out, c)
	}
	for c := range s.approval {
		if _, dup := s.hard[c]; !dup {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

// evaluateInput applies the rules that depend on the ticket and the escalation, not on labels.
func evaluateInput(in Input, _ Config, eff *effective, s *ruleSet) {
	s.hif(in.EscalationFailed, ReasonEscalationFailed)
	s.hif(in.TextTruncated, ReasonTextTruncated)
	s.hif(in.TextEmpty, ReasonNoText)
	s.hif(in.RepeatSubmission, ReasonRepeatSubmission)
	s.hif(in.InjectionHeuristic, ReasonPromptInjectionSuspected)
	if eff == nil {
		return
	}
	s.hif(eff.injection, ReasonPromptInjectionSuspected)
	s.hif(in.Strong != nil && (in.Strong.Category != in.Fast.Category || in.Strong.Action != in.Fast.Action),
		ReasonModelDisagreement)
}

func evaluateAttachments(atts []AttachmentFacts, cfg Config, s *ruleSet) {
	for _, a := range atts {
		if a.AnalysisFailure != nil {
			if *a.AnalysisFailure == FailureLLMRefusal {
				s.h(ReasonImageRefused)
			} else {
				s.h(ReasonImageAnalysisFailed)
			}
		}
		s.hif(a.TextInstructions, ReasonPromptInjectionSuspected)
		if v := a.FinalVerdict; v != nil {
			s.hif(*v == imageanalysis.AdultExplicit, ReasonImageExplicit)
			s.hif(*v == imageanalysis.AdultUncertain, ReasonImageUncertain)
			s.hif(*v == imageanalysis.AdultSuggestive, ReasonImageSuggestive)
			s.hif(a.MinorPossible && *v != imageanalysis.AdultSafe, ReasonImageMinorIndicator)
		}
		s.hif(a.Animated, ReasonImageAnimated)
		for _, f := range a.SensitiveFlags {
			switch f {
			case imageanalysis.FlagViolence, imageanalysis.FlagWeapon, imageanalysis.FlagSelfHarm:
				s.h(ReasonImageSensitiveContent)
			case imageanalysis.FlagIdentityDocument, imageanalysis.FlagPaymentCard:
				s.h(ReasonImageContainsPII)
			}
		}
		s.hif(a.State == attachment.StateRejected, ReasonAttachmentUnprocessable)
		for _, r := range a.LevelRoutes {
			if _, ok := cfg.route(r, RouteImage); !ok {
				s.h(ReasonRouteUnknown)
			}
		}
	}
}

// evaluateClassification applies the rules that read the effective classification.
func evaluateClassification(in Input, cfg Config, e effective, s *ruleSet) {
	s.hif(e.legalThreat, ReasonLegalThreat)
	s.hif(e.safetyRisk, ReasonSafetyRisk)
	s.hif(len(e.sanitized) > 0, ReasonOutputSanitized)
	s.hif(e.consistency == classification.ConsistencyInconsistent, ReasonImageTextInconsistent)
	s.hif(e.importance == classification.ImportanceCritical, ReasonImportanceCritical)
	s.hif(slices.Contains(cfg.HumanActions, e.action), ReasonActionRequiresHuman)
	s.hif(slices.Contains(cfg.HumanCategories, e.category), ReasonCategoryRequiresHuman)
	languageUndetermined := e.language == classification.Und
	s.hif(languageUndetermined, ReasonLanguageUndetermined)

	// H-26: a classification route that is not in the current policy.
	routeUnknown := false
	for _, c := range []*classification.Classification{in.Fast, in.Strong} {
		if c == nil {
			continue
		}
		if _, ok := cfg.route(c.Meta.RouteID, RouteText); !ok {
			routeUnknown = true
		}
	}
	s.hif(routeUnknown, ReasonRouteUnknown)

	// A rules that do not read thresholds.
	s.aif(slices.Contains(cfg.ApprovalActions, e.action), ReasonActionRequiresApproval)
	s.aif(e.isClaim, ReasonClaim)
	s.aif(e.importance == classification.ImportanceHigh, ReasonImportanceHigh)
	s.aif(e.urgency == classification.UrgencyHigh, ReasonUrgencyHigh)
	s.aif(!slices.Contains(cfg.AutoCategories, e.category) && !slices.Contains(cfg.HumanCategories, e.category),
		ReasonCategoryNotAuto)
	// A-07 is superseded by H-25: an undetermined language is reported once.
	s.aif(!languageUndetermined && !slices.Contains(cfg.AutoLanguages, e.language), ReasonLanguageNotAuto)
	s.aif(e.mixedLanguage, ReasonMixedLanguage)
	s.aif(e.sarcasm, ReasonSarcasm)
	if e.action == classification.ActionReplyTemplate && e.templateID != nil {
		s.aif(!slices.Contains(cfg.Templates[*e.templateID], e.category), ReasonTemplateCategoryMismatch)
	}

	// Threshold rules: H-24, A-06, A-11 use the route that produced the effective classification.
	if routeUnknown {
		return
	}
	r, ok := cfg.route(e.route, RouteText)
	if !ok {
		return
	}
	lowConfidence := belowThresholds(e.confidence, r.Approval)
	s.hif(lowConfidence, ReasonLowConfidence)
	// A-06 is superseded by H-24: a confidence below the approval threshold is always below the
	// auto threshold too (validation rule 3), and the hard rule reports it.
	s.aif(!lowConfidence && belowThresholds(e.confidence, r.Auto), ReasonConfidenceBelowAuto)
	s.aif(!r.AutoAllowed, ReasonRouteAutoDisabled)
}

func belowThresholds(c classification.Confidence, t Thresholds) bool {
	return c.Category < t.Category || c.Action < t.Action || c.Importance < t.Importance
}

func routingVersions(in Input) []string {
	var out []string
	for _, c := range []*classification.Classification{in.Fast, in.Strong} {
		if c != nil {
			out = append(out, c.Meta.RoutingVersion)
		}
	}
	for _, a := range in.Attachments {
		out = append(out, a.RoutingVersions...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
