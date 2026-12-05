//go:build integration

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	blobfs "github.com/Gwakko/ticket-triage/internal/adapter/blobstore/fs"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// Markers placed in the ticket and in the provider answers. None of them may reach a log record.
const (
	specMarker     = "ZZ-SECRET-MARKER" // 05 EC-112
	subjectMarker  = "ZZ-SUBJECT-MARKER-4f1a"
	emailMarker    = "zz.person.4f1a@example.invalid"
	providerMarker = "ZZ-PROVIDER-ANSWER-9c2e"
	apiKeyValue    = "sk-ZZ-PROVIDER-KEY-77b3"
	intakeTok      = "ZZ-TOKEN-INTAKE-5d10"
	otherTok       = "ZZ-TOKEN-OTHER-INTAKE-5d11"
	reviewerTok    = "ZZ-TOKEN-REVIEWER-5d12"
)

// sink is the shared record store of every handler derived from one root handler.
type sink struct {
	mu    sync.Mutex
	lines []string
}

func (s *sink) add(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, line)
}

func (s *sink) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lines)
}

// interceptor is a slog.Handler that keeps every record (all levels) as one flat line: the message
// and every attribute, nested groups included, and the attributes added by With and WithGroup.
type interceptor struct {
	sink   *sink
	groups []string
	attrs  []string
}

func (h *interceptor) Enabled(context.Context, slog.Level) bool { return true }

func (h *interceptor) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.attrs = slices.Clone(h.attrs)
	for _, a := range as {
		c.attrs = flatten(c.attrs, h.groups, a)
	}
	return &c
}

func (h *interceptor) WithGroup(name string) slog.Handler {
	c := *h
	c.groups = append(slices.Clone(h.groups), name)
	return &c
}

func (h *interceptor) Handle(_ context.Context, r slog.Record) error {
	parts := append([]string{"level=" + r.Level.String(), "msg=" + r.Message}, h.attrs...)
	r.Attrs(func(a slog.Attr) bool {
		parts = flatten(parts, h.groups, a)
		return true
	})
	h.sink.add(strings.Join(parts, " "))
	return nil
}

func flatten(dst, groups []string, a slog.Attr) []string {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		inner := groups
		if a.Key != "" {
			inner = append(slices.Clone(groups), a.Key)
		}
		for _, ga := range v.Group() {
			dst = flatten(dst, inner, ga)
		}
		return dst
	}
	key := strings.Join(append(slices.Clone(groups), a.Key), ".")
	return append(dst, fmt.Sprintf("%s=%+v", key, v.Any()))
}

// markerAnswers wraps a fake provider: every string field of an answer that carries model-written
// content (the reason, the image description, the text read from the image) is replaced by a
// marker, so a log line that copies provider content is caught.
type markerAnswers struct{ fakeProvider }

func (p markerAnswers) TextAnalyzer(r routing.Route) port.TextAnalyzer {
	return markedText{p.fakeProvider.TextAnalyzer(r)}
}

func (p markerAnswers) ImageAnalyzer(r routing.Route) port.ImageAnalyzer {
	return markedImage{p.fakeProvider.ImageAnalyzer(r)}
}

type markedText struct{ port.TextAnalyzer }

func (m markedText) AnalyzeText(ctx context.Context, req port.TextRequest) (port.ModelResponse, error) {
	resp, err := m.TextAnalyzer.AnalyzeText(ctx, req)
	resp.Body = tagBody(resp.Body)
	return resp, err
}

type markedImage struct{ port.ImageAnalyzer }

func (m markedImage) AnalyzeImage(ctx context.Context, req port.ImageRequest) (port.ModelResponse, error) {
	resp, err := m.ImageAnalyzer.AnalyzeImage(ctx, req)
	resp.Body = tagBody(resp.Body)
	return resp, err
}

