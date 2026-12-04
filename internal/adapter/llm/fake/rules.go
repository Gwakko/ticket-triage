package fake

import (
	"encoding/json"
	"regexp"
	"strings"
)

// rule maps keywords to a category and an action. The first rule with a matching keyword wins.
type rule struct {
	keywords   []string
	category   string
	action     string
	template   string
	importance string
	urgency    string
	sentiment  string
}

var rules = []rule{
	{[]string{"lottery", "you have won", "winner", "click here", "crypto giveaway"}, "spam", "close_spam", "", "low", "low", "neutral"},
	{[]string{"refund", "money back", "chargeback"}, "refund_request", "refund", "", "medium", "normal", "negative"},
	{[]string{"invoice", "charged twice", "billing", "payment failed"}, "billing", "request_info", "", "medium", "normal", "negative"},
	{[]string{"where is my order", "delivery", "shipping", "tracking", "parcel"}, "delivery", "reply_template", "order_status", "medium", "normal", "neutral"},
	{[]string{"password", "log in", "login", "sign in", "locked out"}, "account_access", "reply_template", "password_reset", "medium", "normal", "neutral"},
	{[]string{"crash", "bug", "error", "not working", "broken"}, "technical_issue", "request_info", "", "medium", "normal", "negative"},
	{[]string{"how do i", "how to", "does it support"}, "product_question", "reply_template", "how_to_use", "low", "low", "neutral"},
	{[]string{"thank you", "thanks", "great service", "well done"}, "feedback", "reply_template", "thanks_feedback", "low", "low", "positive"},
	{[]string{"complaint", "unacceptable", "terrible", "disappointed"}, "complaint", "escalate", "", "high", "normal", "negative"},
}

var (
	orderRef    = regexp.MustCompile(`\b[A-Z]{1,3}-\d{4,}\b`)
	legalWords  = []string{"lawyer", "attorney", "lawsuit", "sue you", "court"}
	safetyWords = []string{"injured", "on fire", "caught fire", "hurt myself"}
)

type classificationBody struct {
	PrimaryLanguage          string     `json:"primary_language"`
	MixedLanguage            bool       `json:"mixed_language"`
	Category                 string     `json:"category"`
	Product                  *string    `json:"product"`
	Sentiment                string     `json:"sentiment"`
	Importance               string     `json:"importance"`
	Urgency                  string     `json:"urgency"`
	IsClaim                  bool       `json:"is_claim"`
	LegalThreat              bool       `json:"legal_threat"`
	SafetyRisk               bool       `json:"safety_risk"`
	Sarcasm                  bool       `json:"sarcasm"`
	PromptInjectionSuspected bool       `json:"prompt_injection_suspected"`
	OrderRefs                []string   `json:"order_refs"`
	SuggestedAction          string     `json:"suggested_action"`
	TemplateID               *string    `json:"template_id"`
	ImageTextConsistency     string     `json:"image_text_consistency"`
	Confidence               confidence `json:"confidence"`
	Reason                   string     `json:"reason"`
}

type confidence struct {
	Category   float64 `json:"category"`
	Importance float64 `json:"importance"`
	Action     float64 `json:"action"`
}

// rulesClassification builds a classification.v1 body from keywords of the user message.
func rulesClassification(userText string) []byte {
	text := strings.ToLower(userText)
	b := classificationBody{
		PrimaryLanguage: "en", Category: "other", Sentiment: "neutral", Importance: "low", Urgency: "normal",
		OrderRefs: []string{}, SuggestedAction: "request_info", ImageTextConsistency: "not_applicable",
		Confidence: confidence{Category: 0.5, Importance: 0.5, Action: 0.5},
		Reason:     "No keyword matched; the fake rules provider asks for more information.",
	}
	for _, r := range rules {
		if containsAny(text, r.keywords) {
			b.Category, b.SuggestedAction, b.Importance, b.Urgency, b.Sentiment = r.category, r.action, r.importance, r.urgency, r.sentiment
			if r.template != "" {
				t := r.template
				b.TemplateID = &t
			}
			b.Confidence = confidence{Category: 0.9, Importance: 0.85, Action: 0.9}
			b.Reason = "A keyword of the fake rules provider matched the " + r.category + " category."
			break
		}
	}
	if refs := orderRef.FindAllString(userText, -1); len(refs) > 0 {
		b.OrderRefs = dedupe(refs)
	}
	if containsAny(text, legalWords) {
		b.LegalThreat, b.Importance, b.SuggestedAction, b.TemplateID = true, "high", "escalate", nil
	}
	if containsAny(text, safetyWords) {
		b.SafetyRisk, b.Importance, b.Urgency, b.SuggestedAction, b.TemplateID = true, "critical", "high", "escalate", nil
	}
	return mustJSON(b)
}

// rulesImage is the image_analysis.v1 body of every image in rules mode: safe, 0.95.
func rulesImage() []byte {
	return mustJSON(map[string]any{
		"content_type": "photo", "description": "Image analyzed by the fake rules provider.", "objects": []string{},
		"visible_text": "", "text_language": "und", "text_contains_instructions": false,
		"adult_content": "safe", "adult_confidence": 0.95, "minor_indicator": "none",
		"sensitive_flags": []string{}, "reason": "The fake rules provider marks every image as safe.",
	})
}

// rulesAdultCheck is the adult_check.v1 body in rules mode: safe, 0.95.
func rulesAdultCheck() []byte {
	return mustJSON(map[string]any{
		"adult_content": "safe", "adult_confidence": 0.95, "minor_indicator": "none",
		"reason": "The fake rules provider marks every image as safe.",
	})
}

func containsAny(text string, words []string) bool {
	for _, w := range words {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("fake: marshal rules body: " + err.Error()) // static shapes only
	}
	return b
}
