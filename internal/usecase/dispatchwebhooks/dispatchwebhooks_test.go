package dispatchwebhooks_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/dispatchwebhooks"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

var start = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

// activeTx counts open transactions, to prove that sends happen outside them.
type activeTx struct {
	port.TxRunner
	active atomic.Int32
}

func (a *activeTx) InTx(ctx context.Context, fn func(context.Context, port.Tx) error) error {
	a.active.Add(1)
	defer a.active.Add(-1)
	return a.TxRunner.InTx(ctx, fn)
}

// scripted is a WebhookSender whose answers are set per recipient.
type scripted struct {
	tx      *activeTx
	mu      sync.Mutex
	answers map[string][]port.WebhookResult // consumed in order, the last one repeats
	sent    map[string]int
	inTx    atomic.Bool
	reqs    []port.WebhookRequest
}

func (s *scripted) Send(_ context.Context, r port.WebhookRequest) port.WebhookResult {
	if s.tx.active.Load() != 0 {
		s.inTx.Store(true)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, r)
	list := s.answers[r.RecipientID]
	i := min(s.sent[r.RecipientID], len(list)-1)
	s.sent[r.RecipientID]++
	return list[i]
}

type rig struct {
	store  *memstore.Store
	clock  *testkit.FakeClock
	sender *scripted
	uc     *dispatchwebhooks.UseCase
	events map[string]uuid.UUID // recipient -> event id
}

func status(code int) port.WebhookResult     { return port.WebhookResult{HTTPStatus: code} }
func failure(code string) port.WebhookResult { return port.WebhookResult{ErrorCode: code} }

func newRig(recs []dispatchwebhooks.Recipient, answers map[string][]port.WebhookResult) *rig {
	store := memstore.New()
	tx := &activeTx{TxRunner: store}
	clock := testkit.NewFakeClock(start)
	sender := &scripted{tx: tx, answers: answers, sent: map[string]int{}}
	return &rig{
		store: store, clock: clock, sender: sender, events: map[string]uuid.UUID{},
		uc: dispatchwebhooks.New(dispatchwebhooks.Deps{Tx: tx, Sender: sender, Clock: clock, Recipients: recs, Concurrency: 4}),
	}
}

// seed stores an outbox event and a pending delivery of it for the recipient.
func (r *rig) seed(t *testing.T, recipientID string) uuid.UUID {
	t.Helper()
	event, ticket := uuid.New(), uuid.New()
	r.store.Outbox = append(r.store.Outbox, memstore.OutboxRow{OutboxEvent: port.OutboxEvent{
		ID: event, Type: "ticket.classified", AggregateID: ticket, Payload: map[string]any{"category": "billing"}, CreatedAt: start,
	}})
	id := uuid.New()
	r.store.Webhooks = append(r.store.Webhooks, memstore.WebhookRow{
		ID: id, EventID: event, RecipientID: recipientID, Status: port.WebhookPending, NextAttemptAt: start,
	})
	r.events[recipientID] = event
	return id
}

func (r *rig) row(t *testing.T, id uuid.UUID) memstore.WebhookRow {
	t.Helper()
	for _, w := range r.store.Webhooks {
		if w.ID == id {
			return w
		}
	}
	t.Fatalf("no delivery %s", id)
	return memstore.WebhookRow{}
}

func recipient(id string, maxAttempts int) dispatchwebhooks.Recipient {
	return dispatchwebhooks.Recipient{ID: id, Timeout: 5 * time.Second, MaxAttempts: maxAttempts, Enabled: true}
}

func TestBackoff_Formula(t *testing.T) {
	want := map[int]time.Duration{
		1: 10 * time.Second, 2: 20 * time.Second, 3: 40 * time.Second, 4: 80 * time.Second,
		9: 2560 * time.Second, 10: time.Hour, 20: time.Hour, 40: time.Hour,
	}
	for attempts, d := range want {
		require.Equalf(t, d, dispatchwebhooks.Backoff(attempts), "attempts=%d", attempts)
	}
}

