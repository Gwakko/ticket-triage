// Package imaging validates attachment images at intake without decoding pixels.
package imaging

import (
	"bytes"
	"errors"
)

// Format is an image format detected from the leading bytes of a file.
type Format string

// Supported formats.
const (
	FormatJPEG Format = "jpeg"
	FormatPNG  Format = "png"
	FormatGIF  Format = "gif"
	FormatWebP Format = "webp"
)

// MediaType returns the canonical media type of the format.
func (f Format) MediaType() string {
	switch f {
	case FormatJPEG:
		return "image/jpeg"
	case FormatPNG:
		return "image/png"
	case FormatGIF:
		return "image/gif"
	case FormatWebP:
		return "image/webp"
	default:
		return ""
	}
}

// ErrUnsupportedMediaType means the bytes are not a supported, non-animated JPEG, PNG, GIF or WebP.
// It is a local sentinel for the API code unsupported_media_type (422); the transport layer maps it.
var ErrUnsupportedMediaType = errors.New("unsupported_media_type")

var (
	sigJPEG = []byte{0xFF, 0xD8, 0xFF}
	sigPNG  = []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
)

// Sniff detects the format from the file signature only; a declared Content-Type plays no part.
// An animated WebP (VP8X chunk with the animation flag) is rejected with ErrUnsupportedMediaType.
func Sniff(data []byte) (Format, error) {
	switch {
	case bytes.HasPrefix(data, sigJPEG):
		return FormatJPEG, nil
	case bytes.HasPrefix(data, sigPNG):
		return FormatPNG, nil
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return FormatGIF, nil
	case len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		if isAnimatedWebP(data) {
			return "", ErrUnsupportedMediaType
		}
		return FormatWebP, nil
	}
	return "", ErrUnsupportedMediaType
}

// isAnimatedWebP reports whether the first chunk is VP8X with the animation flag (bit 1 of the flags byte).
func isAnimatedWebP(data []byte) bool {
	// RIFF(4) size(4) WEBP(4) chunk id(4) chunk size(4) flags(1)
	if len(data) < 21 || !bytes.Equal(data[12:16], []byte("VP8X")) {
		return false
	}
	return data[20]&0x02 != 0
}
