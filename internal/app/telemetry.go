package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/adapter/clock"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/resilient"
	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/adapter/telemetry"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// newTelemetry returns the injected telemetry (tests) or builds one from TT_OTEL_EXPORTER, and
// publishes the loaded routing as tt_routing_info.
func newTelemetry(cfg config.Config, rc routing.Config, injected *telemetry.Telemetry) (*telemetry.Telemetry, error) {
	tel := injected
	if tel == nil {
		var err error
		if tel, err = telemetry.New(telemetry.Options{Exporter: cfg.OtelExporter, Stdout: os.Stdout}); err != nil {
			return nil, err
		}
	}
	tel.SetRoutingInfo(rc.RoutingVersion, hex.EncodeToString(rc.SHA256[:]))
	return tel, nil
}

// breakerReadings reads the state of every provider and route breaker.
func breakerReadings(a *Analyzers) []telemetry.BreakerReading {
	if a == nil {
		return nil
	}
	out := make([]telemetry.BreakerReading, 0, len(a.ProviderGuards)+len(a.RouteGuards))
	for name, g := range a.ProviderGuards {
		out = append(out, telemetry.BreakerReading{Scope: "provider", Name: name, State: breakerValue(g.State())})
	}
	for id, g := range a.RouteGuards {
		out = append(out, telemetry.BreakerReading{Scope: "route", Name: string(id), State: breakerValue(g.State())})
	}
	return out
}

// breakerValue is the value of tt_llm_breaker_state: 0 closed, 1 half_open, 2 open.
func breakerValue(s resilient.BreakerState) int {
	switch s {
	case resilient.StateHalfOpen:
		return 1
	case resilient.StateOpen:
		return 2
	}
	return 0
}

// statsPoller builds the poller of the gauges that come from the database.
func statsPoller(tel *telemetry.Telemetry, store *postgres.StatsReader, logger *slog.Logger, recipients []string) *telemetry.Poller {
	return tel.NewPoller(store, clock.System{}, telemetry.PollerOptions{
		Recipients: recipients,
		// The text of a database error is not logged: only that the poll failed.
		OnError: func(error) { logger.Warn("metrics poll failed", "code", "metrics_poll_failed") },
	})
}

// metricsServer serves /metrics for a process that has no HTTP API (the worker).
func metricsServer(tel *telemetry.Telemetry) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", tel.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return &http.Server{Handler: mux, ReadHeaderTimeout: readHeaderTimeout}
}

// serveMetrics serves the metrics on ln until ctx is cancelled and then shuts the server down.
func serveMetrics(ctx context.Context, srv *http.Server, ln net.Listener, logger *slog.Logger) {
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	logger.Info("metrics listening", "addr", ln.Addr().String())
	select {
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics server stopped", "code", "metrics_serve_failed")
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics server stopped", "code", "metrics_serve_failed")
		}
	}
}

// listenMetrics opens the listener of TT_METRICS_ADDR; an empty address means no metrics server.
func listenMetrics(addr string) (net.Listener, error) {
	if strings.TrimSpace(addr) == "" {
		return nil, nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen metrics on %s: %w", addr, err)
	}
	return ln, nil
}
