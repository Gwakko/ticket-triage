//go:build integration

package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func (e *env) get(t *testing.T, token string, id uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	return do(e.h, http.MethodGet, "/v1/tickets/"+id.String(), token, nil, nil)
}

func (e *env) cancel(t *testing.T, token string, id uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	return do(e.h, http.MethodPost, "/v1/tickets/"+id.String()+"/cancel", token, nil, nil)
}

// submitOne creates a ticket (with one attachment) as svc-intake and returns its id.
func (e *env) submitOne(t *testing.T, key string) uuid.UUID {
	t.Helper()
	rec := e.submit(t, intakeToken, key, ticketPart(validTicket("Where is my order?")), filePart("a.png", "image/png", pngBytes(t, 20, 20)))
	return decodeAccepted(t, rec).TicketID
}

func (e *env) setStatus(t *testing.T, id uuid.UUID, status string) {
	t.Helper()
	_, err := e.pool.Exec(context.Background(), `UPDATE tickets SET status = $2 WHERE id = $1`, id, status)
	require.NoError(t, err)
}

func (e *env) jobStatus(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT status FROM jobs WHERE ticket_id = $1`, id).Scan(&s))
	return s
}

// leaseAny tries to lease a job as a worker would, at the current fake time plus an hour.
func (e *env) leaseAny(t *testing.T) bool {
	t.Helper()
	token, err := uuid.NewV7()
	require.NoError(t, err)
	now := e.clock.Now().Add(time.Hour)
	_, ok, err := postgres.NewJobQueue(postgres.NewStore(e.pool)).Lease(context.Background(),
		port.LeaseParams{Owner: "worker:test:1", Token: token, Now: now, LeaseUntil: now.Add(5 * time.Minute)})
	require.NoError(t, err)
	return ok
}

// Covers: EC-93
func TestCancelAPI_QueuedTicketIsCancelledAndItsJobIsNotLeased(t *testing.T) {
	e := newEnv(t)
	id := e.submitOne(t, idemKey)

	rec := e.cancel(t, intakeToken, id)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"ticket_id":"`+id.String()+`","status":"cancelled"}`, rec.Body.String())
	require.Equal(t, "cancelled", e.jobStatus(t, id))
	require.False(t, e.leaseAny(t), "the worker finds nothing to lease")
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets WHERE id = $1 AND status = 'cancelled'`, id))

	// 03 section 8.3: both audit records and the outbox event.
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.cancel_requested' AND actor_type = 'api_key' AND actor_id = 'svc-intake'`, id))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.cancelled'`, id))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.cancelled' AND payload = '{"previous_status":"queued"}'::jsonb`, id))

	// The state is visible through the read endpoint, and a repeated cancel answers 200 again.
	var got struct {
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(e.get(t, intakeToken, id).Body.Bytes(), &got))
	require.Equal(t, "cancelled", got.Status)
	require.Equal(t, http.StatusOK, e.cancel(t, intakeToken, id).Code)
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.cancelled'`, id), "no second audit record")
}

func TestCancelAPI_ProcessingTicketGets202AndARequest(t *testing.T) {
	e := newEnv(t)
	id := e.submitOne(t, idemKey)
	e.setStatus(t, id, "processing")

	for range 2 { // the second call changes nothing
		rec := e.cancel(t, intakeToken, id)
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		require.JSONEq(t, `{"ticket_id":"`+id.String()+`","status":"processing","cancel_requested":true}`, rec.Body.String())
	}
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets WHERE id = $1 AND status = 'processing' AND cancel_requested_at IS NOT NULL`, id))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.cancel_requested'`, id))
	require.Zero(t, e.count(t, `SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.cancelled'`, id))

	var got struct {
		Status          string `json:"status"`
		CancelRequested bool   `json:"cancel_requested"`
	}
	require.NoError(t, json.Unmarshal(e.get(t, intakeToken, id).Body.Bytes(), &got))
	require.Equal(t, "processing", got.Status)
	require.True(t, got.CancelRequested)
}

