package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// StatsReader implements port.StatsSource: four small counting queries for the polled gauges.
type StatsReader struct{ q *sqlcgen.Queries }

var _ port.StatsSource = (*StatsReader)(nil)

// NewStatsReader creates the reader on the pool.
func NewStatsReader(pool *pgxpool.Pool) *StatsReader { return &StatsReader{q: sqlcgen.New(pool)} }

// QueueStats counts the due jobs, the unpublished outbox events, the open reviews by priority and
// the pending webhook deliveries by recipient.
func (r *StatsReader) QueueStats(ctx context.Context, now time.Time) (port.QueueStats, error) {
	out := port.QueueStats{ReviewsOpen: map[string]int{}, WebhookPending: map[string]int{}}
	jobs, err := r.q.CountJobsReady(ctx, now)
	if err != nil {
		return port.QueueStats{}, fmt.Errorf("count ready jobs: %w", classify(err))
	}
	outbox, err := r.q.CountOutboxPending(ctx)
	if err != nil {
		return port.QueueStats{}, fmt.Errorf("count pending outbox: %w", classify(err))
	}
	out.JobsReady, out.OutboxPending = int(jobs), int(outbox)
	reviews, err := r.q.CountOpenReviewsByPriority(ctx)
	if err != nil {
		return port.QueueStats{}, fmt.Errorf("count open reviews: %w", classify(err))
	}
	for _, row := range reviews {
		out.ReviewsOpen[row.Priority] = int(row.N)
	}
	hooks, err := r.q.CountPendingWebhooksByRecipient(ctx)
	if err != nil {
		return port.QueueStats{}, fmt.Errorf("count pending webhooks: %w", classify(err))
	}
	for _, row := range hooks {
		out.WebhookPending[row.RecipientID] = int(row.N)
	}
	return out, nil
}
