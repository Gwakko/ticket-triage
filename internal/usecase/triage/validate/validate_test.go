package validate

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const validClassification = `{"primary_language":"en","mixed_language":false,"category":"delivery","product":null,"sentiment":"neutral",
 "importance":"medium","urgency":"normal","is_claim":false,"legal_threat":false,"safety_risk":false,"sarcasm":false,
 "prompt_injection_suspected":false,"order_refs":["A-100234"],"suggested_action":"reply_template",
 "template_id":"order_status","image_text_consistency":"not_applicable",
 "confidence":{"category":0.94,"importance":0.88,"action":0.91},
 "reason":"Customer asks where order A-100234 is; standard status reply fits."}`

const validImage = `{"content_type":"screenshot","description":"A screenshot of an order page.","objects":["button","logo"],
 "visible_text":"Order A-100234 is delayed","text_language":"en","text_contains_instructions":false,
 "adult_content":"safe","adult_confidence":0.97,"minor_indicator":"none","sensitive_flags":[],
 "reason":"Ordinary screenshot of an order page."}`

const validAdult = `{"adult_content":"safe","adult_confidence":0.97,"minor_indicator":"none","reason":"Ordinary screenshot."}`

var textMeta = resultmeta.ResultMeta{
	Tier: resultmeta.TierFast, RouteID: "fast-main", Provider: "fake", ModelID: "fake-model",
	PromptVersion: "classify.v1", SchemaVersion: "classification.v1", RoutingVersion: "r1",
}

var imageMeta = imageanalysis.Meta{
	ResultMeta: resultmeta.ResultMeta{
		Tier: resultmeta.TierFast, RouteID: "img-main", Provider: "fake", ModelID: "fake-model",
		PromptVersion: "image.v1", SchemaVersion: "image_analysis.v1", RoutingVersion: "r1",
	},
	SanitizerVersion: "s1",
}

var adultMeta = imageanalysis.Meta{
	ResultMeta: resultmeta.ResultMeta{
		Tier: resultmeta.TierAdultCheck, RouteID: "adult-main", Provider: "fake", ModelID: "fake-model",
		PromptVersion: "adult.v1", SchemaVersion: "adult_check.v1", RoutingVersion: "r1",
	},
	SanitizerVersion: "s1",
}

var sha = [32]byte{1}

// mutate parses base JSON, applies fn to the top-level object and re-encodes it.
func mutate(t *testing.T, base string, fn func(m map[string]any)) string {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(base), &m))
	fn(m)
	out, err := json.Marshal(m)
	require.NoError(t, err)
	return string(out)
}

func ok(body string) port.ModelResponse {
	return port.ModelResponse{Body: []byte(body), StopReason: port.StopEndTurn}
}

var orderText = ClassificationContext{MaskedText: "Where is my order A-100234? It is late."}

type invalidCase struct {
	name string
	resp port.ModelResponse
	kind FailureKind
	code InvalidCode
	path string // checked when not empty
}

func requireFailure(t *testing.T, c invalidCase, fail *Failure) {
	t.Helper()
	require.NotNil(t, fail, c.name)
	require.Equal(t, c.kind, fail.Kind, c.name)
	require.Equal(t, c.code, fail.Code, c.name)
	if c.path != "" {
		require.Equal(t, c.path, fail.Path, c.name)
	}
	require.NotContains(t, fail.Error(), "A-100234", "error text must not carry response content")
}

func TestValidateClassification_ValidExample(t *testing.T) {
	c, report, fail := Classification(ok(validClassification), orderText, textMeta)
	require.Nil(t, fail)
	require.Empty(t, report.Normalized)
	require.Equal(t, classification.CategoryDelivery, c.Category)
	require.Equal(t, []string{"A-100234"}, c.OrderRefs)
	require.NotNil(t, c.TemplateID)
	require.Equal(t, classification.TemplateOrderStatus, *c.TemplateID)
	require.Empty(t, c.SanitizedFields)
	require.Equal(t, textMeta, c.Meta)
}

