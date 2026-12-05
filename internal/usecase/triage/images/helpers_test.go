package images_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/validate"
)

const (
	textFast   resultmeta.RouteID = "fake.fast.classify"
	imgFast    resultmeta.RouteID = "fake.fast.image"
	imgStrong  resultmeta.RouteID = "fake.strong.image"
	imgCheck   resultmeta.RouteID = "fake.check.image"
	imgRemoved resultmeta.RouteID = "removed.image"
)

// policyConfig is the policy of 02 section 6 for the routes of these tests.
func policyConfig() policy.Config {
	auto := policy.Thresholds{Category: 0.85, Action: 0.85, Importance: 0.80}
	approval := policy.Thresholds{Category: 0.70, Action: 0.70, Importance: 0.60}
	image := policy.Route{Kind: policy.RouteImage, Calibration: "fixtures", SafeMinConfidence: 0.90}
	return policy.Config{
		PolicyVersion: "p1",
		AutoLanguages: []classification.LanguageCode{"en", "uk", "ru"},
		Routes: map[resultmeta.RouteID]policy.Route{
			textFast:  {Kind: policy.RouteText, AutoAllowed: true, Calibration: "fixtures", Auto: auto, Approval: approval},
			imgFast:   image,
			imgStrong: image,
			imgCheck:  image,
		},
		EscalationEnabled: true,
		AutoCategories: []classification.Category{
			classification.CategoryDelivery, classification.CategoryAccountAccess,
			classification.CategoryProductQuery, classification.CategoryFeedback,
		},
		HumanCategories: []classification.Category{classification.CategoryOther},
		AutoActions:     []classification.Action{classification.ActionReplyTemplate, classification.ActionRequestInfo},
		ApprovalActions: []classification.Action{classification.ActionRefund, classification.ActionCloseSpam},
		HumanActions:    []classification.Action{classification.ActionEscalate, classification.ActionNone},
		Templates: map[classification.TemplateID][]classification.Category{
			classification.TemplateOrderStatus: {classification.CategoryDelivery},
		},
	}
}

// ticketClassification is a clean delivery classification that auto-handles by itself.
func ticketClassification(t *testing.T, mut ...func(*classification.Fields)) *classification.Classification {
	t.Helper()
	tmpl := classification.TemplateOrderStatus
	f := classification.Fields{
		PrimaryLanguage: "en", Category: classification.CategoryDelivery, Sentiment: classification.SentimentNeutral,
		Importance: classification.ImportanceMedium, Urgency: classification.UrgencyNormal,
		Action: classification.ActionReplyTemplate, TemplateID: &tmpl,
		ImageTextConsistency: classification.ConsistencyNotApplicable,
		Confidence:           classification.Confidence{Category: 0.95, Importance: 0.95, Action: 0.95},
		Reason:               "reason",
	}
	for _, m := range mut {
		m(&f)
	}
	c, err := classification.New(f, resultmeta.ResultMeta{
		Tier: resultmeta.TierFast, RouteID: textFast, Provider: "fake", ModelID: "fake-fast",
		PromptVersion: "classify.v1", SchemaVersion: "classification.v1", RoutingVersion: "r1",
	})
	require.NoError(t, err)
	return &c
}

func meta(route resultmeta.RouteID, tier resultmeta.Tier) imageanalysis.Meta {
	return imageanalysis.Meta{
		ResultMeta: resultmeta.ResultMeta{
			Tier: tier, RouteID: route, Provider: "fake", ModelID: "fake-fast",
			PromptVersion: "image.v1", SchemaVersion: "image_analysis.v1", RoutingVersion: "r1",
		},
		SanitizerVersion: "s1",
	}
}

// analysis builds an analysis the way the step does: from a model answer through the validator.
func analysis(t *testing.T, route resultmeta.RouteID, tier resultmeta.Tier, mut ...func(m map[string]any)) imageanalysis.ImageAnalysis {
	t.Helper()
	m := map[string]any{
		"content_type": "screenshot", "description": "A screenshot of an order tracking page.",
		"objects": []string{"page"}, "visible_text": "", "text_language": "und",
		"text_contains_instructions": false, "adult_content": "safe", "adult_confidence": 0.97,
		"minor_indicator": "none", "sensitive_flags": []string{}, "reason": "Ordinary screenshot.",
	}
	for _, f := range mut {
		f(m)
	}
	body, err := json.Marshal(m)
	require.NoError(t, err)
	a, _, fail := validate.ImageAnalysis(port.ModelResponse{Body: body, StopReason: port.StopEndTurn, Provider: "fake"},
		[32]byte{1}, meta(route, tier))
	require.Nil(t, fail)
	return a
}

func adultCheck(t *testing.T, verdict string, confidence float64) imageanalysis.AdultCheck {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"adult_content": verdict, "adult_confidence": confidence, "minor_indicator": "none", "reason": "Independent check.",
	})
	require.NoError(t, err)
	m := meta(imgCheck, resultmeta.TierAdultCheck)
	m.PromptVersion, m.SchemaVersion = "adult.v1", "adult_check.v1"
	c, _, fail := validate.AdultCheck(port.ModelResponse{Body: body, StopReason: port.StopEndTurn, Provider: "fake"}, [32]byte{1}, m)
	require.Nil(t, fail)
	return c
}