func TestRunOnce_SuccessIsRecordedAndNothingIsSentInsideATransaction(t *testing.T) {
	r := newRig([]dispatchwebhooks.Recipient{recipient("crm", 5)}, map[string][]port.WebhookResult{"crm": {status(204)}})
	id := r.seed(t, "crm")

	res, err := r.uc.RunOnce(context.Background())

	require.NoError(t, err)
	require.Equal(t, dispatchwebhooks.Result{Taken: 1, Delivered: 1}, res)
	d := r.row(t, id)
	require.Equal(t, "delivered", d.Status)
	require.Equal(t, 1, d.Attempts)
	require.Equal(t, 204, d.LastHTTPStatus)
	require.NotNil(t, d.DeliveredAt)
	require.False(t, r.sender.inTx.Load(), "the network call happened while a transaction was open")
	require.Equal(t, start, r.sender.reqs[0].Timestamp, "the attempt time comes from the Clock")
	require.Equal(t, id, r.sender.reqs[0].DeliveryID)
	require.Equal(t, r.events["crm"], r.sender.reqs[0].Event.ID)
}

func TestRunOnce_RetryableAnswersBackOffAndThenDeadLetter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer port.WebhookResult
		code   string
	}{
		{"503", status(503), "http_status"},
		{"429", status(429), "http_status"},
		{"408", status(408), "http_status"},
		{"timeout", failure("timeout"), "timeout"},
		{"network error", failure("network_error"), "network_error"},
		{"tls error", failure("tls_error"), "tls_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig([]dispatchwebhooks.Recipient{recipient("crm", 3)}, map[string][]port.WebhookResult{"crm": {tc.answer}})
			id := r.seed(t, "crm")

			for i, wait := range []time.Duration{10 * time.Second, 20 * time.Second} {
				res, err := r.uc.RunOnce(context.Background())
				require.NoError(t, err)
				require.Equal(t, 1, res.Retried)
				d := r.row(t, id)
				require.Equal(t, "pending", d.Status)
				require.Equal(t, i+1, d.Attempts)
				require.Equal(t, r.clock.Now().Add(wait), d.NextAttemptAt)
				require.Equal(t, tc.code, d.LastErrorCode)

				res, err = r.uc.RunOnce(context.Background())
				require.NoError(t, err)
				require.Zero(t, res.Taken, "not due yet: nothing is sent before next_attempt_at")
				r.clock.Advance(wait)
			}

			res, err := r.uc.RunOnce(context.Background())
			require.NoError(t, err)
			require.Equal(t, 1, res.Dead)
			d := r.row(t, id)
			require.Equal(t, "dead", d.Status)
			require.Equal(t, 3, d.Attempts)
			require.Len(t, r.store.DeadLetters, 1)
			require.Equal(t, "max_attempts", r.store.DeadLetters[0].Reason)
			require.Equal(t, tc.answer.HTTPStatus, r.store.DeadLetters[0].HTTPStatus)
			require.Equal(t, tc.code, r.store.DeadLetters[0].ErrorCode)

			r.clock.Advance(24 * time.Hour)
			res, err = r.uc.RunOnce(context.Background())
			require.NoError(t, err)
			require.Zero(t, res.Taken, "no attempts after the dead letter")
		})
	}
}

func TestRunOnce_NonRetryableAnswersDeadLetterAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer port.WebhookResult
		reason string
		code   string
	}{
		{"400", status(400), "rejected_by_recipient", "http_status"},
		{"410", status(410), "rejected_by_recipient", "http_status"},
		{"404", status(404), "rejected_by_recipient", "http_status"},
		{"302", status(302), "rejected_by_recipient", "redirect_not_followed"},
		{"blocked address", failure("blocked_address"), "blocked_address", "blocked_address"},
		{"payload too large", failure("payload_too_large"), "payload_too_large", "payload_too_large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig([]dispatchwebhooks.Recipient{recipient("crm", 12)}, map[string][]port.WebhookResult{"crm": {tc.answer}})
			id := r.seed(t, "crm")

			res, err := r.uc.RunOnce(context.Background())

			require.NoError(t, err)
			require.Equal(t, 1, res.Dead)
			require.Equal(t, "dead", r.row(t, id).Status)
			require.Equal(t, tc.code, r.row(t, id).LastErrorCode)
			require.Len(t, r.store.DeadLetters, 1)
			require.Equal(t, tc.reason, r.store.DeadLetters[0].Reason)
			require.Equal(t, 1, r.sender.sent["crm"], "one attempt, no retries")
		})
	}
}