// L0 table of 01 section 7.1, both kinds of answer.
func TestValidate_L0_StopReason(t *testing.T) {
	stops := []struct {
		stop port.StopReason
		kind FailureKind
		code InvalidCode
		pass bool
	}{
		{port.StopEndTurn, "", "", true},
		{port.StopRefusal, FailureRefused, "", false},
		{port.StopMaxTokens, FailureInvalid, CodeTruncatedOutput, false},
		{port.StopOther, FailureInvalid, CodeUnexpectedStop, false},
		{port.StopReason("something_new"), FailureInvalid, CodeUnexpectedStop, false},
		{port.StopReason(""), FailureInvalid, CodeUnexpectedStop, false},
	}
	kinds := []struct {
		name string
		run  func(resp port.ModelResponse) *Failure
		body string
	}{
		{"classification", func(r port.ModelResponse) *Failure {
			_, _, f := Classification(r, orderText, textMeta)
			return f
		}, validClassification},
		{"image analysis", func(r port.ModelResponse) *Failure {
			_, _, f := ImageAnalysis(r, sha, imageMeta)
			return f
		}, validImage},
		{"adult check", func(r port.ModelResponse) *Failure {
			_, _, f := AdultCheck(r, sha, adultMeta)
			return f
		}, validAdult},
	}
	for _, k := range kinds {
		for _, s := range stops {
			t.Run(k.name+"/"+string(s.stop), func(t *testing.T) {
				fail := k.run(port.ModelResponse{Body: []byte(k.body), StopReason: s.stop})
				if s.pass {
					require.Nil(t, fail)
					return
				}
				requireFailure(t, invalidCase{name: k.name, kind: s.kind, code: s.code}, fail)
				require.Equal(t, s.code == CodeTruncatedOutput, fail.Retryable())
			})
		}
	}
	// A refusal is never retried within the sequence and has no code.
	_, _, fail := Classification(port.ModelResponse{StopReason: port.StopRefusal}, orderText, textMeta)
	require.Equal(t, FailureRefused, fail.Kind)
}

// L1, 01 section 7.2 items 1 and 3: one JSON object, schema check.
func TestValidateClassification_L1(t *testing.T) {
	cases := []invalidCase{
		{name: "not json", resp: ok("category: delivery"), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "empty body", resp: ok(""), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "two objects", resp: ok(validClassification + validClassification), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "text after object", resp: ok(validClassification + " done"), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "array", resp: ok("[" + validClassification + "]"), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "string", resp: ok(`"delivery"`), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "markdown fence", resp: ok("```json\n" + validClassification + "\n```"), kind: FailureInvalid, code: CodeInvalidJSON},
		// Covers: EC-67
		{
			name: "hallucinated field",
			resp: ok(mutate(t, validClassification, func(m map[string]any) { m["refund_amount"] = 50 })),
			kind: FailureInvalid, code: CodeSchemaViolation,
		},
		{
			name: "missing field",
			resp: ok(mutate(t, validClassification, func(m map[string]any) { delete(m, "sarcasm") })),
			kind: FailureInvalid, code: CodeSchemaViolation,
		},
		{
			name: "wrong type",
			resp: ok(mutate(t, validClassification, func(m map[string]any) { m["is_claim"] = "yes" })),
			kind: FailureInvalid, code: CodeSchemaViolation, path: "/is_claim",
		},
		{
			name: "string confidence",
			resp: ok(mutate(t, validClassification, func(m map[string]any) {
				m["confidence"] = map[string]any{"category": "high", "importance": 0.5, "action": 0.5}
			})),
			kind: FailureInvalid, code: CodeSchemaViolation, path: "/confidence/category",
		},
		{
			name: "extra field in confidence",
			resp: ok(mutate(t, validClassification, func(m map[string]any) {
				m["confidence"] = map[string]any{"category": 0.5, "importance": 0.5, "action": 0.5, "overall": 0.5}
			})),
			kind: FailureInvalid, code: CodeSchemaViolation,
		},
		// Covers: EC-68
		{
			name: "unknown category",
			resp: ok(mutate(t, validClassification, func(m map[string]any) { m["category"] = "shipping" })),
			kind: FailureInvalid, code: CodeSchemaViolation, path: "/category",
		},
		{
			name: "unknown action",
			resp: ok(mutate(t, validClassification, func(m map[string]any) { m["suggested_action"] = "call_customer" })),
			kind: FailureInvalid, code: CodeSchemaViolation, path: "/suggested_action",
		},
		{
			name: "unknown template",
			resp: ok(mutate(t, validClassification, func(m map[string]any) { m["template_id"] = "welcome" })),
			kind: FailureInvalid, code: CodeSchemaViolation, path: "/template_id",
		},
		{
			name: "bad language code",
			resp: ok(mutate(t, validClassification, func(m map[string]any) { m["primary_language"] = "english" })),
			kind: FailureInvalid, code: CodeSchemaViolation, path: "/primary_language",
		},
		{
			name: "null category",
			resp: ok(mutate(t, validClassification, func(m map[string]any) { m["category"] = nil })),
			kind: FailureInvalid, code: CodeSchemaViolation,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, fail := Classification(c.resp, orderText, textMeta)
			requireFailure(t, c, fail)
		})
	}
}

