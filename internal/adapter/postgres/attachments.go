package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

type attachmentRepo struct{ q *sqlcgen.Queries }

func (r attachmentRepo) Insert(ctx context.Context, a attachment.Attachment, originalBlobKey string, now time.Time) error {
	return r.q.InsertAttachment(ctx, sqlcgen.InsertAttachmentParams{
		ID:                a.ID,
		TicketID:          a.TicketID,
		Ordinal:           int16(a.Ordinal), //nolint:gosec // bounded to 0..4 by the domain
		Filename:          a.Filename,
		DeclaredMediaType: a.DeclaredMediaType,
		DetectedMediaType: string(a.DetectedMediaType),
		OriginalSha256:    a.OriginalSHA256[:],
		OriginalSize:      a.OriginalSize,
		Width:             int32(a.Width),  //nolint:gosec // bounded to 1..12000 by the domain
		Height:            int32(a.Height), //nolint:gosec // bounded to 1..12000 by the domain
		Animated:          a.Animated,
		OriginalBlobKey:   originalBlobKey,
		State:             string(a.State),
		CreatedAt:         now,
		UpdatedAt:         now,
	})
}

func (r attachmentRepo) ListByTicket(ctx context.Context, ticketID uuid.UUID) ([]port.AttachmentView, error) {
	rows, err := r.q.ListAttachmentsByTicket(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	views := make([]port.AttachmentView, 0, len(rows))
	for _, row := range rows {
		state, err := attachment.ParseState(row.State)
		if err != nil {
			return nil, fmt.Errorf("attachment %s: %w", row.ID, err)
		}
		v := port.AttachmentView{ID: row.ID, Ordinal: int(row.Ordinal), Filename: row.Filename, State: state}
		if row.FinalVerdict.Valid {
			verdict, err := attachment.ParseVerdict(row.FinalVerdict.String)
			if err != nil {
				return nil, fmt.Errorf("attachment %s: %w", row.ID, err)
			}
			v.FinalVerdict = &verdict
		}
		views = append(views, v)
	}
	return views, nil
}
