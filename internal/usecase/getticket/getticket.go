// Package getticket implements the read of a ticket result (docs/spec/04_api.md section 2.2): the
// header, the decision, the effective classification, the attachments and the review reference,
// shaped for the role of the caller (04 section 5).
package getticket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/ticketview"
)

// Deps are the collaborators of the use case.
type Deps struct {
	Tx port.TxRunner
}

// UseCase reads ticket results.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase { return &UseCase{d: d} }

// Input is a read request.
type Input struct {
	Actor    port.Actor
	TicketID uuid.UUID
}

// Output is the ticket result visible to the caller's role. Decision, Classification and Review
// are nil until they exist. Classification.Reason and the filename, final verdict and analysis of
// the attachments are filled for the reviewer role only.
type Output struct {
	TicketID        uuid.UUID
	Status          ticket.Status
	Channel         ticket.Channel
	CustomerID      ticket.CustomerID
	CreatedAt       time.Time
	DecidedAt       *time.Time
	DuplicateOf     *uuid.UUID
	CancelRequested bool
	ticketview.Result
}

// Execute loads the ticket and its attachments. The intake role sees only tickets it submitted
// (another client's ticket is ticket_not_found); the reviewer role sees every ticket.
func (u *UseCase) Execute(ctx context.Context, in Input) (Output, error) {
	reviewer := in.Actor.Role == port.RoleReviewer
	if !reviewer && in.Actor.Role != port.RoleIntake {
		return Output{}, apperr.New(apperr.Forbidden, "the role cannot read tickets")
	}
	var out Output
	err := u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		t, err := tx.Tickets.Get(ctx, in.TicketID)
		if errors.Is(err, port.ErrNotFound) || (err == nil && !reviewer && t.SubmittedBy != in.Actor.KeyName) {
			return apperr.New(apperr.TicketNotFound, "ticket not found")
		}
		if err != nil {
			return fmt.Errorf("load ticket: %w", err)
		}
		res, err := ticketview.Build(ctx, tx, t, reviewer)
		if err != nil {
			return err
		}
		out = Output{
			TicketID:        t.ID,
			Status:          t.Status,
			Channel:         t.Channel,
			CustomerID:      t.CustomerID,
			CreatedAt:       t.CreatedAt,
			DecidedAt:       t.DecidedAt,
			DuplicateOf:     t.DuplicateOf,
			CancelRequested: t.CancelRequestedAt != nil,
			Result:          res,
		}
		return nil
	})
	if err != nil {
		return Output{}, err
	}
	return out, nil
}
