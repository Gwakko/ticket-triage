package imaging

import (
	"bytes"
	"errors"
	"image"
	_ "image/gif"  // register GIF for image.DecodeConfig
	_ "image/jpeg" // register JPEG for image.DecodeConfig
	_ "image/png"  // register PNG for image.DecodeConfig

	_ "golang.org/x/image/webp" // register WebP for image.DecodeConfig (decoding of pixels is never invoked here)
)

// Limits from the attachment constraints (01 section 8, API level).
const (
	MinSide   = 1
	MaxSide   = 12000
	MaxPixels = 40_000_000
)

// Local sentinels for API codes image_dimensions_exceeded and invalid_image (both 422).
// The shared apperr package is not used here; the transport layer maps these.
var (
	ErrDimensionsExceeded = errors.New("image_dimensions_exceeded")
	ErrInvalidImage       = errors.New("invalid_image")
)

// Info is the result of header validation.
type Info struct {
	Format Format
	Width  int
	Height int
}

// CheckHeader validates an image using only its signature and header. It never decodes pixels:
// image.DecodeConfig reads the dimensions from the header.
//
// Errors: ErrUnsupportedMediaType (signature), ErrInvalidImage (unreadable header),
// ErrDimensionsExceeded (a side outside 1..12000 or width*height above 40 000 000).
func CheckHeader(data []byte) (Info, error) {
	format, err := Sniff(data)
	if err != nil {
		return Info{}, err
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return Info{}, ErrInvalidImage
	}
	if cfg.Width < MinSide || cfg.Height < MinSide ||
		cfg.Width > MaxSide || cfg.Height > MaxSide ||
		int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return Info{}, ErrDimensionsExceeded
	}
	return Info{Format: format, Width: cfg.Width, Height: cfg.Height}, nil
}
