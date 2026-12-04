// Package getticket implements the read of a ticket result (docs/spec/04_api.md section 2.2).
// Classification, decision and review are not stored yet (M4 to M7), so the result carries the
// ticket header and the attachment states only.
package getticket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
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

// Attachment is one attachment as shown to the caller. Filename and FinalVerdict are filled for
// the reviewer role only (04 section 2.2).
type Attachment struct {
	ID           uuid.UUID
	Ordinal      int
	State        attachment.State
	Filename     *string
	FinalVerdict *attachment.Verdict
}

// Output is the ticket result visible to the caller's role.
type Output struct {
	TicketID        uuid.UUID
	Status          ticket.Status
	Channel         ticket.Channel
	CustomerID      ticket.CustomerID
	CreatedAt       time.Time
	DecidedAt       *time.Time
	DuplicateOf     *uuid.UUID
	CancelRequested bool
	Attachments     []Attachment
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
		views, err := tx.Attachments.ListByTicket(ctx, t.ID)
		if err != nil {
			return fmt.Errorf("load attachments: %w", err)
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
			Attachments:     make([]Attachment, 0, len(views)),
		}
		for _, v := range views {
			a := Attachment{ID: v.ID, Ordinal: v.Ordinal, State: v.State}
			if reviewer {
				name := v.Filename
				a.Filename = &name
				a.FinalVerdict = v.FinalVerdict
			}
			out.Attachments = append(out.Attachments, a)
		}
		return nil
	})
	if err != nil {
		return Output{}, err
	}
	return out, nil
}
