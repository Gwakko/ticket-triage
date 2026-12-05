package imaging_test

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
)

// Covers: EC-48
func FuzzSanitize(f *testing.F) {
	jpegBase := encodeJPEGBytes(f, halvesImage(48, 48), 90)
	pngBase := encodePNGBytes(f, halvesImage(48, 48))
	f.Add(jpegBase)
	f.Add(insertAfterSOI(jpegBase, exifSegment(binary.LittleEndian, 6), commentSegment("c")))
	f.Add(insertAfterSOI(jpegBase, exifSegment(binary.BigEndian, 8)))
	f.Add(pngBase)
	f.Add(encodePNGBytes(f, noiseImage(40, 40, false)))
	f.Add(gifFrames(f, 3))
	f.Add(gifFrames(f, 1))
	f.Add(webpSolid(32, 20, color.NRGBA{R: 1, G: 2, B: 3, A: 255}))
	f.Add(webpSolid(16, 16, color.NRGBA{A: 0}))
	f.Add(jpegBase[:len(jpegBase)/2])
	f.Add(pngBase[:len(pngBase)-12])
	f.Add([]byte{0xFF, 0xD8, 0xFF})
	f.Add([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF, 'E', 'x', 'i', 'f'})
	f.Add([]byte("RIFF\x04\x00\x00\x00WEBP"))
	f.Add([]byte("GIF89a"))
	f.Add([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'})
	f.Add([]byte{})

	s := imaging.NewSanitizer(64) // a small long edge keeps the resize path hot and cheap
	f.Fuzz(func(t *testing.T, data []byte) {
		res, err := s.Sanitize(data) // a panic fails the fuzz run
		if err != nil {
			skip, reject := imaging.Classify(err)
			require.True(t, skip != "" || reject != "", "unclassified error: %v", err)
			return
		}
		require.Equal(t, "s1", res.Version)
		require.LessOrEqual(t, max(res.Width, res.Height), 64)
		require.False(t, bytes.Contains(res.Bytes, []byte("Exif")))
		cfg, format, derr := image.DecodeConfig(bytes.NewReader(res.Bytes))
		require.NoError(t, derr, "the result must be a decodable image")
		require.Contains(t, []string{"jpeg", "png"}, format)
		require.Equal(t, res.Width, cfg.Width)
		require.Equal(t, res.Height, cfg.Height)
	})
}
