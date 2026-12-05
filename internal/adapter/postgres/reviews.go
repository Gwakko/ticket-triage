package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// verdictJSON is the stored form of one attachment verdict of a resolved review item.
type verdictJSON struct {
	AttachmentID uuid.UUID `json:"attachment_id"`
	Verdict      string    `json:"verdict"`
}

func labelsToJSON(l review.Labels) proposedJSON {
	out := proposedJSON{
		Category: string(l.Category), Importance: string(l.Importance), Urgency: string(l.Urgency),
		IsClaim: l.IsClaim, Action: string(l.Action),
	}
	if l.TemplateID != nil {
		t := string(*l.TemplateID)
		out.TemplateID = &t
	}
	return out
}

func labelsFromJSON(j proposedJSON) review.Labels {
	l := review.Labels{
		Category: classification.Category(j.Category), Importance: classification.Importance(j.Importance),
		Urgency: classification.Urgency(j.Urgency), IsClaim: j.IsClaim, Action: classification.Action(j.Action),
	}
	if j.TemplateID != nil {
		t := classification.TemplateID(*j.TemplateID)
		l.TemplateID = &t
	}
	return l
}

func reviewOf(row sqlcgen.ReviewItem) (review.ReviewItem, error) {
	item := review.ReviewItem{
		ID: row.ID, TicketID: row.TicketID, Kind: review.Kind(row.Kind), Priority: review.Priority(row.Priority),
		Status: review.Status(row.Status), Version: row.Version, Note: row.Note, CreatedAt: row.CreatedAt,
		ResolvedAt: row.ResolvedAt,
	}
	var proposed proposedJSON
	if err := json.Unmarshal(row.Proposed, &proposed); err != nil {
		return review.ReviewItem{}, fmt.Errorf("review %s: decode proposed: %w", row.ID, err)
	}
	item.Proposed = labelsFromJSON(proposed)
	if row.Resolution.Valid {
		r := review.Resolution(row.Resolution.String)
		item.Resolution = &r
	}
	if len(row.Final) > 0 {
		var f proposedJSON
		if err := json.Unmarshal(row.Final, &f); err != nil {
			return review.ReviewItem{}, fmt.Errorf("review %s: decode final: %w", row.ID, err)
		}
		l := labelsFromJSON(f)
		item.Final = &l
	}
	if len(row.AttachmentVerdicts) > 0 {
		var vs []verdictJSON
		if err := json.Unmarshal(row.AttachmentVerdicts, &vs); err != nil {
			return review.ReviewItem{}, fmt.Errorf("review %s: decode verdicts: %w", row.ID, err)
		}
		item.AttachmentVerdicts = make(map[uuid.UUID]review.AttachmentVerdict, len(vs))
		for _, v := range vs {
			item.AttachmentVerdicts[v.AttachmentID] = review.AttachmentVerdict(v.Verdict)
		}
	}
	if row.ResolvedBy.Valid {
		by := row.ResolvedBy.String
		item.ResolvedBy = &by
	}
	item.ResolveIdempotencyKey = row.ResolveIdempotencyKey.String
	copy(item.ResolveRequestSHA256[:], row.ResolveRequestSha256)
	return item, nil
}

func (r reviewRepo) one(row sqlcgen.ReviewItem, err error) (review.ReviewItem, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return review.ReviewItem{}, port.ErrNotFound
	}
	if err != nil {
		return review.ReviewItem{}, err
	}
	return reviewOf(row)
}

func (r reviewRepo) Get(ctx context.Context, id uuid.UUID) (review.ReviewItem, error) {
	row, err := r.q.GetReviewItem(ctx, id)
	return r.one(row, err)
}

func (r reviewRepo) GetForUpdate(ctx context.Context, id uuid.UUID) (review.ReviewItem, error) {
	row, err := r.q.GetReviewItemForUpdate(ctx, id)
	return r.one(row, err)
}

func (r reviewRepo) GetByTicket(ctx context.Context, ticketID uuid.UUID) (review.ReviewItem, error) {
	row, err := r.q.GetReviewItemByTicket(ctx, ticketID)
	return r.one(row, err)
}

