package postgres

import (
	"context"
	"encoding/json"
	"fmt"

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
