//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/relayoutbox"
)

type capture struct {
	mu     sync.Mutex
	events []port.Event
	fail   error
}

func (c *capture) Publish(_ context.Context, e port.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail != nil {
		return c.fail
	}
	c.events = append(c.events, e)
	return nil
}

func (c *capture) ids() []uuid.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]uuid.UUID, len(c.events))
	for i, e := range c.events {
		out[i] = e.ID
	}
	return out
}

// failMarkOnce wraps a TxRunner so that the first MarkPublished call fails: the event was
// published but the mark was not written (the injected fault of EC-97).
type failMarkOnce struct {
	port.TxRunner
	mu     sync.Mutex
	failed bool
}

func (f *failMarkOnce) InTx(ctx context.Context, fn func(context.Context, port.Tx) error) error {
	return f.TxRunner.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		tx.Outbox = &markFault{OutboxRepo: tx.Outbox, owner: f}
		return fn(ctx, tx)
	})
}

type markFault struct {
	port.OutboxRepo
	owner *failMarkOnce
}

func (m *markFault) MarkPublished(ctx context.Context, id uuid.UUID, now time.Time) error {
	m.owner.mu.Lock()
	first := !m.owner.failed
	m.owner.failed = true
	m.owner.mu.Unlock()
	if first {
		return errors.New("injected: published_at not written")
	}
	return m.OutboxRepo.MarkPublished(ctx, id, now)
}

func relayOn(in *intake, tx port.TxRunner, pub port.Publisher) *relayoutbox.UseCase {
	return relayoutbox.New(relayoutbox.Deps{Tx: tx, Publisher: pub, Clock: in.clock})
}

func (in *intake) eventID(t *testing.T, ticket uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, in.pool.QueryRow(context.Background(), `SELECT id FROM outbox WHERE aggregate_id = $1`, ticket).Scan(&id))
	return id
}

// Covers: EC-97
func TestRelay_PublishedMarkLostRepublishesTheEventWithTheSameID(t *testing.T) {
	ctx := context.Background()
	in := newIntake(t)
	out, err := in.uc.Execute(ctx, submitInput("key-00000001", "hello"))
	require.NoError(t, err)
	eventID := in.eventID(t, out.TicketID)

	pub := &capture{}
	relay := relayOn(in, &failMarkOnce{TxRunner: postgres.NewStore(in.pool)}, pub)

	_, err = relay.RunOnce(ctx)
	require.Error(t, err, "the injected failure surfaces")
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM outbox WHERE id = $1 AND published_at IS NULL`, eventID),
		"the transaction rolled back: no published_at")
	require.Equal(t, []uuid.UUID{eventID}, pub.ids(), "the event was handed to the publisher once")

	res, err := relay.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Published: 1}, res)
	require.Equal(t, []uuid.UUID{eventID, eventID}, pub.ids(), "published again with the same event_id")
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM outbox WHERE id = $1 AND published_at IS NOT NULL`, eventID))

	res, err = relay.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{}, res)
	require.Len(t, pub.ids(), 2)
}

func TestRelay_PublishesTheEnvelopeFromStoredColumns(t *testing.T) {
	ctx := context.Background()
	in := newIntake(t)
	out, err := in.uc.Execute(ctx, submitInput("key-00000001", "hello", pngFile(t, "a.png", 20, 10)))
	require.NoError(t, err)
	created := in.clock.Now()
	in.clock.Advance(time.Minute)

	pub := &capture{}
	_, err = relayOn(in, postgres.NewStore(in.pool), pub).RunOnce(ctx)
	require.NoError(t, err)

	require.Len(t, pub.events, 1)
	e := pub.events[0]
	require.Equal(t, in.eventID(t, out.TicketID), e.ID)
	require.Equal(t, "ticket.received", e.Type)
	require.Equal(t, out.TicketID, e.TicketID)
	require.True(t, created.Equal(e.OccurredAt), "occurred_at is the creation time of the event: %s", e.OccurredAt)
	require.Equal(t, map[string]any{"channel": "email", "attachment_count": float64(1), "duplicate_of": nil}, e.Data)
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM outbox WHERE published_at = $1`, in.clock.Now()), "published_at comes from the Clock")
}

// 03 section 7, row "outbox": the failure is stored in attempts, next_attempt_at and last_error.
func TestRelay_FailureIsStoredWithBackoffAndRetriedWhenDue(t *testing.T) {
	ctx := context.Background()
	in := newIntake(t)
	out, err := in.uc.Execute(ctx, submitInput("key-00000001", "hello"))
	require.NoError(t, err)
	eventID := in.eventID(t, out.TicketID)
	failedAt := in.clock.Now()

	pub := &capture{fail: errors.New("sink unavailable")}
	relay := relayOn(in, postgres.NewStore(in.pool), pub)
	res, err := relay.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Failed: 1}, res)

	var attempts int
	var next time.Time
	var lastErr string
	require.NoError(t, in.pool.QueryRow(ctx, `SELECT attempts, next_attempt_at, last_error FROM outbox WHERE id = $1`, eventID).Scan(&attempts, &next, &lastErr))
	require.Equal(t, 1, attempts)
	require.True(t, failedAt.Add(5*time.Second).Equal(next), "next_attempt_at = now + 5 s, got %s", next)
	require.Equal(t, "sink unavailable", lastErr)

	in.clock.Advance(4 * time.Second)
	res, err = relay.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{}, res, "not due yet")

	pub.fail = nil
	in.clock.Advance(time.Second)
	res, err = relay.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Published: 1}, res)
	require.Equal(t, []uuid.UUID{eventID}, pub.ids())
}

// 03 section 10.1: FOR UPDATE SKIP LOCKED lets several relays share the table without double publication.
func TestRelay_ConcurrentRelaysNeverPublishAnEventTwiceInOneRound(t *testing.T) {
	ctx := context.Background()
	in := newIntake(t)
	const tickets = 30
	for i := range tickets {
		_, err := in.uc.Execute(ctx, submitInput(fmt.Sprintf("conc-key-%08d", i), fmt.Sprintf("ticket %d", i)))
		require.NoError(t, err)
	}
	pub := &capture{}
	store := postgres.NewStore(in.pool)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, err := relayOn(in, store, pub).RunOnce(ctx)
			assertNoError(t, err)
		})
	}
	wg.Wait()

	seen := map[uuid.UUID]int{}
	for _, id := range pub.ids() {
		seen[id]++
	}
	require.Len(t, seen, tickets, "every event was published")
	for id, n := range seen {
		require.Equal(t, 1, n, "event %s", id)
	}
}

func assertNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}
