package imaging_test

import (
	"encoding/binary"
	"image"
	"image/color"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
)

func TestJPEGOrientation_AllValuesBothByteOrders(t *testing.T) {
	base := encodeJPEGBytes(t, halvesImage(32, 32), 90)
	for name, order := range map[string]binary.ByteOrder{"little": binary.LittleEndian, "big": binary.BigEndian} {
		for v := uint16(1); v <= 8; v++ {
			src := insertAfterSOI(base, exifSegment(order, v))
			require.Equal(t, int(v), imaging.JPEGOrientation(src), "%s endian, value %d", name, v)
		}
	}
}

func TestJPEGOrientation_AfterOtherSegments(t *testing.T) {
	base := encodeJPEGBytes(t, halvesImage(32, 32), 90)
	src := insertAfterSOI(base, commentSegment("hello"), exifSegment(binary.BigEndian, 3))
	require.Equal(t, 3, imaging.JPEGOrientation(src))
}

func TestJPEGOrientation_DefaultsToOne(t *testing.T) {
	base := encodeJPEGBytes(t, halvesImage(32, 32), 90)
	exif := exifSegment(binary.LittleEndian, 6)

	cases := map[string][]byte{
		"no exif":             base,
		"no orientation tag":  insertAfterSOI(base, exifSegment(binary.LittleEndian, 0)),
		"empty":               nil,
		"not a jpeg":          []byte("GIF89a......"),
		"value zero":          insertAfterSOI(base, exifSegment(binary.LittleEndian, 9)),
		"segment cut short":   insertAfterSOI(base[:2], exif[:len(exif)-30]),
		"length beyond data":  append(append([]byte{0xFF, 0xD8}, 0xFF, 0xE1, 0xFF, 0xFF), "Exif\x00\x00II"...),
		"bad tiff magic":      append(append([]byte{0xFF, 0xD8}, 0xFF, 0xE1, 0x00, 0x10), "Exif\x00\x00II\x2b\x00\x08\x00\x00\x00"...),
		"ifd offset past end": append(append([]byte{0xFF, 0xD8}, 0xFF, 0xE1, 0x00, 0x10), "Exif\x00\x00II\x2a\x00\xff\xff\x00\x00"...),
		"unknown byte order":  append(append([]byte{0xFF, 0xD8}, 0xFF, 0xE1, 0x00, 0x10), "Exif\x00\x00XX\x2a\x00\x08\x00\x00\x00"...),
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			require.NotPanics(t, func() { require.Equal(t, 1, imaging.JPEGOrientation(src)) })
		})
	}
	// Sanity check of the broken-copy helper: the intact segment does report 6.
	require.Equal(t, 6, imaging.JPEGOrientation(insertAfterSOI(base, exif)))
}

func TestJPEGOrientation_EveryTruncationIsSafe(t *testing.T) {
	src := insertAfterSOI(encodeJPEGBytes(t, halvesImage(32, 32), 90), exifSegment(binary.LittleEndian, 6))
	for n := range len(src) {
		require.NotPanics(t, func() { imaging.JPEGOrientation(src[:n]) }, "prefix %d", n)
	}
}

func TestApplyOrientation(t *testing.T) {
	// 3x2 source:  A B C / D E F
	px := map[string]color.NRGBA{
		"A": {R: 1, A: 255}, "B": {R: 2, A: 255}, "C": {R: 3, A: 255},
		"D": {R: 4, A: 255}, "E": {R: 5, A: 255}, "F": {R: 6, A: 255},
	}
	src := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	for i, name := range []string{"ABC", "DEF"} {
		for x, ch := range name {
			src.SetNRGBA(x, i, px[string(ch)])
		}
	}
	want := map[int][]string{
		1: {"ABC", "DEF"},
		2: {"CBA", "FED"},
		3: {"FED", "CBA"},
		4: {"DEF", "ABC"},
		5: {"AD", "BE", "CF"},
		6: {"DA", "EB", "FC"},
		7: {"FC", "EB", "DA"},
		8: {"CF", "BE", "AD"},
	}
	for o, rows := range want {
		got := imaging.ApplyOrientation(src, o)
		require.Equal(t, len(rows[0]), got.Bounds().Dx(), "orientation %d width", o)
		require.Equal(t, len(rows), got.Bounds().Dy(), "orientation %d height", o)
		for y, row := range rows {
			for x, ch := range row {
				require.Equal(t, px[string(ch)], got.NRGBAAt(x, y), "orientation %d at (%d,%d)", o, x, y)
			}
		}
	}
	// The source is never modified.
	require.Equal(t, px["A"], src.NRGBAAt(0, 0))
	require.Same(t, src, imaging.ApplyOrientation(src, 0), "invalid value means no transformation")
	require.Same(t, src, imaging.ApplyOrientation(src, 9))
}
