// Package httpapi is the HTTP adapter.
package httpapi

import (
	"context"
	"net/http"
	"time"
)

const readyTimeout = time.Second

// ReadyCheck reports whether the service can serve traffic (for example, the database answers).
type ReadyCheck func(ctx context.Context) error

// RegisterHealth adds GET /healthz and GET /readyz to the mux.
// /healthz is 200 while the process is alive; /readyz is 200 only when ready returns nil
// within one second, otherwise 503.
func RegisterHealth(mux *http.ServeMux, ready ReadyCheck) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		defer cancel()
		if ready == nil || ready(ctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}
