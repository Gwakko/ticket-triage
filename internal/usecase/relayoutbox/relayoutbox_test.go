package relayoutbox_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/relayoutbox"
)

var start = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// recorder is a Publisher that records events and fails on demand.
type recorder struct {
	mu     sync.Mutex
	events []port.Event
	fail   func(port.Event) error
}

func (r *recorder) Publish(_ context.Context, e port.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		if err := r.fail(e); err != nil {
			return err
		}
	}
	r.events = append(r.events, e)
	return nil
}

func (r *recorder) ids() []uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]uuid.UUID, len(r.events))
	for i, e := range r.events {
		out[i] = e.ID
	}
	return out
}

type rig struct {
	store *memstore.Store
	clock *testkit.FakeClock
	pub   *recorder
	uc    *relayoutbox.UseCase
}

func newRig() *rig {
	store := memstore.New()
	clock := testkit.NewFakeClock(start)
	pub := &recorder{}
	return &rig{store: store, clock: clock, pub: pub, uc: relayoutbox.New(relayoutbox.Deps{Tx: store, Publisher: pub, Clock: clock})}
}

// add stores an event of ticket created at the current fake time and returns its id.
func (r *rig) add(ticket uuid.UUID, eventType string) uuid.UUID {
	id, _ := uuid.NewV7()
	r.store.Outbox = append(r.store.Outbox, memstore.OutboxRow{
		OutboxEvent:   port.OutboxEvent{ID: id, Type: eventType, AggregateID: ticket, Payload: map[string]any{"k": "v"}, CreatedAt: r.clock.Now()},
		NextAttemptAt: r.clock.Now(),
	})
	return id
}

func (r *rig) row(id uuid.UUID) memstore.OutboxRow {
	for _, row := range r.store.Outbox {
		if row.ID == id {
			return row
		}
	}
	panic("unknown event")
}

// 03 section 10.1: published in creation order, published_at = $now.
func TestRelay_PublishesInCreationOrderAndMarksPublished(t *testing.T) {
	r := newRig()
	tk := uuid.New()
	first := r.add(tk, "ticket.received")
	r.clock.Advance(time.Second)
	second := r.add(tk, "ticket.cancelled")
	r.clock.Advance(time.Second)
	now := r.clock.Now()

	res, err := r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Published: 2}, res)
	require.Equal(t, []uuid.UUID{first, second}, r.pub.ids())
	for _, id := range []uuid.UUID{first, second} {
		require.NotNil(t, r.row(id).PublishedAt)
		require.Equal(t, now, *r.row(id).PublishedAt)
	}

	// The envelope of 04 section 6.
	e := r.pub.events[0]
	require.Equal(t, "ticket.received", e.Type)
	require.Equal(t, tk, e.TicketID)
	require.Equal(t, start, e.OccurredAt)
	require.Equal(t, map[string]any{"k": "v"}, e.Data)

	// Nothing is published twice.
	res, err = r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{}, res)
	require.Len(t, r.pub.events, 2)
}

// 03 section 7, row "outbox": attempts + 1, next_attempt_at = now + min(5 s * 2^attempts, 10 min), unlimited.
func TestRelay_FailureBacksOffExponentiallyAndCapsAtTenMinutes(t *testing.T) {
	r := newRig()
	id := r.add(uuid.New(), "ticket.received")
	r.pub.fail = func(port.Event) error { return errors.New("publisher down") }

	wantDelays := []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 320 * time.Second, 10 * time.Minute, 10 * time.Minute,
	}
	for i, delay := range wantDelays {
		now := r.clock.Now()
		res, err := r.uc.RunOnce(context.Background())
		require.NoError(t, err)
		require.Equal(t, relayoutbox.Result{Failed: 1}, res, "attempt %d", i+1)
		row := r.row(id)
		require.Equal(t, i+1, row.Attempts)
		require.Equal(t, now.Add(delay), row.NextAttemptAt, "attempt %d", i+1)
		require.Nil(t, row.PublishedAt)
		require.Equal(t, "publisher down", row.LastError)

		// Not due one second early: the relay leaves the event alone.
		r.clock.Advance(delay - time.Second)
		res, err = r.uc.RunOnce(context.Background())
		require.NoError(t, err)
		require.Equal(t, relayoutbox.Result{}, res, "attempt %d is not due yet", i+1)
		r.clock.Advance(time.Second)
	}

	// The publisher recovers: the same event id is published and marked.
	r.pub.fail = nil
	res, err := r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Published: 1}, res)
	require.Equal(t, []uuid.UUID{id}, r.pub.ids())
	require.NotNil(t, r.row(id).PublishedAt)
}

