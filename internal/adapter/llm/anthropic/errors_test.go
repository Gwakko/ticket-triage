package anthropic_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/anthropic"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const spendLimitBody = `{"type":"error","error":{"type":"rate_limit_error","message":"spend limit reached",` +
	`"details":{"error_code":"enforced_spend_limit_reached"}}}`

// The table of 03 section 6.1: HTTP status -> Kind, Scope, RetryAfter. Scope is the breaker level
// (03 section 6.3): empty counts nowhere.
func TestErrors_MapPerTable(t *testing.T) {
	type tc struct {
		name       string
		status     int
		body       string
		hdr        []string
		kind       port.LLMErrorKind
		scope      port.Scope
		retryAfter time.Duration
	}
	cases := []tc{
		{"429 with retry-after", 429, errorBody("rate_limit_error", "slow down"), []string{"retry-after", "12"}, port.KindRateLimited, "", 12 * time.Second},
		{"429 with fractional retry-after", 429, errorBody("rate_limit_error", "x"), []string{"retry-after", "1.5"}, port.KindRateLimited, "", 1500 * time.Millisecond},
		{"429 without retry-after", 429, errorBody("rate_limit_error", "x"), nil, port.KindRateLimited, "", 0},
		{"429 retry-after is an http date", 429, errorBody("rate_limit_error", "x"), []string{"retry-after", "Wed, 21 Oct 2099 07:28:00 GMT"}, port.KindRateLimited, "", 0},
		{"429 enforced spend limit", 429, spendLimitBody, nil, port.KindAuthError, port.ScopeProvider, 0},
		{"429 enforced spend limit with retry-after", 429, spendLimitBody, []string{"retry-after", "5"}, port.KindAuthError, port.ScopeProvider, 0},
		{"500", 500, errorBody("api_error", "boom"), nil, port.KindServerError, port.ScopeBoth, 0},
		{"502", 502, `<html>bad gateway</html>`, nil, port.KindServerError, port.ScopeBoth, 0},
		{"503", 503, errorBody("api_error", "x"), nil, port.KindServerError, port.ScopeBoth, 0},
		{"504", 504, errorBody("timeout_error", "x"), nil, port.KindServerError, port.ScopeBoth, 0},
		{"529", 529, errorBody("overloaded_error", "Overloaded"), nil, port.KindOverloaded, port.ScopeBoth, 0},
		{"401", 401, errorBody("authentication_error", "invalid x-api-key"), nil, port.KindAuthError, port.ScopeProvider, 0},
		{"403", 403, errorBody("permission_error", "x"), nil, port.KindAuthError, port.ScopeProvider, 0},
		{"402", 402, errorBody("billing_error", "x"), nil, port.KindAuthError, port.ScopeProvider, 0},
		{"404", 404, errorBody("not_found_error", "model: x"), nil, port.KindClientError, port.ScopeRoute, 0},
		{"400", 400, errorBody("invalid_request_error", "output_config.format.schema: unsupported"), nil, port.KindClientError, "", 0},
		{"413", 413, errorBody("request_too_large", "x"), nil, port.KindClientError, "", 0},
		{"422", 422, errorBody("invalid_request_error", "x"), nil, port.KindClientError, "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, c.status, c.body, append(c.hdr, "request-id", "req_err_1")...)
			})

			_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

			var le *port.LLMError
			require.ErrorAs(t, err, &le)
			require.Equal(t, c.kind, le.Kind)
			require.Equal(t, c.scope, le.Scope)
			require.Equal(t, c.status, le.HTTPStatus)
			require.Equal(t, c.retryAfter, le.RetryAfter)
			// The error text names the kind and status only; it never carries the API's message,
			// the body, the prompt or the key.
			for _, leak := range []string{testKey, "USER TEXT", "SYSTEM PROMPT", "slow down", "boom", "unsupported"} {
				require.NotContains(t, err.Error(), leak)
				require.NotContains(t, le.Err.Error(), leak)
			}
			var api2 *anthropic.APIError
			require.ErrorAs(t, err, &api2)
			require.Equal(t, c.status, api2.Status)
			require.Equal(t, "req_err_1", api2.RequestID)
		})
	}
}

// The API's explanation stays reachable for diagnostics through errors.As (the live test prints
// it) although it is not part of the error text.
func TestErrors_APIErrorKeepsTheMessageForDiagnostics(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 400, errorBody("invalid_request_error", "output_config.format.schema: unsupported keyword"))
	})

	_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	var ae *anthropic.APIError
	require.ErrorAs(t, err, &ae)
	require.Equal(t, "invalid_request_error", ae.Type)
	require.Contains(t, ae.Message, "unsupported keyword")
	require.NotContains(t, ae.Error(), "unsupported keyword")
}

// SDK retries are off (03 section 6.2: retries are the decorator's job): one request per call for
// every retryable status, where the SDK default would retry a 429, 5xx and 529 twice.
func TestErrors_SDKDoesNotRetry(t *testing.T) {
	for _, status := range []int{429, 500, 502, 503, 504, 529} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, status, errorBody("api_error", "x"), "retry-after", "0")
			})

			_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

			require.Error(t, err)
			require.Len(t, api.calls(), 1)
		})
	}
}

func TestErrors_ContextCancelledBeforeTheCall(t *testing.T) {
	api := newFakeAPI(t, okHandler)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(ctx, textRequest())

	var le *port.LLMError
	require.ErrorAs(t, err, &le)
	require.Equal(t, port.KindCancelled, le.Kind)
	require.Empty(t, le.Scope)
	require.True(t, errors.Is(err, context.Canceled))
}

// The per-attempt deadline of the route arrives as a context deadline: timeout, both breakers.
func TestErrors_AttemptDeadlineIsATimeout(t *testing.T) {
	release := make(chan struct{})
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(ctx, textRequest())

	var le *port.LLMError
	require.ErrorAs(t, err, &le)
	require.Equal(t, port.KindTimeout, le.Kind)
	require.Equal(t, port.ScopeBoth, le.Scope)
	require.Zero(t, le.HTTPStatus)
}

// A refused connection is a network error that counts against the provider only.
func TestErrors_ConnectionRefusedIsANetworkError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c, err := anthropic.New(anthropic.Config{APIKey: testKey, Endpoint: url})
	require.NoError(t, err)

	_, err = c.TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	var le *port.LLMError
	require.ErrorAs(t, err, &le)
	require.Equal(t, port.KindNetworkError, le.Kind)
	require.Equal(t, port.ScopeProvider, le.Scope)
	require.NotContains(t, err.Error(), testKey)
	require.NotContains(t, le.Err.Error(), testKey)
}

// A connection dropped in the middle of the answer is a network error as well.
func TestErrors_DroppedConnectionIsANetworkError(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, _ := hj.Hijack()
		_ = conn.Close()
	})

	_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	var le *port.LLMError
	require.ErrorAs(t, err, &le)
	require.Equal(t, port.KindNetworkError, le.Kind)
	require.Equal(t, port.ScopeProvider, le.Scope)
}

// An unknown failure (here: a 200 whose body is not a message) is a server error that counts
// against both breakers (03 section 6.1).
func TestErrors_UnparsableSuccessBodyIsAServerError(t *testing.T) {
	var hits atomic.Int32
	api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writeJSON(w, 200, strings.Repeat("x", 10))
	})

	_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	var le *port.LLMError
	require.ErrorAs(t, err, &le)
	require.Equal(t, port.KindServerError, le.Kind)
	require.Equal(t, port.ScopeBoth, le.Scope)
	require.EqualValues(t, 1, hits.Load())
}