// Covers: EC-95
func TestCancelAPI_TicketWithAResultIsNotCancellable(t *testing.T) {
	for _, status := range []string{"in_review", "auto_handled"} {
		t.Run(status, func(t *testing.T) {
			e := newEnv(t)
			id := e.submitOne(t, idemKey)
			e.setStatus(t, id, status)

			rec := e.cancel(t, intakeToken, id)

			require.Equal(t, http.StatusConflict, rec.Code)
			require.Equal(t, "ticket_not_cancellable", decodeProblem(t, rec).Code)
			require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets WHERE id = $1 AND status = $2 AND cancel_requested_at IS NULL`, id, status))
			require.Zero(t, e.count(t, `SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action LIKE 'ticket.cancel%'`, id))
		})
	}
}

func TestCancelAPI_OtherClientsTicketAndUnknownTicketAre404(t *testing.T) {
	e := newEnv(t)
	id := e.submitOne(t, idemKey)

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"other client": e.cancel(t, otherIntakeToken, id),
		"unknown":      e.cancel(t, intakeToken, uuid.New()),
	} {
		require.Equal(t, http.StatusNotFound, rec.Code, name)
		require.Equal(t, "ticket_not_found", decodeProblem(t, rec).Code, name)
	}
	require.Equal(t, "queued", e.jobStatus(t, id))
	require.Equal(t, http.StatusForbidden, e.cancel(t, reviewerToken, id).Code)
}

// 04 section 2.2 for the part that exists before classification.
func TestGetAPI_IntakeSeesItsTicketWithoutReviewerFields(t *testing.T) {
	e := newEnv(t)
	id := e.submitOne(t, idemKey)

	rec := e.get(t, intakeToken, id)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	atts := body["attachments"].([]any)
	require.Len(t, atts, 1)
	att := atts[0].(map[string]any)
	attID, ok := att["attachment_id"].(string)
	require.True(t, ok)
	require.Equal(t, map[string]any{"attachment_id": attID, "ordinal": float64(0), "state": "pending", "final_verdict": nil, "analysis": nil}, att)
	delete(body, "attachments")
	require.Equal(t, map[string]any{
		"ticket_id": id.String(), "status": "queued", "channel": "email", "customer_id": "cust-1",
		"created_at": "2026-12-03T10:00:00Z", "decided_at": nil, "duplicate_of": nil, "cancel_requested": false,
		"decision": nil, "classification": nil, "review": nil,
	}, body)
	require.NotContains(t, rec.Body.String(), "Where is my order?", "ticket text is never returned")
}

func TestGetAPI_ReviewerSeesAnyTicketWithFilenameAndFinalVerdict(t *testing.T) {
	e := newEnv(t)
	id := e.submitOne(t, idemKey)
	_, err := e.pool.Exec(context.Background(), `UPDATE attachments SET final_verdict = 'safe' WHERE ticket_id = $1`, id)
	require.NoError(t, err)

	rec := e.get(t, reviewerToken, id)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		Attachments []map[string]any `json:"attachments"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "a.png", body.Attachments[0]["filename"])
	require.Equal(t, "safe", body.Attachments[0]["final_verdict"])
	require.Contains(t, body.Attachments[0], "analysis")
}

func TestGetAPI_OtherClientsAndUnknownTicketsAre404(t *testing.T) {
	e := newEnv(t)
	id := e.submitOne(t, idemKey)

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"other client": e.get(t, otherIntakeToken, id),
		"unknown":      e.get(t, reviewerToken, uuid.New()),
	} {
		require.Equal(t, http.StatusNotFound, rec.Code, name)
		require.Equal(t, "ticket_not_found", decodeProblem(t, rec).Code, name)
	}
	require.Equal(t, http.StatusBadRequest, do(e.h, http.MethodGet, "/v1/tickets/xyz", intakeToken, nil, nil).Code)
}
