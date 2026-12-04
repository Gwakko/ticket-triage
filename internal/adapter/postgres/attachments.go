package postgres

import (
	"context"
	"time"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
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
