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
	AuditLog    AuditReader

	Classifications ClassificationRepo
	LLMCalls        LLMCallRepo
	Decisions       DecisionRepo
	Reviews         ReviewRepo
	ImageAnalyses   ImageAnalysisRepo
	Webhooks        WebhookRepo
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
	// Get returns the ticket or ErrNotFound.
	Get(ctx context.Context, id uuid.UUID) (ticket.Ticket, error)
	// GetForUpdate returns the ticket and locks its row until the end of the transaction
	// (SELECT ... FOR UPDATE), or ErrNotFound.
	GetForUpdate(ctx context.Context, id uuid.UUID) (ticket.Ticket, error)
	// UpdateState stores the mutable state of the ticket (status, cancel_requested_at, decided_at,
	// version, updated_at). It returns ErrNotFound when the ticket does not exist.
	UpdateState(ctx context.Context, t ticket.Ticket) error
}

// AttachmentView is the part of an attachment that ticket reads need.
type AttachmentView struct {
	ID           uuid.UUID
	Ordinal      int
	Filename     string
	State        attachment.State
	FinalVerdict *attachment.Verdict
}

// AttachmentRepo persists attachments.
type AttachmentRepo interface {
	// Insert stores a new pending attachment; originalBlobKey is the BlobStore key of its original bytes.
	Insert(ctx context.Context, a attachment.Attachment, originalBlobKey string, now time.Time) error
	// ListByTicket returns the attachments of a ticket ordered by ordinal.
	ListByTicket(ctx context.Context, ticketID uuid.UUID) ([]AttachmentView, error)
	// Get returns the attachment with the keys of its files, or ErrNotFound.
	Get(ctx context.Context, id uuid.UUID) (AttachmentRecord, error)
	// SetReviewState moves an attachment from one state to another when a reviewer closes a review
	// (restricted or quarantined to clear, clear or restricted to quarantined). It reports false
	// when the attachment is not in the from state.
	SetReviewState(ctx context.Context, id uuid.UUID, from, to attachment.State, now time.Time) (bool, error)
	// ListRecords returns the attachments of a ticket with the keys of their files, ordered by ordinal.
	ListRecords(ctx context.Context, ticketID uuid.UUID) ([]AttachmentRecord, error)
	// SaveSanitized stores the sanitized data of a pending attachment (the state stays pending,
	// 03 section 3.2 step 9) and its Animated flag, which only the decoder knows. It reports false
	// when the attachment is not pending.
	SaveSanitized(ctx context.Context, id uuid.UUID, s attachment.Sanitized, blobKey string, animated bool, now time.Time) (bool, error)
	// MarkRejected moves a pending attachment to rejected with the code; false when it is not pending.
	MarkRejected(ctx context.Context, id uuid.UUID, code attachment.RejectCode, now time.Time) (bool, error)
	// MarkSkipped moves a pending attachment to skipped with the code; false when it is not pending.
	MarkSkipped(ctx context.Context, id uuid.UUID, code attachment.SkipCode, now time.Time) (bool, error)
	// SetOutcome moves a sanitized pending attachment to clear, restricted or quarantined (03
	// section 8.1 step 3). The final verdict is nil when no analysis was obtained; false is returned
	// when the attachment is not pending.
	SetOutcome(ctx context.Context, id uuid.UUID, state attachment.State, verdict *attachment.Verdict, now time.Time) (bool, error)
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
	// CancelQueuedForTicket sets the queued job of the ticket to cancelled and reports whether
	// there was one. A running job is left alone: its worker observes the cancelled ticket.
	CancelQueuedForTicket(ctx context.Context, ticketID uuid.UUID, now time.Time) (bool, error)
	// HoldsLease reports whether the job is still running under the lease token, and keeps the job
	// row locked until the end of the transaction, so that the lease cannot be taken over while the
	// transaction writes a result (fencing, 03 section 5.2). false means: roll back.
	HoldsLease(ctx context.Context, id, token uuid.UUID) (bool, error)
	// CancelLeased sets the running job to cancelled (the worker observed a cancelled ticket, 03
	// section 8.3). It is fenced by the lease token and reports false when the lease is not held.
	CancelLeased(ctx context.Context, id, token uuid.UUID, now time.Time) (bool, error)
	// CompleteWithCode marks the running job done and records the failure code of the step that
	// ended with a decision instead of a result (last_error_code). It is fenced like Complete.
	CompleteWithCode(ctx context.Context, id, token uuid.UUID, now time.Time, code string) (bool, error)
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

// PendingEvent is an outbox event that has not been published yet.
type PendingEvent struct {
	OutboxEvent
	// Attempts is the number of failed publication attempts so far.
	Attempts int
}

// OutboxRepo persists outbox events and serves the relay.
type OutboxRepo interface {
	Add(ctx context.Context, e OutboxEvent) error
	// LockPending returns up to limit unpublished events whose next attempt is due (at or before
	// now), ordered by creation time, and locks them for the transaction (FOR UPDATE SKIP LOCKED).
	LockPending(ctx context.Context, now time.Time, limit int) ([]PendingEvent, error)
	// MarkPublished sets published_at of the event.
	MarkPublished(ctx context.Context, id uuid.UUID, now time.Time) error
	// MarkFailed records a failed attempt: the new attempts counter, the next attempt time and a
	// short error text (never ticket content).
	MarkFailed(ctx context.Context, id uuid.UUID, attempts int, nextAttemptAt time.Time, lastError string) error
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

// AuditReader reads the audit log (04 section 2.8).
type AuditReader interface {
	// ListByTicket returns up to limit entries of the ticket with id greater than afterID, ordered by id.
	ListByTicket(ctx context.Context, ticketID uuid.UUID, afterID int64, limit int) ([]AuditRecord, error)
}

// AuditRecord is a stored audit entry.
type AuditRecord struct {
	ID int64
	AuditEntry
}
