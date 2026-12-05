//go:build integration

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	webhookpublisher "github.com/Gwakko/ticket-triage/internal/adapter/publisher/webhook"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/dispatchwebhooks"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/relayoutbox"
)

const (
	whSecret    = "whsec-0123456789abcdef0123456789abcdef"
	whBodyMark  = "RECIPIENT-ANSWER-BODY-MARKER"
	whTicketEvt = "ticket.classified"
)

var whStart = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

// whReceiver is an httptest receiver with a script of status codes per call (the last repeats).
type whReceiver struct {
	srv      *httptest.Server
	mu       sync.Mutex
	statuses []int
	reqs     []whSeen
}

type whSeen struct {
	header http.Header
	body   string
}

func newWhReceiver(t *testing.T, statuses ...int) *whReceiver {
	t.Helper()
	r := &whReceiver{statuses: statuses}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(req.Body)
		r.mu.Lock()
		r.reqs = append(r.reqs, whSeen{header: req.Header.Clone(), body: buf.String()})
		code := r.statuses[min(len(r.reqs)-1, len(r.statuses)-1)]
		r.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(whBodyMark))
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *whReceiver) seen() []whSeen {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]whSeen(nil), r.reqs...)
}

type whRecipient struct {
	id          string
	url         string
	events      []string
	maxAttempts int
}

type whRig struct {
	pool   *pgxpool.Pool
	store  *postgres.Store
	clock  *testkit.FakeClock
	relay  *relayoutbox.UseCase
	disp   *dispatchwebhooks.UseCase
	logs   *bytes.Buffer
	logsMu sync.Mutex
}

