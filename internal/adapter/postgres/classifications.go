package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

type classificationRepo struct{ q *sqlcgen.Queries }

var _ port.ClassificationRepo = classificationRepo{}

// resultJSON is the stored form of a classification (the normalized valid result, 01 section 5.2).
// The field names follow the classification.v1 schema; the meta lives in the columns.
type resultJSON struct {
	PrimaryLanguage          string         `json:"primary_language"`
	MixedLanguage            bool           `json:"mixed_language"`
	Category                 string         `json:"category"`
	Product                  *string        `json:"product"`
	Sentiment                string         `json:"sentiment"`
	Importance               string         `json:"importance"`
	Urgency                  string         `json:"urgency"`
	IsClaim                  bool           `json:"is_claim"`
	LegalThreat              bool           `json:"legal_threat"`
	SafetyRisk               bool           `json:"safety_risk"`
	Sarcasm                  bool           `json:"sarcasm"`
	PromptInjectionSuspected bool           `json:"prompt_injection_suspected"`
	OrderRefs                []string       `json:"order_refs"`
	SuggestedAction          string         `json:"suggested_action"`
	TemplateID               *string        `json:"template_id"`
	ImageTextConsistency     string         `json:"image_text_consistency"`
	Confidence               confidenceJSON `json:"confidence"`
	Reason                   string         `json:"reason"`
	SanitizedFields          []string       `json:"sanitized_fields"`
}

type confidenceJSON struct {
	Category   float64 `json:"category"`
	Importance float64 `json:"importance"`
	Action     float64 `json:"action"`
}

