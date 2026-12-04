package port

import "github.com/Gwakko/ticket-triage/internal/domain/attachment"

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
