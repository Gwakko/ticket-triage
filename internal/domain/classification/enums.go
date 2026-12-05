// Package classification holds the ticket classification value object and its enumerations.
package classification

import (
	"fmt"
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

func invalidEnum[T ~string](name, got string, all []T) error {
	return fmt.Errorf("invalid %s %q: want one of %v", name, got, all)
}

// LanguageCode is a two-letter lower-case language code or "und" (undetermined).
type LanguageCode string

// Und is the code for an undetermined language.
const Und LanguageCode = "und"

// Valid reports whether c matches ^[a-z]{2}$ or is "und".
func (c LanguageCode) Valid() bool {
	if c == Und {
		return true
	}
	return len(c) == 2 && c[0] >= 'a' && c[0] <= 'z' && c[1] >= 'a' && c[1] <= 'z'
}

// ParseLanguageCode converts a string to a LanguageCode.
func ParseLanguageCode(s string) (LanguageCode, error) {
	c := LanguageCode(s)
	if !c.Valid() {
		return "", fmt.Errorf("invalid language code %q: want ^[a-z]{2}$ or und", s)
	}
	return c, nil
}

// Category is the ticket category.
type Category string

// Category values.
const (
	CategoryBilling        Category = "billing"
	CategoryRefundRequest  Category = "refund_request"
	CategoryDelivery       Category = "delivery"
	CategoryTechnicalIssue Category = "technical_issue"
	CategoryAccountAccess  Category = "account_access"
	CategoryProductQuery   Category = "product_question"
	CategoryComplaint      Category = "complaint"
	CategoryFeedback       Category = "feedback"
	CategorySpam           Category = "spam"
	CategoryOther          Category = "other"
)

var categories = []Category{
	CategoryBilling, CategoryRefundRequest, CategoryDelivery, CategoryTechnicalIssue, CategoryAccountAccess,
	CategoryProductQuery, CategoryComplaint, CategoryFeedback, CategorySpam, CategoryOther,
}

// Valid reports whether c is a known category.
func (c Category) Valid() bool { return slices.Contains(categories, c) }

// ParseCategory converts a string to a Category.
func ParseCategory(s string) (Category, error) {
	v := Category(s)
	if !v.Valid() {
		return "", invalidEnum("category", s, categories)
	}
	return v, nil
}

// Sentiment is the customer sentiment.
type Sentiment string

// Sentiment values.
const (
	SentimentNegative Sentiment = "negative"
	SentimentNeutral  Sentiment = "neutral"
	SentimentPositive Sentiment = "positive"
	SentimentMixed    Sentiment = "mixed"
)

var sentiments = []Sentiment{SentimentNegative, SentimentNeutral, SentimentPositive, SentimentMixed}

// Valid reports whether s is a known sentiment.
func (s Sentiment) Valid() bool { return slices.Contains(sentiments, s) }

// ParseSentiment converts a string to a Sentiment.
func ParseSentiment(s string) (Sentiment, error) {
	v := Sentiment(s)
	if !v.Valid() {
		return "", invalidEnum("sentiment", s, sentiments)
	}
	return v, nil
}

// Importance is the ticket importance (ordered: low < medium < high < critical).
type Importance string

// Importance values.
const (
	ImportanceLow      Importance = "low"
	ImportanceMedium   Importance = "medium"
	ImportanceHigh     Importance = "high"
	ImportanceCritical Importance = "critical"
)

var importances = []Importance{ImportanceLow, ImportanceMedium, ImportanceHigh, ImportanceCritical}

// Valid reports whether i is a known importance.
func (i Importance) Valid() bool { return slices.Contains(importances, i) }

// Rank returns the position in the order (low = 1 ... critical = 4), 0 for an unknown value.
func (i Importance) Rank() int { return slices.Index(importances, i) + 1 }

// ParseImportance converts a string to an Importance.
func ParseImportance(s string) (Importance, error) {
	v := Importance(s)
	if !v.Valid() {
		return "", invalidEnum("importance", s, importances)
	}
	return v, nil
}

// Urgency is the ticket urgency (ordered: low < normal < high).
type Urgency string

// Urgency values.
const (
	UrgencyLow    Urgency = "low"
	UrgencyNormal Urgency = "normal"
	UrgencyHigh   Urgency = "high"
)

var urgencies = []Urgency{UrgencyLow, UrgencyNormal, UrgencyHigh}

// Valid reports whether u is a known urgency.
func (u Urgency) Valid() bool { return slices.Contains(urgencies, u) }

// Rank returns the position in the order (low = 1 ... high = 3), 0 for an unknown value.
func (u Urgency) Rank() int { return slices.Index(urgencies, u) + 1 }

// ParseUrgency converts a string to an Urgency.
func ParseUrgency(s string) (Urgency, error) {
	v := Urgency(s)
	if !v.Valid() {
		return "", invalidEnum("urgency", s, urgencies)
	}
	return v, nil
}

// Action is the suggested action.
type Action string

// Action values.
const (
	ActionReplyTemplate Action = "reply_template"
	ActionRequestInfo   Action = "request_info"
	ActionRefund        Action = "refund"
	ActionCloseSpam     Action = "close_spam"
	ActionEscalate      Action = "escalate"
	ActionNone          Action = "none"
)

var actions = []Action{
	ActionReplyTemplate, ActionRequestInfo, ActionRefund, ActionCloseSpam, ActionEscalate, ActionNone,
}

// Valid reports whether a is a known action.
func (a Action) Valid() bool { return slices.Contains(actions, a) }

// RequiresTemplate reports whether the action needs a template id.
func (a Action) RequiresTemplate() bool { return a == ActionReplyTemplate }

// ParseAction converts a string to an Action.
func ParseAction(s string) (Action, error) {
	v := Action(s)
	if !v.Valid() {
		return "", invalidEnum("action", s, actions)
	}
	return v, nil
}

// TemplateID is a reply template identifier.
type TemplateID string

// TemplateID values.
const (
	TemplateOrderStatus    TemplateID = "order_status"
	TemplateDeliveryTimes  TemplateID = "delivery_times"
	TemplatePasswordReset  TemplateID = "password_reset"
	TemplateRefundPolicy   TemplateID = "refund_policy"
	TemplateHowToUse       TemplateID = "how_to_use"
	TemplateThanksFeedback TemplateID = "thanks_feedback"
)

var templateIDs = []TemplateID{
	TemplateOrderStatus, TemplateDeliveryTimes, TemplatePasswordReset, TemplateRefundPolicy,
	TemplateHowToUse, TemplateThanksFeedback,
}

// Valid reports whether t is a known template id.
func (t TemplateID) Valid() bool { return slices.Contains(templateIDs, t) }

// ParseTemplateID converts a string to a TemplateID.
func ParseTemplateID(s string) (TemplateID, error) {
	v := TemplateID(s)
	if !v.Valid() {
		return "", invalidEnum("template_id", s, templateIDs)
	}
	return v, nil
}

// Consistency tells whether the image content agrees with the ticket text.
type Consistency string

// Consistency values.
const (
	ConsistencyConsistent    Consistency = "consistent"
	ConsistencyInconsistent  Consistency = "inconsistent"
	ConsistencyNotApplicable Consistency = "not_applicable"
)

var consistencies = []Consistency{ConsistencyConsistent, ConsistencyInconsistent, ConsistencyNotApplicable}

// Valid reports whether c is a known value.
func (c Consistency) Valid() bool { return slices.Contains(consistencies, c) }

// ParseConsistency converts a string to a Consistency.
func ParseConsistency(s string) (Consistency, error) {
	v := Consistency(s)
	if !v.Valid() {
		return "", invalidEnum("image_text_consistency", s, consistencies)
	}
	return v, nil
}

// Tier is the level of a classification: fast (stage ticket_classify) or strong (ticket_escalate).
// It is the same type as the result meta tier, restricted by Classification's constructor.
type Tier = resultmeta.Tier

// Tier values of a classification.
const (
	TierFast   = resultmeta.TierFast
	TierStrong = resultmeta.TierStrong
)

// Categories returns every category in declaration order.
func Categories() []Category { return slices.Clone(categories) }

// Actions returns every action in declaration order.
func Actions() []Action { return slices.Clone(actions) }

// TemplateIDs returns every template id in declaration order.
func TemplateIDs() []TemplateID { return slices.Clone(templateIDs) }
