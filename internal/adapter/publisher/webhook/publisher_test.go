package webhook_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/publisher/webhook"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// 03 section 10.2: one delivery per enabled recipient subscribed to the event type; the others get none.
func TestPublisher_LaysOutOneDeliveryPerSubscriber(t *testing.T) {
	r := newRig(t, []recipient{
		{id: "a", url: "http://a.invalid", events: []string{"ticket.classified", "ticket.cancelled"}},
		{id: "b", url: "http://b.invalid", events: []string{"ticket.classified"}},
		{id: "c", url: "http://c.invalid", events: []string{"ticket.cancelled"}},
	}, false, nil)
	event, _ := r.addEvent(t, "ticket.classified", classified())

	r.relayOnce(t)

	require.Len(t, r.store.Webhooks, 2)
	for _, w := range r.store.Webhooks {
		require.Equal(t, event, w.EventID)
		require.Equal(t, "pending", w.Status)
		require.Equal(t, start, w.NextAttemptAt, "due now")
		require.Contains(t, []string{"a", "b"}, w.RecipientID)
	}
	require.NotNil(t, r.store.Outbox[0].PublishedAt, "the event is marked published")
}

func TestPublisher_EventWithoutSubscribersIsJustPublished(t *testing.T) {
	r := newRig(t, []recipient{{id: "a", url: "http://a.invalid", events: []string{"ticket.cancelled"}}}, false, nil)
	r.addEvent(t, "ticket.classified", classified())

	r.relayOnce(t)

	require.Empty(t, r.store.Webhooks)
	require.NotNil(t, r.store.Outbox[0].PublishedAt)
}

// EC-97 for the webhook publisher: publishing the same event again adds no row.
func TestPublisher_RepeatedPublicationCreatesNoDuplicate(t *testing.T) {
	r := newRig(t, []recipient{{id: "a", url: "http://a.invalid", events: []string{"ticket.classified"}}}, false, nil)
	event, _ := r.addEvent(t, "ticket.classified", classified())
	pub := webhook.NewPublisher([]webhook.Subscription{{ID: "a", Events: []string{"ticket.classified"}}}, &memstore.IDs{}, r.clock)
	e := port.Event{ID: event, Type: "ticket.classified"}

	for range 3 {
		require.NoError(t, r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
			return pub.PublishTx(ctx, tx, e)
		}))
	}

	require.Len(t, r.store.Webhooks, 1)
}

func TestPublisher_PlainPublishIsRefused(t *testing.T) {
	pub := webhook.NewPublisher(nil, &memstore.IDs{}, nil)
	require.ErrorIs(t, pub.Publish(context.Background(), port.Event{}), webhook.ErrNeedsTransaction)
}
