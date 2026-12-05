// Package getreview implements the read of one review item (docs/spec/04_api.md section 2.5).
// Reading is not audited; only revealing a quarantined attachment is (section 2.7).
package getreview

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/ticketview"
)

// Deps are the collaborators of the use case.
type Deps struct {
	Tx port.TxRunner
}

// UseCase reads review items.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase { return &UseCase{d: d} }

// Input is a read request.
type Input struct {
	Actor    port.Actor
	ReviewID uuid.UUID
}

// Output is the full review item: the queue fields, the proposal and resolution, the original
// ticket, every classification tier, the attachments with their analyses and the decision.
type Output = ticketview.Review

// Execute loads the review item. Only the reviewer role may read it; an unknown id is
// review_not_found.
func (u *UseCase) Execute(ctx context.Context, in Input) (Output, error) {
	if in.Actor.Role != port.RoleReviewer {
		return Output{}, apperr.New(apperr.Forbidden, "the role cannot read review items")
	}
	var out Output
	err := u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		item, err := tx.Reviews.Get(ctx, in.ReviewID)
		if errors.Is(err, port.ErrNotFound) {
			return apperr.New(apperr.ReviewNotFound, "review item not found")
		}
		if err != nil {
			return fmt.Errorf("load review: %w", err)
		}
		out, err = ticketview.BuildReview(ctx, tx, item)
		return err
	})
	if err != nil {
		return Output{}, err
	}
	return out, nil
}
