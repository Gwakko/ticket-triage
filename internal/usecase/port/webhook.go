package port

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Webhook delivery statuses (docs/spec/01_domain_and_schemas.md section 5.4).
const (
	WebhookPending   = "pending"
	WebhookDelivered = "delivered"
	WebhookDead      = "dead"
)

// Dead-letter reasons (01 section 5.4).
const (
	DeadMaxAttempts      = "max_attempts"
	DeadRejected         = "rejected_by_recipient"
	DeadPayloadTooLarge  = "payload_too_large"
	DeadRecipientRemoved = "recipient_removed"
	DeadBlockedAddress   = "blocked_address"

	// AuditWebhookDeadLettered is the audit action written with every dead letter.
	AuditWebhookDeadLettered = "webhook.dead_lettered"
)

// Error codes stored in last_error_code and returned by a WebhookSender. They are codes, never
// text of the recipient's answer.
const (
	WebhookErrTimeout          = "timeout"
	WebhookErrNetwork          = "network_error"
	WebhookErrTLS              = "tls_error"
	WebhookErrBlockedAddress   = "blocked_address"
	WebhookErrRedirect         = "redirect_not_followed"
	WebhookErrPayloadTooLarge  = "payload_too_large"
	WebhookErrHTTPStatus       = "http_status"
	WebhookErrUnknownRecipient = "unknown_recipient"
)

// NewWebhookDelivery is a delivery to create for an outbox event and a recipient.
type NewWebhookDelivery struct {
	ID          uuid.UUID
	EventID     uuid.UUID
	RecipientID string
}

// DueWebhookDelivery is a pending delivery that is due, with the outbox event it carries.
type DueWebhookDelivery struct {
	ID          uuid.UUID
	RecipientID string
	// Attempts is the number of attempts made so far.
	Attempts int
	Event    Event
}

// DeadLetter is the record of a delivery that will not be tried again.
type DeadLetter struct {
	DeliveryID  uuid.UUID
	EventID     uuid.UUID
	RecipientID string
	Reason      string
	Attempts    int
	// HTTPStatus is the last status, 0 when there was no answer.
	HTTPStatus int
	ErrorCode  string
}

// WebhookRepo persists webhook deliveries and dead letters (01 section 5.4).
type WebhookRepo interface {
	// AddDeliveries inserts pending deliveries due at now; a pair (event, recipient) that exists
	// already is left alone (ON CONFLICT DO NOTHING). It returns the number of rows created.
	AddDeliveries(ctx context.Context, deliveries []NewWebhookDelivery, now time.Time) (int, error)
	// LockDue returns up to limit pending deliveries with next_attempt_at <= now, oldest first, and
	// locks them for the transaction (FOR UPDATE SKIP LOCKED).
	LockDue(ctx context.Context, now time.Time, limit int) ([]DueWebhookDelivery, error)
	// Lease moves next_attempt_at of a locked delivery to until, so that no other dispatcher
	// takes it while the request is in flight.
	Lease(ctx context.Context, id uuid.UUID, until, now time.Time) error
	// MarkDelivered records success. It reports false when the delivery is no longer pending.
	MarkDelivered(ctx context.Context, id uuid.UUID, attempts, httpStatus int, now time.Time) (bool, error)
	// MarkRetry records a failed attempt that will be repeated at next. httpStatus 0 means no answer.
	MarkRetry(ctx context.Context, id uuid.UUID, attempts int, next time.Time, httpStatus int, errCode string, now time.Time) (bool, error)
	// MarkDead sets the delivery dead and stores its dead letter. It reports false when the
	// delivery is no longer pending.
	MarkDead(ctx context.Context, d DeadLetter, now time.Time) (bool, error)
}

// WebhookRequest is one delivery attempt handed to the sender.
type WebhookRequest struct {
	RecipientID string
	DeliveryID  uuid.UUID
	Event       Event
	// Timestamp is the time of the attempt (from the Clock); it is signed and sent as X-TT-Timestamp.
	Timestamp time.Time
}

// WebhookResult is the outcome of one attempt. The body of the recipient's answer is never part of it.
type WebhookResult struct {
	// HTTPStatus is the answer status, 0 when no answer was received.
	HTTPStatus int
	// ErrorCode is one of the WebhookErr* codes, empty when the recipient answered.
	ErrorCode string
}

// WebhookSender sends one signed request to a recipient (docs/spec/03_pipeline_and_failures.md
// section 10.2). It makes the network call; no transaction may be open around it.
type WebhookSender interface {
	Send(ctx context.Context, r WebhookRequest) WebhookResult
}
