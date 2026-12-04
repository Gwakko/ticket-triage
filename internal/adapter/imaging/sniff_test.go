package imaging_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
)

func TestSniff_Signatures(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want imaging.Format
	}{
		{"jpeg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0}, imaging.FormatJPEG},
		{"png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0}, imaging.FormatPNG},
		{"gif87a", []byte("GIF87a\x01\x00"), imaging.FormatGIF},
		{"gif89a", []byte("GIF89a\x01\x00"), imaging.FormatGIF},
		{"webp", webpVP8L(2, 2), imaging.FormatWebP},
		{"webp VP8X static", webpVP8X(0x10, 2, 2), imaging.FormatWebP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := imaging.Sniff(tt.data)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestSniff_NearMissesRejected(t *testing.T) {
	tests := map[string][]byte{
		"jpeg two bytes":       {0xFF, 0xD8, 0x00},
		"png truncated sig":    {0x89, 'P', 'N', 'G', '\r', '\n', 0x1A},
		"gif wrong version":    []byte("GIF88a"),
		"riff but wave":        []byte("RIFF\x04\x00\x00\x00WAVEfmt "),
		"riff shorter than 12": []byte("RIFF\x04\x00\x00\x00WEB"),
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := imaging.Sniff(data)
			require.ErrorIs(t, err, imaging.ErrUnsupportedMediaType)
		})
	}
}

// Covers: EC-38
func TestSniff_IgnoresDeclaredType(t *testing.T) {
	// Sniff has no declared-type input: JPEG bytes are image/jpeg whatever the part claimed (image/png).
	got, err := imaging.Sniff([]byte{0xFF, 0xD8, 0xFF, 0xE0})
	require.NoError(t, err)
	require.Equal(t, "image/jpeg", got.MediaType())
}

// Covers: EC-41
func TestSniff_AnimatedWebP(t *testing.T) {
	_, err := imaging.Sniff(webpVP8X(0x02, 4, 4))
	require.ErrorIs(t, err, imaging.ErrUnsupportedMediaType)
}
