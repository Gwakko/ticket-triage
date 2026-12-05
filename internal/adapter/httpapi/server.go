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
	// ListReviews, GetReview, ResolveReview, GetAttachment, ListAudit and GetRouting serve the
	// reviewer endpoints; while nil an operation answers 501.
	ListReviews   ReviewLister
	GetReview     ReviewGetter
	ResolveReview ReviewResolver
	GetAttachment AttachmentReader
	ListAudit     AuditLister
	GetRouting    RoutingReader
	// Metrics serves GET /metrics (Prometheus text format) without authentication, like the
	// probes; while nil the path does not exist.
	Metrics http.Handler
	// Middleware wraps the whole handler, the first one outermost (request tracing).
	Middleware []func(http.Handler) http.Handler
}

// NewHandler builds the full HTTP handler: /healthz and /readyz without authentication, the
// /v1 API behind request id, panic recovery, authentication with roles and the body limit.
func NewHandler(d Deps) http.Handler {
	mux := http.NewServeMux()
	strict := gen.NewStrictHandlerWithOptions(server{
		submit: d.Submit, get: d.Get, cancel: d.Cancel, listReviews: d.ListReviews, getReview: d.GetReview,
		resolveReview: d.ResolveReview, getAttachment: d.GetAttachment, listAudit: d.ListAudit, getRouting: d.GetRouting,
	}, nil, gen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  requestError,
		ResponseErrorHandlerFunc: d.responseError,
	})
	gen.HandlerWithOptions(strict, gen.StdHTTPServerOptions{
		BaseURL:          "/v1",
		BaseRouter:       mux,
		ErrorHandlerFunc: requestError,
	})
	RegisterHealth(mux, d.Ready)
	if d.Metrics != nil {
		mux.Handle("GET /metrics", d.Metrics)
	}

	auth := NewAuthenticator(d.Keys)
	mws := append(slices.Clone(d.Middleware), RequestID(d.IDs, d.Logger), Recover(d.Logger))
	return Chain(guard(mux, auth), mws...)
}

// guard resolves the route and applies, in this order: 404 problem for an unknown path; for /v1
// paths authentication (401), so that an unauthenticated caller learns nothing about the routes;
// 405 for a known path with an unsupported method (any authenticated role, with Allow); the role
// check of the route (403); the JSON body check of the resolve operation; the body limit.
func guard(mux *http.ServeMux, auth *Authenticator) http.Handler {
	limited := LimitBody(MaxRequestBytes)(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		if pattern == "" {
			allow := allowedMethods(mux, r)
			if len(allow) == 0 {
				writeProblemStatus(w, r, http.StatusNotFound, codeNotFound, "no such path")
				return
			}
			if isV1Path(r.URL.Path) {
				if _, ok := auth.authenticate(w, r); !ok {
					return
				}
			}
			w.Header().Set("Allow", strings.Join(allow, ", "))
			WriteProblem(w, r, CodeMethodNotAllowed, "")
			return
		}
		if _, path, ok := strings.Cut(pattern, " "); ok && isV1Path(path) {
			authorized, ok := auth.authorize(w, r, pattern)
			if !ok {
				return
			}
			r = authorized
		}
		if pattern == resolvePattern && !checkResolveBody(w, r) {
			return
		}
		limited.ServeHTTP(w, r)
	})
}

// codeNotFound is the code of a path that is not part of the API. 04 section 3 has no such code,
// so it is not in the catalogue of Codes.
const codeNotFound Code = "not_found"

func isV1Path(path string) bool { return path == "/v1" || strings.HasPrefix(path, "/v1/") }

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
