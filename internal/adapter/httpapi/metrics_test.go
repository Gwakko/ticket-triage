package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
)

func TestMetricsEndpoint_IsServedWithoutAuthenticationOnlyWhenAHandlerIsGiven(t *testing.T) {
	serve := func(d httpapi.Deps, path string) *httptest.ResponseRecorder {
		d.Logger, d.IDs, d.Keys = discardLogger(), fixedIDs{}, testKeys()
		rec := httptest.NewRecorder()
		httpapi.NewHandler(d).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	metrics := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("tt_jobs_ready 0\n")) })

	rec := serve(httpapi.Deps{Metrics: metrics}, "/metrics")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "tt_jobs_ready 0\n", rec.Body.String())

	require.Equal(t, http.StatusNotFound, serve(httpapi.Deps{}, "/metrics").Code, "no handler, no endpoint")
	require.Equal(t, http.StatusUnauthorized, serve(httpapi.Deps{Metrics: metrics}, "/v1/routing").Code, "the API stays behind its keys")
}

func TestMiddleware_WrapsEveryRequestFirstOutermost(t *testing.T) {
	var order []string
	mark := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	h := httpapi.NewHandler(httpapi.Deps{
		Logger: discardLogger(), IDs: fixedIDs{}, Keys: testKeys(), Middleware: []func(http.Handler) http.Handler{mark("a"), mark("b")},
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"a", "b"}, order)
	require.NotEmpty(t, rec.Header().Get("X-Request-Id"), "the request id middleware still runs")
}