// lockedWriter makes the shared log buffer safe for the concurrent sends.
type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// newWhRig wires the real publisher, relay, sender and dispatcher on a migrated database. The
// dispatcher knows dispatchKnown (default: all recipients), which lets a test remove a recipient.
func newWhRig(t *testing.T, recs []whRecipient, dispatchKnown ...string) *whRig {
	t.Helper()
	pool := testkit.NewDB(t)
	rig := &whRig{pool: pool, store: postgres.NewStore(pool), clock: testkit.NewFakeClock(whStart), logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(lockedWriter{mu: &rig.logsMu, b: rig.logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var (
		subs    []webhookpublisher.Subscription
		senders []webhookpublisher.Recipient
		known   []dispatchwebhooks.Recipient
	)
	for _, r := range recs {
		maxAttempts := r.maxAttempts
		if maxAttempts == 0 {
			maxAttempts = 12
		}
		subs = append(subs, webhookpublisher.Subscription{ID: r.id, Events: r.events})
		senders = append(senders, webhookpublisher.Recipient{
			ID: r.id, URL: r.url, Secret: []byte(whSecret), Timeout: 5 * time.Second, MaxBodyBytes: 64 << 10, AllowPrivate: true,
		})
		if len(dispatchKnown) == 0 || contains(dispatchKnown, r.id) {
			known = append(known, dispatchwebhooks.Recipient{ID: r.id, Timeout: 5 * time.Second, MaxAttempts: maxAttempts, Enabled: true})
		}
	}
	pub := webhookpublisher.NewPublisher(subs, idgen.UUIDv7{}, rig.clock)
	sender := webhookpublisher.NewSender(webhookpublisher.SenderConfig{Recipients: senders, AllowPrivate: true})
	rig.relay = relayoutbox.New(relayoutbox.Deps{Tx: rig.store, Publisher: pub, Clock: rig.clock, Logger: logger})
	rig.disp = dispatchwebhooks.New(dispatchwebhooks.Deps{
		Tx: rig.store, Sender: sender, Clock: rig.clock, Recipients: known, Concurrency: 4, Logger: logger,
	})
	return rig
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (r *whRig) addEvent(t *testing.T, eventType string) (event, ticket uuid.UUID) {
	t.Helper()
	event, ticket = uuid.New(), uuid.New()
	require.NoError(t, r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		return tx.Outbox.Add(ctx, port.OutboxEvent{
			ID: event, Type: eventType, AggregateID: ticket, CreatedAt: r.clock.Now(),
			Payload: map[string]any{"category": "billing", "importance": "high"},
		})
	}))
	return event, ticket
}

func (r *whRig) relayOnce(t *testing.T) {
	t.Helper()
	_, err := r.relay.RunOnce(context.Background())
	require.NoError(t, err)
}

func (r *whRig) dispatchOnce(t *testing.T) dispatchwebhooks.Result {
	t.Helper()
	res, err := r.disp.RunOnce(context.Background())
	require.NoError(t, err)
	return res
}

type whRow struct {
	ID            uuid.UUID
	Status        string
	Attempts      int
	NextAttemptAt time.Time
	HTTPStatus    *int
	ErrorCode     *string
}

func (r *whRig) delivery(t *testing.T, event uuid.UUID, recipient string) whRow {
	t.Helper()
	var row whRow
	err := r.pool.QueryRow(context.Background(),
		`SELECT id, status, attempts, next_attempt_at, last_http_status, last_error_code
		 FROM webhook_deliveries WHERE event_id = $1 AND recipient_id = $2`, event, recipient).
		Scan(&row.ID, &row.Status, &row.Attempts, &row.NextAttemptAt, &row.HTTPStatus, &row.ErrorCode)
	require.NoError(t, err)
	return row
}

func (r *whRig) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, r.pool.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

// Covers: EC-98
func TestWebhooks_RecipientDownThenUp_BackoffGrowsAndTheEventIsPublishedAtOnce(t *testing.T) {
	recv := newWhReceiver(t, 500, 500, 500, 200)
	r := newWhRig(t, []whRecipient{{id: "crm", url: recv.srv.URL, events: []string{whTicketEvt}}})
	event, _ := r.addEvent(t, whTicketEvt)

	r.relayOnce(t)
	require.Equal(t, 1, r.count(t, `SELECT count(*) FROM outbox WHERE id = $1 AND published_at IS NOT NULL`, event),
		"the event is published as soon as the delivery rows are laid out")

	for i, wait := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second} {
		r.dispatchOnce(t)
		d := r.delivery(t, event, "crm")
		require.Equal(t, "pending", d.Status)
		require.Equal(t, i+1, d.Attempts)
		require.Equal(t, r.clock.Now().Add(wait), d.NextAttemptAt.UTC(), "attempt %d", i+1)
		require.Equal(t, 500, *d.HTTPStatus)
		r.clock.Advance(wait)
	}
	require.Len(t, recv.seen(), 3)

	res := r.dispatchOnce(t)
	require.Equal(t, 1, res.Delivered)
	d := r.delivery(t, event, "crm")
	require.Equal(t, "delivered", d.Status)
	require.Equal(t, 200, *d.HTTPStatus)
	require.Len(t, recv.seen(), 4)
}

// Covers: EC-147
func TestWebhooks_RetryKeepsBodyAndIdempotencyKey_RepublishingCreatesNoSecondDelivery(t *testing.T) {
	recv := newWhReceiver(t, 500, 200)
	r := newWhRig(t, []whRecipient{{id: "crm", url: recv.srv.URL, events: []string{whTicketEvt}}})
	event, _ := r.addEvent(t, whTicketEvt)
	r.relayOnce(t)

	r.dispatchOnce(t)
	r.clock.Advance(10 * time.Second)
	r.dispatchOnce(t)

	reqs := recv.seen()
	require.Len(t, reqs, 2)
	require.Equal(t, reqs[0].body, reqs[1].body, "the same bytes on every attempt")
	require.Equal(t, event.String(), reqs[0].header.Get("Idempotency-Key"))
	require.Equal(t, reqs[0].header.Get("Idempotency-Key"), reqs[1].header.Get("Idempotency-Key"))
	require.NotEqual(t, reqs[0].header.Get("X-TT-Timestamp"), reqs[1].header.Get("X-TT-Timestamp"))
	require.NotEqual(t, reqs[0].header.Get("X-TT-Signature"), reqs[1].header.Get("X-TT-Signature"))
	require.Equal(t, reqs[0].header.Get("X-TT-Delivery-Id"), reqs[1].header.Get("X-TT-Delivery-Id"))

	// The event is published again (as after a lost published_at, EC-97): no second delivery row.
	_, err := r.pool.Exec(context.Background(), `UPDATE outbox SET published_at = NULL WHERE id = $1`, event)
	require.NoError(t, err)
	r.relayOnce(t)
	require.Equal(t, 1, r.count(t, `SELECT count(*) FROM webhook_deliveries WHERE event_id = $1`, event))
	require.Equal(t, "delivered", r.delivery(t, event, "crm").Status, "the delivered row is untouched")
	r.clock.Advance(time.Hour)
	require.Zero(t, r.dispatchOnce(t).Taken, "nothing more to send")
	require.Len(t, recv.seen(), 2)
}

// Covers: EC-151
func TestWebhooks_AttemptsExhausted_DeadLetterAndAudit(t *testing.T) {
	recv := newWhReceiver(t, 503)
	r := newWhRig(t, []whRecipient{{id: "crm", url: recv.srv.URL, events: []string{whTicketEvt}, maxAttempts: 3}})
	event, ticket := r.addEvent(t, whTicketEvt)
	r.relayOnce(t)

	for range 3 {
		r.dispatchOnce(t)
		r.clock.Advance(time.Hour)
	}

	d := r.delivery(t, event, "crm")
	require.Equal(t, "dead", d.Status)
	require.Equal(t, 3, d.Attempts)
	var reason string
	var attempts int
	var status *int
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT reason, attempts, last_http_status FROM webhook_dead_letters WHERE delivery_id = $1`, d.ID).Scan(&reason, &attempts, &status))
	require.Equal(t, "max_attempts", reason)
	require.Equal(t, 3, attempts)
	require.Equal(t, 503, *status)

	var actor, details string
	var auditTicket uuid.UUID
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT actor_type, ticket_id, details::text FROM audit_log WHERE action = 'webhook.dead_lettered'`).Scan(&actor, &auditTicket, &details))
	require.Equal(t, "system", actor)
	require.Equal(t, ticket, auditTicket)
	require.JSONEq(t, fmt.Sprintf(`{"event_id":%q,"event_type":%q,"recipient_id":"crm","reason":"max_attempts","attempts":"3"}`, event, whTicketEvt), details)

	require.Len(t, recv.seen(), 3)
	r.clock.Advance(24 * time.Hour)
	require.Zero(t, r.dispatchOnce(t).Taken)
	require.Len(t, recv.seen(), 3, "no attempts after the dead letter")
}

