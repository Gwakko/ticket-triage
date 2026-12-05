package classification_test

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

var meta = resultmeta.ResultMeta{
	Tier: resultmeta.TierFast, RouteID: "fast-main", Provider: "fake", ModelID: "m",
	PromptVersion: "classify.v1", SchemaVersion: "classification.v1", RoutingVersion: "r1",
}

func valid() classification.Fields {
	tpl := classification.TemplateOrderStatus
	return classification.Fields{
		PrimaryLanguage: "en", Category: classification.CategoryDelivery, Sentiment: classification.SentimentNeutral,
		Importance: classification.ImportanceMedium, Urgency: classification.UrgencyNormal,
		OrderRefs: []string{"A-100234"}, Action: classification.ActionReplyTemplate, TemplateID: &tpl,
		ImageTextConsistency: classification.ConsistencyNotApplicable,
		Confidence:           classification.Confidence{Category: 0.9, Importance: 0.8, Action: 0.7},
		Reason:               "Customer asks about an order.",
	}
}

func TestNew_Valid(t *testing.T) {
	f := valid()
	c, err := classification.New(f, meta)
	require.NoError(t, err)
	require.Equal(t, meta, c.Meta)
	// The value object does not alias the caller's slices.
	f.OrderRefs[0] = "X-1"
	require.Equal(t, "A-100234", c.OrderRefs[0])
}

func TestNew_Invariants(t *testing.T) {
	str := func(s string) *string { return &s }
	tpl := func(s string) *classification.TemplateID { t := classification.TemplateID(s); return &t }
	cases := []struct {
		name string
		mut  func(f *classification.Fields, m *resultmeta.ResultMeta)
	}{
		{"language upper case", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.PrimaryLanguage = "EN" }},
		{"language three letters", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.PrimaryLanguage = "eng" }},
		{"language empty", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.PrimaryLanguage = "" }},
		{"category unknown", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Category = "shipping" }},
		{"sentiment unknown", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Sentiment = "angry" }},
		{"importance unknown", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Importance = "urgent" }},
		{"urgency unknown", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Urgency = "critical" }},
		{"action unknown", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Action = "call" }},
		{"consistency unknown", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.ImageTextConsistency = "maybe" }},
		{"product empty", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Product = str("  ") }},
		{"product 65 runes", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Product = str(strings.Repeat("ж", 65)) }},
		{"11 order refs", func(f *classification.Fields, _ *resultmeta.ResultMeta) {
			f.OrderRefs = []string{"A-01", "A-02", "A-03", "A-04", "A-05", "A-06", "A-07", "A-08", "A-09", "A-10", "A-11"}
		}},
		{"order ref too short", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.OrderRefs = []string{"A1"} }},
		{"order ref too long", func(f *classification.Fields, _ *resultmeta.ResultMeta) {
			f.OrderRefs = []string{strings.Repeat("A", 33)}
		}},
		{"order ref bad character", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.OrderRefs = []string{"A_1234"} }},
		{"order ref duplicate", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.OrderRefs = []string{"A-100", "A-100"} }},
		{"template missing for reply_template", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.TemplateID = nil }},
		{"template set for request_info", func(f *classification.Fields, _ *resultmeta.ResultMeta) {
			f.Action = classification.ActionRequestInfo
		}},
		{"template unknown", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.TemplateID = tpl("welcome") }},
		{"confidence category above 1", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Confidence.Category = 1.1 }},
		{"confidence importance negative", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Confidence.Importance = -0.1 }},
		{"confidence action NaN", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Confidence.Action = math.NaN() }},
		{"confidence action Inf", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Confidence.Action = math.Inf(1) }},
		{"reason empty", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Reason = "" }},
		{"reason 301 runes", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Reason = strings.Repeat("ж", 301) }},
		{"sanitized field unknown", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.SanitizedFields = []string{"reason"} }},
		{"meta route id invalid", func(_ *classification.Fields, m *resultmeta.ResultMeta) { m.RouteID = "Bad Route" }},
		{"meta provider empty", func(_ *classification.Fields, m *resultmeta.ResultMeta) { m.Provider = "" }},
		{"meta tier adult_check", func(_ *classification.Fields, m *resultmeta.ResultMeta) { m.Tier = resultmeta.TierAdultCheck }},
		{"meta tier unknown", func(_ *classification.Fields, m *resultmeta.ResultMeta) { m.Tier = "mid" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, m := valid(), meta
			c.mut(&f, &m)
			_, err := classification.New(f, m)
			require.ErrorIs(t, err, classification.ErrInvalid)
		})
	}
}

