package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/cancelticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/getticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/ticketview"
)

type fakeGetter struct {
	got getticket.Input
	out getticket.Output
	err error
}

func (f *fakeGetter) Execute(_ context.Context, in getticket.Input) (getticket.Output, error) {
	f.got = in
	return f.out, f.err
}

type fakeCanceller struct {
	got cancelticket.Input
	out cancelticket.Output
	err error
}

func (f *fakeCanceller) Execute(_ context.Context, in cancelticket.Input) (cancelticket.Output, error) {
	f.got = in
	return f.out, f.err
}

func readHandler(g *fakeGetter, c *fakeCanceller) http.Handler {
	return httpapi.NewHandler(httpapi.Deps{Logger: discardLogger(), IDs: fixedIDs{}, Keys: testKeys(), Get: g, Cancel: c})
}

var ticketID = uuid.MustParse("0193a1d2-7c4e-7b8a-9f00-2c1e5a6b7d80")

func TestGetHandler_RendersTheTicketResultWithNullsForMissingParts(t *testing.T) {
	created := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	attID := uuid.MustParse("0193a1d2-7c4e-7b8a-9f00-2c1e5a6b7d81")
	g := &fakeGetter{out: getticket.Output{
		TicketID: ticketID, Status: ticket.StatusProcessing, Channel: "email", CustomerID: "c-42",
		CreatedAt: created, CancelRequested: true,
		Result: ticketview.Result{Attachments: []ticketview.Attachment{{ID: attID, Ordinal: 0, State: attachment.StatePending}}},
	}}

	rec := do(readHandler(g, nil), http.MethodGet, "/v1/tickets/"+ticketID.String(), intakeToken, nil, nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "svc-intake", g.got.Actor.KeyName)
	require.Equal(t, ticketID, g.got.TicketID)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, map[string]any{
		"ticket_id": ticketID.String(), "status": "processing", "channel": "email", "customer_id": "c-42",
		"created_at": "2026-12-03T10:00:00Z", "decided_at": nil, "duplicate_of": nil, "cancel_requested": true,
		"decision": nil, "classification": nil, "review": nil,
		"attachments": []any{map[string]any{
			"attachment_id": attID.String(), "ordinal": float64(0), "state": "pending", "final_verdict": nil, "analysis": nil,
		}},
	}, body)
}

func TestGetHandler_ReviewerFieldsAppearForTheReviewerRole(t *testing.T) {
	verdict := attachment.VerdictSafe
	name := "photo.png"
	g := &fakeGetter{out: getticket.Output{
		TicketID: ticketID, Status: ticket.StatusInReview, Channel: "chat", CustomerID: "c-1",
		Result: ticketview.Result{Attachments: []ticketview.Attachment{{ID: uuid.New(), State: attachment.StateClear, Filename: &name, FinalVerdict: &verdict}}},
	}}
	rec := do(readHandler(g, nil), http.MethodGet, "/v1/tickets/"+ticketID.String(), reviewerToken, nil, nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "svc-reviewer", g.got.Actor.KeyName)
	var body struct {
		Attachments []map[string]any `json:"attachments"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "photo.png", body.Attachments[0]["filename"])
	require.Equal(t, "safe", body.Attachments[0]["final_verdict"])
}

func TestGetHandler_ErrorsBecomeProblems(t *testing.T) {
	g := &fakeGetter{err: apperr.New(apperr.TicketNotFound, "ticket not found")}
	h := readHandler(g, nil)

	rec := do(h, http.MethodGet, "/v1/tickets/"+ticketID.String(), intakeToken, nil, nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, "ticket_not_found", decodeProblem(t, rec).Code)

	rec = do(h, http.MethodGet, "/v1/tickets/not-a-uuid", intakeToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "invalid_parameter", decodeProblem(t, rec).Code)

	rec = do(h, http.MethodGet, "/v1/tickets/"+ticketID.String(), "", nil, nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestCancelHandler_Answers200ForACancelledTicketAnd202ForARequest(t *testing.T) {
	c := &fakeCanceller{out: cancelticket.Output{TicketID: ticketID, Status: ticket.StatusCancelled}}
	h := readHandler(nil, c)

	rec := do(h, http.MethodPost, "/v1/tickets/"+ticketID.String()+"/cancel", intakeToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"ticket_id":"`+ticketID.String()+`","status":"cancelled"}`, rec.Body.String())
	require.Equal(t, "svc-intake", c.got.Actor.KeyName)
	require.Equal(t, ticketID, c.got.TicketID)

	c.out = cancelticket.Output{TicketID: ticketID, Status: ticket.StatusProcessing, CancelRequested: true}
	rec = do(h, http.MethodPost, "/v1/tickets/"+ticketID.String()+"/cancel", intakeToken, nil, nil)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"ticket_id":"`+ticketID.String()+`","status":"processing","cancel_requested":true}`, rec.Body.String())
}

func TestCancelHandler_ErrorsBecomeProblems(t *testing.T) {
	c := &fakeCanceller{err: apperr.New(apperr.TicketNotCancellable, "x")}
	h := readHandler(nil, c)

	rec := do(h, http.MethodPost, "/v1/tickets/"+ticketID.String()+"/cancel", intakeToken, nil, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, "ticket_not_cancellable", decodeProblem(t, rec).Code)

	rec = do(h, http.MethodPost, "/v1/tickets/"+ticketID.String()+"/cancel", reviewerToken, nil, nil)
	require.Equal(t, http.StatusForbidden, rec.Code, "04 section 1: cancel is an intake operation")

	rec = do(h, http.MethodPost, "/v1/tickets/xyz/cancel", intakeToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "invalid_parameter", decodeProblem(t, rec).Code)
}
