package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

type outboxRepo struct{ q *sqlcgen.Queries }

func (r outboxRepo) Add(ctx context.Context, e port.OutboxEvent) error {
	payload, err := json.Marshal(e.Payload)
	if err != nil {
		return fmt.Errorf("encode outbox payload: %w", err)
	}
	return r.q.InsertOutboxEvent(ctx, sqlcgen.InsertOutboxEventParams{
		ID:          e.ID,
		EventType:   e.Type,
		AggregateID: e.AggregateID,
		Payload:     payload,
		CreatedAt:   e.CreatedAt,
	})
}

func (r outboxRepo) LockPending(ctx context.Context, now time.Time, limit int) ([]port.PendingEvent, error) {
	rows, err := r.q.LockPendingOutbox(ctx, sqlcgen.LockPendingOutboxParams{Now: now, MaxRows: int32(limit)}) //nolint:gosec // small positive batch size
	if err != nil {
		return nil, err
	}
	events := make([]port.PendingEvent, 0, len(rows))
	for _, row := range rows {
		payload := map[string]any{}
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			return nil, fmt.Errorf("outbox event %s: decode payload: %w", row.ID, err)
		}
		events = append(events, port.PendingEvent{
			OutboxEvent: port.OutboxEvent{
				ID: row.ID, Type: row.EventType, AggregateID: row.AggregateID, Payload: payload, CreatedAt: row.CreatedAt.UTC(),
			},
			Attempts: int(row.Attempts),
		})
	}
	return events, nil
}

func (r outboxRepo) MarkPublished(ctx context.Context, id uuid.UUID, now time.Time) error {
	n, err := r.q.MarkOutboxPublished(ctx, sqlcgen.MarkOutboxPublishedParams{ID: id, Now: &now})
	if err != nil {
		return err
	}
	if n == 0 {
		return port.ErrNotFound
	}
	return nil
}

func (r outboxRepo) MarkFailed(ctx context.Context, id uuid.UUID, attempts int, nextAttemptAt time.Time, lastError string) error {
	n, err := r.q.MarkOutboxFailed(ctx, sqlcgen.MarkOutboxFailedParams{
		ID: id, Attempts: int32(attempts), NextAttemptAt: nextAttemptAt, LastError: pgtype.Text{String: lastError, Valid: true}, //nolint:gosec // small counter
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return port.ErrNotFound
	}
	return nil
}
