package triage_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

func escalationPolicy() policy.Config {
	auto := policy.Thresholds{Category: 0.85, Action: 0.85, Importance: 0.80}
	approval := policy.Thresholds{Category: 0.70, Action: 0.70, Importance: 0.60}
	return policy.Config{
		PolicyVersion: "p1", EscalationEnabled: true,
		AutoLanguages: []classification.LanguageCode{"en"},
		Routes: map[resultmeta.RouteID]policy.Route{
			routeFast: {Kind: policy.RouteText, AutoAllowed: true, Calibration: "fixtures", Auto: auto, Approval: approval},
		},
		AutoCategories:  []classification.Category{classification.CategoryDelivery},
		HumanCategories: []classification.Category{classification.CategoryOther},
		AutoActions:     []classification.Action{classification.ActionReplyTemplate, classification.ActionRequestInfo},
		ApprovalActions: []classification.Action{classification.ActionRefund, classification.ActionCloseSpam},
		HumanActions:    []classification.Action{classification.ActionEscalate, classification.ActionNone},
		Templates: map[classification.TemplateID][]classification.Category{
			classification.TemplateOrderStatus: {classification.CategoryDelivery},
		},
	}
}

func fastWith(t *testing.T, confidence classification.Confidence) classification.Classification {
	t.Helper()
	tmpl := classification.TemplateOrderStatus
	c, err := classification.New(classification.Fields{
		PrimaryLanguage: "en", Category: classification.CategoryDelivery, Sentiment: classification.SentimentNeutral,
		Importance: classification.ImportanceMedium, Urgency: classification.UrgencyNormal,
		Action: classification.ActionReplyTemplate, TemplateID: &tmpl,
		ImageTextConsistency: classification.ConsistencyNotApplicable, Confidence: confidence, Reason: "r",
	}, resultmeta.ResultMeta{
		Tier: resultmeta.TierFast, RouteID: routeFast, Provider: "fake", ModelID: "m",
		PromptVersion: "classify.v1", SchemaVersion: "classification.v1", RoutingVersion: "r1",
	})
	require.NoError(t, err)
	return c
}

// PolicyEscalation is 02 section 4.1 with the facts the step knows: the same fast result is
// escalated or not depending on whether a hard reason already decides the outcome.
func TestPolicyEscalationDecidesBySection41(t *testing.T) {
	low := classification.Confidence{Category: 0.95, Importance: 0.95, Action: 0.80}
	high := classification.Confidence{Category: 0.95, Importance: 0.95, Action: 0.95}
	cfg := escalationPolicy()
	off := cfg
	off.EscalationEnabled = false

	cases := []struct {
		name       string
		cfg        policy.Config
		known      policy.Input
		facts      triage.TextFacts
		confidence classification.Confidence
		stage      bool
		want       bool
	}{
		{"confidence below auto", cfg, policy.Input{}, triage.TextFacts{}, low, true, true},
		{"confidence above auto", cfg, policy.Input{}, triage.TextFacts{}, high, true, false},
		{"escalation disabled", off, policy.Input{}, triage.TextFacts{}, low, true, false},
		{"stage not configured", cfg, policy.Input{}, triage.TextFacts{}, low, false, false},
		{"truncated text decides the outcome in advance", cfg, policy.Input{}, triage.TextFacts{Truncated: true}, low, true, false},
		{"injection heuristic decides the outcome in advance", cfg, policy.Input{}, triage.TextFacts{InjectionHeuristic: true}, low, true, false},
		{"repeat submission decides the outcome in advance", cfg, policy.Input{RepeatSubmission: true}, triage.TextFacts{}, low, true, false},
		{"empty text decides the outcome in advance", cfg, policy.Input{TextEmpty: true}, triage.TextFacts{}, low, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			decide := triage.PolicyEscalation(c.cfg, c.known)
			require.Equal(t, c.want, decide(fastWith(t, c.confidence), c.facts, c.stage))
		})
	}
}
