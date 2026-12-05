package port

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Event is the envelope of an outbox event (docs/spec/04_api.md section 6). Data never contains
// ticket text, visible_text or the model reason.
type Event struct {
	// ID is the idempotency key of the event: the same on every publication of it.
	ID         uuid.UUID
	Type       string
	OccurredAt time.Time
	TicketID   uuid.UUID
	Data       map[string]any
}

// Publisher delivers events to the outside world. Publish may be called more than once for the
// same event ID (at-least-once delivery); consumers deduplicate by it.
type Publisher interface {
	Publish(ctx context.Context, e Event) error
}

// TxPublisher is a Publisher that writes inside the relay's transaction (the webhook publisher
// lays out delivery rows in it, docs/spec/03_pipeline_and_failures.md section 10.2). The relay
// calls PublishTx instead of Publish when the publisher implements it. It must make no network
// call, and its writes must use tx: the row of the event is locked by the relay's transaction.
type TxPublisher interface {
	Publisher
	PublishTx(ctx context.Context, tx Tx, e Event) error
}
