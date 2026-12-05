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
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

type decisionRepo struct{ q *sqlcgen.Queries }

var _ port.DecisionRepo = decisionRepo{}

func (r decisionRepo) Insert(ctx context.Context, d port.NewDecision) error {
	dec := d.Decision
	reasons := make([]string, len(dec.Reasons))
	for i, c := range dec.Reasons {
		reasons[i] = string(c)
	}
	p := sqlcgen.InsertDecisionParams{
		ID: d.ID, TicketID: d.TicketID, Outcome: string(dec.Outcome), Reasons: reasons,
		Action: string(dec.Action), PolicyVersion: dec.PolicyVersion, PolicySha256: dec.PolicySHA256[:],
		RoutingVersions: nonNil(dec.RoutingVersions), CreatedAt: d.CreatedAt,
	}
	if dec.Priority != nil {
		p.Priority = pgtype.Text{String: string(*dec.Priority), Valid: true}
	}
	if dec.EffectiveTier != nil {
		p.EffectiveTier = pgtype.Text{String: string(*dec.EffectiveTier), Valid: true}
	}
	if dec.TemplateID != nil {
		p.TemplateID = pgtype.Text{String: string(*dec.TemplateID), Valid: true}
	}
	if dec.ThresholdRoute != nil {
		p.ThresholdRoute = pgtype.Text{String: string(*dec.ThresholdRoute), Valid: true}
	}
	return r.q.InsertDecision(ctx, p)
}

func (r decisionRepo) GetByTicket(ctx context.Context, ticketID uuid.UUID) (policy.Decision, error) {
	row, err := r.q.GetDecisionByTicket(ctx, ticketID)
	if errors.Is(err, pgx.ErrNoRows) {
		return policy.Decision{}, port.ErrNotFound
	}
	if err != nil {
		return policy.Decision{}, err
	}
	d := policy.Decision{
		Outcome: policy.Outcome(row.Outcome), Action: classification.Action(row.Action),
		PolicyVersion: row.PolicyVersion, RoutingVersions: row.RoutingVersions,
	}
	copy(d.PolicySHA256[:], row.PolicySha256)
	for _, c := range row.Reasons {
		d.Reasons = append(d.Reasons, policy.ReasonCode(c))
	}
	if row.Priority.Valid {
		p := policy.Priority(row.Priority.String)
		d.Priority = &p
	}
	if row.EffectiveTier.Valid {
		t := resultmeta.Tier(row.EffectiveTier.String)
		d.EffectiveTier = &t
	}
	if row.TemplateID.Valid {
		t := classification.TemplateID(row.TemplateID.String)
		d.TemplateID = &t
	}
	if row.ThresholdRoute.Valid {
		t := resultmeta.RouteID(row.ThresholdRoute.String)
		d.ThresholdRoute = &t
	}
	return d, nil
}

type reviewRepo struct{ q *sqlcgen.Queries }

var _ port.ReviewRepo = reviewRepo{}

// proposedJSON is the stored form of the proposed labels (04 section 7, Labels).
type proposedJSON struct {
	Category   string  `json:"category"`
	Importance string  `json:"importance"`
	Urgency    string  `json:"urgency"`
	IsClaim    bool    `json:"is_claim"`
	Action     string  `json:"action"`
	TemplateID *string `json:"template_id"`
}

func (r reviewRepo) Insert(ctx context.Context, item port.NewReviewItem) error {
	l := item.Proposed
	proposed, err := json.Marshal(proposedJSON{
		Category: l.Category, Importance: l.Importance, Urgency: l.Urgency, IsClaim: l.IsClaim,
		Action: l.Action, TemplateID: l.TemplateID,
	})
	if err != nil {
		return fmt.Errorf("encode proposed labels: %w", err)
	}
	return r.q.InsertReviewItem(ctx, sqlcgen.InsertReviewItemParams{
		ID: item.ID, TicketID: item.TicketID, Kind: string(item.Kind), Priority: string(item.Priority),
		PriorityRank: int16(item.Priority.Rank()), //nolint:gosec // 1..4
		Proposed:     proposed, CreatedAt: item.CreatedAt,
	})
}