// 01 section 5.6: the audit record of a dead letter, keys of details and the ticket.
func TestRunOnce_DeadLetterWritesTheAuditRecord(t *testing.T) {
	r := newRig([]dispatchwebhooks.Recipient{recipient("crm", 1)}, map[string][]port.WebhookResult{"crm": {status(500)}})
	r.seed(t, "crm")

	_, err := r.uc.RunOnce(context.Background())

	require.NoError(t, err)
	require.Len(t, r.store.Audit, 1)
	a := r.store.Audit[0]
	require.Equal(t, "webhook.dead_lettered", a.Action)
	require.Equal(t, "system", a.ActorType)
	require.Equal(t, r.store.Outbox[0].AggregateID, *a.TicketID)
	require.Equal(t, map[string]string{
		"event_id": r.events["crm"].String(), "event_type": "ticket.classified", "recipient_id": "crm",
		"reason": "max_attempts", "attempts": "1",
	}, a.Details)
	require.Equal(t, start, a.OccurredAt)
}

func TestRunOnce_RecipientRemovedOrDisabledIsDeadLetteredWithoutARequest(t *testing.T) {
	off := recipient("off", 5)
	off.Enabled = false
	r := newRig([]dispatchwebhooks.Recipient{recipient("crm", 5), off}, map[string][]port.WebhookResult{"crm": {status(200)}})
	gone := r.seed(t, "gone")
	disabled := r.seed(t, "off")
	kept := r.seed(t, "crm")

	res, err := r.uc.RunOnce(context.Background())

	require.NoError(t, err)
	require.Equal(t, 2, res.Dead)
	require.Equal(t, 1, res.Delivered)
	for _, id := range []uuid.UUID{gone, disabled} {
		require.Equal(t, "dead", r.row(t, id).Status)
	}
	require.Equal(t, "delivered", r.row(t, kept).Status)
	require.Len(t, r.store.DeadLetters, 2)
	for _, d := range r.store.DeadLetters {
		require.Equal(t, "recipient_removed", d.Reason)
		require.Zero(t, d.Attempts)
	}
	require.Equal(t, 1, r.sender.sent["crm"])
	require.Zero(t, r.sender.sent["gone"]+r.sender.sent["off"], "no request for a removed recipient")
	require.Len(t, r.store.Audit, 2)
}

// The lease: while a delivery is in flight its next_attempt_at is pushed past the recipient timeout.
func TestRunOnce_TakenDeliveriesAreLeased(t *testing.T) {
	r := newRig([]dispatchwebhooks.Recipient{recipient("crm", 5)}, map[string][]port.WebhookResult{"crm": {status(503)}})
	id := r.seed(t, "crm")
	var leased time.Time
	r.sender.answers["crm"] = []port.WebhookResult{status(503)}
	// Observe the row at send time through the sender's request log: after the send the row is
	// rewritten, so check the lease by running take through a sender that inspects the store.
	probe := &probeSender{store: r.store, id: id, out: &leased}
	r.uc = dispatchwebhooks.New(dispatchwebhooks.Deps{
		Tx: r.store, Sender: probe, Clock: r.clock, Recipients: []dispatchwebhooks.Recipient{recipient("crm", 5)},
	})

	_, err := r.uc.RunOnce(context.Background())

	require.NoError(t, err)
	require.Equal(t, start.Add(5*time.Second+30*time.Second), leased, "timeout + 30 s")
}

type probeSender struct {
	store *memstore.Store
	id    uuid.UUID
	out   *time.Time
}

func (p *probeSender) Send(context.Context, port.WebhookRequest) port.WebhookResult {
	for _, w := range p.store.Webhooks {
		if w.ID == p.id {
			*p.out = w.NextAttemptAt
		}
	}
	return status(503)
}

// 03 section 10.2: a recipient in retries does not hold the others back.
func TestRunOnce_FailingRecipientDoesNotDelayOthers(t *testing.T) {
	r := newRig(
		[]dispatchwebhooks.Recipient{recipient("a", 12), recipient("b", 12)},
		map[string][]port.WebhookResult{"a": {status(500)}, "b": {status(200)}},
	)
	a, b := r.seed(t, "a"), r.seed(t, "b")

	res, err := r.uc.RunOnce(context.Background())

	require.NoError(t, err)
	require.Equal(t, dispatchwebhooks.Result{Taken: 2, Delivered: 1, Retried: 1}, res)
	require.Equal(t, "delivered", r.row(t, b).Status)
	require.Equal(t, "pending", r.row(t, a).Status)
	require.Equal(t, 1, r.sender.sent["b"])
}

