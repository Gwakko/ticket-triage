package imaging

import (
	"errors"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Inspector implements port.ImageInspector on top of CheckHeader and maps its sentinel errors
// to the application error codes of docs/spec/04_api.md section 3.
type Inspector struct{}

var _ port.ImageInspector = Inspector{}

// Inspect validates the header of an uploaded image. Errors are *apperr.Error with the code
// unsupported_media_type, invalid_image or image_dimensions_exceeded.
func (Inspector) Inspect(data []byte) (port.ImageInfo, error) {
	info, err := CheckHeader(data)
	if err != nil {
		return port.ImageInfo{}, mapError(err)
	}
	return port.ImageInfo{
		MediaType: attachment.MediaType(info.Format.MediaType()),
		Width:     info.Width,
		Height:    info.Height,
	}, nil
}

func mapError(err error) error {
	switch {
	case errors.Is(err, ErrUnsupportedMediaType):
		return apperr.New(apperr.UnsupportedMediaType, "only JPEG, PNG, GIF and non-animated WebP are supported")
	case errors.Is(err, ErrDimensionsExceeded):
		return apperr.New(apperr.ImageDimensionsExceeded, "image dimensions are out of the allowed range")
	case errors.Is(err, ErrInvalidImage):
		return apperr.New(apperr.InvalidImage, "image header cannot be read")
	default:
		return err
	}
}
