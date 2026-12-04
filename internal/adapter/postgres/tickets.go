package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const idempotencyConstraint = "tickets_idem_uniq"

type ticketRepo struct{ q *sqlcgen.Queries }

func (r ticketRepo) FindByIdempotencyKey(ctx context.Context, submittedBy string, key ticket.IdempotencyKey) (ticket.Ticket, error) {
	row, err := r.q.GetTicketByIdempotencyKey(ctx, sqlcgen.GetTicketByIdempotencyKeyParams{
		SubmittedBy: submittedBy, IdempotencyKey: string(key),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ticket.Ticket{}, port.ErrNotFound
	}
	if err != nil {
		return ticket.Ticket{}, err
	}
	return ticketFromRow(row)
}

func (r ticketRepo) FindDuplicate(ctx context.Context, customer ticket.CustomerID, content [32]byte, since time.Time) (*uuid.UUID, error) {
	id, err := r.q.FindDuplicateTicket(ctx, sqlcgen.FindDuplicateTicketParams{
		CustomerID: string(customer), ContentSha256: content[:], Since: since,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func (r ticketRepo) Insert(ctx context.Context, t ticket.Ticket) error {
	err := r.q.InsertTicket(ctx, sqlcgen.InsertTicketParams{
		ID:                 t.ID,
		CustomerID:         string(t.CustomerID),
		Channel:            string(t.Channel),
		Subject:            t.Subject,
		BodyText:           t.Text,
		AttachmentCount:    int16(t.AttachmentCount), //nolint:gosec // bounded to 0..5 by the domain
		SubmittedBy:        t.SubmittedBy,
		IdempotencyKey:     string(t.IdempotencyKey),
		RequestSha256:      t.RequestSHA256[:],
		ContentSha256:      t.ContentSHA256[:],
		DuplicateOf:        t.DuplicateOf,
		Status:             string(t.Status),
		CancelRequestedAt:  t.CancelRequestedAt,
		ProcessingDeadline: t.ProcessingDeadline,
		Version:            t.Version,
		CreatedAt:          t.CreatedAt,
		UpdatedAt:          t.UpdatedAt,
		DecidedAt:          t.DecidedAt,
	})
	if isUniqueViolation(err, idempotencyConstraint) {
		return port.ErrIdempotencyConflict
	}
	return err
}

func (r ticketRepo) Get(ctx context.Context, id uuid.UUID) (ticket.Ticket, error) {
	row, err := r.q.GetTicket(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ticket.Ticket{}, port.ErrNotFound
	}
	if err != nil {
		return ticket.Ticket{}, err
	}
	return ticketFromRow(row)
}

func (r ticketRepo) GetForUpdate(ctx context.Context, id uuid.UUID) (ticket.Ticket, error) {
	row, err := r.q.GetTicketForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ticket.Ticket{}, port.ErrNotFound
	}
	if err != nil {
		return ticket.Ticket{}, err
	}
	return ticketFromRow(row)
}

func (r ticketRepo) UpdateState(ctx context.Context, t ticket.Ticket) error {
	n, err := r.q.UpdateTicketState(ctx, sqlcgen.UpdateTicketStateParams{
		ID:                t.ID,
		Status:            string(t.Status),
		CancelRequestedAt: t.CancelRequestedAt,
		DecidedAt:         t.DecidedAt,
		Version:           t.Version,
		UpdatedAt:         t.UpdatedAt,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return port.ErrNotFound
	}
	return nil
}

func ticketFromRow(row sqlcgen.Ticket) (ticket.Ticket, error) {
	status, err := ticket.ParseStatus(row.Status)
	if err != nil {
		return ticket.Ticket{}, fmt.Errorf("ticket %s: %w", row.ID, err)
	}
	channel, err := ticket.ParseChannel(row.Channel)
	if err != nil {
		return ticket.Ticket{}, fmt.Errorf("ticket %s: %w", row.ID, err)
	}
	t := ticket.Ticket{
		ID:                 row.ID,
		CustomerID:         ticket.CustomerID(row.CustomerID),
		Channel:            channel,
		Subject:            row.Subject,
		Text:               row.BodyText,
		AttachmentCount:    int(row.AttachmentCount),
		IdempotencyKey:     ticket.IdempotencyKey(row.IdempotencyKey),
		SubmittedBy:        row.SubmittedBy,
		DuplicateOf:        row.DuplicateOf,
		Status:             status,
		CancelRequestedAt:  utcPtr(row.CancelRequestedAt),
		ProcessingDeadline: row.ProcessingDeadline.UTC(),
		Version:            row.Version,
		CreatedAt:          row.CreatedAt.UTC(),
		UpdatedAt:          row.UpdatedAt.UTC(),
		DecidedAt:          utcPtr(row.DecidedAt),
	}
	if len(row.RequestSha256) != len(t.RequestSHA256) || len(row.ContentSha256) != len(t.ContentSHA256) {
		return ticket.Ticket{}, fmt.Errorf("ticket %s: stored hash has an unexpected length", row.ID)
	}
	copy(t.RequestSHA256[:], row.RequestSha256)
	copy(t.ContentSHA256[:], row.ContentSha256)
	return t, nil
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
