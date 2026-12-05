package imaging_test

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	red  = color.NRGBA{R: 220, G: 20, B: 20, A: 255}
	blue = color.NRGBA{R: 20, G: 20, B: 220, A: 255}
)

// halvesImage is w x h, red on the left half and blue on the right half.
func halvesImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, image.Rect(0, 0, w/2, h), image.NewUniform(red), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(w/2, 0, w, h), image.NewUniform(blue), image.Point{}, draw.Src)
	return img
}

func encodeJPEGBytes(t testing.TB, img image.Image, quality int) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, jpeg.Encode(&b, img, &jpeg.Options{Quality: quality}))
	return b.Bytes()
}

func encodePNGBytes(t testing.TB, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, img))
	return b.Bytes()
}

// noiseImage is an opaque or translucent image of random pixels from a fixed seed.
func noiseImage(w, h int, opaque bool) *image.NRGBA {
	rng := rand.New(rand.NewPCG(1, 2))
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		v := rng.Uint32()
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
		if opaque {
			img.Pix[i+3] = 0xFF
		}
	}
	return img
}

// exifSegment builds an APP1 segment (marker and length included) with a TIFF structure holding
// IFD0 with an ImageDescription text containing GPS words, the Orientation tag (when orientation
// is not 0) and a GPS IFD pointer, plus a GPS IFD with latitude data.
func exifSegment(order binary.ByteOrder, orientation uint16) []byte {
	var t bytes.Buffer
	put16 := func(v uint16) { _ = binary.Write(&t, order, v) }
	put32 := func(v uint32) { _ = binary.Write(&t, order, v) }
	if order == binary.LittleEndian {
		t.WriteString("II")
	} else {
		t.WriteString("MM")
	}
	put16(42)
	put32(8)

	desc := []byte("GPSLatitude 50.4501 N GPSLongitude 30.5234 E\x00")
	entries := 2
	if orientation != 0 {
		entries = 3
	}
	ifd0Size := 2 + entries*12 + 4
	descOff := uint32(8 + ifd0Size)
	gpsOff := descOff + uint32(len(desc))

	put16(uint16(entries))
	// ImageDescription (0x010E), ASCII.
	put16(0x010E)
	put16(2)
	put32(uint32(len(desc)))
	put32(descOff)
	if orientation != 0 {
		put16(0x0112)
		put16(3)
		put32(1)
		put16(orientation)
		put16(0)
	}
	// GPS IFD pointer (0x8825), LONG.
	put16(0x8825)
	put16(4)
	put32(1)
	put32(gpsOff)
	put32(0) // next IFD
	t.Write(desc)
	// GPS IFD: GPSLatitudeRef (0x0001) "N".
	put16(1)
	put16(0x0001)
	put16(2)
	put32(2)
	t.Write([]byte{'N', 0, 0, 0})
	put32(0)

	body := append([]byte("Exif\x00\x00"), t.Bytes()...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(body)+2))
	return append(seg, body...)
}

// insertAfterSOI inserts raw segments right after the SOI marker of a JPEG file.
func insertAfterSOI(jpegData []byte, segments ...[]byte) []byte {
	out := append([]byte{}, jpegData[:2]...)
	for _, s := range segments {
		out = append(out, s...)
	}
	return append(out, jpegData[2:]...)
}

// commentSegment builds a COM segment.
func commentSegment(text string) []byte {
	seg := []byte{0xFF, 0xFE, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(text)+2))
	return append(seg, text...)
}

// pngChunks splits a PNG file into (type, data) pairs.
func pngChunks(t *testing.T, data []byte) (types []string, bodies [][]byte) {
	t.Helper()
	require.True(t, bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}))
	pos := 8
	for pos < len(data) {
		require.LessOrEqual(t, pos+12, len(data))
		n := int(binary.BigEndian.Uint32(data[pos:]))
		require.LessOrEqual(t, pos+12+n, len(data))
		types = append(types, string(data[pos+4:pos+8]))
		bodies = append(bodies, data[pos+8:pos+8+n])
		pos += 12 + n
	}
	return types, bodies
}

// pngInsertBeforeIDAT adds ancillary chunks before the first IDAT chunk.
func pngInsertBeforeIDAT(t *testing.T, data []byte, chunks map[string][]byte, order []string) []byte {
	t.Helper()
	idat := bytes.Index(data, []byte("IDAT")) - 4
	require.Positive(t, idat)
	var extra bytes.Buffer
	for _, typ := range order {
		body := chunks[typ]
		_ = binary.Write(&extra, binary.BigEndian, uint32(len(body)))
		c := append([]byte(typ), body...)
		extra.Write(c)
		_ = binary.Write(&extra, binary.BigEndian, crc32.ChecksumIEEE(c))
	}
	out := append([]byte{}, data[:idat]...)
	out = append(out, extra.Bytes()...)
	return append(out, data[idat:]...)
}

// gifFrames builds a GIF with the given number of 20x20 frames, frame i filled with palette entry i.
func gifFrames(t testing.TB, n int) []byte {
	t.Helper()
	pal := color.Palette{color.NRGBA{255, 0, 0, 255}, color.NRGBA{0, 255, 0, 255}, color.NRGBA{0, 0, 255, 255}}
	g := &gif.GIF{}
	for i := range n {
		f := image.NewPaletted(image.Rect(0, 0, 20, 20), pal)
		draw.Draw(f, f.Bounds(), image.NewUniform(pal[i%len(pal)]), image.Point{}, draw.Src)
		g.Image = append(g.Image, f)
		g.Delay = append(g.Delay, 10)
	}
	var b bytes.Buffer
	require.NoError(t, gif.EncodeAll(&b, g))
	return b.Bytes()
}

// bitWriter writes bits least significant first, as the WebP lossless bitstream expects.
type bitWriter struct {
	buf  []byte
	nbit int
}

func (w *bitWriter) write(v uint32, n int) {
	for i := range n {
		if w.nbit%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if v>>uint(i)&1 == 1 {
			w.buf[len(w.buf)-1] |= 1 << uint(w.nbit%8)
		}
		w.nbit++
	}
}

// webpSolid builds a valid lossless WebP (VP8L) of one color: no transforms, no color cache,
// and five single-symbol prefix codes, so no pixel data bits are needed.
func webpSolid(w, h int, c color.NRGBA) []byte {
	bw := &bitWriter{}
	bw.write(0x2F, 8)
	bw.write(uint32(w-1), 14)
	bw.write(uint32(h-1), 14)
	bw.write(1, 1) // alpha is used
	bw.write(0, 3) // version
	bw.write(0, 1) // no transform
	bw.write(0, 1) // no color cache
	bw.write(0, 1) // no meta prefix image
	for _, sym := range []byte{c.G, c.R, c.B, c.A, 0} {
		bw.write(1, 1) // simple code
		bw.write(0, 1) // one symbol
		bw.write(1, 1) // symbol uses 8 bits
		bw.write(uint32(sym), 8)
	}
	payload := bw.buf
	if len(payload)%2 == 1 {
		payload = append(payload, 0)
	}
	return riffChunk("VP8L", bw.buf, payload)
}

// riffChunk wraps a chunk into a RIFF/WEBP container; padded is the payload with the pad byte.
func riffChunk(id string, raw, padded []byte) []byte {
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(4+8+len(padded)))
	b.WriteString("WEBP")
	b.WriteString(id)
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(raw)))
	b.Write(padded)
	return b.Bytes()
}