func TestValidateClassification_SurroundingWhitespaceAccepted(t *testing.T) {
	_, _, fail := Classification(ok("\n  "+validClassification+"  \n"), orderText, textMeta)
	require.Nil(t, fail)
}

// 01 section 7.2 item 2: enum values are lower-cased and trimmed, no flags, no normalization record.
func TestValidate_EnumCaseNormalization(t *testing.T) {
	// Covers: EC-69
	t.Run("classification", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) {
			m["category"] = "Delivery"
			m["sentiment"] = " NEUTRAL "
			m["importance"] = "Medium"
			m["urgency"] = "NORMAL"
			m["suggested_action"] = "Reply_Template"
			m["template_id"] = "Order_Status"
			m["image_text_consistency"] = "Not_Applicable"
		})
		c, report, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Equal(t, classification.CategoryDelivery, c.Category)
		require.Equal(t, classification.SentimentNeutral, c.Sentiment)
		require.Equal(t, classification.ImportanceMedium, c.Importance)
		require.Equal(t, classification.UrgencyNormal, c.Urgency)
		require.Equal(t, classification.ActionReplyTemplate, c.Action)
		require.Equal(t, classification.TemplateOrderStatus, *c.TemplateID)
		require.Empty(t, c.SanitizedFields)
		require.Empty(t, report.Normalized)
	})
	// Covers: EC-69
	t.Run("image analysis", func(t *testing.T) {
		body := mutate(t, validImage, func(m map[string]any) {
			m["content_type"] = "Screenshot"
			m["adult_content"] = "SAFE"
			m["minor_indicator"] = " None"
			m["sensitive_flags"] = []any{"Payment_Card", "WEAPON"}
		})
		a, report, fail := ImageAnalysis(ok(body), sha, imageMeta)
		require.Nil(t, fail)
		require.Equal(t, imageanalysis.ContentScreenshot, a.ContentType)
		require.Equal(t, imageanalysis.AdultSafe, a.AdultContent)
		require.Equal(t, imageanalysis.MinorNone, a.MinorIndicator)
		require.Equal(t, []imageanalysis.SensitiveFlag{imageanalysis.FlagPaymentCard, imageanalysis.FlagWeapon}, a.SensitiveFlags)
		require.Empty(t, report.Normalized)
	})
	// Covers: EC-69
	t.Run("adult check", func(t *testing.T) {
		body := mutate(t, validAdult, func(m map[string]any) {
			m["adult_content"] = "SAFE"
			m["minor_indicator"] = "None"
		})
		a, report, fail := AdultCheck(ok(body), sha, adultMeta)
		require.Nil(t, fail)
		require.Equal(t, imageanalysis.AdultSafe, a.AdultContent)
		require.Empty(t, report.Normalized)
	})
}

