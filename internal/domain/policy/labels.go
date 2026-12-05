package policy

import (
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// Labels are the effective labels of a ticket (02 section 1.1): the classification the policy
// decided on, with importance and urgency taken as the maximum of both tiers and the flags as the
// logical OR. They are the data of the outbox event ticket.classified and of the proposal of a
// review item.
type Labels struct {
	Category        classification.Category
	Importance      classification.Importance
	Urgency         classification.Urgency
	IsClaim         bool
	Action          classification.Action
	TemplateID      *classification.TemplateID
	PrimaryLanguage classification.LanguageCode
	// Meta is the meta of the result the labels come from: Strong when there is one, else Fast.
	Meta resultmeta.ResultMeta
}

// EffectiveLabels returns the effective labels of fast and strong (strong may be nil). fast must
// not be nil.
func EffectiveLabels(fast, strong *classification.Classification) Labels {
	e := effectiveOf(fast, strong)
	meta := fast.Meta
	if strong != nil {
		meta = strong.Meta
	}
	return Labels{
		Category: e.category, Importance: e.importance, Urgency: e.urgency, IsClaim: e.isClaim,
		Action: e.action, TemplateID: e.templateID, PrimaryLanguage: e.language, Meta: meta,
	}
}