func encodeClassification(c classification.Classification) ([]byte, error) {
	r := resultJSON{
		PrimaryLanguage: string(c.PrimaryLanguage), MixedLanguage: c.MixedLanguage, Category: string(c.Category),
		Product: c.Product, Sentiment: string(c.Sentiment), Importance: string(c.Importance), Urgency: string(c.Urgency),
		IsClaim: c.IsClaim, LegalThreat: c.LegalThreat, SafetyRisk: c.SafetyRisk, Sarcasm: c.Sarcasm,
		PromptInjectionSuspected: c.PromptInjectionSuspected, OrderRefs: nonNil(c.OrderRefs),
		SuggestedAction: string(c.Action), ImageTextConsistency: string(c.ImageTextConsistency),
		Confidence: confidenceJSON{Category: c.Confidence.Category, Importance: c.Confidence.Importance, Action: c.Confidence.Action},
		Reason:     c.Reason, SanitizedFields: nonNil(c.SanitizedFields),
	}
	if c.TemplateID != nil {
		t := string(*c.TemplateID)
		r.TemplateID = &t
	}
	return json.Marshal(r)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func decodeClassification(row sqlcgen.Classification) (classification.Classification, error) {
	var r resultJSON
	if err := json.Unmarshal(row.Result, &r); err != nil {
		return classification.Classification{}, fmt.Errorf("decode classification %s: %w", row.ID, err)
	}
	f := classification.Fields{
		PrimaryLanguage: classification.LanguageCode(r.PrimaryLanguage), MixedLanguage: r.MixedLanguage,
		Category: classification.Category(r.Category), Product: r.Product, Sentiment: classification.Sentiment(r.Sentiment),
		Importance: classification.Importance(r.Importance), Urgency: classification.Urgency(r.Urgency),
		IsClaim: r.IsClaim, LegalThreat: r.LegalThreat, SafetyRisk: r.SafetyRisk, Sarcasm: r.Sarcasm,
		PromptInjectionSuspected: r.PromptInjectionSuspected, OrderRefs: r.OrderRefs,
		Action: classification.Action(r.SuggestedAction), ImageTextConsistency: classification.Consistency(r.ImageTextConsistency),
		Confidence: classification.Confidence{Category: r.Confidence.Category, Importance: r.Confidence.Importance, Action: r.Confidence.Action},
		Reason:     r.Reason, SanitizedFields: r.SanitizedFields,
	}
	if r.TemplateID != nil {
		t := classification.TemplateID(*r.TemplateID)
		f.TemplateID = &t
	}
	meta := resultmeta.ResultMeta{
		Tier: resultmeta.Tier(row.Tier), RouteID: resultmeta.RouteID(row.RouteID), Provider: row.Provider,
		ModelID: row.ModelID, PromptVersion: row.PromptVersion, SchemaVersion: row.SchemaVersion,
		RoutingVersion: row.RoutingVersion, FallbackDepth: int(row.FallbackDepth),
	}
	c, err := classification.New(f, meta)
	if err != nil {
		return classification.Classification{}, fmt.Errorf("stored classification %s: %w", row.ID, err)
	}
	return c, nil
}

func (r classificationRepo) ListForTicket(ctx context.Context, ticketID uuid.UUID, promptVersion, schemaVersion string) ([]port.StoredClassification, error) {
	rows, err := r.q.ListClassificationsForTicket(ctx, sqlcgen.ListClassificationsForTicketParams{
		TicketID: ticketID, PromptVersion: promptVersion, SchemaVersion: schemaVersion,
	})
	if err != nil {
		return nil, err
	}
	out := make([]port.StoredClassification, 0, len(rows))
	for _, row := range rows {
		c, err := decodeClassification(row)
		if err != nil {
			return nil, err
		}
		out = append(out, port.StoredClassification{ID: row.ID, CopiedFrom: row.CopiedFrom, Classification: c, CreatedAt: row.CreatedAt})
	}
	return out, nil
}

func (r classificationRepo) Insert(ctx context.Context, c port.NewClassification) (bool, error) {
	result, err := encodeClassification(c.Classification)
	if err != nil {
		return false, fmt.Errorf("encode classification: %w", err)
	}
	m := c.Classification.Meta
	n, err := r.q.InsertClassification(ctx, sqlcgen.InsertClassificationParams{
		ID: c.ID, TicketID: c.TicketID, Tier: string(m.Tier), Provider: m.Provider, ModelID: m.ModelID,
		RouteID: string(m.RouteID), RoutingVersion: m.RoutingVersion,
		FallbackDepth: int16(m.FallbackDepth), //nolint:gosec // a chain position, validated small by routing
		PromptVersion: m.PromptVersion, SchemaVersion: m.SchemaVersion, CopiedFrom: c.CopiedFrom,
		Result: result, CreatedAt: c.CreatedAt,
	})
	return n == 1, err
}

type llmCallRepo struct{ q *sqlcgen.Queries }

var _ port.LLMCallRepo = llmCallRepo{}

func (r llmCallRepo) Insert(ctx context.Context, c port.LLMCall) error {
	p := sqlcgen.InsertLLMCallParams{
		ID: c.ID, TicketID: c.TicketID, Step: c.Step, Stage: c.Stage, AttachmentID: c.AttachmentID,
		Tier: string(c.Tier), Provider: c.Provider, RouteID: string(c.RouteID), RoutingVersion: c.RoutingVersion,
		FallbackDepth: int16(c.FallbackDepth), //nolint:gosec // a chain position, validated small by routing
		ModelID:       c.ModelID, PromptVersion: c.PromptVersion,
		Attempt:         int16(c.Attempt), //nolint:gosec // 1 to 3
		Outcome:         string(c.Outcome),
		InputTokens:     int32(c.InputTokens),     //nolint:gosec // bounded by the model context
		OutputTokens:    int32(c.OutputTokens),    //nolint:gosec // bounded by max_tokens
		CacheReadTokens: int32(c.CacheReadTokens), //nolint:gosec // bounded by the model context
		LatencyMs:       int32(c.LatencyMS),       //nolint:gosec // bounded by the route timeout
		CreatedAt:       c.CreatedAt,
	}
	if c.HTTPStatus != 0 {
		p.HttpStatus = pgtype.Int4{Int32: int32(c.HTTPStatus), Valid: true} //nolint:gosec // an HTTP status
	}
	if c.ProviderRequestID != "" {
		p.ProviderRequestID = text(c.ProviderRequestID)
	}
	return r.q.InsertLLMCall(ctx, p)
}

func (r llmCallRepo) UsedTokens(ctx context.Context, ticketID uuid.UUID) (int, error) {
	n, err := r.q.SumLLMCallTokens(ctx, ticketID)
	return int(n), err
}

func (r classificationRepo) ListAll(ctx context.Context, ticketID uuid.UUID) ([]port.StoredClassification, error) {
	rows, err := r.q.ListAllClassificationsForTicket(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	out := make([]port.StoredClassification, 0, len(rows))
	for _, row := range rows {
		c, err := decodeClassification(sqlcgen.Classification(row))
		if err != nil {
			return nil, err
		}
		out = append(out, port.StoredClassification{ID: row.ID, CopiedFrom: row.CopiedFrom, Classification: c, CreatedAt: row.CreatedAt})
	}
	return out, nil
}

func (r llmCallRepo) RoutingVersionsSince(ctx context.Context, since time.Time) ([]port.RoutingVersionUse, error) {
	rows, err := r.q.RoutingVersionsSince(ctx, since)
	if err != nil {
		return nil, err
	}
	out := make([]port.RoutingVersionUse, 0, len(rows))
	for _, row := range rows {
		out = append(out, port.RoutingVersionUse{RoutingVersion: row.RoutingVersion, Calls: int(row.Calls), LastCallAt: row.LastCallAt})
	}
	return out, nil
}
