// Package webhook is the webhook publisher (docs/spec/03_pipeline_and_failures.md section 10.2).
// The Publisher lays out one delivery row per subscribed recipient inside the relay's
// transaction; the Sender (sender.go) makes the signed HTTP request of one delivery attempt,
// outside any transaction, with the SSRF protections of the spec.
package webhook

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Subscription is a recipient as the publisher sees it: its id and the event types it takes.
// Only enabled recipients are given to the publisher.
type Subscription struct {
	ID     string
	Events []string
}

// Publisher writes webhook_deliveries rows for outbox events.
type Publisher struct {
	subs  []Subscription
	ids   port.IDGen
	clock port.Clock
}

var _ port.TxPublisher = (*Publisher)(nil)

// NewPublisher creates a Publisher for the subscriptions.
func NewPublisher(subs []Subscription, ids port.IDGen, clock port.Clock) *Publisher {
	return &Publisher{subs: slices.Clone(subs), ids: ids, clock: clock}
}

// ErrNeedsTransaction is returned by Publish: the publisher works only inside the relay's
// transaction (PublishTx), because the delivery rows reference the locked outbox row.
var ErrNeedsTransaction = errors.New("webhook publisher: must run inside the relay transaction")

// Publish always fails; the relay calls PublishTx.
func (*Publisher) Publish(context.Context, port.Event) error { return ErrNeedsTransaction }

// PublishTx inserts one pending delivery, due now, for every recipient subscribed to the event type.
// A pair (event, recipient) that exists already is left alone, so a repeated publication of the
// same event creates no duplicate (EC-97, EC-147). An event nobody subscribes to creates nothing
// and is still reported as published.
func (p *Publisher) PublishTx(ctx context.Context, tx port.Tx, e port.Event) error {
	var rows []port.NewWebhookDelivery
	for _, s := range p.subs {
		if !slices.Contains(s.Events, e.Type) {
			continue
		}
		id, err := p.ids.NewID()
		if err != nil {
			return fmt.Errorf("new delivery id: %w", err)
		}
		rows = append(rows, port.NewWebhookDelivery{ID: id, EventID: e.ID, RecipientID: s.ID})
	}
	if len(rows) == 0 {
		return nil
	}
	if _, err := tx.Webhooks.AddDeliveries(ctx, rows, p.clock.Now().UTC()); err != nil {
		return fmt.Errorf("lay out webhook deliveries: %w", err)
	}
	return nil
}
