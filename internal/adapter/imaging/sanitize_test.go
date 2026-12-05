package imaging_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // decoders for the result check
	"image/jpeg"
	_ "image/png"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
)

func decodeResult(t *testing.T, data []byte) (image.Image, string) {
	t.Helper()
	img, format, err := image.Decode(bytes.NewReader(data))
	require.NoError(t, err)
	return img, format
}

// near reports whether the pixel is within tol of want on every channel.
func near(c color.Color, want color.NRGBA, tol int) bool {
	r, g, b, _ := c.RGBA()
	d := func(a uint32, w uint8) int {
		v := int(a>>8) - int(w)
		if v < 0 {
			v = -v
		}
		return v
	}
	return d(r, want.R) <= tol && d(g, want.G) <= tol && d(b, want.B) <= tol
}

// Covers: EC-42
func TestSanitize_EXIFWithGPSAndOrientation6(t *testing.T) {
	// 64x32, red left and blue right; Orientation 6 means "rotate 90 degrees clockwise to display".
	src := insertAfterSOI(encodeJPEGBytes(t, halvesImage(64, 32), 95),
		exifSegment(binary.LittleEndian, 6), commentSegment("secret comment GPS"))
	require.Contains(t, string(src), "Exif")
	require.Contains(t, string(src), "GPSLatitude")
	require.Equal(t, 6, imaging.JPEGOrientation(src))

	res, err := imaging.NewSanitizer(1568).Sanitize(src)
	require.NoError(t, err)

	// No APP1 marker and no metadata strings anywhere in the result.
	require.False(t, bytes.Contains(res.Bytes, []byte{0xFF, 0xE1}), "APP1 marker FFE1 present")
	require.NotContains(t, string(res.Bytes), "Exif")
	require.NotContains(t, string(res.Bytes), "GPS")
	require.NotContains(t, string(res.Bytes), "secret")

	// Rotated by 90 degrees: width and height swapped, left half (red) is now on top.
	require.Equal(t, attachment.MediaJPEG, res.MediaType)
	require.Equal(t, 32, res.Width)
	require.Equal(t, 64, res.Height)
	img, format := decodeResult(t, res.Bytes)
	require.Equal(t, "jpeg", format)
	require.Equal(t, image.Rect(0, 0, 32, 64), img.Bounds())
	require.True(t, near(img.At(16, 8), red, 40), "top must be red")
	require.True(t, near(img.At(16, 56), blue, 40), "bottom must be blue")

	// The orientation is applied once: re-sanitizing the result does not rotate it again.
	again, err := imaging.NewSanitizer(1568).Sanitize(res.Bytes)
	require.NoError(t, err)
	require.Equal(t, 32, again.Width)
	require.Equal(t, 64, again.Height)
}

// Covers: EC-36
func TestSanitize_LargeImageIsShrunkKeepingProportions(t *testing.T) {
	big := image.NewRGBA(image.Rect(0, 0, 6000, 4000))
	draw.Draw(big, big.Bounds(), image.NewUniform(color.RGBA{R: 30, G: 120, B: 200, A: 255}), image.Point{}, draw.Src)
	src := encodeJPEGBytes(t, big, 80)

	res, err := imaging.NewSanitizer(1568).Sanitize(src)
	require.NoError(t, err)
	require.Equal(t, 1568, res.Width)
	require.Equal(t, 1045, res.Height) // 4000*1568/6000 = 1045.33, rounded down
	img, _ := decodeResult(t, res.Bytes)
	require.Equal(t, image.Rect(0, 0, 1568, 1045), img.Bounds())
	require.True(t, near(img.At(700, 500), color.NRGBA{R: 30, G: 120, B: 200, A: 255}, 12))
}

func TestSanitize_PortraitAndConfiguredLongEdge(t *testing.T) {
	src := encodePNGBytes(t, halvesImage(300, 900))
	res, err := imaging.NewSanitizer(600).Sanitize(src)
	require.NoError(t, err)
	require.Equal(t, 200, res.Width)
	require.Equal(t, 600, res.Height)

	small, err := imaging.NewSanitizer(600).Sanitize(encodePNGBytes(t, halvesImage(100, 50)))
	require.NoError(t, err)
	require.Equal(t, 100, small.Width, "an image within the limit is not scaled")
	require.Equal(t, 50, small.Height)
}

// Covers: EC-33
func TestSanitize_TrackingPixelIsSkipped(t *testing.T) {
	for name, src := range map[string][]byte{
		"gif 1x1":     realGIF(t, 1, 1),
		"png 15x400":  encodePNGBytes(t, halvesImage(15, 400)),
		"jpeg 400x15": encodeJPEGBytes(t, halvesImage(400, 15), 90),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := imaging.NewSanitizer(1568).Sanitize(src)
			require.ErrorIs(t, err, imaging.ErrImageTooSmall)
			skip, reject := imaging.Classify(err)
			require.Equal(t, attachment.SkipImageTooSmall, skip)
			require.Empty(t, reject)
		})
	}

	res, err := imaging.NewSanitizer(1568).Sanitize(encodePNGBytes(t, halvesImage(16, 16)))
	require.NoError(t, err, "16 px on both sides is processed")
	require.Equal(t, 16, res.Width)
}