func TestRelay_FailedEventBlocksLaterEventsOfTheSameTicketOnly(t *testing.T) {
	r := newRig()
	a, b := uuid.New(), uuid.New()
	a1 := r.add(a, "ticket.received")
	r.clock.Advance(time.Millisecond)
	a2 := r.add(a, "ticket.cancelled")
	b1 := r.add(b, "ticket.received")
	r.pub.fail = func(e port.Event) error {
		if e.ID == a1 {
			return errors.New("boom")
		}
		return nil
	}

	res, err := r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Published: 1, Failed: 1, Skipped: 1}, res)
	require.Equal(t, []uuid.UUID{b1}, r.pub.ids())
	require.Nil(t, r.row(a1).PublishedAt)
	require.Nil(t, r.row(a2).PublishedAt)
	require.Equal(t, 0, r.row(a2).Attempts, "a skipped event is not charged an attempt")
}

func TestRelay_BatchHoldsAtMostFiftyEvents(t *testing.T) {
	r := newRig()
	for range relayoutbox.BatchSize + 5 {
		r.add(uuid.New(), "ticket.received")
		r.clock.Advance(time.Millisecond)
	}
	res, err := r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Published: 50}, res)
	res, err = r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Published: 5}, res)
}

// EC-97 at the use case level: the mark is lost, the transaction rolls back and the event is published again.
func TestRelay_LostPublishedMarkRepublishesTheSameEventID(t *testing.T) {
	r := newRig()
	id := r.add(uuid.New(), "ticket.received")
	r.store.FailMarkPublished = errors.New("injected")

	_, err := r.uc.RunOnce(context.Background())
	require.Error(t, err)
	require.Nil(t, r.row(id).PublishedAt)
	require.Equal(t, []uuid.UUID{id}, r.pub.ids())

	res, err := r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Published: 1}, res)
	require.Equal(t, []uuid.UUID{id, id}, r.pub.ids(), "same event_id both times")
	require.NotNil(t, r.row(id).PublishedAt)
}

func TestRelay_LongErrorTextIsTruncated(t *testing.T) {
	r := newRig()
	id := r.add(uuid.New(), "ticket.received")
	long := make([]byte, 1000)
	for i := range long {
		long[i] = 'x'
	}
	r.pub.fail = func(port.Event) error { return errors.New(string(long)) }
	_, err := r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Len(t, r.row(id).LastError, 200)
}

func TestBackoff_FollowsTheSpecFormula(t *testing.T) {
	cases := map[int]time.Duration{
		0: 5 * time.Second, 1: 10 * time.Second, 2: 20 * time.Second, 6: 320 * time.Second,
		7: 10 * time.Minute, 8: 10 * time.Minute, 100: 10 * time.Minute, -3: 5 * time.Second,
	}
	for attempts, want := range cases {
		require.Equal(t, want, relayoutbox.Backoff(attempts), "attempts=%d", attempts)
	}
}

// Run polls on the injected timer and stops when the context is cancelled.
func TestRun_PollsOnTheTimerAndStopsOnCancel(t *testing.T) {
	r := newRig()
	r.add(uuid.New(), "ticket.received")

	ticks := make(chan time.Time)
	var gotInterval time.Duration
	var once sync.Once
	relay := relayoutbox.New(relayoutbox.Deps{
		Tx: r.store, Publisher: r.pub, Clock: r.clock,
		After: func(d time.Duration) <-chan time.Time {
			once.Do(func() { gotInterval = d })
			return ticks
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { relay.Run(ctx, 3*time.Second); close(done) }()

	ticks <- start // first poll
	ticks <- start // returns only after the first batch finished, so the event is published
	require.Len(t, r.pub.ids(), 1)
	cancel()
	<-done
	require.Equal(t, 3*time.Second, gotInterval)
}

// txRecorder is a TxPublisher: the relay hands it the transaction instead of calling Publish.
type txRecorder struct {
	recorder
	txCalls int
	sawTx   bool
}

func (p *txRecorder) PublishTx(_ context.Context, tx port.Tx, e port.Event) error {
	p.txCalls++
	p.sawTx = tx.Outbox != nil
	return p.Publish(context.Background(), e)
}

func TestRunOnce_PublisherThatWritesInTheTransactionGetsIt(t *testing.T) {
	r := newRig()
	pub := &txRecorder{}
	uc := relayoutbox.New(relayoutbox.Deps{Tx: r.store, Publisher: pub, Clock: r.clock})
	id := uuid.New()
	r.store.Outbox = append(r.store.Outbox, memstore.OutboxRow{OutboxEvent: port.OutboxEvent{
		ID: id, Type: "ticket.classified", AggregateID: uuid.New(), CreatedAt: start,
	}, NextAttemptAt: start})

	res, err := uc.RunOnce(context.Background())

	require.NoError(t, err)
	require.Equal(t, relayoutbox.Result{Published: 1}, res)
	require.Equal(t, 1, pub.txCalls)
	require.True(t, pub.sawTx)
	require.Equal(t, []uuid.UUID{id}, pub.ids())
}