func tagBody(body []byte) []byte {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	for _, k := range []string{"reason", "description", "visible_text"} {
		if _, ok := m[k]; ok {
			m[k] = providerMarker + "-" + k
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// apiClient talks to the API of the test.
type apiClient struct {
	t    *testing.T
	base string
}

func (c apiClient) do(method, path, token string, headers map[string]string, body []byte) (int, []byte) {
	c.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, c.base+path, bytes.NewReader(body))
	require.NoError(c.t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)
	return resp.StatusCode, data
}

func (c apiClient) submit(token, idemKey, subject, text string, pngData []byte) uuid.UUID {
	c.t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	meta, err := json.Marshal(map[string]any{"customer_id": "cust-1", "channel": "email", "subject": subject, "text": text})
	require.NoError(c.t, err)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="ticket"`)
	h.Set("Content-Type", "application/json")
	pw, err := w.CreatePart(h)
	require.NoError(c.t, err)
	_, err = pw.Write(meta)
	require.NoError(c.t, err)
	if pngData != nil {
		h = textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="attachments"; filename="photo.png"`)
		h.Set("Content-Type", "image/png")
		pw, err = w.CreatePart(h)
		require.NoError(c.t, err)
		_, err = pw.Write(pngData)
		require.NoError(c.t, err)
	}
	require.NoError(c.t, w.Close())
	status, data := c.do(http.MethodPost, "/v1/tickets", token,
		map[string]string{"Content-Type": w.FormDataContentType(), "Idempotency-Key": idemKey}, buf.Bytes())
	require.Equal(c.t, http.StatusAccepted, status, string(data))
	var out struct {
		TicketID uuid.UUID `json:"ticket_id"`
	}
	require.NoError(c.t, json.Unmarshal(data, &out))
	return out.TicketID
}

func (c apiClient) json(method, path, token string, headers map[string]string, body any) (int, []byte) {
	c.t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		require.NoError(c.t, err)
		merged := map[string]string{"Content-Type": "application/json"}
		for k, v := range headers {
			merged[k] = v
		}
		headers = merged
	}
	return c.do(method, path, token, headers, raw)
}

func samplePNG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewGray(image.Rect(0, 0, 24, 24))))
	return b.Bytes()
}

// auditRow is one audit_log record read straight from the table.
type auditRow struct {
	Action  string
	Actor   string
	Details map[string]string
}

