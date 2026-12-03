// Package app is the composition root: it builds adapters and use cases and wires them together.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const (
	readHeaderTimeout = 10 * time.Second
	shutdownTimeout   = 10 * time.Second
)

// API is the assembled HTTP service.
type API struct {
	server *http.Server
	logger *slog.Logger
}

// BuildAPI assembles the HTTP service from the configuration.
// No database is wired yet, so /readyz answers 503.
func BuildAPI(cfg config.Config) (*API, error) {
	return buildAPI(cfg, newLogger(cfg, os.Stderr)), nil
}

func buildAPI(cfg config.Config, logger *slog.Logger) *API {
	keys := make([]httpapi.APIKey, len(cfg.APIKeys))
	for i, k := range cfg.APIKeys {
		keys[i] = httpapi.APIKey{Name: k.Name, Role: port.Role(k.Role), SHA256: k.SHA256}
	}
	handler := httpapi.NewHandler(httpapi.Deps{
		Logger: logger,
		IDs:    idgen.UUIDv7{},
		Keys:   keys,
		Ready:  nil, // no database yet: /readyz answers 503
	})
	return &API{
		server: &http.Server{
			Addr:              cfg.HTTPAddr,
			Handler:           handler,
			ReadHeaderTimeout: readHeaderTimeout,
		},
		logger: logger,
	}
}

// Run serves HTTP until ctx is cancelled, then shuts down gracefully.
func (a *API) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", a.server.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", a.server.Addr, err)
	}
	return a.serve(ctx, ln)
}

func (a *API) serve(ctx context.Context, ln net.Listener) error {
	errc := make(chan error, 1)
	go func() { errc <- a.server.Serve(ln) }()
	a.logger.Info("api started", "addr", ln.Addr().String())

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	a.logger.Info("api shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := a.server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

func newLogger(cfg config.Config, w io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.LogFormat == config.LogFormatText {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}
