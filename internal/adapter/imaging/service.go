package imaging

import (
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Service adapts a Sanitizer to port.ImageSanitizer: the skip and reject outcomes become
// *port.SanitizeError, anything else is returned as it is.
type Service struct {
	Sanitizer Sanitizer
}

var _ port.ImageSanitizer = Service{}

// NewService returns the port implementation with the given long edge limit (TT_IMAGE_MAX_LONG_EDGE).
func NewService(maxLongEdge int) Service { return Service{Sanitizer: NewSanitizer(maxLongEdge)} }

// Sanitize implements port.ImageSanitizer.
func (s Service) Sanitize(data []byte) (port.SanitizedImage, error) {
	res, err := s.Sanitizer.Sanitize(data)
	if err != nil {
		if skip, reject := Classify(err); skip != "" || reject != "" {
			return port.SanitizedImage{}, &port.SanitizeError{Skip: skip, Reject: reject}
		}
		return port.SanitizedImage{}, err
	}
	return port.SanitizedImage{
		Bytes: res.Bytes, MediaType: res.MediaType, Width: res.Width, Height: res.Height,
		Animated: res.Animated, SHA256: res.SHA256, Version: res.Version,
	}, nil
}
