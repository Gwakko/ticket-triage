//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
)

// The counts behind tt_jobs_ready, tt_outbox_pending, tt_reviews_open and tt_webhook_pending. Times
// come from the caller: a job that is due only in the future is not ready.
func TestStatsReader_CountsReadyJobsPendingEventsOpenReviewsAndPendingDeliveries(t *testing.T) {
	ctx := context.Background()
	r := newQueueRig(t)
	reader := postgres.NewStatsReader(r.pool)
	now := r.clock.Now()

	empty, err := reader.QueueStats(ctx, now)
	require.NoError(t, err)
	require.Zero(t, empty.JobsReady)
	require.Zero(t, empty.OutboxPending)
	require.Empty(t, empty.ReviewsOpen)
	require.Empty(t, empty.WebhookPending)

	first, second := r.submit(t), r.submit(t)
	s, err := reader.QueueStats(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 2, s.JobsReady)
	require.Equal(t, 2, s.OutboxPending, "one ticket.received event per submission")

	_, err = r.pool.Exec(ctx, `UPDATE jobs SET run_at = $1 WHERE ticket_id = $2`, now.Add(time.Hour), second)
	require.NoError(t, err)
	s, err = reader.QueueStats(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 1, s.JobsReady, "a job that is due in an hour is not ready now")
	s, err = reader.QueueStats(ctx, now.Add(2*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 2, s.JobsReady, "the time is a parameter, not the database clock")

	job, ok := r.lease(t, "worker:a")
	require.True(t, ok)
	require.Equal(t, first, job.TicketID)
	s, err = reader.QueueStats(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 0, s.JobsReady, "a running job is not ready")

	_, err = r.pool.Exec(ctx, `UPDATE outbox SET published_at = $1 WHERE aggregate_id = $2`, now, first)
	require.NoError(t, err)
	s, err = reader.QueueStats(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 1, s.OutboxPending)

	r.openItem(t, policy.OutcomeNeedsHuman, policy.PriorityHigh, now, refundLabels())
	r.openItem(t, policy.OutcomeNeedsHuman, policy.PriorityHigh, now, refundLabels())
	_, lowReview := r.openItem(t, policy.OutcomeNeedsApproval, policy.PriorityLow, now, refundLabels())
	_, err = r.pool.Exec(ctx, `UPDATE review_items SET status = 'resolved', resolution = 'approved', final = '{}', resolved_at = $1 WHERE id = $2`, now, lowReview)
	require.NoError(t, err)
	s, err = reader.QueueStats(ctx, now)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"high": 2}, s.ReviewsOpen, "resolved items are not open")

	rows, err := r.pool.Query(ctx, `SELECT id FROM outbox ORDER BY created_at, id LIMIT 4`)
	require.NoError(t, err)
	var events []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		events = append(events, id)
	}
	require.NoError(t, rows.Err())
	require.Len(t, events, 4)
	for i, d := range []struct{ recipient, status string }{
		{"crm", "pending"}, {"crm", "pending"}, {"crm", "delivered"}, {"billing", "pending"},
	} {
		_, err = r.pool.Exec(ctx, `INSERT INTO webhook_deliveries (id, event_id, recipient_id, status, next_attempt_at, created_at, updated_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, $4, $4)`, events[i], d.recipient, d.status, now)
		require.NoError(t, err)
	}
	s, err = reader.QueueStats(ctx, now)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"crm": 2, "billing": 1}, s.WebhookPending)
}
