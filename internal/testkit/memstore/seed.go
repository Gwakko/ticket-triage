package memstore

import (
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
)

// NewClassification builds a valid classification of the tier: delivery, reply_template with
// order_status, medium importance, normal urgency, language en, confidence 0.95, routing r1. The
// route is fake.fast.classify or fake.strong.classify by tier. mut adjusts the fields first.
func NewClassification(tier resultmeta.Tier, mut ...func(*classification.Fields)) classification.Classification {
	tmpl := classification.TemplateOrderStatus
	f := classification.Fields{
		PrimaryLanguage: "en", Category: classification.CategoryDelivery, Sentiment: classification.SentimentNeutral,
		Importance: classification.ImportanceMedium, Urgency: classification.UrgencyNormal,
		Action: classification.ActionReplyTemplate, TemplateID: &tmpl,
		ImageTextConsistency: classification.ConsistencyNotApplicable,
		Confidence:           classification.Confidence{Category: 0.95, Importance: 0.95, Action: 0.95},
		Reason:               "the customer asks where the parcel is",
	}
	for _, m := range mut {
		m(&f)
	}
	route := resultmeta.RouteID("fake.fast.classify")
	if tier == resultmeta.TierStrong {
		route = "fake.strong.classify"
	}
	c, err := classification.New(f, resultmeta.ResultMeta{
		Tier: tier, RouteID: route, Provider: "fake", ModelID: "fake-" + string(tier), PromptVersion: "classify.v1",
		SchemaVersion: "classification.v1", RoutingVersion: "r1",
	})
	if err != nil {
		panic(err)
	}
	return c
}

// AddClassification stores a classification of a ticket.
func (s *Store) AddClassification(ticketID uuid.UUID, c classification.Classification, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := uuid.NewV7()
	if err != nil {
		panic(err)
	}
	s.Classifications = append(s.Classifications, ClassificationRow{
		TicketID:             ticketID,
		StoredClassification: portStored(id, c, at),
	})
}

// AddDecision stores the decision of a ticket.
func (s *Store) AddDecision(ticketID uuid.UUID, d policy.Decision, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := uuid.NewV7()
	if err != nil {
		panic(err)
	}
	s.Decisions = append(s.Decisions, newDecision(id, ticketID, d, at))
}

// AddReview stores an open review item of the ticket created at the given time, with a decision
// of that kind carrying the reasons.
func (s *Store) AddReview(t ticket.Ticket, kind review.Kind, priority review.Priority, proposed review.Labels, createdAt time.Time, reasons ...policy.ReasonCode) review.ReviewItem {
	id, err := uuid.NewV7()
	if err != nil {
		panic(err)
	}
	item, err := review.NewItem(id, t.ID, kind, priority, proposed, createdAt)
	if err != nil {
		panic(err)
	}
	p := policy.Priority(priority)
	s.AddDecision(t.ID, policy.Decision{
		Outcome: policy.Outcome(kind), Reasons: reasons, Priority: &p, Action: proposed.Action, PolicyVersion: "p1",
	}, createdAt)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ReviewItems = append(s.ReviewItems, item)
	return item
}
