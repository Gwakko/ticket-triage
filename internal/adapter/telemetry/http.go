package telemetry

import (
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// HTTPMiddleware starts a server span per request: the method, the path with identifiers replaced
// by ":id" and the status. Query strings, headers and bodies are never recorded. The probes and
// /metrics are not traced.
func (t *Telemetry) HTTPMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if untraced(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			path := route(r.URL.Path)
			ctx, sp := t.Start(r.Context(), "HTTP "+r.Method,
				port.StringAttr("http.request.method", r.Method), port.StringAttr("http.route", path))
			defer sp.End()
			rec := &statusWriter{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r.WithContext(ctx))
			sp.SetAttributes(port.IntAttr("http.response.status_code", rec.status))
		})
	}
}

func untraced(path string) bool {
	return path == "/metrics" || path == "/healthz" || path == "/readyz"
}

// route replaces the path segments that are UUIDs.
func route(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if _, err := uuid.Parse(p); err == nil {
			parts[i] = ":id"
		}
	}
	return strings.Join(parts, "/")
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
