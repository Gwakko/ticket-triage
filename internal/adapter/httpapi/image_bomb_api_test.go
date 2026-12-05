//go:build integration

package httpapi_test

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"net/http"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// bombPNG builds a PNG prefix (signature, IHDR, IEND) that declares w x h RGBA8 pixels but carries
// no pixel data: a decompression bomb that is a few dozen bytes long.
func bombPNG(w, h uint32) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'})
	chunk := func(typ string, data []byte) {
		body := append([]byte(typ), data...)
		_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.Write(body)
		_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(body))
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 6 // bit depth 8, colour type RGBA
	chunk("IHDR", ihdr)
	chunk("IEND", nil)
	return b.Bytes()
}

// Covers: EC-35
func TestSubmitAPI_DecompressionBombIsRejectedWithoutDecodingIt(t *testing.T) {
	e := newEnv(t)
	bomb := bombPNG(20000, 20000)
	require.Less(t, len(bomb), 1<<20, "the file is far below the size limit")

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	rec := e.submit(t, intakeToken, idemKey, ticketPart(validTicket("x")), filePart("bomb.png", "image/png", bomb))
	runtime.ReadMemStats(&after)

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	p := decodeFields(t, rec)
	require.Equal(t, "image_dimensions_exceeded", p.Code)
	require.Equal(t, "attachments[0]", p.Fields[0].Field)
	// Decoding 20000 x 20000 RGBA pixels would allocate 1.6 GB; the whole request stays far below that.
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<20), "no pixel buffer was allocated")
	require.Zero(t, e.count(t, `SELECT count(*) FROM tickets`), "no ticket was created")
	require.Zero(t, e.count(t, `SELECT count(*) FROM attachments`))
}
