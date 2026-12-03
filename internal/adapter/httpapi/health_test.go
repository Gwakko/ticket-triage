package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
)

func status(t *testing.T, mux *http.ServeMux, path string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code
}

func TestHealth_HealthzAlwaysOK(t *testing.T) {
	mux := http.NewServeMux()
	httpapi.RegisterHealth(mux, func(context.Context) error { return errors.New("down") })
	require.Equal(t, http.StatusOK, status(t, mux, "/healthz"))
}

func TestHealth_ReadyzWithoutCheckIs503(t *testing.T) {
	mux := http.NewServeMux()
	httpapi.RegisterHealth(mux, nil)
	require.Equal(t, http.StatusServiceUnavailable, status(t, mux, "/readyz"))
}

func TestHealth_ReadyzFollowsCheck(t *testing.T) {
	fail := true
	mux := http.NewServeMux()
	httpapi.RegisterHealth(mux, func(context.Context) error {
		if fail {
			return errors.New("db down")
		}
		return nil
	})
	require.Equal(t, http.StatusServiceUnavailable, status(t, mux, "/readyz"))
	fail = false
	require.Equal(t, http.StatusOK, status(t, mux, "/readyz"))
}