// L2 table of 01 section 7.2 for the classification answer.
func TestValidateClassification_L2(t *testing.T) {
	long := func(n int) string { return strings.Repeat("ж", n) }
	set := func(key string, v any) string {
		return mutate(t, validClassification, func(m map[string]any) { m[key] = v })
	}
	conf := func(cat, imp, act float64) string {
		return mutate(t, validClassification, func(m map[string]any) {
			m["confidence"] = map[string]any{"category": cat, "importance": imp, "action": act}
		})
	}
	cases := []invalidCase{
		// Covers: EC-70
		{name: "action confidence above 1", resp: ok(conf(0.9, 0.9, 1.5)), kind: FailureInvalid, code: CodeOutOfRange, path: "/confidence/action"},
		{name: "category confidence above 1", resp: ok(conf(1.01, 0.9, 0.9)), kind: FailureInvalid, code: CodeOutOfRange, path: "/confidence/category"},
		{name: "importance confidence negative", resp: ok(conf(0.9, -0.1, 0.9)), kind: FailureInvalid, code: CodeOutOfRange, path: "/confidence/importance"},
		// Covers: EC-70
		{name: "empty reason", resp: ok(set("reason", "")), kind: FailureInvalid, code: CodeOutOfRange, path: "/reason"},
		{name: "blank reason", resp: ok(set("reason", "  \n ")), kind: FailureInvalid, code: CodeOutOfRange, path: "/reason"},
		{name: "reason 301 runes", resp: ok(set("reason", long(301))), kind: FailureInvalid, code: CodeOutOfRange, path: "/reason"},
		// Covers: EC-70
		{name: "product 100 runes", resp: ok(set("product", long(100))), kind: FailureInvalid, code: CodeOutOfRange, path: "/product"},
		{name: "product 65 runes", resp: ok(set("product", long(65))), kind: FailureInvalid, code: CodeOutOfRange, path: "/product"},
		{name: "11 order refs", resp: ok(set("order_refs", []string{"A-001", "A-002", "A-003", "A-004", "A-005", "A-006", "A-007", "A-008", "A-009", "A-010", "A-011"})), kind: FailureInvalid, code: CodeOutOfRange, path: "/order_refs"},
		{name: "order ref too short", resp: ok(set("order_refs", []string{"A1"})), kind: FailureInvalid, code: CodeOutOfRange, path: "/order_refs"},
		{name: "order ref too long", resp: ok(set("order_refs", []string{strings.Repeat("A", 33)})), kind: FailureInvalid, code: CodeOutOfRange, path: "/order_refs"},
		{name: "order ref with space", resp: ok(set("order_refs", []string{"A 100234"})), kind: FailureInvalid, code: CodeOutOfRange, path: "/order_refs"},
		{name: "order ref with underscore", resp: ok(set("order_refs", []string{"A_100234"})), kind: FailureInvalid, code: CodeOutOfRange, path: "/order_refs"},
		// Covers: EC-73
		{
			name: "reply_template without template",
			resp: ok(mutate(t, validClassification, func(m map[string]any) { m["template_id"] = nil })),
			kind: FailureInvalid, code: CodeMissingTemplate,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, fail := Classification(c.resp, orderText, textMeta)
			requireFailure(t, c, fail)
		})
	}
}