func (r reviewRepo) SaveResolution(ctx context.Context, item review.ReviewItem) error {
	if item.Resolution == nil || item.Final == nil || item.ResolvedAt == nil || item.ResolvedBy == nil {
		return errors.New("review item is not resolved")
	}
	final, err := json.Marshal(labelsToJSON(*item.Final))
	if err != nil {
		return fmt.Errorf("encode final labels: %w", err)
	}
	verdicts := make([]verdictJSON, 0, len(item.AttachmentVerdicts))
	for id, v := range item.AttachmentVerdicts {
		verdicts = append(verdicts, verdictJSON{AttachmentID: id, Verdict: string(v)})
	}
	encoded, err := json.Marshal(verdicts)
	if err != nil {
		return fmt.Errorf("encode verdicts: %w", err)
	}
	n, err := r.q.ResolveReviewItem(ctx, sqlcgen.ResolveReviewItemParams{
		ID: item.ID, Version: item.Version, Resolution: pgtype.Text{String: string(*item.Resolution), Valid: true},
		Final: final, AttachmentVerdicts: encoded, ResolvedBy: pgtype.Text{String: *item.ResolvedBy, Valid: true},
		ResolvedAt: item.ResolvedAt, Note: item.Note,
		ResolveIdempotencyKey: pgtype.Text{String: item.ResolveIdempotencyKey, Valid: true},
		ResolveRequestSha256:  item.ResolveRequestSHA256[:],
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return port.ErrNotFound
	}
	return nil
}

func (r reviewRepo) List(ctx context.Context, q port.ReviewQuery) ([]port.ReviewSummary, error) {
	var priority pgtype.Text
	if q.Priority != nil {
		priority = pgtype.Text{String: string(*q.Priority), Valid: true}
	}
	limit := int32(q.Limit) //nolint:gosec // bounded by the use case
	var rows []sqlcgen.ReviewItem
	var reasons [][]string
	if q.Status == review.StatusResolved {
		p := sqlcgen.ListResolvedReviewsParams{Priority: priority, RowLimit: limit}
		if q.After != nil {
			p.AfterAt, p.AfterID = &q.After.At, &q.After.ID
		}
		res, err := r.q.ListResolvedReviews(ctx, p)
		if err != nil {
			return nil, err
		}
		for _, row := range res {
			rows = append(rows, sqlcgen.ReviewItem{
				ID: row.ID, TicketID: row.TicketID, Kind: row.Kind, Priority: row.Priority, PriorityRank: row.PriorityRank,
				Status: row.Status, Version: row.Version, Proposed: row.Proposed, Resolution: row.Resolution, Final: row.Final,
				AttachmentVerdicts: row.AttachmentVerdicts, ResolvedBy: row.ResolvedBy, ResolvedAt: row.ResolvedAt, Note: row.Note,
				ResolveIdempotencyKey: row.ResolveIdempotencyKey, ResolveRequestSha256: row.ResolveRequestSha256, CreatedAt: row.CreatedAt,
			})
			reasons = append(reasons, row.Reasons)
		}
	} else {
		p := sqlcgen.ListOpenReviewsParams{Priority: priority, RowLimit: limit}
		if q.After != nil {
			p.AfterRank = pgtype.Int2{Int16: int16(q.After.Rank), Valid: true} //nolint:gosec // 1..4
			p.AfterAt, p.AfterID = &q.After.At, &q.After.ID
		}
		res, err := r.q.ListOpenReviews(ctx, p)
		if err != nil {
			return nil, err
		}
		for _, row := range res {
			rows = append(rows, sqlcgen.ReviewItem{
				ID: row.ID, TicketID: row.TicketID, Kind: row.Kind, Priority: row.Priority, PriorityRank: row.PriorityRank,
				Status: row.Status, Version: row.Version, Proposed: row.Proposed, Resolution: row.Resolution, Final: row.Final,
				AttachmentVerdicts: row.AttachmentVerdicts, ResolvedBy: row.ResolvedBy, ResolvedAt: row.ResolvedAt, Note: row.Note,
				ResolveIdempotencyKey: row.ResolveIdempotencyKey, ResolveRequestSha256: row.ResolveRequestSha256, CreatedAt: row.CreatedAt,
			})
			reasons = append(reasons, row.Reasons)
		}
	}
	out := make([]port.ReviewSummary, 0, len(rows))
	for i, row := range rows {
		item, err := reviewOf(row)
		if err != nil {
			return nil, err
		}
		out = append(out, port.ReviewSummary{ReviewItem: item, Reasons: reasons[i]})
	}
	return out, nil
}
