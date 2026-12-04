// Package cancelticket implements the API side of ticket cancellation
// (docs/spec/03_pipeline_and_failures.md section 8.3): a queued ticket is cancelled at once, a
// processing ticket gets a cancel request that the worker acts on.
package cancelticket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Audit actions and the outbox event type written by cancellation.
const (
	actionCancelRequested = "ticket.cancel_requested"
	actionCancelled       = "ticket.cancelled"
	eventCancelled        = "ticket.cancelled"
)

// Deps are the collaborators of the use case.
type Deps struct {
	Tx     port.TxRunner
	Clock  port.Clock
	IDs    port.IDGen
	Logger *slog.Logger
}

// UseCase cancels tickets on behalf of the client that submitted them.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase {
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	return &UseCase{d: d}
}

// Input is a cancel request.
type Input struct {
	Actor    port.Actor
	TicketID uuid.UUID
}

// Output is the ticket state after the request. Cancelled tickets report Status cancelled
// (HTTP 200); tickets still being processed report Status processing and CancelRequested
// (HTTP 202).
type Output struct {
	TicketID        uuid.UUID
	Status          ticket.Status
	CancelRequested bool
}

// Execute applies the cancellation table of section 8.3 in one transaction that locks the ticket.
// A ticket of another client is reported as ticket_not_found; a ticket that already has a result
// is ticket_not_cancellable.
func (u *UseCase) Execute(ctx context.Context, in Input) (Output, error) {
	if in.Actor.Role != port.RoleIntake {
		return Output{}, apperr.New(apperr.Forbidden, "only the intake role can cancel tickets")
	}
	var out Output
	err := u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		now := u.d.Clock.Now().UTC()
		t, err := tx.Tickets.GetForUpdate(ctx, in.TicketID)
		if errors.Is(err, port.ErrNotFound) || (err == nil && t.SubmittedBy != in.Actor.KeyName) {
			return apperr.New(apperr.TicketNotFound, "ticket not found")
		}
		if err != nil {
			return fmt.Errorf("load ticket: %w", err)
		}
		previous := t.Status
		switch previous {
		case ticket.StatusQueued:
			out, err = u.cancelQueued(ctx, tx, t, in.Actor, now)
		case ticket.StatusProcessing:
			out, err = u.requestCancel(ctx, tx, t, in.Actor, now)
		case ticket.StatusCancelled:
			out = Output{TicketID: t.ID, Status: ticket.StatusCancelled}
		default:
			return apperr.New(apperr.TicketNotCancellable, "the ticket already has a result and cannot be cancelled")
		}
		return err
	})
	if err != nil {
		return Output{}, err
	}
	return out, nil
}

func (u *UseCase) cancelQueued(ctx context.Context, tx port.Tx, t ticket.Ticket, actor port.Actor, now time.Time) (Output, error) {
	if err := t.RequestCancel(now); err != nil {
		return Output{}, err
	}
	if err := t.Cancel(now); err != nil {
		return Output{}, err
	}
	if err := tx.Tickets.UpdateState(ctx, t); err != nil {
		return Output{}, fmt.Errorf("store ticket: %w", err)
	}
	if _, err := tx.Jobs.CancelQueuedForTicket(ctx, t.ID, now); err != nil {
		return Output{}, fmt.Errorf("cancel job: %w", err)
	}
	details := map[string]string{"previous_status": string(ticket.StatusQueued)}
	for _, action := range []string{actionCancelRequested, actionCancelled} {
		if err := tx.Audit.Append(ctx, port.AuditEntry{
			OccurredAt: now, ActorType: port.ActorTypeAPIKey, ActorID: actor.KeyName,
			Action: action, TicketID: &t.ID, Details: details,
		}); err != nil {
			return Output{}, fmt.Errorf("append audit: %w", err)
		}
	}
	eventID, err := u.d.IDs.NewID()
	if err != nil {
		return Output{}, fmt.Errorf("generate event id: %w", err)
	}
	if err := tx.Outbox.Add(ctx, port.OutboxEvent{
		ID: eventID, Type: eventCancelled, AggregateID: t.ID, CreatedAt: now,
		Payload: map[string]any{"previous_status": string(ticket.StatusQueued)},
	}); err != nil {
		return Output{}, fmt.Errorf("add outbox event: %w", err)
	}
	return Output{TicketID: t.ID, Status: ticket.StatusCancelled}, nil
}

func (u *UseCase) requestCancel(ctx context.Context, tx port.Tx, t ticket.Ticket, actor port.Actor, now time.Time) (Output, error) {
	out := Output{TicketID: t.ID, Status: ticket.StatusProcessing, CancelRequested: true}
	if t.CancelRequestedAt != nil {
		return out, nil
	}
	if err := t.RequestCancel(now); err != nil {
		return Output{}, err
	}
	if err := tx.Tickets.UpdateState(ctx, t); err != nil {
		return Output{}, fmt.Errorf("store ticket: %w", err)
	}
	if err := tx.Audit.Append(ctx, port.AuditEntry{
		OccurredAt: now, ActorType: port.ActorTypeAPIKey, ActorID: actor.KeyName,
		Action: actionCancelRequested, TicketID: &t.ID,
		Details: map[string]string{"previous_status": string(ticket.StatusProcessing)},
	}); err != nil {
		return Output{}, fmt.Errorf("append audit: %w", err)
	}
	return out, nil
}
