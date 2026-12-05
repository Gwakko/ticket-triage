package port

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// StoredClassification is a classification row as it was saved.
type StoredClassification struct {
	ID uuid.UUID
	// CopiedFrom is the classification this one was copied from (a duplicate ticket, 03 section 4.4).
	CopiedFrom     *uuid.UUID
	Classification classification.Classification
	CreatedAt      time.Time
}

// NewClassification is a classification to save. Its tier, route, provider, model and versions are
// the ones of Classification.Meta.
type NewClassification struct {
	ID             uuid.UUID
	TicketID       uuid.UUID
	Classification classification.Classification
	CopiedFrom     *uuid.UUID
	CreatedAt      time.Time
}

// ClassificationRepo persists the classifications of tickets (01 section 5.2).
type ClassificationRepo interface {
	// ListForTicket returns the classifications of the ticket saved for the given prompt and schema
	// versions, ordered by tier (fast before strong).
	ListForTicket(ctx context.Context, ticketID uuid.UUID, promptVersion, schemaVersion string) ([]StoredClassification, error)
	// ListAll returns the newest classification of each tier of the ticket whatever its prompt and
	// schema versions, ordered by tier (fast before strong).
	ListAll(ctx context.Context, ticketID uuid.UUID) ([]StoredClassification, error)
	// Insert saves a classification. It reports false and changes nothing when the ticket already has
	// one for the same tier and versions (INSERT ... ON CONFLICT DO NOTHING).
	Insert(ctx context.Context, c NewClassification) (bool, error)
}

// LLMCall is one llm_calls row (01 section 5.2): accounting of one attempt, without content.
type LLMCall struct {
	ID       uuid.UUID
	TicketID uuid.UUID
	// Step is classify, image or adult_check; Stage is the routing stage of the route called.
	Step  string
	Stage string
	// AttachmentID is set for the image steps.
	AttachmentID   *uuid.UUID
	Tier           resultmeta.Tier
	Provider       string
	RouteID        resultmeta.RouteID
	RoutingVersion string
	FallbackDepth  int
	ModelID        string
	PromptVersion  string
	// Attempt is the number of the attempt with an answer within the step (1 to 3, 03 section 6.4).
	// Retries inside one call (03 section 6.2) share the number of their attempt; their order is
	// the order of created_at and id.
	Attempt           int
	Outcome           CallOutcome
	HTTPStatus        int // 0 when there was no HTTP response
	InputTokens       int
	OutputTokens      int
	CacheReadTokens   int
	LatencyMS         int
	ProviderRequestID string
	CreatedAt         time.Time
}

// LLMCallRepo persists LLM accounting.
type LLMCallRepo interface {
	Insert(ctx context.Context, c LLMCall) error
	// UsedTokens returns the sum of input and output tokens of all calls of the ticket (03 section 6.5).
	UsedTokens(ctx context.Context, ticketID uuid.UUID) (int, error)
	// RoutingVersionsSince returns the distinct routing versions of the calls made at or after
	// since, with the number of calls and the time of the last one, newest last call first.
	RoutingVersionsSince(ctx context.Context, since time.Time) ([]RoutingVersionUse, error)
}

// RoutingVersionUse is one routing version seen in llm_calls (04 section 2.10).
type RoutingVersionUse struct {
	RoutingVersion string
	Calls          int
	LastCallAt     time.Time
}
