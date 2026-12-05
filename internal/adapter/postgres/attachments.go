package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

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

var _ port.AttachmentRepo = attachmentRepo{}

func (r attachmentRepo) ListRecords(ctx context.Context, ticketID uuid.UUID) ([]port.AttachmentRecord, error) {
	rows, err := r.q.ListAttachmentRecordsByTicket(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	out := make([]port.AttachmentRecord, 0, len(rows))
	for _, row := range rows {
		rec, err := recordOf(row)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func recordOf(row sqlcgen.Attachment) (port.AttachmentRecord, error) {
	state, err := attachment.ParseState(row.State)
	if err != nil {
		return port.AttachmentRecord{}, fmt.Errorf("attachment %s: %w", row.ID, err)
	}
	detected, err := attachment.ParseMediaType(row.DetectedMediaType)
	if err != nil {
		return port.AttachmentRecord{}, fmt.Errorf("attachment %s: %w", row.ID, err)
	}
	a := attachment.Attachment{
		ID: row.ID, TicketID: row.TicketID, Ordinal: int(row.Ordinal), Filename: row.Filename,
		DeclaredMediaType: row.DeclaredMediaType, DetectedMediaType: detected, OriginalSize: row.OriginalSize,
		Width: int(row.Width), Height: int(row.Height), Animated: row.Animated, State: state,
	}
	copy(a.OriginalSHA256[:], row.OriginalSha256)
	if len(row.SanitizedSha256) == len(a.SanitizedSHA256) {
		copy(a.SanitizedSHA256[:], row.SanitizedSha256)
		mt, err := attachment.ParseMediaType(row.SanitizedMediaType.String)
		if err != nil {
			return port.AttachmentRecord{}, fmt.Errorf("attachment %s: %w", row.ID, err)
		}
		a.SanitizedMediaType = mt
		a.SanitizedWidth, a.SanitizedHeight = int(row.SanitizedWidth.Int32), int(row.SanitizedHeight.Int32)
		a.SanitizedSize = row.SanitizedSize.Int64
		a.SanitizerVersion = row.SanitizerVersion.String
	}
	if row.RejectCode.Valid {
		c, err := attachment.ParseRejectCode(row.RejectCode.String)
		if err != nil {
			return port.AttachmentRecord{}, fmt.Errorf("attachment %s: %w", row.ID, err)
		}
		a.RejectCode = &c
	}
	if row.SkipCode.Valid {
		c, err := attachment.ParseSkipCode(row.SkipCode.String)
		if err != nil {
			return port.AttachmentRecord{}, fmt.Errorf("attachment %s: %w", row.ID, err)
		}
		a.SkipCode = &c
	}
	if row.FinalVerdict.Valid {
		v, err := attachment.ParseVerdict(row.FinalVerdict.String)
		if err != nil {
			return port.AttachmentRecord{}, fmt.Errorf("attachment %s: %w", row.ID, err)
		}
		a.FinalVerdict = &v
	}
	return port.AttachmentRecord{Attachment: a, OriginalBlobKey: row.OriginalBlobKey, SanitizedBlobKey: row.SanitizedBlobKey.String}, nil
}

func (r attachmentRepo) SaveSanitized(ctx context.Context, id uuid.UUID, s attachment.Sanitized, blobKey string, animated bool, now time.Time) (bool, error) {
	n, err := r.q.SaveAttachmentSanitized(ctx, sqlcgen.SaveAttachmentSanitizedParams{
		ID: id, SanitizedSha256: s.SHA256[:], SanitizedMediaType: pgtype.Text{String: string(s.MediaType), Valid: true},
		SanitizedWidth:   pgtype.Int4{Int32: int32(s.Width), Valid: true},  //nolint:gosec // bounded by the sanitizer limit
		SanitizedHeight:  pgtype.Int4{Int32: int32(s.Height), Valid: true}, //nolint:gosec // bounded by the sanitizer limit
		SanitizedSize:    pgtype.Int8{Int64: s.Size, Valid: true},
		SanitizedBlobKey: pgtype.Text{String: blobKey, Valid: true},
		SanitizerVersion: pgtype.Text{String: s.Version, Valid: true}, Animated: animated, UpdatedAt: now,
	})
	return n == 1, err
}

func (r attachmentRepo) MarkRejected(ctx context.Context, id uuid.UUID, code attachment.RejectCode, now time.Time) (bool, error) {
	n, err := r.q.MarkAttachmentRejected(ctx, sqlcgen.MarkAttachmentRejectedParams{
		ID: id, RejectCode: pgtype.Text{String: string(code), Valid: true}, UpdatedAt: now,
	})
	return n == 1, err
}

func (r attachmentRepo) MarkSkipped(ctx context.Context, id uuid.UUID, code attachment.SkipCode, now time.Time) (bool, error) {
	n, err := r.q.MarkAttachmentSkipped(ctx, sqlcgen.MarkAttachmentSkippedParams{
		ID: id, SkipCode: pgtype.Text{String: string(code), Valid: true}, UpdatedAt: now,
	})
	return n == 1, err
}

func (r attachmentRepo) SetOutcome(ctx context.Context, id uuid.UUID, state attachment.State, verdict *attachment.Verdict, now time.Time) (bool, error) {
	var v pgtype.Text
	if verdict != nil {
		v = pgtype.Text{String: string(*verdict), Valid: true}
	}
	n, err := r.q.SetAttachmentOutcome(ctx, sqlcgen.SetAttachmentOutcomeParams{ID: id, State: string(state), FinalVerdict: v, UpdatedAt: now})
	return n == 1, err
}

func (r attachmentRepo) Get(ctx context.Context, id uuid.UUID) (port.AttachmentRecord, error) {
	row, err := r.q.GetAttachment(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return port.AttachmentRecord{}, port.ErrNotFound
	}
	if err != nil {
		return port.AttachmentRecord{}, err
	}
	return recordOf(row)
}

func (r attachmentRepo) SetReviewState(ctx context.Context, id uuid.UUID, from, to attachment.State, now time.Time) (bool, error) {
	n, err := r.q.SetAttachmentReviewState(ctx, sqlcgen.SetAttachmentReviewStateParams{
		ID: id, FromState: string(from), ToState: string(to), UpdatedAt: now,
	})
	return n == 1, err
}