// Covers: EC-152
func TestWebhooks_NonRetryableAnswers_OneAttemptThenDeadLetter(t *testing.T) {
	bad := newWhReceiver(t, 400)
	gone := newWhReceiver(t, 410)
	r := newWhRig(t, []whRecipient{
		{id: "bad", url: bad.srv.URL, events: []string{whTicketEvt}},
		{id: "gone", url: gone.srv.URL, events: []string{whTicketEvt}},
	})
	event, _ := r.addEvent(t, whTicketEvt)
	r.relayOnce(t)

	res := r.dispatchOnce(t)
	r.clock.Advance(time.Hour)
	r.dispatchOnce(t)

	require.Equal(t, 2, res.Dead)
	require.Len(t, bad.seen(), 1)
	require.Len(t, gone.seen(), 1)
	for _, id := range []string{"bad", "gone"} {
		d := r.delivery(t, event, id)
		require.Equal(t, "dead", d.Status)
		require.Equal(t, 1, r.count(t, `SELECT count(*) FROM webhook_dead_letters WHERE delivery_id = $1 AND reason = 'rejected_by_recipient'`, d.ID))
	}
	require.Equal(t, 2, r.count(t, `SELECT count(*) FROM audit_log WHERE action = 'webhook.dead_lettered'`))
}

// Covers: EC-154
func TestWebhooks_RecipientsAreIndependent_AndOnlySubscribersGetRows(t *testing.T) {
	a := newWhReceiver(t, 500)
	b := newWhReceiver(t, 200)
	c := newWhReceiver(t, 200)
	r := newWhRig(t, []whRecipient{
		{id: "a", url: a.srv.URL, events: []string{whTicketEvt}},
		{id: "b", url: b.srv.URL, events: []string{whTicketEvt}},
		{id: "c", url: c.srv.URL, events: []string{"ticket.cancelled"}},
	})
	event, _ := r.addEvent(t, whTicketEvt)
	r.relayOnce(t)

	r.dispatchOnce(t)

	require.Equal(t, "delivered", r.delivery(t, event, "b").Status, "b is delivered at the first attempt while a is in retries")
	require.Equal(t, "pending", r.delivery(t, event, "a").Status)
	require.Equal(t, 1, r.delivery(t, event, "a").Attempts)
	require.Zero(t, r.count(t, `SELECT count(*) FROM webhook_deliveries WHERE recipient_id = 'c'`), "c is not subscribed: no row")
	require.Empty(t, c.seen())

	for range 3 {
		r.clock.Advance(time.Hour)
		r.dispatchOnce(t)
	}
	require.Len(t, b.seen(), 1, "b is not sent again while a keeps failing")
	require.Len(t, a.seen(), 4)
}