// Covers: EC-40
func TestSanitize_AnimatedGIFUsesFirstFrame(t *testing.T) {
	res, err := imaging.NewSanitizer(1568).Sanitize(gifFrames(t, 3))
	require.NoError(t, err)
	require.True(t, res.Animated)
	require.Equal(t, attachment.MediaPNG, res.MediaType)
	img, format := decodeResult(t, res.Bytes)
	require.Equal(t, "png", format)
	require.True(t, near(img.At(10, 10), color.NRGBA{R: 255}, 2), "first frame is red")

	single, err := imaging.NewSanitizer(1568).Sanitize(gifFrames(t, 1))
	require.NoError(t, err)
	require.False(t, single.Animated)
}

// Covers: EC-43
func TestSanitize_PNGMetadataChunksAreDropped(t *testing.T) {
	plain := encodePNGBytes(t, halvesImage(40, 40))
	src := pngInsertBeforeIDAT(t, plain, map[string][]byte{
		"tEXt": []byte("Comment\x00secret-note"),
		"iTXt": []byte("XML:com.adobe.xmp\x00\x00\x00\x00\x00<x:xmpmeta>secret-xmp</x:xmpmeta>"),
		"eXIf": []byte("MM\x00\x2a\x00\x00\x00\x08\x00\x00GPSsecret"),
		"iCCP": []byte("profile\x00\x00xx"),
	}, []string{"tEXt", "iTXt", "eXIf", "iCCP"})
	inTypes, _ := pngChunks(t, src)
	require.Subset(t, inTypes, []string{"tEXt", "iTXt", "eXIf"})

	res, err := imaging.NewSanitizer(1568).Sanitize(src)
	require.NoError(t, err)
	outTypes, _ := pngChunks(t, res.Bytes)
	for _, typ := range outTypes {
		require.Contains(t, []string{"IHDR", "IDAT", "IEND"}, typ, "only critical chunks may remain")
	}
	for _, s := range []string{"secret", "tEXt", "iTXt", "eXIf", "iCCP", "GPS"} {
		require.NotContains(t, string(res.Bytes), s)
	}
}

func TestSanitize_WebPBecomesPNG(t *testing.T) {
	c := color.NRGBA{R: 10, G: 200, B: 90, A: 255}
	res, err := imaging.NewSanitizer(1568).Sanitize(webpSolid(48, 32, c))
	require.NoError(t, err)
	require.Equal(t, attachment.MediaPNG, res.MediaType)
	require.Equal(t, 48, res.Width)
	require.Equal(t, 32, res.Height)
	img, _ := decodeResult(t, res.Bytes)
	require.True(t, near(img.At(5, 5), c, 1))
}

func TestSanitize_ResultFields(t *testing.T) {
	src := encodePNGBytes(t, halvesImage(64, 64))
	res, err := imaging.NewSanitizer(1568).Sanitize(src)
	require.NoError(t, err)
	require.Equal(t, "s1", res.Version)
	require.Equal(t, "s1", imaging.SanitizerVersion)
	require.Equal(t, sha256.Sum256(res.Bytes), res.SHA256)
	require.False(t, res.Animated)

	again, err := imaging.NewSanitizer(1568).Sanitize(src)
	require.NoError(t, err)
	require.Equal(t, res.SHA256, again.SHA256, "the same input gives the same result")
}

// Covers: EC-47
func TestSanitize_LargeResultFallsBackToJPEG(t *testing.T) {
	src := encodePNGBytes(t, noiseImage(1568, 1568, false))
	// The setup of the scenario: the PNG form of the result is over the 5 000 000 limit.
	require.Greater(t, len(base64.StdEncoding.EncodeToString(src)), imaging.DefaultMaxBase64Len)

	res, err := imaging.NewSanitizer(1568).Sanitize(src)
	require.NoError(t, err)
	require.Equal(t, attachment.MediaJPEG, res.MediaType)
	require.LessOrEqual(t, len(base64.StdEncoding.EncodeToString(res.Bytes)), imaging.DefaultMaxBase64Len)
	_, format := decodeResult(t, res.Bytes)
	require.Equal(t, "jpeg", format)
	require.Equal(t, 1568, res.Width)
}

// Covers: EC-47
func TestSanitize_StillTooLargeIsRejected(t *testing.T) {
	// Second branch of EC-47 with the reduced limit of the adapter config.
	s := imaging.NewSanitizer(1568)
	s.MaxBase64Len = 20_000
	_, err := s.Sanitize(encodePNGBytes(t, noiseImage(400, 400, true)))
	require.ErrorIs(t, err, imaging.ErrTooLargeAfterProcessing)
	skip, reject := imaging.Classify(err)
	require.Empty(t, skip)
	require.Equal(t, attachment.RejectTooLargeAfterProcess, reject)

	_, err = s.Sanitize(encodeJPEGBytes(t, noiseImage(400, 400, true), 90))
	require.ErrorIs(t, err, imaging.ErrTooLargeAfterProcessing, "JPEG source: q=90 and q=75 both too big")
}

