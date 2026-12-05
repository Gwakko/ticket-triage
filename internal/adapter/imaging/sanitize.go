package imaging

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/webp"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
)

// SanitizerVersion identifies the sanitization algorithm (docs/spec/03 section 3.2). It must change
// whenever the output for the same input can change.
const SanitizerVersion = "s1"

// Limits of the sanitizer.
const (
	// MinProcessedSide: an image with a shorter side is skipped (image_too_small).
	MinProcessedSide = 16
	// DefaultMaxLongEdge is the default of TT_IMAGE_MAX_LONG_EDGE.
	DefaultMaxLongEdge = 1568
	// DefaultMaxBase64Len is the largest allowed base64 length of the result.
	DefaultMaxBase64Len = 5_000_000

	jpegQualityMain     = 90
	jpegQualityFallback = 75
)

// Outcomes of Sanitize other than success. The text of each equals the attachment code.
var (
	// ErrImageTooSmall: a side is shorter than MinProcessedSide; the attachment is skipped.
	ErrImageTooSmall = errors.New(string(attachment.SkipImageTooSmall))
	// ErrDecodeFailed: the file cannot be decoded (error or recovered decoder panic); rejected.
	ErrDecodeFailed = errors.New(string(attachment.RejectDecodeFailed))
	// ErrTooLargeAfterProcessing: the result is above the size limit in every encoding; rejected.
	ErrTooLargeAfterProcessing = errors.New(string(attachment.RejectTooLargeAfterProcess))
)

// Classify maps a Sanitize error to the attachment code: a skip code for ErrImageTooSmall or a
// reject code for the other two outcomes. Both are empty for any other error.
func Classify(err error) (attachment.SkipCode, attachment.RejectCode) {
	switch {
	case errors.Is(err, ErrImageTooSmall):
		return attachment.SkipImageTooSmall, ""
	case errors.Is(err, ErrDecodeFailed):
		return "", attachment.RejectDecodeFailed
	case errors.Is(err, ErrTooLargeAfterProcessing):
		return "", attachment.RejectTooLargeAfterProcess
	default:
		return "", ""
	}
}

// Result is a sanitized image.
type Result struct {
	// Bytes is the re-encoded image; it carries no metadata of the original.
	Bytes     []byte
	MediaType attachment.MediaType
	Width     int
	Height    int
	// Animated is true for a GIF with more than one frame (the first frame is used).
	Animated bool
	SHA256   [32]byte
	Version  string
}

// Sanitizer decodes an image, applies the EXIF orientation, shrinks it and encodes it again so
// that no metadata (EXIF, XMP, IPTC, ICC, text chunks, comments) survives.
type Sanitizer struct {
	// MaxLongEdge is the longest allowed side after processing (TT_IMAGE_MAX_LONG_EDGE).
	MaxLongEdge int
	// MaxBase64Len is the largest allowed base64 length of the result.
	MaxBase64Len int

	// decode is replaced in tests; nil means decodeImage.
	decode func(data []byte, f Format) (*image.NRGBA, bool, error)
}

// NewSanitizer returns a Sanitizer with the given long edge limit; a value below 1 selects
// DefaultMaxLongEdge.
func NewSanitizer(maxLongEdge int) Sanitizer {
	if maxLongEdge < 1 {
		maxLongEdge = DefaultMaxLongEdge
	}
	return Sanitizer{MaxLongEdge: maxLongEdge, MaxBase64Len: DefaultMaxBase64Len}
}

// Sanitize implements steps 2 to 8 of docs/spec/03 section 3.2 on the original bytes. It returns
// ErrImageTooSmall, ErrDecodeFailed or ErrTooLargeAfterProcessing for the skip and reject
// outcomes (see Classify). Any panic raised while decoding or processing is recovered and
// reported as ErrDecodeFailed, so a hostile file cannot take the process down. It never logs
// and never includes file content in errors.
func (s Sanitizer) Sanitize(data []byte) (res Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = Result{}, ErrDecodeFailed
		}
	}()
	return s.sanitize(data)
}

func (s Sanitizer) sanitize(data []byte) (Result, error) {
	format, err := Sniff(data)
	if err != nil {
		return Result{}, ErrDecodeFailed
	}
	// Repeat the header checks of intake: the stored file may differ from what was inspected.
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 {
		return Result{}, ErrDecodeFailed
	}
	if cfg.Width < MinProcessedSide || cfg.Height < MinProcessedSide {
		return Result{}, ErrImageTooSmall
	}
	if cfg.Width > MaxSide || cfg.Height > MaxSide || int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return Result{}, ErrDecodeFailed
	}

	orientation := 1
	if format == FormatJPEG {
		orientation = JPEGOrientation(data)
	}

	decode := s.decode
	if decode == nil {
		decode = decodeImage
	}
	img, animated, err := decode(data, format)
	if err != nil || img == nil {
		return Result{}, ErrDecodeFailed
	}

	img = ApplyOrientation(img, orientation)
	img = shrink(img, s.maxLongEdge())

	out, mediaType, err := s.encode(img, format)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Bytes:     out,
		MediaType: mediaType,
		Width:     img.Bounds().Dx(),
		Height:    img.Bounds().Dy(),
		Animated:  animated,
		SHA256:    sha256.Sum256(out),
		Version:   SanitizerVersion,
	}, nil
}

