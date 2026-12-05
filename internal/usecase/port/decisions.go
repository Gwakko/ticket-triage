package port

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
)

// NewDecision is the decision of a ticket to store (01 section 5.3). There is at most one per
// ticket: a second insert for the same ticket fails.
type NewDecision struct {
	ID        uuid.UUID
	TicketID  uuid.UUID
	Decision  policy.Decision
	CreatedAt time.Time
}

// DecisionRepo persists decisions.
type DecisionRepo interface {
	Insert(ctx context.Context, d NewDecision) error
}

// ReviewLabels is the snapshot of the proposed labels of a review item (01 section 2.6, Proposed).
// All fields are empty when the ticket has no classification.
type ReviewLabels struct {
	Category   string
	Importance string
	Urgency    string
	IsClaim    bool
	Action     string
	TemplateID *string
}

// NewReviewItem is an open review item to store (version 1). There is one per ticket.
type NewReviewItem struct {
	ID       uuid.UUID
	TicketID uuid.UUID
	// Kind is the outcome of the decision (needs_human or needs_approval).
	Kind      policy.Outcome
	Priority  policy.Priority
	Proposed  ReviewLabels
	CreatedAt time.Time
}

// ReviewRepo persists review items.
type ReviewRepo interface {
	Insert(ctx context.Context, r NewReviewItem) error
}
