package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Kinds of image_analyses rows (01 section 5.2).
const (
	kindAnalysis   = "analysis"
	kindAdultCheck = "adult_check"
)

type imageAnalysisRepo struct{ q *sqlcgen.Queries }

var _ port.ImageAnalysisRepo = imageAnalysisRepo{}

// analysisJSON is the stored form of an image analysis (the normalized valid result, 01 section
// 5.2). The names follow the image_analysis.v1 schema; the meta lives in the columns and the hash of
// the image in sanitized_sha256. visible_text is the masked text.
type analysisJSON struct {
	ContentType              string   `json:"content_type"`
	Description              string   `json:"description"`
	Objects                  []string `json:"objects"`
	VisibleText              string   `json:"visible_text"`
	VisibleTextTruncated     bool     `json:"visible_text_truncated"`
	TextLanguage             string   `json:"text_language"`
	TextContainsInstructions bool     `json:"text_contains_instructions"`
	AdultContent             string   `json:"adult_content"`
	AdultConfidence          float64  `json:"adult_confidence"`
	MinorIndicator           string   `json:"minor_indicator"`
	SensitiveFlags           []string `json:"sensitive_flags"`
	Reason                   string   `json:"reason"`
}

// adultCheckJSON is the stored form of an adult check (schema adult_check.v1).
type adultCheckJSON struct {
	AdultContent    string  `json:"adult_content"`
	AdultConfidence float64 `json:"adult_confidence"`
	MinorIndicator  string  `json:"minor_indicator"`
	Reason          string  `json:"reason"`
}

func encodeAnalysis(a imageanalysis.ImageAnalysis) ([]byte, error) {
	flags := make([]string, len(a.SensitiveFlags))
	for i, f := range a.SensitiveFlags {
		flags[i] = string(f)
	}
	return json.Marshal(analysisJSON{
		ContentType: string(a.ContentType), Description: a.Description, Objects: nonNil(a.Objects),
		VisibleText: a.VisibleText, VisibleTextTruncated: a.VisibleTextTruncated, TextLanguage: string(a.TextLanguage),
		TextContainsInstructions: a.TextContainsInstructions, AdultContent: string(a.AdultContent),
		AdultConfidence: a.AdultConfidence, MinorIndicator: string(a.MinorIndicator), SensitiveFlags: flags, Reason: a.Reason,
	})
}

func encodeAdultCheck(a imageanalysis.AdultCheck) ([]byte, error) {
	return json.Marshal(adultCheckJSON{
		AdultContent: string(a.AdultContent), AdultConfidence: a.AdultConfidence,
		MinorIndicator: string(a.MinorIndicator), Reason: a.Reason,
	})
}

// rowMeta is what both kinds of rows need to rebuild the meta of a result.
type rowMeta struct {
	sha                                        []byte
	fingerprint                                []byte
	provider, model, prompt, schema, sanitizer string
	tier                                       resultmeta.Tier
	route, routingVersion                      string
	depth                                      int
}

func (m rowMeta) meta() imageanalysis.Meta {
	out := imageanalysis.Meta{
		ResultMeta: resultmeta.ResultMeta{
			Tier: m.tier, RouteID: resultmeta.RouteID(m.route), Provider: m.provider, ModelID: m.model,
			PromptVersion: m.prompt, SchemaVersion: m.schema, RoutingVersion: m.routingVersion, FallbackDepth: m.depth,
		},
		SanitizerVersion: m.sanitizer,
	}
	copy(out.RouteFingerprint[:], m.fingerprint)
	return out
}

func decodeAnalysis(result []byte, m rowMeta) (imageanalysis.ImageAnalysis, error) {
	var r analysisJSON
	if err := json.Unmarshal(result, &r); err != nil {
		return imageanalysis.ImageAnalysis{}, fmt.Errorf("decode image analysis: %w", err)
	}
	f := imageanalysis.Fields{
		ContentType: imageanalysis.ContentType(r.ContentType), Description: r.Description, Objects: r.Objects,
		VisibleText: r.VisibleText, VisibleTextTruncated: r.VisibleTextTruncated,
		TextLanguage:             classification.LanguageCode(r.TextLanguage),
		TextContainsInstructions: r.TextContainsInstructions, AdultContent: imageanalysis.AdultVerdict(r.AdultContent),
		AdultConfidence: r.AdultConfidence, MinorIndicator: imageanalysis.MinorIndicator(r.MinorIndicator), Reason: r.Reason,
	}
	copy(f.SanitizedSHA256[:], m.sha)
	for _, fl := range r.SensitiveFlags {
		f.SensitiveFlags = append(f.SensitiveFlags, imageanalysis.SensitiveFlag(fl))
	}
	a, err := imageanalysis.New(f, m.meta())
	if err != nil {
		return imageanalysis.ImageAnalysis{}, fmt.Errorf("stored image analysis: %w", err)
	}
	return a, nil
}

