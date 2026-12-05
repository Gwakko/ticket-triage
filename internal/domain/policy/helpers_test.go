package policy_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// Route ids used by the examples of 02 section 8.
const (
	fastText   resultmeta.RouteID = "fake.fast.classify"
	strongText resultmeta.RouteID = "fake.strong.classify"
	strictText resultmeta.RouteID = "test.strict.classify"
	noAutoText resultmeta.RouteID = "test.noauto.classify"
	removedTxt resultmeta.RouteID = "removed.classify"
	fastImage  resultmeta.RouteID = "fake.fast.image"
	strongImg  resultmeta.RouteID = "fake.strong.image"
	checkImage resultmeta.RouteID = "fake.check.image"
	removedImg resultmeta.RouteID = "removed.image"
)

func textRoute(autoAllowed bool, auto, approval policy.Thresholds) policy.Route {
	return policy.Route{
		Kind: policy.RouteText, AutoAllowed: autoAllowed, Calibration: "fixtures", Auto: auto, Approval: approval,
	}
}

func imageRoute(safeMin float64) policy.Route {
	return policy.Route{Kind: policy.RouteImage, Calibration: "fixtures", SafeMinConfidence: safeMin}
}

// defaultConfig is the policy of 02 section 6 plus the test routes of 02 section 8.
func defaultConfig() policy.Config {
	auto := policy.Thresholds{Category: 0.85, Action: 0.85, Importance: 0.80}
	approval := policy.Thresholds{Category: 0.70, Action: 0.70, Importance: 0.60}
	return policy.Config{
		PolicyVersion: "p1",
		AutoLanguages: []classification.LanguageCode{"en", "uk", "ru"},
		Routes: map[resultmeta.RouteID]policy.Route{
			fastText:   textRoute(true, auto, approval),
			strongText: textRoute(true, auto, approval),
			strictText: textRoute(true,
				policy.Thresholds{Category: 0.92, Action: 0.92, Importance: 0.90},
				policy.Thresholds{Category: 0.75, Action: 0.75, Importance: 0.65}),
			noAutoText: textRoute(false, auto, approval),
			fastImage:  imageRoute(0.90),
			strongImg:  imageRoute(0.90),
			checkImage: imageRoute(0.90),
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
			classification.TemplateOrderStatus:    {classification.CategoryDelivery},
			classification.TemplateDeliveryTimes:  {classification.CategoryDelivery},
			classification.TemplatePasswordReset:  {classification.CategoryAccountAccess},
			classification.TemplateRefundPolicy:   {classification.CategoryRefundRequest, classification.CategoryBilling},
			classification.TemplateHowToUse:       {classification.CategoryProductQuery, classification.CategoryTechnicalIssue},
			classification.TemplateThanksFeedback: {classification.CategoryFeedback},
		},
	}
}

func metaFor(route resultmeta.RouteID, tier resultmeta.Tier) resultmeta.ResultMeta {
	return resultmeta.ResultMeta{
		Tier: tier, RouteID: route, Provider: "p", ModelID: "m", PromptVersion: "classify.v1",
		SchemaVersion: "classification.v1", RoutingVersion: "r1",
	}
}

func tmpl(t classification.TemplateID) *classification.TemplateID { return &t }

// baseFields are the defaults of 02 section 8: delivery, reply_template/order_status, medium, normal,
// confidences 0.95, language en, all flags false, consistency not_applicable.
func baseFields() classification.Fields {
	return classification.Fields{
		PrimaryLanguage: "en", Category: classification.CategoryDelivery, Sentiment: classification.SentimentNeutral,
		Importance: classification.ImportanceMedium, Urgency: classification.UrgencyNormal,
		Action: classification.ActionReplyTemplate, TemplateID: tmpl(classification.TemplateOrderStatus),
		ImageTextConsistency: classification.ConsistencyNotApplicable,
		Confidence:           classification.Confidence{Category: 0.95, Importance: 0.95, Action: 0.95},
		Reason:               "reason",
	}
}

func cls(t *testing.T, route resultmeta.RouteID, tier resultmeta.Tier, mut ...func(*classification.Fields)) *classification.Classification {
	t.Helper()
	f := baseFields()
	for _, m := range mut {
		m(&f)
	}
	c, err := classification.New(f, metaFor(route, tier))
	require.NoError(t, err)
	return &c
}

func fast(t *testing.T, mut ...func(*classification.Fields)) *classification.Classification {
	return cls(t, fastText, resultmeta.TierFast, mut...)
}

func strong(t *testing.T, mut ...func(*classification.Fields)) *classification.Classification {
	return cls(t, strongText, resultmeta.TierStrong, mut...)
}

func conf(category, action, importance float64) func(*classification.Fields) {
	return func(f *classification.Fields) {
		f.Confidence = classification.Confidence{Category: category, Action: action, Importance: importance}
	}
}

func verdictPtr(v imageanalysis.AdultVerdict) *imageanalysis.AdultVerdict { return &v }

func failurePtr(c policy.FailureCode) *policy.FailureCode { return &c }

// facts builds attachment facts as the specification states them: the final verdict is given.
func facts(state attachment.State, v imageanalysis.AdultVerdict, route resultmeta.RouteID) policy.AttachmentFacts {
	return policy.AttachmentFacts{State: state, FinalVerdict: verdictPtr(v), LevelRoutes: []resultmeta.RouteID{route}}
}

func imgMeta(route resultmeta.RouteID, tier resultmeta.Tier) imageanalysis.Meta {
	m := metaFor(route, tier)
	m.PromptVersion, m.SchemaVersion = "image.v1", "image_analysis.v1"
	return imageanalysis.Meta{ResultMeta: m, SanitizerVersion: "s1"}
}

func analysis(
	t *testing.T, route resultmeta.RouteID, tier resultmeta.Tier, v imageanalysis.AdultVerdict, conf float64,
	mut ...func(*imageanalysis.Fields),
) *imageanalysis.ImageAnalysis {
	t.Helper()
	f := imageanalysis.Fields{
		ContentType: imageanalysis.ContentPhoto, Description: "d", TextLanguage: classification.Und,
		AdultContent: v, AdultConfidence: conf, MinorIndicator: imageanalysis.MinorNone, Reason: "r",
	}
	for _, m := range mut {
		m(&f)
	}
	a, err := imageanalysis.New(f, imgMeta(route, tier))
	require.NoError(t, err)
	return &a
}

func adultCheck(
	t *testing.T, route resultmeta.RouteID, v imageanalysis.AdultVerdict, conf float64, minor imageanalysis.MinorIndicator,
) *imageanalysis.AdultCheck {
	t.Helper()
	c, err := imageanalysis.NewAdultCheck(imageanalysis.AdultCheckFields{
		AdultContent: v, AdultConfidence: conf, MinorIndicator: minor, Reason: "r",
	}, imgMeta(route, resultmeta.TierAdultCheck))
	require.NoError(t, err)
	return &c
}
