package port

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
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
	// GetByTicket returns the decision of the ticket, or ErrNotFound.
	GetByTicket(ctx context.Context, ticketID uuid.UUID) (policy.Decision, error)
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

// ReviewSummary is a row of the review queue: the item and the reasons of the decision of its ticket.
type ReviewSummary struct {
	review.ReviewItem
	Reasons []string
}

// ReviewKey is the sort key of a queue row, the position a cursor points at. For an open queue
// (priority_rank DESC, created_at ASC, id ASC) At is created_at and Rank is the priority rank; for
// a resolved queue (resolved_at DESC, id DESC) At is resolved_at and Rank is not used.
type ReviewKey struct {
	Rank int
	At   time.Time
	ID   uuid.UUID
}

// ReviewQuery selects a page of the queue (04 section 2.4). After is the key of the last row of
// the previous page, nil for the first page; Limit is the page size.
type ReviewQuery struct {
	Status   review.Status
	Priority *review.Priority
	After    *ReviewKey
	Limit    int
}

// ReviewRepo persists review items.
type ReviewRepo interface {
	Insert(ctx context.Context, r NewReviewItem) error
	// Get returns the item or ErrNotFound.
	Get(ctx context.Context, id uuid.UUID) (review.ReviewItem, error)
	// GetForUpdate returns the item and locks its row until the end of the transaction.
	GetForUpdate(ctx context.Context, id uuid.UUID) (review.ReviewItem, error)
	// GetByTicket returns the item of the ticket or ErrNotFound.
	GetByTicket(ctx context.Context, ticketID uuid.UUID) (review.ReviewItem, error)
	// SaveResolution stores the closing of an open item (status, version, resolution, final,
	// verdicts, resolver, time, note, idempotency key and hash). It returns ErrNotFound when the
	// item is not open.
	SaveResolution(ctx context.Context, r review.ReviewItem) error
	// List returns up to q.Limit rows in the order of the queue (open: priority_rank DESC,
	// created_at, id; resolved: resolved_at DESC, id DESC) after q.After.
	List(ctx context.Context, q ReviewQuery) ([]ReviewSummary, error)
}
