package anthropic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// maxRetryAfter keeps an absurd retry-after header from becoming a duration overflow; the caller
// caps the pause itself (03 section 6.1: min(retry-after, 30 s)).
const maxRetryAfter = time.Hour

// APIError is what the adapter keeps of an API error response in port.LLMError.Err. Its text holds
// the status, type, code and request id only; Message (the API's explanation) is available through
// errors.As for diagnostics (the live test prints it) but is never part of Error().
type APIError struct {
	Status    int
	Type      string
	Code      string
	RequestID string
	Message   string
}

// Error implements error without the message and without any request content.
func (e *APIError) Error() string {
	s := fmt.Sprintf("anthropic api error: status %d", e.Status)
	if e.Type != "" {
		s += " type " + e.Type
	}
	if e.Code != "" {
		s += " code " + e.Code
	}
	if e.RequestID != "" {
		s += " request-id " + e.RequestID
	}
	return s
}

// mapError turns an SDK or transport error into *port.LLMError per 03 section 6.1. The scope is
// the breaker level the error counts against (03 section 6.3):
//
//	timeout                              both
//	network error                        provider
//	429 with retry-after                 rate_limited, no scope (counts nowhere)
//	429 enforced_spend_limit_reached     auth_error, provider
//	500 502 503 504, 529                 server_error / overloaded, both
//	401 403 402                          auth_error, provider
//	404                                  client_error, route
//	400 413 422 (other 4xx)              client_error, no scope
//	anything else                        server_error, both
func mapError(err error) *port.LLMError {
	var api *sdk.Error
	if errors.As(err, &api) {
		return mapAPIError(api)
	}
	switch {
	case errors.Is(err, context.Canceled):
		return &port.LLMError{Kind: port.KindCancelled, Err: err}
	case errors.Is(err, context.DeadlineExceeded):
		return &port.LLMError{Kind: port.KindTimeout, Scope: port.ScopeBoth, Err: err}
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return &port.LLMError{Kind: port.KindTimeout, Scope: port.ScopeBoth, Err: err}
	}
	var uerr *url.Error
	var operr *net.OpError
	if errors.As(err, &uerr) || errors.As(err, &operr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return &port.LLMError{Kind: port.KindNetworkError, Scope: port.ScopeProvider, Err: err}
	}
	// 03 section 6.1: an unknown error is a server error.
	return &port.LLMError{Kind: port.KindServerError, Scope: port.ScopeBoth, Err: err}
}

func mapAPIError(api *sdk.Error) *port.LLMError {
	detail := &APIError{
		Status: api.StatusCode, Type: string(api.Type()), Code: string(api.ErrorCode()),
		RequestID: api.RequestID, Message: api.Message,
	}
	le := &port.LLMError{HTTPStatus: api.StatusCode, Err: detail}
	switch s := api.StatusCode; {
	case s == 429:
		if api.ErrorCode() == sdk.ErrorCodeEnforcedSpendLimitReached {
			le.Kind, le.Scope = port.KindAuthError, port.ScopeProvider
			return le
		}
		le.Kind = port.KindRateLimited
		if api.Response != nil {
			le.RetryAfter = parseRetryAfter(api.Response.Header.Get("Retry-After"))
		}
	case s == 529:
		le.Kind, le.Scope = port.KindOverloaded, port.ScopeBoth
	case s == 401 || s == 402 || s == 403:
		le.Kind, le.Scope = port.KindAuthError, port.ScopeProvider
	case s == 404:
		le.Kind, le.Scope = port.KindClientError, port.ScopeRoute
	case s >= 500:
		le.Kind, le.Scope = port.KindServerError, port.ScopeBoth
	case s >= 400:
		// 400, 413, 422 and every other 4xx: the request is wrong, no breaker counts it.
		le.Kind = port.KindClientError
	default:
		// A non-2xx status below 400 (a redirect the SDK did not follow) is not a request error.
		le.Kind, le.Scope = port.KindServerError, port.ScopeBoth
	}
	return le
}

// parseRetryAfter reads the delay-seconds form of Retry-After (what the API sends). A missing,
// malformed or HTTP-date value is 0 (no retry-after).
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	secs, err := strconv.ParseFloat(v, 64)
	if err != nil || secs <= 0 {
		return 0
	}
	d := time.Duration(secs * float64(time.Second))
	if d <= 0 || d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}
