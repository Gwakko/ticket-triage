package imaging_test

import (
	"bytes"
	"image"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
)

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))))
	return b.Bytes()
}

// Covers: EC-38
func TestInspector_AcceptsAndReportsDetectedType(t *testing.T) {
	var b bytes.Buffer
	require.NoError(t, jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, 20, 10)), nil))

	info, err := imaging.Inspector{}.Inspect(b.Bytes())
	require.NoError(t, err)
	require.Equal(t, attachment.MediaJPEG, info.MediaType)
	require.Equal(t, 20, info.Width)
	require.Equal(t, 10, info.Height)
}

// Covers: EC-35, EC-37, EC-41
func TestInspector_MapsErrorsToAPICodes(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want apperr.Code
	}{
		{"not an image", []byte("%PDF-1.7 not an image"), apperr.UnsupportedMediaType},
		{"truncated png header", pngBytes(t, 5, 5)[:20], apperr.InvalidImage},
		{"side over 12000", pngBytes(t, 12001, 1), apperr.ImageDimensionsExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := imaging.Inspector{}.Inspect(tt.data)
			require.Error(t, err)
			require.True(t, apperr.Is(err, tt.want), "got %v", err)
		})
	}
}