func decodeAdultCheck(result []byte, m rowMeta) (imageanalysis.AdultCheck, error) {
	var r adultCheckJSON
	if err := json.Unmarshal(result, &r); err != nil {
		return imageanalysis.AdultCheck{}, fmt.Errorf("decode adult check: %w", err)
	}
	f := imageanalysis.AdultCheckFields{
		AdultContent: imageanalysis.AdultVerdict(r.AdultContent), AdultConfidence: r.AdultConfidence,
		MinorIndicator: imageanalysis.MinorIndicator(r.MinorIndicator), Reason: r.Reason,
	}
	copy(f.SanitizedSHA256[:], m.sha)
	a, err := imageanalysis.NewAdultCheck(f, m.meta())
	if err != nil {
		return imageanalysis.AdultCheck{}, fmt.Errorf("stored adult check: %w", err)
	}
	return a, nil
}

func (r imageAnalysisRepo) find(ctx context.Context, key port.ImageCacheKey, kind string) (sqlcgen.ImageAnalysis, bool, error) {
	row, err := r.q.FindImageAnalysis(ctx, sqlcgen.FindImageAnalysisParams{
		SanitizedSha256: key.SanitizedSHA256[:], RouteFingerprint: key.RouteFingerprint[:],
		PromptVersion: key.PromptVersion, SchemaVersion: key.SchemaVersion, SanitizerVersion: key.SanitizerVersion, Kind: kind,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.ImageAnalysis{}, false, nil
	}
	return row, err == nil, err
}

// FindAnalysis returns the cached analysis. The tier of its meta is fast: the cache row does not
// know the tier, and the step relabels a hit with the tier it asked for.
func (r imageAnalysisRepo) FindAnalysis(ctx context.Context, key port.ImageCacheKey) (imageanalysis.ImageAnalysis, bool, error) {
	row, ok, err := r.find(ctx, key, kindAnalysis)
	if err != nil || !ok {
		return imageanalysis.ImageAnalysis{}, false, err
	}
	a, err := decodeAnalysis(row.Result, rowMeta{
		sha: row.SanitizedSha256, fingerprint: row.RouteFingerprint, provider: row.Provider, model: row.ModelID,
		prompt: row.PromptVersion, schema: row.SchemaVersion, sanitizer: row.SanitizerVersion,
		tier: resultmeta.TierFast, route: row.RouteID, routingVersion: row.RoutingVersion,
	})
	return a, err == nil, err
}

// FindAdultCheck returns the cached adult check.
func (r imageAnalysisRepo) FindAdultCheck(ctx context.Context, key port.ImageCacheKey) (imageanalysis.AdultCheck, bool, error) {
	row, ok, err := r.find(ctx, key, kindAdultCheck)
	if err != nil || !ok {
		return imageanalysis.AdultCheck{}, false, err
	}
	a, err := decodeAdultCheck(row.Result, rowMeta{
		sha: row.SanitizedSha256, fingerprint: row.RouteFingerprint, provider: row.Provider, model: row.ModelID,
		prompt: row.PromptVersion, schema: row.SchemaVersion, sanitizer: row.SanitizerVersion,
		tier: resultmeta.TierAdultCheck, route: row.RouteID, routingVersion: row.RoutingVersion,
	})
	return a, err == nil, err
}

func (r imageAnalysisRepo) SaveLevel(ctx context.Context, l port.NewImageLevel) (bool, error) {
	var (
		kind    string
		meta    imageanalysis.Meta
		sha     [32]byte
		verdict string
		conf    float64
		result  []byte
		err     error
	)
	switch {
	case l.Analysis != nil:
		a := l.Analysis
		kind, meta, sha, verdict, conf = kindAnalysis, a.Meta, a.SanitizedSHA256, string(a.AdultContent), a.AdultConfidence
		result, err = encodeAnalysis(*a)
	case l.AdultCheck != nil:
		a := l.AdultCheck
		kind, meta, sha, verdict, conf = kindAdultCheck, a.Meta, a.SanitizedSHA256, string(a.AdultContent), a.AdultConfidence
		result, err = encodeAdultCheck(*a)
	default:
		return false, errors.New("image level has no result")
	}
	if err != nil {
		return false, fmt.Errorf("encode image result: %w", err)
	}
	if _, err := r.q.InsertImageAnalysis(ctx, sqlcgen.InsertImageAnalysisParams{
		ID: l.ID, SanitizedSha256: sha[:], Kind: kind, RouteFingerprint: meta.RouteFingerprint[:], Provider: meta.Provider,
		ModelID: meta.ModelID, RouteID: string(meta.RouteID), RoutingVersion: meta.RoutingVersion,
		PromptVersion: meta.PromptVersion, SchemaVersion: meta.SchemaVersion, SanitizerVersion: meta.SanitizerVersion,
		AdultContent: verdict, AdultConfidence: conf, Result: result, CreatedAt: l.CreatedAt,
	}); err != nil {
		return false, err
	}
	row, ok, err := r.find(ctx, port.ImageCacheKey{
		SanitizedSHA256: sha, RouteFingerprint: meta.RouteFingerprint, PromptVersion: meta.PromptVersion,
		SchemaVersion: meta.SchemaVersion, SanitizerVersion: meta.SanitizerVersion,
	}, kind)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, errors.New("image_analyses row is missing after the insert")
	}
	n, err := r.q.InsertAttachmentAnalysis(ctx, sqlcgen.InsertAttachmentAnalysisParams{
		AttachmentID: l.AttachmentID, Tier: string(meta.Tier), ImageAnalysisID: row.ID, RouteID: string(meta.RouteID),
		RoutingVersion: meta.RoutingVersion, FallbackDepth: int16(meta.FallbackDepth), //nolint:gosec // a chain position
		CacheHit: l.CacheHit,
	})
	return n == 1, err
}

