package httpapi_test

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
)

func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// newRequestWithLength builds a request that announces n bytes without allocating them.
func newRequestWithLength(method, target string, n int64) *http.Request {
	req := httptest.NewRequest(method, target, io.LimitReader(zeroReader{}, n))
	req.ContentLength = n
	return req
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestRecover_PanicBecomes500ProblemWithoutLeakingTheValue(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	const secret = "customer secret text"

	h := httpapi.Chain(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(secret) }),
		httpapi.RequestID(fixedIDs{}, logger),
		httpapi.Recover(logger),
	)
	rec := serve(h, httptest.NewRequest(http.MethodGet, "/x", nil))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	p := decodeProblem(t, rec)
	require.Equal(t, "internal_error", p.Code)
	require.NotEmpty(t, p.RequestID)
	require.NotContains(t, rec.Body.String(), secret)
	require.NotContains(t, logs.String(), secret, "the panic value may carry request data and must not be logged")
	require.Contains(t, logs.String(), "panic in handler")
}

func TestRecover_AbortHandlerIsRethrown(t *testing.T) {
	h := httpapi.Recover(discardLogger())(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	})
}

func TestLimitBody_ReadingPastTheLimitYieldsMaxBytesError(t *testing.T) {
	var readErr error
	h := httpapi.LimitBody(10)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, readErr = io.ReadAll(r.Body)
	}))
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(strings.Repeat("a", 11)))
	req.ContentLength = -1 // unknown length: only the reader can enforce the limit
	serve(h, req)

	var tooLarge *http.MaxBytesError
	require.True(t, errors.As(readErr, &tooLarge), "got %v", readErr)
	require.Equal(t, int64(10), tooLarge.Limit)
}

func TestLimitBody_AtTheLimitIsReadFully(t *testing.T) {
	var got []byte
	h := httpapi.LimitBody(10)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
	}))
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(strings.Repeat("a", 10)))
	serve(h, req)
	require.Len(t, got, 10)
}

func TestLimitBody_DeclaredLengthOverLimitIsRejectedWithoutReading(t *testing.T) {
	called := false
	h := httpapi.LimitBody(10)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	rec := serve(h, newRequestWithLength(http.MethodPost, "/x", 11))
	require.False(t, called)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	require.Equal(t, "request_too_large", decodeProblem(t, rec).Code)
}
