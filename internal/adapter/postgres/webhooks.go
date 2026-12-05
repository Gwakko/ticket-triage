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

// webhookRepo implements port.WebhookRepo on one query handle (a transaction). Every time is a
// parameter taken from the caller's Clock; no query reads the database clock.
type webhookRepo struct{ q *sqlcgen.Queries }

var _ port.WebhookRepo = webhookRepo{}

func (r webhookRepo) AddDeliveries(ctx context.Context, deliveries []port.NewWebhookDelivery, now time.Time) (int, error) {
	created := 0
	for _, d := range deliveries {
		n, err := r.q.InsertWebhookDelivery(ctx, sqlcgen.InsertWebhookDeliveryParams{
			ID: d.ID, EventID: d.EventID, RecipientID: d.RecipientID, Now: now,
		})
		if err != nil {
			return created, err
		}
		created += int(n)
	}
	return created, nil
}

func (r webhookRepo) LockDue(ctx context.Context, now time.Time, limit int) ([]port.DueWebhookDelivery, error) {
	rows, err := r.q.LockDueWebhookDeliveries(ctx, sqlcgen.LockDueWebhookDeliveriesParams{Now: now, MaxRows: int32(limit)}) //nolint:gosec // small positive batch size
	if err != nil {
		return nil, err
	}
	out := make([]port.DueWebhookDelivery, 0, len(rows))
	for _, row := range rows {
		data := map[string]any{}
		if err := json.Unmarshal(row.Payload, &data); err != nil {
			return nil, fmt.Errorf("outbox event %s: decode payload: %w", row.EventID, err)
		}
		out = append(out, port.DueWebhookDelivery{
			ID: row.ID, RecipientID: row.RecipientID, Attempts: int(row.Attempts),
			Event: port.Event{ID: row.EventID, Type: row.EventType, OccurredAt: row.EventCreatedAt.UTC(), TicketID: row.AggregateID, Data: data},
		})
	}
	return out, nil
}

func (r webhookRepo) Lease(ctx context.Context, id uuid.UUID, until, now time.Time) error {
	n, err := r.q.LeaseWebhookDelivery(ctx, sqlcgen.LeaseWebhookDeliveryParams{ID: id, Until: until, Now: now})
	if err != nil {
		return err
	}
	if n == 0 {
		return port.ErrNotFound
	}
	return nil
}

func (r webhookRepo) MarkDelivered(ctx context.Context, id uuid.UUID, attempts, httpStatus int, now time.Time) (bool, error) {
	n, err := r.q.MarkWebhookDelivered(ctx, sqlcgen.MarkWebhookDeliveredParams{
		ID: id, Attempts: int32(attempts), HttpStatus: status(httpStatus), Now: &now, //nolint:gosec // small counter
	})
	return n == 1, err
}

func (r webhookRepo) MarkRetry(ctx context.Context, id uuid.UUID, attempts int, next time.Time, httpStatus int, errCode string, now time.Time) (bool, error) {
	n, err := r.q.MarkWebhookRetry(ctx, sqlcgen.MarkWebhookRetryParams{
		ID: id, Attempts: int32(attempts), NextAttemptAt: next, HttpStatus: status(httpStatus), //nolint:gosec // small counter
		ErrorCode: pgtype.Text{String: errCode, Valid: errCode != ""}, Now: now,
	})
	return n == 1, err
}

func (r webhookRepo) MarkDead(ctx context.Context, d port.DeadLetter, now time.Time) (bool, error) {
	n, err := r.q.MarkWebhookDead(ctx, sqlcgen.MarkWebhookDeadParams{
		ID: d.DeliveryID, Attempts: int32(d.Attempts), HttpStatus: status(d.HTTPStatus), //nolint:gosec // small counter
		ErrorCode: pgtype.Text{String: d.ErrorCode, Valid: d.ErrorCode != ""}, Now: now,
	})
	if err != nil || n == 0 {
		return false, err
	}
	if err := r.q.InsertWebhookDeadLetter(ctx, sqlcgen.InsertWebhookDeadLetterParams{
		DeliveryID: d.DeliveryID, EventID: d.EventID, RecipientID: d.RecipientID, Reason: d.Reason,
		Attempts: int32(d.Attempts), HttpStatus: status(d.HTTPStatus), //nolint:gosec // small counter
		ErrorCode: pgtype.Text{String: d.ErrorCode, Valid: d.ErrorCode != ""}, Now: now,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// status maps 0 (no answer) to NULL.
func status(code int) pgtype.Int4 { return pgtype.Int4{Int32: int32(code), Valid: code != 0} } //nolint:gosec // HTTP status