func TestRunOnce_BatchIsLimitedToTwenty(t *testing.T) {
	r := newRig([]dispatchwebhooks.Recipient{recipient("crm", 5)}, map[string][]port.WebhookResult{"crm": {status(200)}})
	for range 25 {
		r.seed(t, "crm")
	}

	res, err := r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, 20, res.Delivered)

	res, err = r.uc.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, 5, res.Delivered)
}

func TestRunOnce_ReportsResultsToTheHook(t *testing.T) {
	store := memstore.New()
	clock := testkit.NewFakeClock(start)
	tx := &activeTx{TxRunner: store}
	sender := &scripted{tx: tx, answers: map[string][]port.WebhookResult{"a": {status(200)}, "b": {status(500)}, "c": {status(400)}}, sent: map[string]int{}}
	var mu sync.Mutex
	got := map[string]string{}
	uc := dispatchwebhooks.New(dispatchwebhooks.Deps{
		Tx: tx, Sender: sender, Clock: clock, Concurrency: 2,
		Recipients: []dispatchwebhooks.Recipient{recipient("a", 5), recipient("b", 5), recipient("c", 5)},
		OnResult:   func(id, result string) { mu.Lock(); got[id] = result; mu.Unlock() },
	})
	r := &rig{store: store, events: map[string]uuid.UUID{}}
	for _, id := range []string{"a", "b", "c"} {
		r.seed(t, id)
	}

	_, err := uc.RunOnce(context.Background())

	require.NoError(t, err)
	require.Equal(t, map[string]string{"a": "delivered", "b": "retry", "c": "dead"}, got)
}

// Run polls on an injected timer and finishes the batch in progress at shutdown.
func TestRun_PollsUntilCancelled(t *testing.T) {
	r := newRig([]dispatchwebhooks.Recipient{recipient("crm", 5)}, map[string][]port.WebhookResult{"crm": {status(200)}})
	id := r.seed(t, "crm")
	ticks := make(chan time.Time)
	r.uc = dispatchwebhooks.New(dispatchwebhooks.Deps{
		Tx: r.store, Sender: r.sender, Clock: r.clock, Recipients: []dispatchwebhooks.Recipient{recipient("crm", 5)},
		After: func(time.Duration) <-chan time.Time { return ticks },
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.uc.Run(ctx, time.Second); close(done) }()

	ticks <- start // the poll runs after this tick is taken
	ticks <- start // the second tick is taken only after the first poll finished
	require.Equal(t, "delivered", r.row(t, id).Status)

	cancel()
	<-done
}

// spanRecorder is a port.Tracer that keeps the name and the attributes of each span.
type spanRecorder struct {
	mu    sync.Mutex
	spans []*recordedSpan
}

type recordedSpan struct {
	name  string
	attrs map[string]any
	ended bool
}

func (r *spanRecorder) Start(ctx context.Context, name string, attrs ...port.Attr) (context.Context, port.Span) {
	s := &recordedSpan{name: name, attrs: map[string]any{}}
	for _, a := range attrs {
		s.attrs[a.Key] = a.Value
	}
	r.mu.Lock()
	r.spans = append(r.spans, s)
	r.mu.Unlock()
	return ctx, s
}

func (s *recordedSpan) SetAttributes(attrs ...port.Attr) {
	for _, a := range attrs {
		s.attrs[a.Key] = a.Value
	}
}
func (s *recordedSpan) End() { s.ended = true }

func TestRunOnce_TracesEachSendWithRecipientAttemptAndStatus(t *testing.T) {
	store := memstore.New()
	tx := &activeTx{TxRunner: store}
	sender := &scripted{tx: tx, answers: map[string][]port.WebhookResult{"a": {status(503)}}, sent: map[string]int{}}
	tr := &spanRecorder{}
	uc := dispatchwebhooks.New(dispatchwebhooks.Deps{
		Tx: tx, Sender: sender, Clock: testkit.NewFakeClock(start), Recipients: []dispatchwebhooks.Recipient{recipient("a", 5)}, Tracer: tr,
	})
	(&rig{store: store, events: map[string]uuid.UUID{}}).seed(t, "a")

	_, err := uc.RunOnce(context.Background())

	require.NoError(t, err)
	require.Len(t, tr.spans, 1)
	sp := tr.spans[0]
	require.Equal(t, "webhook.deliver", sp.name)
	require.True(t, sp.ended)
	require.Equal(t, map[string]any{"recipient": "a", "attempt": 1, "http_status": 503}, sp.attrs,
		"recipient, attempt and http_status of 03 section 11, nothing else")
}
