package imaging_test

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
)

// pngHeaderOnly builds a structurally valid PNG prefix (signature, IHDR, IEND) that declares
// w x h RGBA8 pixels but carries no pixel data.
func pngHeaderOnly(w, h uint32) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'})
	chunk := func(typ string, data []byte) {
		_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
		body := append([]byte(typ), data...)
		b.Write(body)
		_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(body))
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	chunk("IHDR", ihdr)
	chunk("IEND", nil)
	return b.Bytes()
}

func realPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h))))
	return b.Bytes()
}

func realJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)), nil))
	return b.Bytes()
}

func realGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var b bytes.Buffer
	require.NoError(t, gif.Encode(&b, img, nil))
	return b.Bytes()
}

// webpVP8L builds a minimal lossless WebP header declaring w x h (header only, no pixels).
func webpVP8L(w, h int) []byte {
	payload := make([]byte, 5)
	payload[0] = 0x2F
	bits := uint32(w-1) | uint32(h-1)<<14
	binary.LittleEndian.PutUint32(payload[1:], bits)
	return riff("VP8L", payload)
}

func riff(chunkID string, payload []byte) []byte {
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(4+8+len(payload)))
	b.WriteString("WEBP")
	b.WriteString(chunkID)
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(payload)))
	b.Write(payload)
	return b.Bytes()
}

// webpVP8X builds a RIFF/WEBP file whose first chunk is VP8X with the given flags byte.
func webpVP8X(flags byte, w, h int) []byte {
	p := make([]byte, 10)
	p[0] = flags
	put24 := func(dst []byte, v int) { dst[0], dst[1], dst[2] = byte(v), byte(v>>8), byte(v>>16) }
	put24(p[4:], w-1)
	put24(p[7:], h-1)
	return riff("VP8X", p)
}

// Covers: EC-35
func TestCheckHeader_DecompressionBomb(t *testing.T) {
	data := pngHeaderOnly(20000, 20000)
	require.Less(t, len(data), 1<<20)

	_, err := imaging.CheckHeader(data)
	require.ErrorIs(t, err, imaging.ErrDimensionsExceeded)
}

// Covers: EC-35
func TestCheckHeader_BombAllocatesNoPixelMemory(t *testing.T) {
	data := pngHeaderOnly(20000, 20000)
	// 20000*20000*4 bytes would be 1.6 GB; the whole check must stay far below 1 MiB.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := imaging.CheckHeader(data)
	runtime.ReadMemStats(&after)
	require.ErrorIs(t, err, imaging.ErrDimensionsExceeded)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20))

	allocs := testing.AllocsPerRun(10, func() { _, _ = imaging.CheckHeader(data) })
	require.Less(t, allocs, float64(100))
}

func TestCheckHeader_DimensionLimits(t *testing.T) {
	tests := []struct {
		name    string
		w, h    uint32
		wantErr error
	}{
		{"max side accepted", 12000, 3333, nil}, // 39 996 000 pixels
		{"side over 12000", 12001, 1, imaging.ErrDimensionsExceeded},
		{"height over 12000", 1, 12001, imaging.ErrDimensionsExceeded},
		{"product over 40M", 12000, 3334, imaging.ErrDimensionsExceeded}, // 40 008 000
		{"product exactly 40M", 8000, 5000, nil},
		{"one pixel", 1, 1, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := imaging.CheckHeader(pngHeaderOnly(tt.w, tt.h))
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, int(tt.w), info.Width)
			require.Equal(t, int(tt.h), info.Height)
		})
	}
}

func TestCheckHeader_ZeroSideRejected(t *testing.T) {
	_, err := imaging.CheckHeader(pngHeaderOnly(0, 10))
	require.Error(t, err) // either unreadable header or exceeded dimensions; never accepted
	require.True(t, err == imaging.ErrInvalidImage || err == imaging.ErrDimensionsExceeded)
}

func TestCheckHeader_SupportedFormats(t *testing.T) {
	tests := []struct {
		name   string
		data   []byte
		format imaging.Format
		media  string
	}{
		{"png", realPNG(t, 7, 5), imaging.FormatPNG, "image/png"},
		{"jpeg", realJPEG(t, 9, 6), imaging.FormatJPEG, "image/jpeg"},
		{"gif", realGIF(t, 4, 3), imaging.FormatGIF, "image/gif"},
		{"webp lossless", webpVP8L(11, 8), imaging.FormatWebP, "image/webp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := imaging.CheckHeader(tt.data)
			require.NoError(t, err)
			require.Equal(t, tt.format, info.Format)
			require.Equal(t, tt.media, info.Format.MediaType())
		})
	}
	info, _ := imaging.CheckHeader(realJPEG(t, 9, 6))
	require.Equal(t, 9, info.Width)
	require.Equal(t, 6, info.Height)
}

func TestCheckHeader_UnreadableHeader(t *testing.T) {
	good := realPNG(t, 7, 5)
	tests := map[string][]byte{
		"png signature only":  good[:8],
		"png truncated IHDR":  good[:14],
		"jpeg signature only": {0xFF, 0xD8, 0xFF},
		"gif signature only":  []byte("GIF89a"),
		"webp riff only":      []byte("RIFF\x04\x00\x00\x00WEBP"),
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := imaging.CheckHeader(data)
			require.ErrorIs(t, err, imaging.ErrInvalidImage)
		})
	}
}

// Covers: EC-37
func TestCheckHeader_UnsupportedFormats(t *testing.T) {
	tests := map[string][]byte{
		"heic":  append([]byte{0, 0, 0, 0x18}, []byte("ftypheic")...),
		"bmp":   []byte("BM\x36\x00\x00\x00\x00\x00\x00\x00\x36\x00\x00\x00"),
		"pdf":   []byte("%PDF-1.7\n"),
		"svg":   []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"/>"),
		"tiff":  {'I', 'I', 0x2A, 0x00, 8, 0, 0, 0},
		"empty": nil,
		"short": {0xFF, 0xD8},
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := imaging.CheckHeader(data)
			require.ErrorIs(t, err, imaging.ErrUnsupportedMediaType)
		})
	}
}

// Covers: EC-41
func TestCheckHeader_AnimatedWebPRejected(t *testing.T) {
	_, err := imaging.CheckHeader(webpVP8X(0x02, 16, 16))
	require.ErrorIs(t, err, imaging.ErrUnsupportedMediaType)

	// Animation flag together with other flags (alpha 0x10, ICC 0x20).
	_, err = imaging.CheckHeader(webpVP8X(0x02|0x10|0x20, 16, 16))
	require.ErrorIs(t, err, imaging.ErrUnsupportedMediaType)
}
