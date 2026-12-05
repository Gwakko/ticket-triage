package memstore

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// WebhookRow is a webhook delivery as the store keeps it.
type WebhookRow struct {
	ID            uuid.UUID
	EventID       uuid.UUID
	RecipientID   string
	Status        string
	Attempts      int
	NextAttemptAt time.Time
	// LastHTTPStatus is 0 when there was no answer.
	LastHTTPStatus int
	LastErrorCode  string
	DeliveredAt    *time.Time
}

type webhooks struct {
	port.WebhookRepo
	s *Store
}

func (r *webhooks) AddDeliveries(_ context.Context, ds []port.NewWebhookDelivery, now time.Time) (int, error) {
	created := 0
	for _, d := range ds {
		exists := slices.ContainsFunc(r.s.Webhooks, func(w WebhookRow) bool {
			return w.EventID == d.EventID && w.RecipientID == d.RecipientID
		})
		if exists {
			continue
		}
		r.s.Webhooks = append(r.s.Webhooks, WebhookRow{
			ID: d.ID, EventID: d.EventID, RecipientID: d.RecipientID, Status: port.WebhookPending, NextAttemptAt: now,
		})
		created++
	}
	return created, nil
}

func (r *webhooks) LockDue(_ context.Context, now time.Time, limit int) ([]port.DueWebhookDelivery, error) {
	var due []WebhookRow
	for _, w := range r.s.Webhooks {
		if w.Status == port.WebhookPending && !w.NextAttemptAt.After(now) {
			due = append(due, w)
		}
	}
	slices.SortStableFunc(due, func(a, b WebhookRow) int {
		if c := a.NextAttemptAt.Compare(b.NextAttemptAt); c != 0 {
			return c
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	if len(due) > limit {
		due = due[:limit]
	}
	out := make([]port.DueWebhookDelivery, 0, len(due))
	for _, w := range due {
		for _, o := range r.s.Outbox {
			if o.ID != w.EventID {
				continue
			}
			out = append(out, port.DueWebhookDelivery{
				ID: w.ID, RecipientID: w.RecipientID, Attempts: w.Attempts,
				Event: port.Event{ID: o.ID, Type: o.Type, OccurredAt: o.CreatedAt, TicketID: o.AggregateID, Data: o.Payload},
			})
		}
	}
	return out, nil
}

// pending returns the pending row with the id, or nil.
func (r *webhooks) pending(id uuid.UUID) *WebhookRow {
	for i := range r.s.Webhooks {
		if r.s.Webhooks[i].ID == id && r.s.Webhooks[i].Status == port.WebhookPending {
			return &r.s.Webhooks[i]
		}
	}
	return nil
}

func (r *webhooks) Lease(_ context.Context, id uuid.UUID, until, _ time.Time) error {
	w := r.pending(id)
	if w == nil {
		return port.ErrNotFound
	}
	w.NextAttemptAt = until
	return nil
}

func (r *webhooks) MarkDelivered(_ context.Context, id uuid.UUID, attempts, status int, now time.Time) (bool, error) {
	w := r.pending(id)
	if w == nil {
		return false, nil
	}
	w.Status, w.Attempts, w.LastHTTPStatus, w.LastErrorCode = port.WebhookDelivered, attempts, status, ""
	at := now
	w.DeliveredAt = &at
	return true, nil
}

func (r *webhooks) MarkRetry(_ context.Context, id uuid.UUID, attempts int, next time.Time, status int, code string, _ time.Time) (bool, error) {
	w := r.pending(id)
	if w == nil {
		return false, nil
	}
	w.Attempts, w.NextAttemptAt, w.LastHTTPStatus, w.LastErrorCode = attempts, next, status, code
	return true, nil
}

func (r *webhooks) MarkDead(_ context.Context, d port.DeadLetter, _ time.Time) (bool, error) {
	w := r.pending(d.DeliveryID)
	if w == nil {
		return false, nil
	}
	w.Status, w.Attempts, w.LastHTTPStatus, w.LastErrorCode = port.WebhookDead, d.Attempts, d.HTTPStatus, d.ErrorCode
	r.s.DeadLetters = append(r.s.DeadLetters, d)
	return true, nil
}
