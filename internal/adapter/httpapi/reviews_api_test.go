//go:build integration

package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// reviewRef is a ticket of the worker that waits in the review queue.
type reviewRef struct {
	ticketID, reviewID uuid.UUID
}

// waitReview submits a ticket with one image, lets the worker decide it and returns the ids. The
// worker of the environment must be running.
func (e *env) waitReview(t *testing.T, key, text string) reviewRef {
	t.Helper()
	rec := e.submit(t, intakeToken, key, ticketPart(validTicket(text)), filePart("a.png", "image/png", pngBytes(t, 20, 20)))
	a := decodeAccepted(t, rec)
	require.Eventually(t, func() bool {
		return e.count(t, `SELECT count(*) FROM review_items WHERE ticket_id = $1`, a.TicketID) == 1
	}, 20*time.Second, 10*time.Millisecond, "the worker opens a review item")
	r := reviewRef{ticketID: a.TicketID}
	require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT id FROM review_items WHERE ticket_id = $1`, a.TicketID).Scan(&r.reviewID))
	return r
}

func (e *env) refund(t *testing.T, key string) reviewRef {
	t.Helper()
	return e.waitReview(t, key, "I want a refund for my broken order")
}

func (e *env) resolve(t *testing.T, token string, id uuid.UUID, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	return do(e.h, http.MethodPost, "/v1/reviews/"+id.String()+"/resolve", token,
		map[string]string{"Idempotency-Key": key, "Content-Type": "application/json"}, bytes.NewReader(raw))
}

func (e *env) getReview(t *testing.T, token string, id uuid.UUID) map[string]any {
	t.Helper()
	rec := do(e.h, http.MethodGet, "/v1/reviews/"+id.String(), token, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var m map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &m))
	return m
}

func (e *env) audit(t *testing.T, id uuid.UUID) []map[string]any {
	t.Helper()
	rec := do(e.h, http.MethodGet, "/v1/audit?ticket_id="+id.String(), reviewerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	return page.Items
}

func countAction(entries []map[string]any, action string) int {
	n := 0
	for _, e := range entries {
		if e["action"] == action {
			n++
		}
	}
	return n
}

// setAttachment puts the only attachment of the ticket into a state the fake provider never
// produces (restricted, quarantined).
func (e *env) setAttachment(t *testing.T, ticketID uuid.UUID, state, verdict string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, e.pool.QueryRow(context.Background(),
		`UPDATE attachments SET state = $2, final_verdict = $3 WHERE ticket_id = $1 RETURNING id`, ticketID, state, verdict).Scan(&id))
	return id
}

func approveBody(version int) map[string]any {
	return map[string]any{"expected_version": version, "resolution": "approved"}
}

func overrideBody(version int, final map[string]any) map[string]any {
	return map[string]any{"expected_version": version, "resolution": "overridden", "final": final}
}

func finalLabels(action string, template any) map[string]any {
	return map[string]any{"category": "delivery", "importance": "medium", "urgency": "normal", "is_claim": false, "action": action, "template_id": template}
}

func TestReviewsAPI_QueueDetailAndApproval(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.refund(t, "key-refund-01")

	// The list shows the open item to the reviewer only.
	rec := do(e.h, http.MethodGet, "/v1/reviews", reviewerToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list struct {
		Items []struct {
			ReviewID string `json:"review_id"`
			Kind     string `json:"kind"`
			Status   string `json:"status"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)
	require.Equal(t, r.reviewID.String(), list.Items[0].ReviewID)
	require.Equal(t, "needs_approval", list.Items[0].Kind)

	detail := e.getReview(t, reviewerToken, r.reviewID)
	require.EqualValues(t, 1, detail["version"])
	require.Equal(t, "open", detail["status"])
	require.Equal(t, "refund", detail["proposed"].(map[string]any)["action"])
	require.Nil(t, detail["final"])
	require.Nil(t, detail["attachment_verdicts"])

	// Approve.
	res := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", approveBody(1))
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Empty(t, res.Header().Get("Idempotent-Replayed"))
	var done map[string]any
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &done))
	require.Equal(t, "resolved", done["status"])
	require.EqualValues(t, 2, done["version"])
	require.Equal(t, "approved", done["resolution"])
	require.Equal(t, "svc-reviewer", done["resolved_by"])
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets WHERE id = $1 AND status = 'resolved'`, r.ticketID))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.review_resolved'`, r.ticketID))

	// The open queue is empty, the resolved one has the item.
	empty := do(e.h, http.MethodGet, "/v1/reviews?status=open", reviewerToken, nil, nil)
	require.JSONEq(t, `{"items":[],"next_cursor":null}`, empty.Body.String())
	resolved := do(e.h, http.MethodGet, "/v1/reviews?status=resolved", reviewerToken, nil, nil)
	require.Contains(t, resolved.Body.String(), r.reviewID.String())
}

