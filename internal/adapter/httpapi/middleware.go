package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// MaxRequestBytes is the limit of a whole request body (04 section 4 and 01 section 8): 26 MiB.
const MaxRequestBytes = 26 << 20

const requestIDHeader = "X-Request-Id"

var validRequestID = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

type ctxKey int

const (
	requestIDKey ctxKey = iota
	actorKey
)

// RequestIDFrom returns the request id stored by RequestID, or an empty string.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

// ActorFrom returns the authenticated actor stored by the auth guard.
func ActorFrom(ctx context.Context) (port.Actor, bool) {
	a, ok := ctx.Value(actorKey).(port.Actor)
	return a, ok
}

// RequestID keeps a valid incoming X-Request-Id and generates a new UUIDv7 otherwise.
// The id is stored in the context and returned in the response header.
func RequestID(ids port.IDGen, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get(requestIDHeader)
			if !validRequestID.MatchString(id) {
				uid, err := ids.NewID()
				if err != nil {
					logger.Error("generate request id failed", "error", err)
					id = "unknown"
				} else {
					id = uid.String()
				}
			}
			w.Header().Set(requestIDHeader, id)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey, id)))
		})
	}
}

// Recover turns a panic in a handler into a 500 internal_error problem.
// Only the panic type and the stack are logged, never the panic value (it may carry request data).
func Recover(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				if v == http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity on purpose
					panic(v)
				}
				logger.Error("panic in handler", "request_id", RequestIDFrom(r.Context()),
					"panic_type", fmt.Sprintf("%T", v), "stack", string(debug.Stack()))
				WriteProblem(w, r, CodeInternalError, "")
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// LimitBody rejects requests announcing more than max bytes with 413 request_too_large and
// caps the body read of every other request, so handlers see *http.MaxBytesError.
func LimitBody(max int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > max {
				WriteProblem(w, r, CodeRequestTooLarge, "")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, max)
			next.ServeHTTP(w, r)
		})
	}
}

// Chain applies middlewares so that the first one is the outermost.
func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}