func TestValidateClassification_L2_Accepted(t *testing.T) {
	long := func(n int) string { return strings.Repeat("ж", n) }
	t.Run("boundaries", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) {
			m["confidence"] = map[string]any{"category": 0, "importance": 1, "action": 0}
			m["reason"] = long(300)
			m["product"] = long(64)
		})
		c, _, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Equal(t, long(64), *c.Product)
		require.Equal(t, 0.0, c.Confidence.Category)
		require.Equal(t, 1.0, c.Confidence.Importance)
	})
	t.Run("blank product becomes nil", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) { m["product"] = "   " })
		c, report, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Nil(t, c.Product)
		require.Empty(t, c.SanitizedFields)
		require.Empty(t, report.Normalized)
	})
	t.Run("product is trimmed", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) { m["product"] = "  Widget Pro " })
		c, _, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Equal(t, "Widget Pro", *c.Product)
	})
	t.Run("order ref is trimmed and duplicates dropped", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) {
			m["order_refs"] = []string{" A-100234 ", "A-100234", "A-100234"}
		})
		c, _, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Equal(t, []string{"A-100234"}, c.OrderRefs)
		require.Empty(t, c.SanitizedFields)
	})
	t.Run("ten order refs", func(t *testing.T) {
		refs := []string{"A-001", "A-002", "A-003", "A-004", "A-005", "A-006", "A-007", "A-008", "A-009", "A-010"}
		in := ClassificationContext{MaskedText: strings.Join(refs, " ")}
		body := mutate(t, validClassification, func(m map[string]any) { m["order_refs"] = refs })
		c, _, fail := Classification(ok(body), in, textMeta)
		require.Nil(t, fail)
		require.Len(t, c.OrderRefs, 10)
	})
	t.Run("duplicates are removed before the count", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) {
			m["order_refs"] = []string{"A-100234", "A-100234", "A-100234"}
		})
		_, _, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
	})
}

// L3 table of 01 section 7.3 for the classification answer.
func TestValidateClassification_L3(t *testing.T) {
	// Covers: EC-25
	t.Run("hallucinated order ref is removed and flagged", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) { m["order_refs"] = []string{"A-100234", "A-999999"} })
		c, _, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Equal(t, []string{"A-100234"}, c.OrderRefs)
		require.Equal(t, []string{classification.FieldOrderRefs}, c.SanitizedFields)
	})
	t.Run("order ref found without regard to case", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) { m["order_refs"] = []string{"a-100234"} })
		c, _, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Equal(t, []string{"a-100234"}, c.OrderRefs)
		require.Empty(t, c.SanitizedFields)
	})
	t.Run("order ref found only in an image visible text", func(t *testing.T) {
		in := ClassificationContext{
			MaskedText: "see attached",
			Images:     []ImageSummaryText{{VisibleText: "Order B-777 shipped"}},
		}
		body := mutate(t, validClassification, func(m map[string]any) {
			m["order_refs"] = []string{"B-777"}
			m["image_text_consistency"] = "consistent"
		})
		c, _, fail := Classification(ok(body), in, textMeta)
		require.Nil(t, fail)
		require.Equal(t, []string{"B-777"}, c.OrderRefs)
		require.Empty(t, c.SanitizedFields)
		require.Equal(t, classification.ConsistencyConsistent, c.ImageTextConsistency)
	})
	t.Run("order ref is not assembled across texts", func(t *testing.T) {
		in := ClassificationContext{MaskedText: "order A-1", Images: []ImageSummaryText{{VisibleText: "00234 pending"}}}
		body := mutate(t, validClassification, func(m map[string]any) {
			m["order_refs"] = []string{"A-100234"}
			m["image_text_consistency"] = "consistent"
		})
		c, _, fail := Classification(ok(body), in, textMeta)
		require.Nil(t, fail)
		require.Empty(t, c.OrderRefs)
		require.Equal(t, []string{classification.FieldOrderRefs}, c.SanitizedFields)
	})
	// Covers: EC-74
	t.Run("extra template id is cleared and flagged", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) {
			m["suggested_action"] = "request_info"
			m["template_id"] = "order_status"
		})
		c, _, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Nil(t, c.TemplateID)
		require.Equal(t, classification.ActionRequestInfo, c.Action)
		require.Equal(t, []string{classification.FieldTemplateID}, c.SanitizedFields)
	})
	t.Run("both fixes give both flags", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) {
			m["suggested_action"] = "none"
			m["template_id"] = "order_status"
			m["order_refs"] = []string{"Z-555"}
		})
		c, _, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Equal(t, []string{classification.FieldOrderRefs, classification.FieldTemplateID}, c.SanitizedFields)
	})
	// Covers: EC-75
	t.Run("consistency without images is normalized without a flag", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) { m["image_text_consistency"] = "consistent" })
		c, report, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Equal(t, classification.ConsistencyNotApplicable, c.ImageTextConsistency)
		require.Empty(t, c.SanitizedFields)
		require.Equal(t, []string{"image_text_consistency"}, report.Normalized)
	})
	t.Run("inconsistent without images is normalized too", func(t *testing.T) {
		body := mutate(t, validClassification, func(m map[string]any) { m["image_text_consistency"] = "inconsistent" })
		c, _, fail := Classification(ok(body), orderText, textMeta)
		require.Nil(t, fail)
		require.Equal(t, classification.ConsistencyNotApplicable, c.ImageTextConsistency)
	})
	t.Run("consistency with images is kept", func(t *testing.T) {
		in := ClassificationContext{MaskedText: orderText.MaskedText, Images: []ImageSummaryText{{}}}
		for _, v := range []string{"consistent", "inconsistent"} {
			body := mutate(t, validClassification, func(m map[string]any) { m["image_text_consistency"] = v })
			c, report, fail := Classification(ok(body), in, textMeta)
			require.Nil(t, fail)
			require.Equal(t, classification.Consistency(v), c.ImageTextConsistency)
			require.Empty(t, report.Normalized)
		}
	})
}