// Covers: EC-100
func TestReviewsAPI_ReplayWithTheSameKeyAndBodyIs200WithTheReplayedHeader(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.refund(t, "key-refund-01")
	first := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", approveBody(1))
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())

	second := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", approveBody(1))

	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	require.Equal(t, "true", second.Header().Get("Idempotent-Replayed"))
	require.JSONEq(t, first.Body.String(), second.Body.String(), "the same representation")
	require.Equal(t, 1, countAction(e.audit(t, r.ticketID), "review.resolved"), "one audit record")
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.review_resolved'`, r.ticketID), "one event")
}

// Covers: EC-101
func TestReviewsAPI_AnotherKeyOnAClosedItemIs409ReviewClosed(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.refund(t, "key-refund-01")
	require.Equal(t, http.StatusOK, e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", approveBody(1)).Code)
	before := e.getReview(t, reviewerToken, r.reviewID)

	// The reviewer has read the closed item (version 2) and tries to close it again.
	rec := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-02", overrideBody(2, finalLabels("none", nil)))

	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Equal(t, "review_closed", decodeProblem(t, rec).Code)
	require.Equal(t, before, e.getReview(t, reviewerToken, r.reviewID), "the data did not change")
	require.Equal(t, 1, countAction(e.audit(t, r.ticketID), "review.resolved"))
}

// Covers: EC-102
func TestReviewsAPI_SameKeyAnotherBodyIs422IdempotencyKeyReused(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.refund(t, "key-refund-01")
	require.Equal(t, http.StatusOK, e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", approveBody(1)).Code)

	rec := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", overrideBody(1, finalLabels("none", nil)))

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Equal(t, "idempotency_key_reused", decodeProblem(t, rec).Code)
	require.Equal(t, "approved", e.getReview(t, reviewerToken, r.reviewID)["resolution"])
}

// Covers: EC-104
func TestReviewsAPI_ApproveOfANeedsHumanItemIs422(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.waitReview(t, "key-blank-001", " ") // a blank text with an image: needs_human (EC-09)

	rec := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", approveBody(1))

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Equal(t, "approve_not_allowed", decodeProblem(t, rec).Code)
	require.Equal(t, "open", e.getReview(t, reviewerToken, r.reviewID)["status"])
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets WHERE id = $1 AND status = 'in_review'`, r.ticketID))
}

// Covers: EC-105
func TestReviewsAPI_ApprovedWithFinalIs422WithTheField(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.refund(t, "key-refund-01")
	body := approveBody(1)
	body["final"] = finalLabels("refund", nil)

	rec := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", body)

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	p := decodeFields(t, rec)
	require.Equal(t, "validation_failed", p.Code)
	require.Contains(t, rec.Body.String(), `"field":"final"`)
	require.Contains(t, rec.Body.String(), `"code":"must_be_absent"`)
	require.Equal(t, "open", e.getReview(t, reviewerToken, r.reviewID)["status"])
}

// Covers: EC-106
func TestReviewsAPI_OverrideBreakingTheTemplateRuleIs422(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.refund(t, "key-refund-01")

	rec := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", overrideBody(1, finalLabels("refund", "order_status")))

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Equal(t, "validation_failed", decodeProblem(t, rec).Code)
	require.Contains(t, rec.Body.String(), `"field":"final.template_id"`)
	require.Contains(t, rec.Body.String(), `"code":"must_be_absent"`)

	missing := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-02", overrideBody(1, finalLabels("reply_template", nil)))
	require.Equal(t, http.StatusUnprocessableEntity, missing.Code, missing.Body.String())
	require.Contains(t, missing.Body.String(), `"code":"required"`)
	require.Equal(t, "open", e.getReview(t, reviewerToken, r.reviewID)["status"])
}

// Covers: EC-107
func TestReviewsAPI_IntakeIsForbiddenAndAForeignTicketIs404(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.refund(t, "key-refund-01")

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"list":    do(e.h, http.MethodGet, "/v1/reviews", intakeToken, nil, nil),
		"get":     do(e.h, http.MethodGet, "/v1/reviews/"+r.reviewID.String(), intakeToken, nil, nil),
		"resolve": e.resolve(t, intakeToken, r.reviewID, "resolve-key-01", approveBody(1)),
		"audit":   do(e.h, http.MethodGet, "/v1/audit?ticket_id="+r.ticketID.String(), intakeToken, nil, nil),
	} {
		require.Equal(t, http.StatusForbidden, rec.Code, name)
		require.Equal(t, "forbidden", decodeProblem(t, rec).Code, name)
	}
	require.Equal(t, "open", e.getReview(t, reviewerToken, r.reviewID)["status"], "nothing was resolved")

	// Another client's ticket does not exist for an intake key.
	other := do(e.h, http.MethodGet, "/v1/tickets/"+r.ticketID.String(), otherIntakeToken, nil, nil)
	require.Equal(t, http.StatusNotFound, other.Code)
	require.Equal(t, "ticket_not_found", decodeProblem(t, other).Code)
}

// Covers: EC-63
func TestReviewsAPI_AVerdictClearsAQuarantinedAttachmentAndIsAudited(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.waitReview(t, "key-blank-001", " ")
	att := e.setAttachment(t, r.ticketID, "quarantined", "explicit")
	body := overrideBody(1, finalLabels("escalate", nil))
	body["attachment_verdicts"] = []map[string]any{{"attachment_id": att, "verdict": "clear"}}

	rec := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM attachments WHERE id = $1 AND state = 'clear'`, att))
	entries := e.audit(t, r.ticketID)
	require.Equal(t, 1, countAction(entries, "attachment.verdict_changed"))
	for _, en := range entries {
		if en["action"] == "attachment.verdict_changed" {
			require.Equal(t, "svc-reviewer", en["actor_id"])
			require.Equal(t, att.String(), en["attachment_id"])
			require.Equal(t, map[string]any{"from_state": "quarantined", "to_state": "clear"}, en["details"])
		}
	}
	// The reviewer can now read the bytes without a reveal, and nothing is audited as a reveal.
	content := do(e.h, http.MethodGet, "/v1/attachments/"+att.String()+"/content", reviewerToken, nil, nil)
	require.Equal(t, http.StatusOK, content.Code, content.Body.String())
}

