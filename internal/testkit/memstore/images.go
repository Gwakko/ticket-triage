package memstore

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// The write side of the image pipeline: attachment state changes and the image results with their
// cache (03 sections 3.2, 4.1). Like the rest of the store it keeps the ordering and the conflict
// rules the ports promise; the SQL is covered by the integration tests.

// imageCacheRow is an image_analyses row: the key and exactly one of the two results.
type imageCacheRow struct {
	key      port.ImageCacheKey
	analysis *imageanalysis.ImageAnalysis
	adult    *imageanalysis.AdultCheck
}

func cacheKeyOf(m imageanalysis.Meta, sha [32]byte) port.ImageCacheKey {
	return port.ImageCacheKey{
		SanitizedSHA256: sha, RouteFingerprint: m.RouteFingerprint, PromptVersion: m.PromptVersion,
		SchemaVersion: m.SchemaVersion, SanitizerVersion: m.SanitizerVersion,
	}
}

// edit applies fn to the record and the view of the attachment when pred accepts the record.
func (s *Store) edit(id uuid.UUID, pred func(port.AttachmentRecord) bool, fn func(*port.AttachmentRecord)) bool {
	for i := range s.Records {
		rec := &s.Records[i]
		if rec.ID != id || !pred(*rec) {
			continue
		}
		fn(rec)
		views := s.Attachments[rec.TicketID]
		for j := range views {
			if views[j].ID == id {
				views[j].State, views[j].FinalVerdict = rec.State, rec.FinalVerdict
			}
		}
		return true
	}
	return false
}

func pending(r port.AttachmentRecord) bool { return r.State == attachment.StatePending }

func (r *attachments) SaveSanitized(_ context.Context, id uuid.UUID, san attachment.Sanitized, blobKey string, animated bool, _ time.Time) (bool, error) {
	return r.s.edit(id, pending, func(rec *port.AttachmentRecord) {
		rec.SanitizedSHA256, rec.SanitizedMediaType = san.SHA256, san.MediaType
		rec.SanitizedWidth, rec.SanitizedHeight, rec.SanitizedSize = san.Width, san.Height, san.Size
		rec.SanitizerVersion, rec.SanitizedBlobKey, rec.Animated = san.Version, blobKey, animated
	}), nil
}

func (r *attachments) MarkRejected(_ context.Context, id uuid.UUID, code attachment.RejectCode, _ time.Time) (bool, error) {
	return r.s.edit(id, pending, func(rec *port.AttachmentRecord) {
		rec.State, rec.RejectCode = attachment.StateRejected, &code
	}), nil
}

func (r *attachments) MarkSkipped(_ context.Context, id uuid.UUID, code attachment.SkipCode, _ time.Time) (bool, error) {
	return r.s.edit(id, pending, func(rec *port.AttachmentRecord) {
		rec.State, rec.SkipCode = attachment.StateSkipped, &code
	}), nil
}

func (r *attachments) SetOutcome(_ context.Context, id uuid.UUID, state attachment.State, verdict *attachment.Verdict, _ time.Time) (bool, error) {
	return r.s.edit(id, pending, func(rec *port.AttachmentRecord) {
		rec.State, rec.FinalVerdict = state, verdict
	}), nil
}

func (r *imageLevels) FindAnalysis(_ context.Context, key port.ImageCacheKey) (imageanalysis.ImageAnalysis, bool, error) {
	for _, row := range r.s.imageCache {
		if row.analysis != nil && row.key == key {
			return *row.analysis, true, nil
		}
	}
	return imageanalysis.ImageAnalysis{}, false, nil
}

func (r *imageLevels) FindAdultCheck(_ context.Context, key port.ImageCacheKey) (imageanalysis.AdultCheck, bool, error) {
	for _, row := range r.s.imageCache {
		if row.adult != nil && row.key == key {
			return *row.adult, true, nil
		}
	}
	return imageanalysis.AdultCheck{}, false, nil
}

func (r *imageLevels) SaveLevel(_ context.Context, l port.NewImageLevel) (bool, error) {
	var (
		meta imageanalysis.Meta
		sha  [32]byte
	)
	if l.Analysis != nil {
		meta, sha = l.Analysis.Meta, l.Analysis.SanitizedSHA256
	} else {
		meta, sha = l.AdultCheck.Meta, l.AdultCheck.SanitizedSHA256
	}
	key := cacheKeyOf(meta, sha)
	if !slices.ContainsFunc(r.s.imageCache, func(c imageCacheRow) bool {
		return c.key == key && (c.analysis != nil) == (l.Analysis != nil)
	}) {
		r.s.imageCache = append(r.s.imageCache, imageCacheRow{key: key, analysis: l.Analysis, adult: l.AdultCheck})
	}
	for _, e := range r.s.ImageLevels {
		if e.AttachmentID == l.AttachmentID && e.Tier == meta.Tier {
			return false, nil
		}
	}
	r.s.ImageLevels = append(r.s.ImageLevels, port.StoredImageLevel{
		AttachmentID: l.AttachmentID, Tier: meta.Tier, Analysis: l.Analysis, AdultCheck: l.AdultCheck, CacheHit: l.CacheHit,
	})
	return true, nil
}

func (r *imageLevels) ListLevels(ctx context.Context, ticketID uuid.UUID, v port.ImageVersions) ([]port.StoredImageLevel, error) {
	all, err := r.ListAllLevels(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	var out []port.StoredImageLevel
	for _, l := range all {
		switch {
		case l.Analysis != nil && l.Analysis.Meta.PromptVersion == v.AnalysisPrompt && l.Analysis.Meta.SchemaVersion == v.AnalysisSchema:
			out = append(out, l)
		case l.AdultCheck != nil && l.AdultCheck.Meta.PromptVersion == v.AdultPrompt && l.AdultCheck.Meta.SchemaVersion == v.AdultSchema:
			out = append(out, l)
		}
	}
	slices.SortStableFunc(out, func(a, b port.StoredImageLevel) int { return strings.Compare(string(a.Tier), string(b.Tier)) })
	return out, nil
}
