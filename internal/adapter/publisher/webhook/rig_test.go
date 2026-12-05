package webhook_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/publisher/webhook"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/dispatchwebhooks"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/relayoutbox"
)

var start = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

const testSecret = "0123456789abcdef0123456789abcdef"

// recipient describes one receiver of a test.
type recipient struct {
	id          string
	url         string
	events      []string
	timeout     time.Duration
	maxBody     int
	maxAttempts int
	private     bool // allow_private_network of the recipient
}

type rig struct {
	store *memstore.Store
	clock *testkit.FakeClock
	relay *relayoutbox.UseCase
	disp  *dispatchwebhooks.UseCase
}

// newRig wires publisher, relay, sender and dispatcher on the in-memory store. allowPrivate is
// TT_WEBHOOK_ALLOW_PRIVATE; lookup replaces the name resolution.
func newRig(t *testing.T, recs []recipient, allowPrivate bool, lookup func(context.Context, string) ([]netip.Addr, error)) *rig {
	t.Helper()
	store := memstore.New()
	clock := testkit.NewFakeClock(start)
	var (
		subs    []webhook.Subscription
		senders []webhook.Recipient
		disp    []dispatchwebhooks.Recipient
	)
	for _, r := range recs {
		timeout := r.timeout
		if timeout == 0 {
			timeout = 5 * time.Second
		}
		maxBody := r.maxBody
		if maxBody == 0 {
			maxBody = 64 << 10
		}
		maxAttempts := r.maxAttempts
		if maxAttempts == 0 {
			maxAttempts = 12
		}
		subs = append(subs, webhook.Subscription{ID: r.id, Events: r.events})
		senders = append(senders, webhook.Recipient{
			ID: r.id, URL: r.url, Secret: []byte(testSecret), Timeout: timeout, MaxBodyBytes: maxBody, AllowPrivate: r.private,
		})
		disp = append(disp, dispatchwebhooks.Recipient{ID: r.id, Timeout: timeout, MaxAttempts: maxAttempts, Enabled: true})
	}
	pub := webhook.NewPublisher(subs, &memstore.IDs{}, clock)
	sender := webhook.NewSender(webhook.SenderConfig{Recipients: senders, AllowPrivate: allowPrivate, LookupHost: lookup})
	return &rig{
		store: store, clock: clock,
		relay: relayoutbox.New(relayoutbox.Deps{Tx: store, Publisher: pub, Clock: clock}),
		disp:  dispatchwebhooks.New(dispatchwebhooks.Deps{Tx: store, Sender: sender, Clock: clock, Recipients: disp, Concurrency: 4}),
	}
}

// addEvent stores an outbox event and returns its id and ticket id.
func (r *rig) addEvent(t *testing.T, eventType string, data map[string]any) (event, ticket uuid.UUID) {
	t.Helper()
	event, ticket = uuid.New(), uuid.New()
	require.NoError(t, r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		return tx.Outbox.Add(ctx, port.OutboxEvent{ID: event, Type: eventType, AggregateID: ticket, Payload: data, CreatedAt: r.clock.Now()})
	}))
	return event, ticket
}

func (r *rig) relayOnce(t *testing.T) {
	t.Helper()
	_, err := r.relay.RunOnce(context.Background())
	require.NoError(t, err)
}

func (r *rig) dispatchOnce(t *testing.T) dispatchwebhooks.Result {
	t.Helper()
	res, err := r.disp.RunOnce(context.Background())
	require.NoError(t, err)
	return res
}

func (r *rig) delivery(t *testing.T, recipientID string) memstore.WebhookRow {
	t.Helper()
	for _, w := range r.store.Webhooks {
		if w.RecipientID == recipientID {
			return w
		}
	}
	t.Fatalf("no delivery for recipient %s", recipientID)
	return memstore.WebhookRow{}
}

// received is what a test receiver saw.
type received struct {
	mu   sync.Mutex
	reqs []seen
}

type seen struct {
	header http.Header
	body   string
}

func (r *received) add(req *http.Request, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, seen{header: req.Header.Clone(), body: body})
}

func (r *received) all() []seen {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]seen(nil), r.reqs...)
}

// receiver starts an httptest server that answers with status codes taken from the list (the last
// one repeats) and records every request.
func receiver(t *testing.T, statuses ...int) (*httptest.Server, *received) {
	t.Helper()
	rec := &received{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := req.Body.Read(buf)
			sb.Write(buf[:n])
			if err != nil {
				break
			}
		}
		rec.add(req, sb.String())
		i := min(len(rec.all())-1, len(statuses)-1)
		w.WriteHeader(statuses[i])
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func classified() map[string]any {
	return map[string]any{"category": "billing", "importance": "high", "action": "reply_template", "primary_language": "en"}
}
