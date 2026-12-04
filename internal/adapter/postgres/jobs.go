package postgres

import (
	"context"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const (
	jobKindProcessTicket = "process_ticket"
	jobStatusQueued      = "queued"
)

type jobRepo struct{ q *sqlcgen.Queries }

func (r jobRepo) EnqueueProcessTicket(ctx context.Context, j port.NewJob) error {
	return r.q.InsertJob(ctx, sqlcgen.InsertJobParams{
		ID:          j.ID,
		Kind:        jobKindProcessTicket,
		TicketID:    j.TicketID,
		Status:      jobStatusQueued,
		MaxAttempts: int16(j.MaxAttempts), //nolint:gosec // validated small positive configuration value
		RunAt:       j.RunAt,
		CreatedAt:   j.CreatedAt,
	})
}
