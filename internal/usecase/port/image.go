package port

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// ImageInfo is the result of the header-level check of an uploaded image.
type ImageInfo struct {
	MediaType attachment.MediaType
	Width     int
	Height    int
}

// ImageInspector validates an uploaded image by its signature and header only (no pixel decoding).
// Errors are *apperr.Error with the codes unsupported_media_type, invalid_image or
// image_dimensions_exceeded.
type ImageInspector interface {
	Inspect(data []byte) (ImageInfo, error)
}

// SanitizedImage is the result of the sanitization of one original (03 section 3.2 steps 2 to 8).
type SanitizedImage struct {
	// Bytes is the re-encoded image; it carries no metadata of the original.
	Bytes     []byte
	MediaType attachment.MediaType
	Width     int
	Height    int
	// Animated is true for a GIF with more than one frame (the first frame is used).
	Animated bool
	SHA256   [32]byte
	// Version is the sanitizer version (attachments.sanitizer_version).
	Version string
}

// SanitizeError is the error of ImageSanitizer for an outcome that is a state of the attachment and
// not a failure: exactly one of Skip and Reject is set.
type SanitizeError struct {
	Skip   attachment.SkipCode
	Reject attachment.RejectCode
}

// Error implements error. The text is the code; it never holds file content.
func (e *SanitizeError) Error() string {
	if e.Skip != "" {
		return "attachment skipped: " + string(e.Skip)
	}
	return "attachment rejected: " + string(e.Reject)
}

// ImageSanitizer decodes an original and produces the sanitized image (docs/spec/03 section 3.2).
// Any other error than *SanitizeError is a failure of the infrastructure, not of the file.
type ImageSanitizer interface {
	Sanitize(data []byte) (SanitizedImage, error)
}

// ErrNoSanitizer is returned by use cases that need an ImageSanitizer and got none.
var ErrNoSanitizer = errors.New("image sanitizer is not configured")

// AttachmentRecord is a stored attachment with the keys of its files.
type AttachmentRecord struct {
	attachment.Attachment
	// OriginalBlobKey is original/<attachment_id>; the file is deleted after the sanitization is saved.
	OriginalBlobKey string
	// SanitizedBlobKey is sanitized/<sha256 hex>; empty until the attachment is sanitized.
	SanitizedBlobKey string
}

// Sanitized reports whether the sanitized data of the attachment is saved.
func (r AttachmentRecord) Sanitized() bool { return r.SanitizerVersion != "" }

// ImageVersions are the prompt and schema versions the stored image results must have to be used
// (03 sections 4.1 step 1, 6.12).
type ImageVersions struct {
	AnalysisPrompt, AnalysisSchema string
	AdultPrompt, AdultSchema       string
}

// NewImageLevel is one level result of an attachment to save (03 section 4.1 step 4): the cache
// row image_analyses (kept when it exists) and the row attachment_analyses. Exactly one of Analysis
// and AdultCheck is set; its meta carries the route, routing version and fallback depth stored in
// attachment_analyses and the fingerprint, versions and model stored in image_analyses.
type NewImageLevel struct {
	// ID is the id of the image_analyses row when it is new.
	ID           uuid.UUID
	AttachmentID uuid.UUID
	Analysis     *imageanalysis.ImageAnalysis
	AdultCheck   *imageanalysis.AdultCheck
	CacheHit     bool
	CreatedAt    time.Time
}

// StoredImageLevel is a level result as it was saved for an attachment. Its meta has the tier, route,
// routing version and fallback depth of attachment_analyses and the rest of image_analyses.
type StoredImageLevel struct {
	AttachmentID uuid.UUID
	Tier         resultmeta.Tier
	Analysis     *imageanalysis.ImageAnalysis
	AdultCheck   *imageanalysis.AdultCheck
	CacheHit     bool
}

// ImageAnalysisRepo persists the image results (01 section 5.2). It reads the cache of the step
// (ImageAnalysisCache) and writes through SaveLevel.
type ImageAnalysisRepo interface {
	ImageAnalysisCache
	// SaveLevel inserts the image_analyses row (ON CONFLICT DO NOTHING on the cache key), reads the
	// row back and inserts the attachment_analyses row (ON CONFLICT DO NOTHING). It reports whether
	// the attachment_analyses row is new.
	SaveLevel(ctx context.Context, l NewImageLevel) (bool, error)
	// ListLevels returns the levels saved for the attachments of the ticket under the given
	// versions, ordered by attachment and tier.
	ListLevels(ctx context.Context, ticketID uuid.UUID, v ImageVersions) ([]StoredImageLevel, error)
	// ListAllLevels returns the levels saved for the attachments of the ticket whatever their
	// prompt and schema versions (a read model), ordered by attachment ordinal and tier.
	ListAllLevels(ctx context.Context, ticketID uuid.UUID) ([]StoredImageLevel, error)
}
