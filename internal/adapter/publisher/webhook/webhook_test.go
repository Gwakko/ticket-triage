package webhook_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/publisher/webhook"
	"github.com/Gwakko/ticket-triage/internal/usecase/dispatchwebhooks"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

var classifiedOnly = []string{"ticket.classified"}

// Covers: EC-146
func TestDelivery_SignatureAndHeaders(t *testing.T) {
	srv, got := receiver(t, 200)
	r := newRig(t, []recipient{{id: "crm", url: srv.URL, events: classifiedOnly, private: true}}, true, nil)
	eventID, ticketID := r.addEvent(t, "ticket.classified", classified())

	r.relayOnce(t)
	res := r.dispatchOnce(t)

	require.Equal(t, 1, res.Delivered)
	reqs := got.all()
	require.Len(t, reqs, 1)
	h, body := reqs[0].header, reqs[0].body

	// The receiver recomputes HMAC-SHA256(secret, X-TT-Timestamp + "." + body) on its own.
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte(h.Get("X-TT-Timestamp") + "." + body))
	require.Equal(t, "v1="+hex.EncodeToString(mac.Sum(nil)), h.Get("X-TT-Signature"))
	require.Equal(t, strconv.FormatInt(start.Unix(), 10), h.Get("X-TT-Timestamp"), "the timestamp comes from the Clock")

	d := r.delivery(t, "crm")
	require.Equal(t, eventID.String(), h.Get("Idempotency-Key"))
	require.Equal(t, eventID.String(), h.Get("X-TT-Event-Id"))
	require.Equal(t, d.ID.String(), h.Get("X-TT-Delivery-Id"))
	require.Equal(t, "ticket.classified", h.Get("X-TT-Event-Type"))
	require.Equal(t, "application/json", h.Get("Content-Type"))
	require.Equal(t, "ticket-triage-webhook/1", h.Get("User-Agent"))

	// The body is the envelope of 04 section 6, without ticket text.
	var env map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &env))
	require.ElementsMatch(t, []string{"event_id", "event_type", "occurred_at", "ticket_id", "data"}, keys(env))
	require.Equal(t, eventID.String(), env["event_id"])
	require.Equal(t, ticketID.String(), env["ticket_id"])
	require.Equal(t, start.Format(time.RFC3339Nano), env["occurred_at"])
	require.ElementsMatch(t, []string{"category", "importance", "action", "primary_language"}, keys(env["data"].(map[string]any)))
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// 03 section 10.2: the same bytes on every attempt (fixed field order, sorted keys of data).
func TestBody_IsDeterministic(t *testing.T) {
	e := port.Event{ID: uuid.New(), Type: "ticket.classified", OccurredAt: start, TicketID: uuid.New(),
		Data: map[string]any{"b": 1, "a": "x", "c": map[string]any{"z": true, "y": nil}}}
	first, err := webhook.Body(e)
	require.NoError(t, err)
	for range 20 {
		again, err := webhook.Body(e)
		require.NoError(t, err)
		require.Equal(t, string(first), string(again))
	}
	require.Contains(t, string(first), `"data":{"a":"x","b":1,"c":{"y":null,"z":true}}`)
	require.Less(t, indexOf(string(first), `"event_id"`), indexOf(string(first), `"event_type"`))
	require.Less(t, indexOf(string(first), `"occurred_at"`), indexOf(string(first), `"data"`))
}

func indexOf(s, sub string) int {
	for i := range s {
		if len(s)-i >= len(sub) && s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestSign_KnownVector(t *testing.T) {
	// HMAC-SHA256("key", "1.{}") computed independently.
	mac := hmac.New(sha256.New, []byte("key"))
	mac.Write([]byte("1.{}"))
	require.Equal(t, "v1="+hex.EncodeToString(mac.Sum(nil)), webhook.Sign([]byte("key"), "1", []byte("{}")))
}

// Covers: EC-148
func TestSend_NameResolvingToAForbiddenAddressIsRefusedAtConnection(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	cases := map[string]string{
		"private 10.0.0.5":          "10.0.0.5",
		"loopback of the receiver":  "127.0.0.1",
		"metadata address":          "169.254.169.254",
		"IPv4-mapped IPv6 loopback": "::ffff:127.0.0.1",
	}
	for name, ip := range cases {
		t.Run(name, func(t *testing.T) {
			lookup := func(context.Context, string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr(ip)}, nil }
			// Both switches off: the name is "public", the address behind it is not.
			r := newRig(t, []recipient{{id: "crm", url: "http://hooks.rebind.test:" + port + "/h", events: classifiedOnly, timeout: 2 * time.Second}}, false, lookup)
			_, ticket := r.addEvent(t, "ticket.classified", classified())

			r.relayOnce(t)
			res := r.dispatchOnce(t)

			require.Equal(t, 1, res.Dead)
			require.Zero(t, hits.Load(), "the receiver got no request")
			d := r.delivery(t, "crm")
			require.Equal(t, statusDead, d.Status)
			require.Equal(t, "blocked_address", d.LastErrorCode)
			require.Len(t, r.store.DeadLetters, 1)
			require.Equal(t, "blocked_address", r.store.DeadLetters[0].Reason)
			require.Equal(t, 1, d.Attempts)
			require.Equal(t, "webhook.dead_lettered", r.store.Audit[len(r.store.Audit)-1].Action)
			require.Equal(t, ticket, *r.store.Audit[len(r.store.Audit)-1].TicketID)
		})
	}
}

const statusDead = "dead"

// Covers: EC-149
func TestDelivery_RedirectIsNotFollowed(t *testing.T) {
	second, secondGot := receiver(t, 200)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, second.URL+"/elsewhere", http.StatusFound)
	}))
	t.Cleanup(first.Close)
	r := newRig(t, []recipient{{id: "crm", url: first.URL, events: classifiedOnly, private: true}}, true, nil)
	r.addEvent(t, "ticket.classified", classified())

	r.relayOnce(t)
	res := r.dispatchOnce(t)

	require.Equal(t, 1, res.Dead)
	require.Empty(t, secondGot.all(), "the second server got no request")
	d := r.delivery(t, "crm")
	require.Equal(t, "dead", d.Status)
	require.Equal(t, "redirect_not_followed", d.LastErrorCode)
	require.Equal(t, "rejected_by_recipient", r.store.DeadLetters[0].Reason)
}

