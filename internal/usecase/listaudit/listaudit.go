// Package listaudit implements the read of the audit log of a ticket (docs/spec/04_api.md section 2.8).
package listaudit

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Page size limits of the audit list.
const (
	DefaultLimit = 50
	MaxLimit     = 200
)

// Deps are the collaborators of the use case.
type Deps struct {
	Tx port.TxRunner
}

// UseCase lists audit entries.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase { return &UseCase{d: d} }

// Input is a list request. Zero Limit means DefaultLimit; Cursor is the NextCursor of the previous
// page (the id of its last entry), empty for the first page.
type Input struct {
	Actor    port.Actor
	TicketID uuid.UUID
	Limit    int
	Cursor   string
}

// Entry is one audit record as the API shows it.
type Entry struct {
	ID           int64
	OccurredAt   time.Time
	ActorType    string
	ActorID      string
	Action       string
	TicketID     *uuid.UUID
	ReviewID     *uuid.UUID
	AttachmentID *uuid.UUID
	Details      map[string]string
}

// Output is a page of entries ordered by id. NextCursor is empty on the last page.
type Output struct {
	Items      []Entry
	NextCursor string
}

// Execute returns one page of the audit log of the ticket.
func (u *UseCase) Execute(ctx context.Context, in Input) (Output, error) {
	if in.Actor.Role != port.RoleReviewer {
		return Output{}, apperr.New(apperr.Forbidden, "the role cannot read the audit log")
	}
	limit := in.Limit
	if limit == 0 {
		limit = DefaultLimit
	}
	if limit < 1 || limit > MaxLimit {
		return Output{}, apperr.New(apperr.InvalidParameter, fmt.Sprintf("limit must be between 1 and %d", MaxLimit))
	}
	var after int64
	if in.Cursor != "" {
		id, err := strconv.ParseInt(in.Cursor, 10, 64)
		if err != nil || id < 0 || strconv.FormatInt(id, 10) != in.Cursor {
			return Output{}, apperr.New(apperr.InvalidCursor, "the cursor must be the id of an audit entry")
		}
		after = id
	}
	var rows []port.AuditRecord
	err := u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		var lerr error
		rows, lerr = tx.AuditLog.ListByTicket(ctx, in.TicketID, after, limit+1) // one more: is there a next page
		return lerr
	})
	if err != nil {
		return Output{}, fmt.Errorf("list audit: %w", err)
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	out := Output{Items: make([]Entry, 0, len(rows))}
	for _, r := range rows {
		details := r.Details
		if details == nil {
			details = map[string]string{}
		}
		out.Items = append(out.Items, Entry{
			ID: r.ID, OccurredAt: r.OccurredAt, ActorType: r.ActorType, ActorID: r.ActorID, Action: r.Action,
			TicketID: r.TicketID, ReviewID: r.ReviewID, AttachmentID: r.AttachmentID, Details: details,
		})
	}
	if more {
		out.NextCursor = strconv.FormatInt(rows[len(rows)-1].ID, 10)
	}
	return out, nil
}
