package imaging_test

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func TestService_MapsTheSanitizerOutcomesToThePort(t *testing.T) {
	svc := imaging.NewService(0)
	var ok bytes.Buffer
	require.NoError(t, png.Encode(&ok, image.NewNRGBA(image.Rect(0, 0, 32, 24))))
	var tiny bytes.Buffer
	require.NoError(t, png.Encode(&tiny, image.NewNRGBA(image.Rect(0, 0, 4, 4))))

	res, err := svc.Sanitize(ok.Bytes())
	require.NoError(t, err)
	require.Equal(t, attachment.MediaPNG, res.MediaType)
	require.Equal(t, [2]int{32, 24}, [2]int{res.Width, res.Height})
	require.Equal(t, imaging.SanitizerVersion, res.Version)
	require.NotEmpty(t, res.Bytes)

	_, err = svc.Sanitize(tiny.Bytes())
	var se *port.SanitizeError
	require.True(t, errors.As(err, &se))
	require.Equal(t, attachment.SkipImageTooSmall, se.Skip)
	require.Empty(t, se.Reject)

	_, err = svc.Sanitize([]byte("not an image at all, only text"))
	require.True(t, errors.As(err, &se))
	require.Equal(t, attachment.RejectDecodeFailed, se.Reject)
	require.Empty(t, se.Skip)
	require.NotContains(t, err.Error(), "not an image", "no file content in the error")
}