// Covers: EC-155
func TestWebhooks_RecipientRemovedFromTheFile_PendingDeliveriesAreDeadLettered(t *testing.T) {
	old := newWhReceiver(t, 200)
	kept := newWhReceiver(t, 200)
	// The dispatcher no longer knows "old": it was removed from webhooks.json after the rows were laid out.
	r := newWhRig(t, []whRecipient{
		{id: "old", url: old.srv.URL, events: []string{whTicketEvt}},
		{id: "kept", url: kept.srv.URL, events: []string{whTicketEvt}},
	}, "kept")
	event, _ := r.addEvent(t, whTicketEvt)
	r.relayOnce(t)

	res := r.dispatchOnce(t)

	require.Equal(t, 1, res.Dead)
	require.Equal(t, 1, res.Delivered)
	d := r.delivery(t, event, "old")
	require.Equal(t, "dead", d.Status)
	require.Equal(t, 1, r.count(t, `SELECT count(*) FROM webhook_dead_letters WHERE delivery_id = $1 AND reason = 'recipient_removed'`, d.ID))
	require.Empty(t, old.seen(), "no request to a removed recipient")
	require.Equal(t, "delivered", r.delivery(t, event, "kept").Status)
}

// Two dispatchers on the same database never send one delivery twice (FOR UPDATE SKIP LOCKED and the lease).
func TestWebhooks_ConcurrentDispatchersSendEachDeliveryOnce(t *testing.T) {
	recv := newWhReceiver(t, 200)
	r := newWhRig(t, []whRecipient{{id: "crm", url: recv.srv.URL, events: []string{whTicketEvt}}})
	const n = 45
	for range n {
		r.addEvent(t, whTicketEvt)
	}
	for r.count(t, `SELECT count(*) FROM outbox WHERE published_at IS NULL`) > 0 {
		r.relayOnce(t)
	}

	var wg sync.WaitGroup
	var sent atomic.Int32
	for range 3 {
		wg.Go(func() {
			for {
				res, err := r.disp.RunOnce(context.Background())
				if err != nil || res.Taken == 0 {
					return
				}
				sent.Add(int32(res.Delivered)) //nolint:gosec // small
			}
		})
	}
	wg.Wait()

	require.Equal(t, int32(n), sent.Load())
	require.Len(t, recv.seen(), n)
	seen := map[string]bool{}
	for _, s := range recv.seen() {
		id := s.header.Get("X-TT-Delivery-Id")
		require.False(t, seen[id], "delivery %s was sent twice", id)
		seen[id] = true
	}
	require.Equal(t, n, r.count(t, `SELECT count(*) FROM webhook_deliveries WHERE status = 'delivered'`))
}

// The body of the recipient's answer is stored nowhere and the secret reaches no log line.
func TestWebhooks_AnswerBodyAndSecretStayOutOfTheDatabaseAndTheLogs(t *testing.T) {
	ok := newWhReceiver(t, 200)
	failing := newWhReceiver(t, 503)
	rejecting := newWhReceiver(t, 400)
	r := newWhRig(t, []whRecipient{
		{id: "ok", url: ok.srv.URL, events: []string{whTicketEvt}},
		{id: "fail", url: failing.srv.URL, events: []string{whTicketEvt}, maxAttempts: 1},
		{id: "reject", url: rejecting.srv.URL, events: []string{whTicketEvt}},
	})
	r.addEvent(t, whTicketEvt)
	r.relayOnce(t)
	r.dispatchOnce(t)

	for _, table := range []string{"webhook_deliveries", "webhook_dead_letters", "audit_log", "outbox"} {
		var dump string
		require.NoError(t, r.pool.QueryRow(context.Background(),
			fmt.Sprintf(`SELECT coalesce(string_agg(t::text, E'\n'), '') FROM %s t`, table)).Scan(&dump))
		require.NotContains(t, dump, whBodyMark, table)
		require.NotContains(t, dump, whSecret, table)
	}
	r.logsMu.Lock()
	logs := r.logs.String()
	r.logsMu.Unlock()
	require.NotEmpty(t, logs)
	require.NotContains(t, logs, whBodyMark)
	require.NotContains(t, logs, whSecret)
	require.NotContains(t, logs, "127.0.0.1:", "the receiver URL is not logged")
}

// A failing recipient publisher error leaves the relay transaction rolled back with the event pending.
func TestWebhooks_PublisherNeedsTheRelayTransaction(t *testing.T) {
	pub := webhookpublisher.NewPublisher(nil, idgen.UUIDv7{}, testkit.NewFakeClock(whStart))
	require.True(t, errors.Is(pub.Publish(context.Background(), port.Event{}), webhookpublisher.ErrNeedsTransaction))
}