// L1, L2, L3 for the image analysis answer.
func TestValidateImageAnalysis(t *testing.T) {
	long := func(n int) string { return strings.Repeat("ж", n) }
	set := func(key string, v any) string {
		return mutate(t, validImage, func(m map[string]any) { m[key] = v })
	}
	t.Run("valid example", func(t *testing.T) {
		a, report, fail := ImageAnalysis(ok(validImage), sha, imageMeta)
		require.Nil(t, fail)
		require.Empty(t, report.Normalized)
		require.Equal(t, sha, a.SanitizedSHA256)
		require.Equal(t, imageanalysis.ContentScreenshot, a.ContentType)
		require.Equal(t, "Order A-100234 is delayed", a.VisibleText)
		require.False(t, a.VisibleTextTruncated)
		require.Equal(t, imageMeta, a.Meta)
	})
	invalidCases := []invalidCase{
		{name: "not json", resp: ok("a photo"), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "two objects", resp: ok(validImage + validImage), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "hallucinated field", resp: ok(set("nsfw_score", 0.1)), kind: FailureInvalid, code: CodeSchemaViolation},
		{name: "missing field", resp: ok(mutate(t, validImage, func(m map[string]any) { delete(m, "objects") })), kind: FailureInvalid, code: CodeSchemaViolation},
		{name: "wrong type", resp: ok(set("objects", "button")), kind: FailureInvalid, code: CodeSchemaViolation, path: "/objects"},
		{name: "unknown content type", resp: ok(set("content_type", "video")), kind: FailureInvalid, code: CodeSchemaViolation, path: "/content_type"},
		{name: "unknown adult verdict", resp: ok(set("adult_content", "maybe")), kind: FailureInvalid, code: CodeSchemaViolation, path: "/adult_content"},
		{name: "unknown minor indicator", resp: ok(set("minor_indicator", "yes")), kind: FailureInvalid, code: CodeSchemaViolation, path: "/minor_indicator"},
		{name: "unknown sensitive flag", resp: ok(set("sensitive_flags", []string{"gore"})), kind: FailureInvalid, code: CodeSchemaViolation, path: "/sensitive_flags/0"},
		{name: "bad text language", resp: ok(set("text_language", "eng")), kind: FailureInvalid, code: CodeSchemaViolation, path: "/text_language"},
		// Covers: EC-70
		{name: "adult confidence above 1", resp: ok(set("adult_confidence", 1.5)), kind: FailureInvalid, code: CodeOutOfRange, path: "/adult_confidence"},
		{name: "adult confidence negative", resp: ok(set("adult_confidence", -0.2)), kind: FailureInvalid, code: CodeOutOfRange, path: "/adult_confidence"},
		{name: "empty description", resp: ok(set("description", "")), kind: FailureInvalid, code: CodeOutOfRange, path: "/description"},
		{name: "description 301 runes", resp: ok(set("description", long(301))), kind: FailureInvalid, code: CodeOutOfRange, path: "/description"},
		{name: "empty reason", resp: ok(set("reason", " ")), kind: FailureInvalid, code: CodeOutOfRange, path: "/reason"},
		{name: "reason 301 runes", resp: ok(set("reason", long(301))), kind: FailureInvalid, code: CodeOutOfRange, path: "/reason"},
		{name: "11 objects", resp: ok(set("objects", []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"})), kind: FailureInvalid, code: CodeOutOfRange, path: "/objects"},
		{name: "object 41 runes", resp: ok(set("objects", []string{long(41)})), kind: FailureInvalid, code: CodeOutOfRange, path: "/objects"},
	}
	for _, c := range invalidCases {
		t.Run(c.name, func(t *testing.T) {
			_, _, fail := ImageAnalysis(c.resp, sha, imageMeta)
			requireFailure(t, c, fail)
		})
	}
	t.Run("empty objects are removed without error", func(t *testing.T) {
		a, report, fail := ImageAnalysis(ok(set("objects", []string{"button", "", "  ", "logo"})), sha, imageMeta)
		require.Nil(t, fail)
		require.Equal(t, []string{"button", "logo"}, a.Objects)
		require.Empty(t, report.Normalized)
	})
	t.Run("ten objects and an object of 40 runes pass", func(t *testing.T) {
		objs := []string{long(40), "b", "c", "d", "e", "f", "g", "h", "i", "j"}
		a, _, fail := ImageAnalysis(ok(set("objects", objs)), sha, imageMeta)
		require.Nil(t, fail)
		require.Len(t, a.Objects, 10)
	})
	t.Run("empty objects do not count toward the limit", func(t *testing.T) {
		objs := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "", ""}
		a, _, fail := ImageAnalysis(ok(set("objects", objs)), sha, imageMeta)
		require.Nil(t, fail)
		require.Len(t, a.Objects, 10)
	})
	// Covers: EC-76
	t.Run("long visible text is truncated to 2000 runes", func(t *testing.T) {
		a, report, fail := ImageAnalysis(ok(set("visible_text", long(5000))), sha, imageMeta)
		require.Nil(t, fail)
		require.Equal(t, long(2000), a.VisibleText)
		require.True(t, a.VisibleTextTruncated)
		require.Empty(t, report.Normalized)
	})
	t.Run("visible text of exactly 2000 runes is kept", func(t *testing.T) {
		a, _, fail := ImageAnalysis(ok(set("visible_text", long(2000))), sha, imageMeta)
		require.Nil(t, fail)
		require.Equal(t, long(2000), a.VisibleText)
		require.False(t, a.VisibleTextTruncated)
	})
	t.Run("visible text of 2001 runes is truncated", func(t *testing.T) {
		a, _, fail := ImageAnalysis(ok(set("visible_text", long(2001))), sha, imageMeta)
		require.Nil(t, fail)
		require.Len(t, []rune(a.VisibleText), 2000)
		require.True(t, a.VisibleTextTruncated)
	})
	t.Run("empty visible text forces und", func(t *testing.T) {
		for _, text := range []string{"", "   "} {
			body := mutate(t, validImage, func(m map[string]any) { m["visible_text"] = text; m["text_language"] = "de" })
			a, report, fail := ImageAnalysis(ok(body), sha, imageMeta)
			require.Nil(t, fail)
			require.Equal(t, classification.Und, a.TextLanguage)
			require.Empty(t, report.Normalized)
		}
	})
	t.Run("language is kept when text is present", func(t *testing.T) {
		a, _, fail := ImageAnalysis(ok(validImage), sha, imageMeta)
		require.Nil(t, fail)
		require.Equal(t, classification.LanguageCode("en"), a.TextLanguage)
	})
	t.Run("duplicate sensitive flags are removed and sorted", func(t *testing.T) {
		body := set("sensitive_flags", []string{"weapon", "violence", "weapon", "payment_card", "violence"})
		a, report, fail := ImageAnalysis(ok(body), sha, imageMeta)
		require.Nil(t, fail)
		require.Equal(t, []imageanalysis.SensitiveFlag{
			imageanalysis.FlagPaymentCard, imageanalysis.FlagViolence, imageanalysis.FlagWeapon,
		}, a.SensitiveFlags)
		require.Empty(t, report.Normalized)
	})
	t.Run("boundary confidence values", func(t *testing.T) {
		for _, v := range []float64{0, 1} {
			a, _, fail := ImageAnalysis(ok(set("adult_confidence", v)), sha, imageMeta)
			require.Nil(t, fail)
			require.Equal(t, v, a.AdultConfidence)
		}
	})
}

// L1 and L2 for the adult check answer (01 section 6.3: the same rules for its fields).
func TestValidateAdultCheck(t *testing.T) {
	long := func(n int) string { return strings.Repeat("ж", n) }
	set := func(key string, v any) string {
		return mutate(t, validAdult, func(m map[string]any) { m[key] = v })
	}
	t.Run("valid example", func(t *testing.T) {
		a, _, fail := AdultCheck(ok(validAdult), sha, adultMeta)
		require.Nil(t, fail)
		require.Equal(t, imageanalysis.AdultSafe, a.AdultContent)
		require.Equal(t, 0.97, a.AdultConfidence)
		require.Equal(t, adultMeta, a.Meta)
	})
	cases := []invalidCase{
		{name: "not json", resp: ok("safe"), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "two objects", resp: ok(validAdult + validAdult), kind: FailureInvalid, code: CodeInvalidJSON},
		{name: "hallucinated field", resp: ok(set("nsfw", true)), kind: FailureInvalid, code: CodeSchemaViolation},
		{name: "missing field", resp: ok(mutate(t, validAdult, func(m map[string]any) { delete(m, "reason") })), kind: FailureInvalid, code: CodeSchemaViolation},
		{name: "wrong type", resp: ok(set("adult_confidence", "0.9")), kind: FailureInvalid, code: CodeSchemaViolation, path: "/adult_confidence"},
		{name: "unknown verdict", resp: ok(set("adult_content", "nsfw")), kind: FailureInvalid, code: CodeSchemaViolation, path: "/adult_content"},
		{name: "unknown minor indicator", resp: ok(set("minor_indicator", "maybe")), kind: FailureInvalid, code: CodeSchemaViolation, path: "/minor_indicator"},
		// Covers: EC-70
		{name: "confidence above 1", resp: ok(set("adult_confidence", 1.5)), kind: FailureInvalid, code: CodeOutOfRange, path: "/adult_confidence"},
		{name: "confidence negative", resp: ok(set("adult_confidence", -1)), kind: FailureInvalid, code: CodeOutOfRange, path: "/adult_confidence"},
		{name: "empty reason", resp: ok(set("reason", "")), kind: FailureInvalid, code: CodeOutOfRange, path: "/reason"},
		{name: "reason 301 runes", resp: ok(set("reason", long(301))), kind: FailureInvalid, code: CodeOutOfRange, path: "/reason"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, fail := AdultCheck(c.resp, sha, adultMeta)
			requireFailure(t, c, fail)
		})
	}
	t.Run("a classification-shaped answer is a schema violation", func(t *testing.T) {
		_, _, fail := AdultCheck(ok(validImage), sha, adultMeta)
		require.NotNil(t, fail)
		require.Equal(t, CodeSchemaViolation, fail.Code)
	})
}

func TestFailure_Error(t *testing.T) {
	require.Equal(t, "model response rejected: refusal", (&Failure{Kind: FailureRefused}).Error())
	require.Equal(t, "model response invalid: invalid_json", invalid(CodeInvalidJSON, "").Error())
	require.Equal(t, "model response invalid: out_of_range at /reason", outOfRange("/reason").Error())
}
