package port

import (
	"context"

	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
)

// ImageCacheKey identifies a cached image result (01 section 5.2, image_analyses): the sanitized
// image, the fingerprint of the route that produced the result and the versions that shape the
// answer. The routing version and the route id are not part of it, so a new routing with the same
// model and parameters hits the cache (03 section 6.12).
type ImageCacheKey struct {
	SanitizedSHA256  [32]byte
	RouteFingerprint [32]byte
	PromptVersion    string
	SchemaVersion    string
	SanitizerVersion string
}

// ImageAnalysisCache is the read side of the cache of image results by content hash (R-27, 03
// section 4.1 step 2). Writing is not a port of the step: the step hands every final result to its
// caller (triage.ImageStepInput.OnResult), which stores it together with the attachment row in its
// own short transaction (ImageAnalysisRepo.SaveLevel).
//
// A result returned from the cache was already stored with masked visible text. The meta of the
// returned value describes the call that produced it first; the step relabels it with the route of
// the current plan.
type ImageAnalysisCache interface {
	// FindAnalysis returns the cached analysis of kind "analysis" (schema image_analysis.*) or false.
	FindAnalysis(ctx context.Context, key ImageCacheKey) (imageanalysis.ImageAnalysis, bool, error)
	// FindAdultCheck returns the cached check of kind "adult_check" (schema adult_check.*) or false.
	FindAdultCheck(ctx context.Context, key ImageCacheKey) (imageanalysis.AdultCheck, bool, error)
}