// Covers: EC-150
func TestDelivery_SlowReceiverTimesOutThenBackoffFollowsTheFormula(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); srv.Close() })
	r := newRig(t, []recipient{{id: "crm", url: srv.URL, events: classifiedOnly, private: true, timeout: 100 * time.Millisecond}}, true, nil)
	r.addEvent(t, "ticket.classified", classified())

	r.relayOnce(t)
	res := r.dispatchOnce(t)

	require.Equal(t, 1, res.Retried)
	d := r.delivery(t, "crm")
	require.Equal(t, "pending", d.Status)
	require.Equal(t, 1, d.Attempts)
	require.Equal(t, "timeout", d.LastErrorCode)
	require.Equal(t, start.Add(10*time.Second), d.NextAttemptAt, "5 s * 2^1")
}

// Covers: EC-150
func TestDelivery_EndlessAnswerBodyIsCutAndTheDeliveryIsDelivered(t *testing.T) {
	var written atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := make([]byte, 8<<10)
		for req.Context().Err() == nil {
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	r := newRig(t, []recipient{{id: "crm", url: srv.URL, events: classifiedOnly, private: true, timeout: 5 * time.Second}}, true, nil)
	r.addEvent(t, "ticket.classified", classified())

	r.relayOnce(t)
	done := make(chan dispatchwebhooks.Result, 1)
	go func() { done <- r.dispatchOnce(t) }()
	var res dispatchwebhooks.Result
	select {
	case res = <-done:
	case <-time.After(2 * time.Second): // the recipient timeout is 5 s: reading must stop long before
		t.Fatal("the endless answer body was read until the timeout instead of being cut at 64 KiB")
	}

	require.Equal(t, 1, res.Delivered, "a 200 with an endless body is delivered, the process does not hang")
	d := r.delivery(t, "crm")
	require.Equal(t, "delivered", d.Status)
	require.Equal(t, 200, d.LastHTTPStatus)
	require.NotNil(t, d.DeliveredAt)
}

// Covers: EC-153
func TestDelivery_EnvelopeAboveTheLimitIsNeverSent(t *testing.T) {
	srv, got := receiver(t, 200)
	r := newRig(t, []recipient{{id: "crm", url: srv.URL, events: classifiedOnly, private: true, maxBody: 1024}}, true, nil)
	big := classified()
	big["blob"] = string(make([]byte, 2048))
	r.addEvent(t, "ticket.classified", big)

	r.relayOnce(t)
	res := r.dispatchOnce(t)

	require.Equal(t, 1, res.Dead)
	require.Empty(t, got.all(), "no request was sent")
	require.Equal(t, "payload_too_large", r.store.DeadLetters[0].Reason)
	require.Equal(t, "dead", r.delivery(t, "crm").Status)
}

// Covers: EC-148
func TestSend_UnknownRecipientIsReportedAsCode(t *testing.T) {
	s := webhook.NewSender(webhook.SenderConfig{})
	res := s.Send(context.Background(), port.WebhookRequest{RecipientID: "ghost", Event: port.Event{ID: uuid.New()}})
	require.Equal(t, port.WebhookErrUnknownRecipient, res.ErrorCode)
}

func TestSend_TLSErrorIsACode(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	s := webhook.NewSender(webhook.SenderConfig{
		Recipients:   []webhook.Recipient{{ID: "crm", URL: srv.URL, Secret: []byte(testSecret), Timeout: 2 * time.Second, MaxBodyBytes: 1 << 16, AllowPrivate: true}},
		AllowPrivate: true, // the certificate of httptest is not trusted: the handshake fails
	})
	res := s.Send(context.Background(), port.WebhookRequest{RecipientID: "crm", DeliveryID: uuid.New(), Timestamp: start,
		Event: port.Event{ID: uuid.New(), Type: "ticket.classified", OccurredAt: start, TicketID: uuid.New()}})
	require.Equal(t, port.WebhookErrTLS, res.ErrorCode)
	require.Zero(t, res.HTTPStatus)
}

func TestSend_ErrorsAndLogsNeverCarryTheSecretOrTheURL(t *testing.T) {
	rec := webhook.Recipient{ID: "crm", URL: "https://token-in-path.example/hook/abc123", Secret: []byte("secret-marker-0123456789abcdef0123")}
	require.NotContains(t, rec.String(), "secret-marker")
	require.NotContains(t, rec.String(), "token-in-path")
	require.NotContains(t, fmt.Sprintf("%v %+v %#v", rec, rec, rec), "secret-marker")
}
