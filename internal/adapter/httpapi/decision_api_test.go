//go:build integration

package httpapi_test

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/app"
	"github.com/Gwakko/ticket-triage/internal/config"
)

// runWorker starts the real worker (fake routing, shipped policy, default job handler) on the
// database of the environment and stops it when the test ends.
func (e *env) runWorker(t *testing.T) {
	t.Helper()
	root := filepath.Join("..", "..", "..", "config")
	cfg := config.Config{
		DBURL: e.url, DBStatementTimeout: 10 * time.Second, LogLevel: slog.LevelError + 4,
		WorkerConcurrency: 1, JobLease: time.Minute, WorkerShutdownGrace: time.Second,
		Publisher: config.PublisherLog, OutboxPoll: 10 * time.Millisecond,
		TokenBudgetPerTicket: 100000, LLMMaxTextRunes: 12000, BlobDir: e.blobDir, ImageMaxLongEdge: 1568,
		RoutingFile: filepath.Join(root, "routing.fake.json"), PolicyFile: filepath.Join(root, "policy.json"),
	}
	rc, err := app.LoadRouting(cfg)
	require.NoError(t, err)
	pc, err := app.LoadPolicy(cfg)
	require.NoError(t, err)
	w, err := app.BuildWorker(context.Background(), cfg, rc, pc, app.WithClock(e.clock))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(20 * time.Second):
			t.Fatal("worker did not stop")
		}
	})
}

// Covers: EC-09
//
// The row on the real worker: the API accepts a blank text with one image (202); the worker
// sanitizes and analyzes the image (the fake provider says safe), the attachment is clear and the
// decision is needs_human with no_text and no reason about the image.
func TestSubmitAPI_BlankTextWithAnImageEndsWithNeedsHumanNoText(t *testing.T) {
	e := newEnv(t)
	rec := e.submit(t, intakeToken, idemKey, ticketPart(validTicket(" \n\n ")), filePart("a.png", "image/png", pngBytes(t, 20, 20)))
	a := decodeAccepted(t, rec) // 202
	e.runWorker(t)

	require.Eventually(t, func() bool {
		return e.count(t, `SELECT count(*) FROM tickets WHERE id = $1 AND status = 'in_review'`, a.TicketID) == 1
	}, 20*time.Second, 10*time.Millisecond, "the worker decides the ticket")

	var outcome string
	var reasons []string
	require.NoError(t, e.pool.QueryRow(context.Background(),
		`SELECT outcome, reasons FROM decisions WHERE ticket_id = $1`, a.TicketID).Scan(&outcome, &reasons))
	require.Equal(t, "needs_human", outcome)
	require.Contains(t, reasons, "no_text")
	for _, r := range reasons { // the classification of an empty text adds its own reasons, the image none
		require.NotContains(t, r, "image_", "the image is safe")
		require.NotEqual(t, "attachment_unprocessable", r)
	}

	var state, verdict string
	require.NoError(t, e.pool.QueryRow(context.Background(),
		`SELECT state, final_verdict FROM attachments WHERE ticket_id = $1`, a.TicketID).Scan(&state, &verdict))
	require.Equal(t, "clear", state, "the image was sanitized and analyzed")
	require.Equal(t, "safe", verdict)
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM attachment_analyses aa JOIN attachments x ON x.id = aa.attachment_id WHERE x.ticket_id = $1`, a.TicketID))

	get := do(e.h, http.MethodGet, "/v1/tickets/"+a.TicketID.String(), reviewerToken, nil, nil)
	require.Equal(t, http.StatusOK, get.Code)
	require.Contains(t, get.Body.String(), `"status":"in_review"`)
}