// Covers: EC-64
func TestReviewsAPI_ARestrictedAttachmentWithoutAVerdictIs422AndTheReviewStaysOpen(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.waitReview(t, "key-blank-001", " ")
	att := e.setAttachment(t, r.ticketID, "restricted", "suggestive")

	rec := e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", overrideBody(1, finalLabels("escalate", nil)))

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Equal(t, "attachment_verdict_required", decodeProblem(t, rec).Code)
	require.Equal(t, "open", e.getReview(t, reviewerToken, r.reviewID)["status"])
	require.EqualValues(t, 1, e.getReview(t, reviewerToken, r.reviewID)["version"])
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM attachments WHERE id = $1 AND state = 'restricted'`, att))
	require.Zero(t, countAction(e.audit(t, r.ticketID), "review.resolved"))
}

// Covers: EC-52
func TestAttachmentsAPI_AQuarantinedAttachmentNeedsAReveal(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.waitReview(t, "key-blank-001", " ")
	att := e.setAttachment(t, r.ticketID, "quarantined", "explicit")
	url := "/v1/attachments/" + att.String() + "/content"

	intake := do(e.h, http.MethodGet, url+"?reveal=true", intakeToken, nil, nil)
	require.Equal(t, http.StatusForbidden, intake.Code)
	require.Equal(t, "forbidden", decodeProblem(t, intake).Code)

	plain := do(e.h, http.MethodGet, url, reviewerToken, nil, nil)
	require.Equal(t, http.StatusForbidden, plain.Code)
	require.Equal(t, "attachment_quarantined", decodeProblem(t, plain).Code)
	require.Zero(t, countAction(e.audit(t, r.ticketID), "attachment.revealed"))
}

// Covers: EC-62
func TestAttachmentsAPI_ARevealReturnsTheSanitizedBytesAndIsAudited(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.waitReview(t, "key-blank-001", " ")
	att := e.setAttachment(t, r.ticketID, "quarantined", "explicit")

	rec := do(e.h, http.MethodGet, "/v1/attachments/"+att.String()+"/content?reveal=true", reviewerToken, nil, nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "image/png", rec.Header().Get("Content-Type"))
	require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	require.Contains(t, rec.Header().Get("Cache-Control"), "no-store")
	require.True(t, bytes.HasPrefix(rec.Body.Bytes(), []byte("\x89PNG")), "the bytes are an image")
	entries := e.audit(t, r.ticketID)
	require.Equal(t, 1, countAction(entries, "attachment.revealed"))
	for _, en := range entries {
		if en["action"] == "attachment.revealed" {
			require.Equal(t, "svc-reviewer", en["actor_id"])
			require.Equal(t, att.String(), en["attachment_id"])
		}
	}
	// The same call twice is two reveals.
	do(e.h, http.MethodGet, "/v1/attachments/"+att.String()+"/content?reveal=true", reviewerToken, nil, nil)
	require.Equal(t, 2, countAction(e.audit(t, r.ticketID), "attachment.revealed"))
}

func TestAttachmentsAPI_UnknownAndPendingAttachments(t *testing.T) {
	e := newEnv(t)
	missing := do(e.h, http.MethodGet, "/v1/attachments/"+uuid.NewString()+"/content", reviewerToken, nil, nil)
	require.Equal(t, http.StatusNotFound, missing.Code)
	require.Equal(t, "attachment_not_found", decodeProblem(t, missing).Code)

	id := e.submitOne(t, idemKey) // no worker: the attachment is pending
	var att uuid.UUID
	require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT id FROM attachments WHERE ticket_id = $1`, id).Scan(&att))
	rec := do(e.h, http.MethodGet, "/v1/attachments/"+att.String()+"/content", reviewerToken, nil, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Equal(t, "attachment_not_ready", decodeProblem(t, rec).Code)
}

