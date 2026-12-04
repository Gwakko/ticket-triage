package cancelticket_test

import (
	"context"
	"errors"

	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// failAfterTicketUpdate runs the use case on the store and fails the outbox write, which is the
// last step of cancelling a queued ticket, so that earlier writes must be undone.
type failAfterTicketUpdate struct{ store *memstore.Store }

func (f failAfterTicketUpdate) InTx(ctx context.Context, fn func(context.Context, port.Tx) error) error {
	return f.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		tx.Outbox = failingOutbox{}
		return fn(ctx, tx)
	})
}

type failingOutbox struct{ port.OutboxRepo }

func (failingOutbox) Add(context.Context, port.OutboxEvent) error {
	return errors.New("outbox insert failed")
}
