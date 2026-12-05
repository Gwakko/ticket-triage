package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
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