func TestAuditAPI_PagesByCursor(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	r := e.refund(t, "key-refund-01")
	require.Equal(t, http.StatusOK, e.resolve(t, reviewerToken, r.reviewID, "resolve-key-01", approveBody(1)).Code)
	all := e.audit(t, r.ticketID)
	require.GreaterOrEqual(t, len(all), 2)

	var seen []any
	cursor := ""
	for range 50 {
		rec := do(e.h, http.MethodGet, "/v1/audit?limit=1&ticket_id="+r.ticketID.String()+cursor, reviewerToken, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var page struct {
			Items      []map[string]any `json:"items"`
			NextCursor *string          `json:"next_cursor"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
		require.Len(t, page.Items, 1)
		seen = append(seen, page.Items[0]["id"])
		if page.NextCursor == nil {
			break
		}
		cursor = "&cursor=" + *page.NextCursor
	}
	require.Len(t, seen, len(all))

	bad := do(e.h, http.MethodGet, "/v1/audit?ticket_id="+r.ticketID.String()+"&cursor=x", reviewerToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, bad.Code)
	require.Equal(t, "invalid_cursor", decodeProblem(t, bad).Code)
	zero := do(e.h, http.MethodGet, "/v1/audit?limit=0&ticket_id="+r.ticketID.String(), reviewerToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, zero.Code)
}

func TestReviewsAPI_ParametersAndBodyChecks(t *testing.T) {
	e := newEnv(t)
	for target, want := range map[string]string{
		"/v1/reviews?limit=0":          "invalid_parameter",
		"/v1/reviews?limit=101":        "invalid_parameter",
		"/v1/reviews?status=nope":      "invalid_parameter",
		"/v1/reviews?priority=urgent":  "invalid_parameter",
		"/v1/reviews?cursor=%21%21%21": "invalid_cursor",
	} {
		rec := do(e.h, http.MethodGet, target, reviewerToken, nil, nil)
		require.Equal(t, http.StatusBadRequest, rec.Code, target)
		require.Equal(t, want, decodeProblem(t, rec).Code, target)
	}
	id := uuid.New()
	notJSON := do(e.h, http.MethodPost, "/v1/reviews/"+id.String()+"/resolve", reviewerToken,
		map[string]string{"Idempotency-Key": "resolve-key-01", "Content-Type": "text/plain"}, strings.NewReader("{}"))
	require.Equal(t, http.StatusUnsupportedMediaType, notJSON.Code)
	unknown := do(e.h, http.MethodPost, "/v1/reviews/"+id.String()+"/resolve", reviewerToken,
		map[string]string{"Idempotency-Key": "resolve-key-01", "Content-Type": "application/json"},
		strings.NewReader(`{"expected_version":1,"resolution":"approved","extra":1}`))
	require.Equal(t, http.StatusUnprocessableEntity, unknown.Code)
	require.Contains(t, unknown.Body.String(), `"code":"unknown_field"`)
	missing := e.resolve(t, reviewerToken, id, "resolve-key-01", approveBody(1))
	require.Equal(t, http.StatusNotFound, missing.Code)
	require.Equal(t, "review_not_found", decodeProblem(t, missing).Code)
}