func TestNew_Accepted(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		name string
		mut  func(f *classification.Fields, m *resultmeta.ResultMeta)
	}{
		{"language und", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.PrimaryLanguage = "und" }},
		{"product 64 runes", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Product = str(strings.Repeat("ж", 64)) }},
		{"no order refs", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.OrderRefs = nil }},
		{"order ref 3 and 32 chars", func(f *classification.Fields, _ *resultmeta.ResultMeta) {
			f.OrderRefs = []string{"A-1", strings.Repeat("a", 32)}
		}},
		{"request_info without template", func(f *classification.Fields, _ *resultmeta.ResultMeta) {
			f.Action = classification.ActionRequestInfo
			f.TemplateID = nil
		}},
		{"confidence 0 and 1", func(f *classification.Fields, _ *resultmeta.ResultMeta) {
			f.Confidence = classification.Confidence{Category: 0, Importance: 1, Action: 1}
		}},
		{"reason 300 runes", func(f *classification.Fields, _ *resultmeta.ResultMeta) { f.Reason = strings.Repeat("ж", 300) }},
		{"both sanitized fields", func(f *classification.Fields, _ *resultmeta.ResultMeta) {
			f.SanitizedFields = []string{classification.FieldOrderRefs, classification.FieldTemplateID}
		}},
		{"strong tier", func(_ *classification.Fields, m *resultmeta.ResultMeta) { m.Tier = resultmeta.TierStrong }},
		{"fallback depth 2", func(_ *classification.Fields, m *resultmeta.ResultMeta) { m.FallbackDepth = 2 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, m := valid(), meta
			c.mut(&f, &m)
			_, err := classification.New(f, m)
			require.NoError(t, err)
		})
	}
}

func TestEnums(t *testing.T) {
	t.Run("parse accepts every listed value and rejects others", func(t *testing.T) {
		for _, s := range []string{"billing", "refund_request", "delivery", "technical_issue", "account_access",
			"product_question", "complaint", "feedback", "spam", "other"} {
			_, err := classification.ParseCategory(s)
			require.NoError(t, err, s)
		}
		_, err := classification.ParseCategory("Billing")
		require.Error(t, err)
		for _, s := range []string{"negative", "neutral", "positive", "mixed"} {
			_, err := classification.ParseSentiment(s)
			require.NoError(t, err, s)
		}
		for _, s := range []string{"reply_template", "request_info", "refund", "close_spam", "escalate", "none"} {
			_, err := classification.ParseAction(s)
			require.NoError(t, err, s)
		}
		for _, s := range []string{"order_status", "delivery_times", "password_reset", "refund_policy", "how_to_use", "thanks_feedback"} {
			_, err := classification.ParseTemplateID(s)
			require.NoError(t, err, s)
		}
		for _, s := range []string{"consistent", "inconsistent", "not_applicable"} {
			_, err := classification.ParseConsistency(s)
			require.NoError(t, err, s)
		}
		_, err = classification.ParseImportance("urgent")
		require.Error(t, err)
		_, err = classification.ParseUrgency("critical")
		require.Error(t, err)
	})
	t.Run("importance and urgency are ordered", func(t *testing.T) {
		require.Less(t, classification.ImportanceLow.Rank(), classification.ImportanceMedium.Rank())
		require.Less(t, classification.ImportanceMedium.Rank(), classification.ImportanceHigh.Rank())
		require.Less(t, classification.ImportanceHigh.Rank(), classification.ImportanceCritical.Rank())
		require.Less(t, classification.UrgencyLow.Rank(), classification.UrgencyNormal.Rank())
		require.Less(t, classification.UrgencyNormal.Rank(), classification.UrgencyHigh.Rank())
		require.Equal(t, 0, classification.Importance("x").Rank())
		require.Equal(t, 0, classification.Urgency("x").Rank())
	})
	t.Run("language code", func(t *testing.T) {
		for _, s := range []string{"en", "ru", "und"} {
			_, err := classification.ParseLanguageCode(s)
			require.NoError(t, err, s)
		}
		for _, s := range []string{"", "e", "EN", "eng", "e1", "e-"} {
			_, err := classification.ParseLanguageCode(s)
			require.Error(t, err, s)
		}
	})
	t.Run("only reply_template requires a template", func(t *testing.T) {
		require.True(t, classification.ActionReplyTemplate.RequiresTemplate())
		require.False(t, classification.ActionRequestInfo.RequiresTemplate())
	})
}
