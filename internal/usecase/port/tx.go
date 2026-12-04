package port

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
)

// Sentinel errors of the repositories.
var (
	// ErrNotFound means the requested row does not exist.
	ErrNotFound = errors.New("not found")
	// ErrIdempotencyConflict means a ticket with the same (submitted_by, idempotency_key) already exists.
	ErrIdempotencyConflict = errors.New("idempotency key conflict")
)

// TxRunner runs fn in one database transaction (READ COMMITTED). The transaction commits when fn
// returns nil and rolls back otherwise. fn may be called once per transaction attempt only; the
// runner never retries.
type TxRunner interface {
	InTx(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error
}

// Tx gives access to the repositories bound to one transaction.
type Tx struct {
	Tickets     TicketRepo
	Attachments AttachmentRepo
	Jobs        JobRepo
	Outbox      OutboxRepo
	Audit       AuditRepo
}

// TicketRepo persists tickets.
type TicketRepo interface {
	// FindByIdempotencyKey returns the ticket submitted by the key owner under the idempotency key,
	// or ErrNotFound.
	FindByIdempotencyKey(ctx context.Context, submittedBy string, key ticket.IdempotencyKey) (ticket.Ticket, error)
	// FindDuplicate returns the id of the earliest ticket of the customer with the same content hash
	// created at or after since, or nil.
	FindDuplicate(ctx context.Context, customer ticket.CustomerID, content [32]byte, since time.Time) (*uuid.UUID, error)
	// Insert stores a new ticket. A violation of the idempotency uniqueness yields ErrIdempotencyConflict.
	Insert(ctx context.Context, t ticket.Ticket) error
}

// AttachmentRepo persists attachments.
type AttachmentRepo interface {
	// Insert stores a new pending attachment; originalBlobKey is the BlobStore key of its original bytes.
	Insert(ctx context.Context, a attachment.Attachment, originalBlobKey string, now time.Time) error
}

// NewJob describes a job to enqueue.
type NewJob struct {
	ID          uuid.UUID
	TicketID    uuid.UUID
	MaxAttempts int
	RunAt       time.Time
	CreatedAt   time.Time
}

// JobRepo persists queue jobs.
type JobRepo interface {
	// EnqueueProcessTicket inserts a queued process_ticket job.
	EnqueueProcessTicket(ctx context.Context, j NewJob) error
	// JobQueue operations bound to the transaction, for example Complete inside a finalization.
	JobQueue
}

// OutboxEvent is an event stored for later publication. Payload is the event data of
// docs/spec/04_api.md section 6; it never contains ticket text.
type OutboxEvent struct {
	ID          uuid.UUID
	Type        string
	AggregateID uuid.UUID
	Payload     map[string]any
	CreatedAt   time.Time
}

// OutboxRepo persists outbox events.
type OutboxRepo interface {
	Add(ctx context.Context, e OutboxEvent) error
}

// Audit actor types.
const (
	ActorTypeSystem = "system"
	ActorTypeAPIKey = "api_key"
	ActorIDSystem   = "system"
)

// AuditEntry is one append-only audit record. Details hold codes, ids, versions and numbers only.
type AuditEntry struct {
	OccurredAt   time.Time
	ActorType    string
	ActorID      string
	Action       string
	TicketID     *uuid.UUID
	ReviewID     *uuid.UUID
	AttachmentID *uuid.UUID
	Details      map[string]string
}

// AuditRepo appends audit records.
type AuditRepo interface {
	Append(ctx context.Context, e AuditEntry) error
}