func TestSanitize_JPEGRetriesWithLowerQuality(t *testing.T) {
	noise := noiseImage(400, 400, true)
	src := encodeJPEGBytes(t, noise, 95)
	q90 := len(encodeJPEGBytes(t, noise, 90))
	q75 := len(encodeJPEGBytes(t, noise, 75))
	require.Greater(t, q90, q75)

	s := imaging.NewSanitizer(1568)
	s.MaxBase64Len = (q90+q75)/2/3*4 + 4 // fits q=75, does not fit q=90
	res, err := s.Sanitize(src)
	require.NoError(t, err)
	require.Equal(t, attachment.MediaJPEG, res.MediaType)
	require.LessOrEqual(t, len(base64.StdEncoding.EncodeToString(res.Bytes)), s.MaxBase64Len)
	_, err = jpeg.Decode(bytes.NewReader(res.Bytes))
	require.NoError(t, err)
}

func TestSanitize_TransparentPNGTooLargeIsFlattenedOnWhite(t *testing.T) {
	// Fully transparent but noisy pixels: PNG stays big, the flattened JPEG is tiny.
	img := noiseImage(300, 300, true)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 0
	}
	src := encodePNGBytes(t, img)
	s := imaging.NewSanitizer(1568)
	s.MaxBase64Len = 40_000
	require.Greater(t, len(src)/3*4, s.MaxBase64Len)

	res, err := s.Sanitize(src)
	require.NoError(t, err)
	require.Equal(t, attachment.MediaJPEG, res.MediaType)
	out, _ := decodeResult(t, res.Bytes)
	require.True(t, near(out.At(150, 150), color.NRGBA{R: 255, G: 255, B: 255, A: 255}, 6))
}

func TestSanitize_TransparencyKeptInPNG(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	img.SetNRGBA(5, 5, color.NRGBA{R: 255, A: 128})
	res, err := imaging.NewSanitizer(1568).Sanitize(encodePNGBytes(t, img))
	require.NoError(t, err)
	out, _ := decodeResult(t, res.Bytes)
	_, _, _, a := out.At(5, 5).RGBA()
	require.InDelta(t, 128, a>>8, 2)
	_, _, _, a = out.At(0, 0).RGBA()
	require.Zero(t, a)
}

func TestSanitize_InputErrors(t *testing.T) {
	good := encodePNGBytes(t, halvesImage(64, 64))
	cases := map[string][]byte{
		"empty":            nil,
		"not an image":     []byte("hello world, this is not an image at all"),
		"truncated png":    good[:len(good)/2],
		"truncated header": good[:20],
		"bomb header":      pngHeaderOnly(20000, 20000),
		"animated webp":    webpVP8X(0x02, 64, 64),
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := imaging.NewSanitizer(1568).Sanitize(src)
			require.ErrorIs(t, err, imaging.ErrDecodeFailed)
		})
	}
}

// Covers: EC-48
func TestSanitize_HostileFilesAreRejectedNotFatal(t *testing.T) {
	jpegBase := encodeJPEGBytes(t, halvesImage(64, 64), 90)
	pngBase := encodePNGBytes(t, halvesImage(64, 64))
	gifBase := gifFrames(t, 2)
	webpBase := webpSolid(32, 32, red)

	corrupt := func(src []byte, from int) []byte {
		out := append([]byte{}, src...)
		for i := from; i < len(out); i++ {
			out[i] ^= 0xA5
		}
		return out
	}
	// A JPEG whose header is valid but whose scan data is cut and then garbage.
	cutJPEG := append(append([]byte{}, jpegBase[:len(jpegBase)/2]...), bytes.Repeat([]byte{0xFF, 0x00, 0xD9}, 20)...)

	seeds := map[string][]byte{
		"jpeg corrupt body":  corrupt(jpegBase, len(jpegBase)/2),
		"jpeg cut":           cutJPEG,
		"png corrupt idat":   corrupt(pngBase, len(pngBase)/2),
		"png wrong crc":      corrupt(pngBase, len(pngBase)-8),
		"gif corrupt body":   corrupt(gifBase, len(gifBase)/2),
		"gif truncated":      gifBase[:len(gifBase)-30],
		"webp corrupt":       corrupt(webpBase, 20),
		"webp truncated":     webpBase[:len(webpBase)-4],
		"jpeg sig only":      {0xFF, 0xD8, 0xFF},
		"jpeg huge segment":  {0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF, 'E', 'x', 'i', 'f'},
		"riff header only":   []byte("RIFF\x04\x00\x00\x00WEBP"),
		"gif header only":    []byte("GIF89a"),
		"png signature only": {0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'},
	}
	for name, src := range seeds {
		t.Run(name, func(t *testing.T) {
			require.NotPanics(t, func() {
				_, err := imaging.NewSanitizer(1568).Sanitize(src)
				require.Error(t, err)
				require.ErrorIs(t, err, imaging.ErrDecodeFailed)
				skip, reject := imaging.Classify(err)
				require.Empty(t, skip)
				require.Equal(t, attachment.RejectDecodeFailed, reject)
			})
		})
	}
}