func auditRows(t *testing.T, pool *pgxpool.Pool, ticket uuid.UUID) []auditRow {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT action, actor_type, details FROM audit_log WHERE ticket_id = $1 ORDER BY id`, ticket)
	require.NoError(t, err)
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		var raw []byte
		require.NoError(t, rows.Scan(&r.Action, &r.Actor, &raw))
		require.NoError(t, json.Unmarshal(raw, &r.Details))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func actions(rows []auditRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Action
	}
	return out
}

func (r auditRow) keys() []string {
	ks := make([]string, 0, len(r.Details))
	for k := range r.Details {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

// allowedKeys is the table of 01 section 5.6: the keys of `details` per action (webhook.dead_lettered
// belongs to M7.2 and is not produced here).
var allowedKeys = map[string][]string{
	"ticket.received":            {"channel", "attachment_count", "idempotency_replayed"},
	"ticket.duplicate_detected":  {"duplicate_of"},
	"ticket.processing_started":  {"job_id", "attempt"},
	"attachment.sanitized":       {"sanitizer_version", "sanitized_sha256", "width", "height"},
	"attachment.rejected":        {"code"},
	"attachment.skipped":         {"code"},
	"image.analyzed":             {"tier", "provider", "model_id", "route_id", "routing_version", "fallback_depth", "prompt_version", "schema_version", "adult_content", "cache_hit"},
	"ticket.classified":          {"tier", "provider", "model_id", "route_id", "routing_version", "fallback_depth", "prompt_version", "schema_version", "copied_from"},
	"ticket.escalated":           {"step", "trigger"},
	"llm.call_failed":            {"step", "stage", "tier", "provider", "route_id", "outcome", "http_status", "attempt"},
	"llm.fallback_used":          {"stage", "from_route", "to_route", "cause", "fallback_depth"},
	"ticket.decided":             {"outcome", "reasons", "priority", "policy_version", "threshold_route", "routing_versions", "action", "template_id"},
	"attachment.quarantined":     {"verdict", "by"},
	"review.opened":              {"kind", "priority"},
	"review.resolved":            {"resolution", "final_action", "changed_fields"},
	"attachment.verdict_changed": {"from_state", "to_state"},
	"attachment.revealed":        {"state"},
	"ticket.cancel_requested":    {"previous_status"},
	"ticket.cancelled":           {"previous_status"},
	"job.retry_scheduled":        {"job_id", "attempt", "error_code", "run_at"},
	"job.dead":                   {"job_id", "attempts", "error_code"},
}

// requiredKeys are the keys that an entry of the action must carry in the runs of this test (every
// key of the 5.6 row that applies: copied_from only to a copy, and so on). EC-109 lists the version
// keys of image.analyzed, ticket.classified and ticket.decided.
var requiredKeys = map[string][]string{
	"ticket.received":            {"channel", "attachment_count", "idempotency_replayed"},
	"ticket.duplicate_detected":  {"duplicate_of"},
	"ticket.processing_started":  {"job_id", "attempt"},
	"attachment.sanitized":       {"sanitizer_version", "sanitized_sha256", "width", "height"},
	"image.analyzed":             {"tier", "provider", "model_id", "route_id", "routing_version", "fallback_depth", "prompt_version", "schema_version", "adult_content", "cache_hit"},
	"ticket.classified":          {"tier", "provider", "model_id", "route_id", "routing_version", "fallback_depth", "prompt_version", "schema_version"},
	"ticket.escalated":           {"step", "trigger"},
	"ticket.decided":             {"outcome", "policy_version", "threshold_route", "routing_versions", "action"},
	"review.opened":              {"kind", "priority"},
	"review.resolved":            {"resolution", "final_action", "changed_fields"},
	"attachment.verdict_changed": {"from_state", "to_state"},
	"attachment.revealed":        {"state"},
	"ticket.cancel_requested":    {"previous_status"},
	"ticket.cancelled":           {"previous_status"},
}

// checkAuditShape verifies every record against the 5.6 table: a known action, keys from the
// whitelist, the required keys, no empty values and no ticket or provider content.
func checkAuditShape(t *testing.T, name string, rows []auditRow, forbidden []string) {
	t.Helper()
	for _, r := range rows {
		allowed, known := allowedKeys[r.Action]
		require.True(t, known, "%s: action %q is not in 01 section 5.6", name, r.Action)
		for _, k := range r.keys() {
			require.Contains(t, allowed, k, "%s: %s has the key %q that 5.6 does not list", name, r.Action, k)
			if r.Action != "ticket.decided" || k != "reasons" { // an empty reason list is the empty string
				require.NotEmpty(t, r.Details[k], "%s: %s key %q is empty", name, r.Action, k)
			}
			for _, f := range forbidden {
				require.NotContains(t, r.Details[k], f, "%s: %s key %q holds ticket or provider content", name, r.Action, k)
			}
		}
		for _, k := range requiredKeys[r.Action] {
			require.Contains(t, r.Details, k, "%s: %s misses the key %q of 5.6", name, r.Action, k)
		}
	}
}

func (h *logsRig) waitFor(cond func() bool, msg string) {
	h.t.Helper()
	require.Eventually(h.t, cond, 30*time.Second, 10*time.Millisecond, msg)
}

func (h *logsRig) count(q string, args ...any) int {
	h.t.Helper()
	var n int
	require.NoError(h.t, h.pool.QueryRow(context.Background(), q, args...).Scan(&n))
	return n
}

// logsRig is the API and the worker of one test, built through the app package over one database
// and logging into one interceptor.
type logsRig struct {
	t       *testing.T
	pool    *pgxpool.Pool
	cfg     config.Config
	api     apiClient
	logs    *sink
	logger  *slog.Logger
	rc      routing.Config
	pc      policy.Config
	stopAPI func()
	stopWrk func()
	// workerOpts are added to the options of BuildWorker; worker is the worker once started.
	workerOpts []WorkerOption
	worker     *Worker
}

// rigOptions customize the rig: options of the API and of the worker, and a change of the
// configuration before either is built.
type rigOptions struct {
	api    []APIOption
	worker []WorkerOption
	cfg    func(*config.Config)
}

func newLogsRig(t *testing.T, routingFile string, mutate func(*policy.Config)) *logsRig {
	t.Helper()
	return newLogsRigWith(t, routingFile, mutate, rigOptions{})
}

func newLogsRigWith(t *testing.T, routingFile string, mutate func(*policy.Config), ro rigOptions) *logsRig {
	t.Helper()
	url := testkit.NewDBURL(t)
	pool, err := pgxpool.New(context.Background(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	blobDir := t.TempDir()
	_, err = blobfs.New(blobDir)
	require.NoError(t, err)

	key := func(name, role, token string) config.APIKey {
		return config.APIKey{Name: name, Role: role, SHA256: sha256.Sum256([]byte(token))}
	}
	cfg := config.Config{
		DBURL: url, DBStatementTimeout: 10 * time.Second, BlobDir: blobDir,
		TicketMaxProcessing: 2 * time.Hour, JobMaxAttempts: 5,
		APIKeys: []config.APIKey{
			key("svc-intake", config.RoleIntake, intakeTok),
			key("svc-intake-b", config.RoleIntake, otherTok),
			key("svc-reviewer", config.RoleReviewer, reviewerTok),
		},
		WorkerConcurrency: 1, JobLease: time.Minute, WorkerShutdownGrace: time.Second,
		Publisher: config.PublisherLog, OutboxPoll: 10 * time.Millisecond,
		TokenBudgetPerTicket: 100000, LLMMaxTextRunes: 12000, ImageMaxLongEdge: 1568,
	}
	if ro.cfg != nil {
		ro.cfg(&cfg)
	}
	s := &sink{}
	logger := slog.New(&interceptor{sink: s})

	// The provider "fake" becomes a keyed one (it needs an API key from the environment lookup) and
	// answers with marker content.
	rc := loadRouting(t, routingFile)
	providers := map[string]routing.Provider{}
	for k, v := range rc.Providers {
		v.Adapter, v.APIKeyEnv = keyedKind, keyedEnv
		providers[k] = v
	}
	rc.Providers = providers

	pc := loadPolicy(t)
	if mutate != nil {
		mutate(&pc)
	}
	h := &logsRig{t: t, pool: pool, cfg: cfg, logs: s, logger: logger, rc: rc, pc: pc, workerOpts: ro.worker}
	api, err := BuildAPI(cfg, rc, pc, append([]APIOption{WithAPILogger(logger)}, ro.api...)...)
	require.NoError(t, err)
	srv := httptest.NewServer(api.server.Handler)
	h.api = apiClient{t: t, base: srv.URL}
	h.stopAPI = func() { srv.Close(); api.pool.Close() }
	t.Cleanup(h.stopAPI)
	return h
}

func (h *logsRig) startWorker() {
	h.t.Helper()
	spec := fake.Spec()
	spec.RequiresAPIKey = true
	kinds := adapterKinds()
	kinds[keyedKind] = adapterKind{spec, func(in ProviderInit) (ProviderClient, error) {
		p, err := newFakeProvider(in)
		if err != nil {
			return nil, err
		}
		return markerAnswers{p.(fakeProvider)}, nil
	}}
	secrets := func(name string) (string, bool) {
		if name == keyedEnv {
			return apiKeyValue, true
		}
		return "", false
	}
	w, err := BuildWorker(context.Background(), h.cfg, h.rc, h.pc, append([]WorkerOption{
		WithLogger(h.logger), WithRandom(fixedRandom(0.5)),
		WithLLMOptions(withAdapterKinds(kinds), WithSecrets(secrets), WithJitter(zeroRandom{}))}, h.workerOpts...)...)
	require.NoError(h.t, err)
	h.worker = w
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	var once sync.Once
	h.stopWrk = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				require.NoError(h.t, err)
			case <-time.After(20 * time.Second):
				h.t.Error("worker did not stop")
			}
		})
	}
	h.t.Cleanup(h.stopWrk)
}

func (h *logsRig) jobDone(ticket uuid.UUID) bool {
	return h.count(`SELECT count(*) FROM jobs WHERE ticket_id = $1 AND status = 'done'`, ticket) == 1
}

func (h *logsRig) reviewID(ticket uuid.UUID) uuid.UUID {
	h.t.Helper()
	var id uuid.UUID
	require.NoError(h.t, h.pool.QueryRow(context.Background(), `SELECT id FROM review_items WHERE ticket_id = $1`, ticket).Scan(&id))
	return id
}

func labels(action string) map[string]any {
	return map[string]any{"category": "refund_request", "importance": "medium", "urgency": "normal", "is_claim": false, "action": action, "template_id": nil}
}

// Covers: EC-109, EC-112
//
// One run through the app package: tickets are accepted by the API, processed by the worker on the
// fake provider (one with an image, one a duplicate, one with a low-confidence text),
// reviewed and resolved, and one other ticket is cancelled. API and worker log into one
// interceptor. Part 1: no record holds ticket text, subject, e-mail, provider answers, API keys or
// bearer tokens. Part 2: every audit record has a 5.6 action with 5.6 keys only, and every
// scenario has the actions it must have.
func TestFullRun_LogsHoldNoContentAndTheAuditIsCompleteWithKeysOfTheTable(t *testing.T) {
	h := newLogsRig(t, "routing.fake.json", nil)
	refundText := "I want a refund for my broken order A-100234. " + specMarker + " mail " + emailMarker
	refundSubject := "Refund " + subjectMarker
	lowText := "Hello, I have something to tell you. " + specMarker + " " + emailMarker

	// A queued ticket is cancelled by its owner before any worker runs.
	cancelled := h.api.submit(otherTok, "full-run-cancel-01", "Cancel "+subjectMarker, "please ignore "+specMarker, nil)
	status, body := h.api.json(http.MethodPost, "/v1/tickets/"+cancelled.String()+"/cancel", otherTok, nil, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	h.startWorker()

	// Ticket with an image: refund keyword, needs approval.
	img := samplePNG(t)
	first := h.api.submit(intakeTok, "full-run-key-01", refundSubject, refundText, img)
	h.waitFor(func() bool { return h.jobDone(first) }, "first ticket processed")
	// The same content again: a duplicate, its classification is copied.
	dup := h.api.submit(intakeTok, "full-run-key-02", refundSubject, refundText, img)
	h.waitFor(func() bool { return h.jobDone(dup) }, "duplicate processed")
	// A text without keywords: low confidence, escalation to the strong tier.
	low := h.api.submit(intakeTok, "full-run-key-03", "Question "+subjectMarker, lowText, nil)
	h.waitFor(func() bool { return h.jobDone(low) }, "low confidence ticket processed")

	// Reading side: reviewer lists and reads, moves the attachment to quarantine (the fake provider
	// never does), reveals it and resolves with an override and a verdict.
	for _, path := range []string{"/v1/reviews", "/v1/reviews/" + h.reviewID(first).String(), "/v1/tickets/" + first.String(),
		"/v1/audit?ticket_id=" + first.String(), "/v1/routing"} {
		status, body = h.api.json(http.MethodGet, path, reviewerTok, nil, nil)
		require.Equal(t, http.StatusOK, status, path+": "+string(body))
		require.NotContains(t, string(body), apiKeyValue)
	}
	status, body = h.api.json(http.MethodGet, "/v1/tickets/"+first.String(), intakeTok, nil, nil)
	require.Equal(t, http.StatusOK, status, string(body))

	var att uuid.UUID
	require.NoError(t, h.pool.QueryRow(context.Background(),
		`UPDATE attachments SET state = 'quarantined', final_verdict = 'explicit' WHERE ticket_id = $1 RETURNING id`, first).Scan(&att))
	status, body = h.api.json(http.MethodGet, "/v1/attachments/"+att.String()+"/content?reveal=true", reviewerTok, nil, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	resolve := map[string]any{
		"expected_version": 1, "resolution": "overridden", "final": labels("escalate"),
		"attachment_verdicts": []map[string]any{{"attachment_id": att, "verdict": "clear"}},
	}
	status, body = h.api.json(http.MethodPost, "/v1/reviews/"+h.reviewID(first).String()+"/resolve", reviewerTok,
		map[string]string{"Idempotency-Key": "full-run-resolve-1"}, resolve)
	require.Equal(t, http.StatusOK, status, string(body))
	status, body = h.api.json(http.MethodPost, "/v1/reviews/"+h.reviewID(low).String()+"/resolve", reviewerTok,
		map[string]string{"Idempotency-Key": "full-run-resolve-2"}, map[string]any{"expected_version": 1, "resolution": "overridden", "final": labels("request_info")})
	require.Equal(t, http.StatusOK, status, string(body))

	// Failing requests (the api logs only internal errors, so these add no records, but the content
	// of a rejected body must not appear anywhere): a bad body that holds the marker, and a role violation.
	status, _ = h.api.do(http.MethodPost, "/v1/tickets", intakeTok, map[string]string{"Idempotency-Key": "full-run-bad-0001"}, []byte(specMarker+" "+subjectMarker))
	require.GreaterOrEqual(t, status, 400)
	status, _ = h.api.json(http.MethodGet, "/v1/reviews", intakeTok, nil, nil)
	require.Equal(t, http.StatusForbidden, status)

	h.stopWrk()
	h.stopAPI()

	// Part 1 (EC-112): the interceptor saw the api and the worker, and nothing of the content.
	lines := h.logs.all()
	joined := strings.Join(lines, "\n")
	require.Contains(t, joined, "msg=outbox event", "the logs hold records of the worker")
	for _, id := range []uuid.UUID{first, dup, low} {
		require.Contains(t, joined, id.String(), "the worker and the api log the ticket id")
	}
	forbidden := []string{specMarker, subjectMarker, emailMarker, providerMarker, apiKeyValue, intakeTok, otherTok, reviewerTok,
		"refund for my broken order", "something to tell you", "Image analyzed by the fake", "A keyword of the fake rules"}
	for _, line := range lines {
		for _, f := range forbidden {
			require.NotContains(t, line, f, "log record holds forbidden content")
		}
	}

	// Part 2 (EC-109 and 01 section 5.6): the audit of every scenario.
	content := []string{specMarker, subjectMarker, emailMarker, providerMarker, apiKeyValue, "refund for my broken order"}
	scenarios := []struct {
		name   string
		ticket uuid.UUID
		want   []string
	}{
		{"cancelled before processing", cancelled, []string{"ticket.received", "ticket.cancel_requested", "ticket.cancelled"}},
		{"image ticket reviewed and resolved", first, []string{
			"ticket.received", "ticket.processing_started", "attachment.sanitized", "image.analyzed", "ticket.classified",
			"ticket.decided", "review.opened", "attachment.revealed", "attachment.verdict_changed", "review.resolved"}},
		{"duplicate with a copied classification", dup, []string{
			"ticket.received", "ticket.duplicate_detected", "ticket.processing_started", "attachment.sanitized", "image.analyzed",
			"ticket.classified", "ticket.decided", "review.opened"}},
		{"low confidence needing a human", low, []string{
			"ticket.received", "ticket.processing_started", "ticket.classified", "ticket.decided",
			"review.opened", "review.resolved"}},
	}
	for _, sc := range scenarios {
		rows := auditRows(t, h.pool, sc.ticket)
		checkAuditShape(t, sc.name, rows, content)
		got := actions(rows)
		for _, want := range sc.want {
			require.Contains(t, got, want, "%s: the audit lacks %s, has %v", sc.name, want, got)
		}
	}
	// The copy says where it comes from; a classification of the first ticket does not.
	copied := 0
	for _, r := range auditRows(t, h.pool, dup) {
		if r.Action == "ticket.classified" && r.Details["copied_from"] != "" {
			copied++
		}
	}
	require.Positive(t, copied, "a duplicate's classification is audited with copied_from")
	// The second image goes through the analysis cache.
	for _, r := range auditRows(t, h.pool, dup) {
		if r.Action == "image.analyzed" {
			require.Equal(t, "true", r.Details["cache_hit"])
		}
	}
}

// finish stops the worker and the api, then checks the interceptor and the audit of the tickets.
func (h *logsRig) finish(tickets map[string][]string, ids map[string]uuid.UUID, forbidden []string) {
	h.t.Helper()
	h.stopWrk()
	h.stopAPI()
	for _, line := range h.logs.all() {
		for _, f := range forbidden {
			require.NotContains(h.t, line, f, "log record holds forbidden content")
		}
	}
	for name, want := range tickets {
		rows := auditRows(h.t, h.pool, ids[name])
		checkAuditShape(h.t, name, rows, forbidden)
		for _, w := range want {
			require.Contains(h.t, actions(rows), w, "%s: the audit lacks %s, has %v", name, w, actions(rows))
		}
	}
}

var contentMarkers = []string{specMarker, subjectMarker, emailMarker, providerMarker, apiKeyValue, intakeTok, otherTok, reviewerTok}

// Covers: EC-109
//
// The escalation of the classification (the fast route thresholds are raised so that the keyword
// answer of the fake provider is not confident enough): audit ticket.escalated with step and
// trigger, the strong classification with its versions, and no content in the logs.
func TestFullRun_EscalationIsAudited(t *testing.T) {
	h := newLogsRig(t, "routing.fake.json", func(pc *policy.Config) {
		routes := map[resultmeta.RouteID]policy.Route{}
		for id, r := range pc.Routes {
			routes[id] = r
		}
		fast := routes["fake.fast.classify"]
		fast.Auto.Category = 0.95
		routes["fake.fast.classify"] = fast
		pc.Routes = routes
	})
	h.startWorker()
	id := h.api.submit(intakeTok, "full-run-esc-01", "Order "+subjectMarker, "Where is my order A-100234? "+specMarker, nil)
	h.waitFor(func() bool { return h.jobDone(id) }, "ticket processed")
	h.finish(map[string][]string{"escalated": {"ticket.received", "ticket.processing_started", "ticket.classified", "ticket.escalated", "ticket.decided"}},
		map[string]uuid.UUID{"escalated": id}, contentMarkers)
	var strong int
	for _, r := range auditRows(t, h.pool, id) {
		if r.Action == "ticket.classified" && r.Details["tier"] == "strong" {
			strong++
		}
	}
	require.Equal(t, 1, strong, "the strong classification is audited with its versions")
}

// Covers: EC-109
//
// The primary provider is down (fail_all overloaded): every failed attempt is audited as
// llm.call_failed and the move to the next route as llm.fallback_used, with the keys of 5.6; the
// answer comes from the fallback route and the logs hold no content.
func TestFullRun_FailedCallsAndFallbackAreAudited(t *testing.T) {
	h := newLogsRig(t, "routing.fake-fallback.json", nil)
	h.startWorker()
	id := h.api.submit(intakeTok, "full-run-fb-001", "Order "+subjectMarker, "Where is my order A-100234? "+specMarker, nil)
	h.waitFor(func() bool { return h.jobDone(id) }, "ticket processed")
	h.finish(map[string][]string{"fallback": {"ticket.received", "ticket.processing_started", "llm.call_failed", "llm.fallback_used", "ticket.classified", "ticket.decided"}},
		map[string]uuid.UUID{"fallback": id}, contentMarkers)
	failed := 0
	for _, r := range auditRows(t, h.pool, id) {
		switch r.Action {
		case "llm.call_failed":
			failed++
			require.Equal(t, "overloaded", r.Details["outcome"])
			require.Equal(t, "fake_down.fast.classify", r.Details["route_id"])
		case "llm.fallback_used":
			require.Equal(t, "fake_down.fast.classify", r.Details["from_route"])
			require.Equal(t, "fake_alt.fast.classify", r.Details["to_route"])
			require.Equal(t, "unavailable", r.Details["cause"])
		case "ticket.classified":
			require.Equal(t, "fake_alt.fast.classify", r.Details["route_id"])
			require.Equal(t, "1", r.Details["fallback_depth"])
		}
	}
	require.Equal(t, 3, failed, "one record per attempt of the route (retries = 3)")
}
