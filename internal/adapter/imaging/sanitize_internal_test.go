package imaging

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"testing"

	"github.com/stretchr/testify/require"
)

// Covers: EC-48
func TestSanitize_DecoderPanicBecomesDecodeFailed(t *testing.T) {
	src := pngFixture(t)
	for name, decode := range map[string]func([]byte, Format) (*image.NRGBA, bool, error){
		"string panic": func([]byte, Format) (*image.NRGBA, bool, error) { panic("decoder blew up") },
		"runtime panic": func([]byte, Format) (*image.NRGBA, bool, error) {
			var s []int
			_ = s[3]
			return nil, false, nil
		},
		"decoder error": func([]byte, Format) (*image.NRGBA, bool, error) { return nil, false, errors.New("bad") },
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSanitizer(1568)
			s.decode = decode
			var err error
			require.NotPanics(t, func() { _, err = s.Sanitize(src) })
			require.ErrorIs(t, err, ErrDecodeFailed)
			require.NotContains(t, err.Error(), "blew up", "the panic value must not leak into the error")
		})
	}
}

func pngFixture(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 32, 32))))
	return b.Bytes()
}