func (s Sanitizer) maxLongEdge() int {
	if s.MaxLongEdge < 1 {
		return DefaultMaxLongEdge
	}
	return s.MaxLongEdge
}

func (s Sanitizer) maxBase64Len() int {
	if s.MaxBase64Len < 1 {
		return DefaultMaxBase64Len
	}
	return s.MaxBase64Len
}

// decodeImage decodes data into an NRGBA image with its origin at (0, 0). For a GIF it takes the
// first frame composed on the logical screen and reports whether there is more than one frame.
func decodeImage(data []byte, f Format) (*image.NRGBA, bool, error) {
	r := bytes.NewReader(data)
	switch f {
	case FormatJPEG:
		img, err := jpeg.Decode(r)
		return toNRGBA(img), false, err
	case FormatPNG:
		img, err := png.Decode(r)
		return toNRGBA(img), false, err
	case FormatWebP:
		img, err := webp.Decode(r)
		return toNRGBA(img), false, err
	case FormatGIF:
		g, err := gif.DecodeAll(r)
		if err != nil {
			return nil, false, err
		}
		if len(g.Image) == 0 {
			return nil, false, errors.New("gif without frames")
		}
		w, h := g.Config.Width, g.Config.Height
		if w < 1 || h < 1 {
			b := g.Image[0].Bounds()
			w, h = b.Max.X, b.Max.Y
		}
		canvas := image.NewNRGBA(image.Rect(0, 0, w, h))
		first := g.Image[0]
		draw.Draw(canvas, first.Bounds(), first, first.Bounds().Min, draw.Src)
		return canvas, len(g.Image) > 1, nil
	default:
		return nil, false, errors.New("unsupported format")
	}
}

// toNRGBA copies any image into a new NRGBA image whose origin is (0, 0); nil stays nil.
func toNRGBA(src image.Image) *image.NRGBA {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}

// shrink scales img down so that its long side is at most maxEdge, keeping the proportions; the
// short side is rounded down (6000x4000 with 1568 gives 1568x1045). A smaller image is unchanged.
func shrink(img *image.NRGBA, maxEdge int) *image.NRGBA {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	long := max(w, h)
	if long <= maxEdge {
		return img
	}
	nw, nh := max(w*maxEdge/long, 1), max(h*maxEdge/long, 1)
	if w >= h {
		nw = maxEdge
	} else {
		nh = maxEdge
	}
	dst := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, img.Bounds(), xdraw.Src, nil)
	return dst
}

// encode implements steps 7 and 8: a source JPEG stays JPEG (q=90, then q=75 when too big); any
// other source becomes PNG, and a PNG that is too big becomes JPEG q=90 with transparency
// flattened onto white. Go encoders write no metadata.
func (s Sanitizer) encode(img *image.NRGBA, f Format) ([]byte, attachment.MediaType, error) {
	limit := s.maxBase64Len()
	if f == FormatJPEG {
		flat := flatten(img)
		for _, q := range []int{jpegQualityMain, jpegQualityFallback} {
			out, err := encodeJPEG(flat, q)
			if err != nil {
				return nil, "", ErrDecodeFailed
			}
			if base64Len(len(out)) <= limit {
				return out, attachment.MediaJPEG, nil
			}
		}
		return nil, "", ErrTooLargeAfterProcessing
	}

	out, err := encodePNG(img)
	if err != nil {
		return nil, "", ErrDecodeFailed
	}
	if base64Len(len(out)) <= limit {
		return out, attachment.MediaPNG, nil
	}
	out, err = encodeJPEG(flatten(img), jpegQualityMain)
	if err != nil {
		return nil, "", ErrDecodeFailed
	}
	if base64Len(len(out)) <= limit {
		return out, attachment.MediaJPEG, nil
	}
	return nil, "", ErrTooLargeAfterProcessing
}

// flatten composes img over a white background and returns an opaque RGBA image.
func flatten(img *image.NRGBA) *image.RGBA {
	dst := image.NewRGBA(img.Bounds())
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), img, img.Bounds().Min, draw.Over)
	return dst
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// encodePNG writes img as PNG; a fully opaque image is written as RGB, which is smaller.
func encodePNG(img *image.NRGBA) ([]byte, error) {
	var src image.Image = img
	if opaque(img) {
		src = flatten(img)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, src); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func opaque(img *image.NRGBA) bool {
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] != 0xFF {
			return false
		}
	}
	return true
}

// base64Len is the length of the standard padded base64 encoding of n bytes.
func base64Len(n int) int { return (n + 2) / 3 * 4 }
