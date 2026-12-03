package httpapi_test

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const (
	intakeToken   = "test-intake-token"
	reviewerToken = "test-reviewer-token"
)

type fixedIDs struct{}

func (fixedIDs) NewID() (uuid.UUID, error) { return uuid.NewV7() }

func testKeys() []httpapi.APIKey {
	return []httpapi.APIKey{
		{Name: "svc-intake", Role: port.RoleIntake, SHA256: sha256.Sum256([]byte(intakeToken))},
		{Name: "svc-reviewer", Role: port.RoleReviewer, SHA256: sha256.Sum256([]byte(reviewerToken))},
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newHandler(t *testing.T) http.Handler {
	t.Helper()
	return httpapi.NewHandler(httpapi.Deps{Logger: discardLogger(), IDs: fixedIDs{}, Keys: testKeys()})
}

type problem struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Code      string `json:"code"`
	Detail    string `json:"detail"`
	RequestID string `json:"request_id"`
}

func do(h http.Handler, method, target, token string, headers map[string]string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) problem {
	t.Helper()
	require.True(t, strings.HasPrefix(rec.Header().Get("Content-Type"), "application/problem+json"),
		"content type was %q", rec.Header().Get("Content-Type"))
	var p problem
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p))
	require.Equal(t, rec.Code, p.Status)
	require.Equal(t, "about:blank", p.Type)
	require.NotEmpty(t, p.Title)
	return p
}