func (r imageAnalysisRepo) ListLevels(ctx context.Context, ticketID uuid.UUID, v port.ImageVersions) ([]port.StoredImageLevel, error) {
	rows, err := r.q.ListAttachmentAnalysesForTicket(ctx, sqlcgen.ListAttachmentAnalysesForTicketParams{
		TicketID: ticketID, AnalysisPrompt: v.AnalysisPrompt, AnalysisSchema: v.AnalysisSchema,
		AdultPrompt: v.AdultPrompt, AdultSchema: v.AdultSchema,
	})
	if err != nil {
		return nil, err
	}
	out := make([]port.StoredImageLevel, 0, len(rows))
	for _, row := range rows {
		level, err := levelOf(row)
		if err != nil {
			return nil, err
		}
		out = append(out, level)
	}
	return out, nil
}

func (r imageAnalysisRepo) ListAllLevels(ctx context.Context, ticketID uuid.UUID) ([]port.StoredImageLevel, error) {
	rows, err := r.q.ListAllAttachmentAnalysesForTicket(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	out := make([]port.StoredImageLevel, 0, len(rows))
	for _, row := range rows {
		level, err := levelOf(sqlcgen.ListAttachmentAnalysesForTicketRow(row))
		if err != nil {
			return nil, err
		}
		out = append(out, level)
	}
	return out, nil
}

func levelOf(row sqlcgen.ListAttachmentAnalysesForTicketRow) (port.StoredImageLevel, error) {
	m := rowMeta{
		sha: row.SanitizedSha256, fingerprint: row.RouteFingerprint, provider: row.Provider, model: row.ModelID,
		prompt: row.PromptVersion, schema: row.SchemaVersion, sanitizer: row.SanitizerVersion,
		tier: resultmeta.Tier(row.Tier), route: row.LevelRouteID, routingVersion: row.LevelRoutingVersion,
		depth: int(row.LevelFallbackDepth),
	}
	level := port.StoredImageLevel{AttachmentID: row.AttachmentID, Tier: m.tier, CacheHit: row.CacheHit}
	if row.Kind == kindAdultCheck {
		a, err := decodeAdultCheck(row.Result, m)
		if err != nil {
			return port.StoredImageLevel{}, err
		}
		level.AdultCheck = &a
		return level, nil
	}
	a, err := decodeAnalysis(row.Result, m)
	if err != nil {
		return port.StoredImageLevel{}, err
	}
	level.Analysis = &a
	return level, nil
}
