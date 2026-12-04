package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Deps are the collaborators of the HTTP handler.
type Deps struct {
	Logger *slog.Logger
	IDs    port.IDGen
	Keys   []APIKey
	Ready  ReadyCheck
	// Submit serves POST /v1/tickets; while nil the operation answers 501.
	Submit TicketSubmitter
	// Get serves GET /v1/tickets/{id}; while nil the operation answers 501.
	Get TicketGetter
	// Cancel serves POST /v1/tickets/{id}/cancel; while nil the operation answers 501.
	Cancel TicketCanceller
}

// NewHandler builds the full HTTP handler: /healthz and /readyz without authentication, the
// /v1 API behind request id, panic recovery, authentication with roles and the body limit.
func NewHandler(d Deps) http.Handler {
	mux := http.NewServeMux()
	strict := gen.NewStrictHandlerWithOptions(server{submit: d.Submit, get: d.Get, cancel: d.Cancel}, nil, gen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  requestError,
		ResponseErrorHandlerFunc: d.responseError,
	})
	gen.HandlerWithOptions(strict, gen.StdHTTPServerOptions{
		BaseURL:          "/v1",
		BaseRouter:       mux,
		ErrorHandlerFunc: requestError,
	})
	RegisterHealth(mux, d.Ready)

	auth := NewAuthenticator(d.Keys)
	return Chain(guard(mux, auth), RequestID(d.IDs, d.Logger), Recover(d.Logger))
}

// guard resolves the route, answers 405 problems, authenticates /v1 routes and limits the body.
func guard(mux *http.ServeMux, auth *Authenticator) http.Handler {
	limited := LimitBody(MaxRequestBytes)(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		if pattern == "" {
			if allow := allowedMethods(mux, r); len(allow) > 0 {
				w.Header().Set("Allow", strings.Join(allow, ", "))
				WriteProblem(w, r, CodeMethodNotAllowed, "")
				return
			}
			mux.ServeHTTP(w, r)
			return
		}
		if _, path, ok := strings.Cut(pattern, " "); ok && strings.HasPrefix(path, "/v1/") {
			authorized, ok := auth.authorize(w, r, pattern)
			if !ok {
				return
			}
			r = authorized
		}
		limited.ServeHTTP(w, r)
	})
}

// allowedMethods lists the methods for which the mux has a route for the request path.
func allowedMethods(mux *http.ServeMux, r *http.Request) []string {
	var allow []string
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		probe := r.Clone(r.Context())
		probe.Method = m
		if _, p := mux.Handler(probe); p != "" {
			allow = append(allow, m)
		}
	}
	slices.Sort(allow)
	return allow
}

// requestError maps request decoding and parameter binding errors to problems.
func requestError(w http.ResponseWriter, r *http.Request, err error) {
	var tooLarge *http.MaxBytesError
	var header *gen.RequiredHeaderError
	var required *gen.RequiredParamError
	var invalid *gen.InvalidParamFormatError
	var unmarshal *gen.UnmarshalingParamError
	switch {
	case errors.As(err, &tooLarge):
		WriteProblem(w, r, CodeRequestTooLarge, "")
	case errors.Is(err, http.ErrNotMultipart), errors.Is(err, http.ErrMissingBoundary):
		WriteProblem(w, r, CodeUnsupportedContentType, "the request must be multipart/form-data")
	case errors.As(err, &header) && header.ParamName == "Idempotency-Key":
		WriteProblem(w, r, CodeMissingIdempotencyKey, "")
	case errors.As(err, &required), errors.As(err, &invalid), errors.As(err, &unmarshal), errors.As(err, &header):
		WriteProblem(w, r, CodeInvalidParameter, paramName(err))
	default:
		WriteProblem(w, r, CodeInvalidJSON, "")
	}
}

func paramName(err error) string {
	var required *gen.RequiredParamError
	var invalid *gen.InvalidParamFormatError
	var unmarshal *gen.UnmarshalingParamError
	var header *gen.RequiredHeaderError
	switch {
	case errors.As(err, &required):
		return required.ParamName
	case errors.As(err, &invalid):
		return invalid.ParamName
	case errors.As(err, &unmarshal):
		return unmarshal.ParamName
	case errors.As(err, &header):
		return header.ParamName
	}
	return ""
}

// responseError maps errors returned by operations to problems. Internal details go to the log only.
func (d Deps) responseError(w http.ResponseWriter, r *http.Request, err error) {
	var tooLarge *http.MaxBytesError
	var appErr *apperr.Error
	switch {
	case errors.Is(err, errNotImplemented):
		writeProblemStatus(w, r, http.StatusNotImplemented, CodeInternalError, "not implemented")
	case errors.As(err, &tooLarge):
		WriteProblem(w, r, CodeRequestTooLarge, "")
	case errors.As(err, &appErr):
		d.writeAppError(w, r, appErr)
	default:
		d.Logger.Error("request failed", "request_id", RequestIDFrom(r.Context()), "error", err)
		WriteProblem(w, r, CodeInternalError, "")
	}
}

// writeAppError maps an application error to its problem. Codes outside the catalogue of
// 04 section 3 (for example invalid_state_transition) are internal errors.
func (d Deps) writeAppError(w http.ResponseWriter, r *http.Request, e *apperr.Error) {
	code := Code(e.Code)
	if _, known := statusByCode[code]; !known {
		d.Logger.Error("request failed", "request_id", RequestIDFrom(r.Context()), "error", e)
		WriteProblem(w, r, CodeInternalError, "")
		return
	}
	if code == CodeInternalError || code == CodeDBUnavailable || code == CodeStorageUnavailable {
		d.Logger.Warn("request failed", "request_id", RequestIDFrom(r.Context()), "code", string(code))
	}
	fields := make([]FieldError, len(e.Fields))
	for i, f := range e.Fields {
		fields[i] = FieldError{Field: f.Field, Code: f.Code}
	}
	WriteProblem(w, r, code, e.Message, fields...)
}
