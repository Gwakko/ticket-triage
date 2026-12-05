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
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	blobfs "github.com/Gwakko/ticket-triage/internal/adapter/blobstore/fs"
	"github.com/Gwakko/ticket-triage/internal/adapter/clock"
	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/adapter/telemetry"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/usecase/cancelticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/getattachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/getreview"
	"github.com/Gwakko/ticket-triage/internal/usecase/getrouting"
	"github.com/Gwakko/ticket-triage/internal/usecase/getticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/listaudit"
	"github.com/Gwakko/ticket-triage/internal/usecase/listreviews"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/resolvereview"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

const (
	readHeaderTimeout = 10 * time.Second
	shutdownTimeout   = 10 * time.Second
)

// API is the assembled HTTP service.
type API struct {
	server *http.Server
	logger *slog.Logger
	pool   *pgxpool.Pool // nil when the service runs without a database (tests)
	routes routing.Config
	tel    *telemetry.Telemetry
	poller *telemetry.Poller // nil without a database
}

// Telemetry returns the metrics and the tracer of the service.
func (a *API) Telemetry() *telemetry.Telemetry { return a.tel }

// Routing returns the routing configuration the service was built with.
func (a *API) Routing() routing.Config { return a.routes }

// APIOption customizes BuildAPI.
type APIOption func(*apiOptions)

type apiOptions struct {
	logger *slog.Logger
	tel    *telemetry.Telemetry
}

// WithAPITelemetry replaces the telemetry BuildAPI creates from TT_OTEL_EXPORTER (tests that read
// the spans through an in-memory exporter).
func WithAPITelemetry(t *telemetry.Telemetry) APIOption { return func(o *apiOptions) { o.tel = t } }

// WithAPILogger replaces the logger BuildAPI creates from the configuration (tests that capture the
// log records of the API and the worker together).
func WithAPILogger(l *slog.Logger) APIOption { return func(o *apiOptions) { o.logger = l } }

// BuildAPI assembles the HTTP service from the configuration: the database pool (connections are
// opened lazily, /readyz reports availability), the blob store and the use cases. rc is the
// validated routing configuration and pc the validated policy (V10 is checked here); the API makes no LLM calls, so it builds no analyzers and needs
// no provider secrets.
func BuildAPI(cfg config.Config, rc routing.Config, pc policy.Config, opts ...APIOption) (*API, error) {
	if err := checkPolicy(rc, pc); err != nil {
		return nil, err
	}
	var o apiOptions
	for _, opt := range opts {
		opt(&o)
	}
	logger := o.logger
	if logger == nil {
		logger = newLogger(cfg, os.Stderr)
	}
	tel, err := newTelemetry(cfg, rc, o.tel)
	if err != nil {
		return nil, err
	}
	pool, err := newPool(cfg)
	if err != nil {
		return nil, err
	}
	blobs, err := blobfs.New(cfg.BlobDir)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("blob store: %w", err)
	}
	store := postgres.NewStore(pool)
	submit := submitticket.New(submitticket.Deps{
		Tx:     store,
		Blobs:  blobs,
		Images: imaging.Inspector{},
		Clock:  clock.System{},
		IDs:    idgen.UUIDv7{},
		Logger: logger,
		Config: submitticket.Config{
			MaxProcessing:  cfg.TicketMaxProcessing,
			JobMaxAttempts: cfg.JobMaxAttempts,
		},
		Metrics: tel,
	})
	api := buildAPI(cfg, logger, apiDeps{
		submit: submit,
		get:    getticket.New(getticket.Deps{Tx: store}),
		cancel: cancelticket.New(cancelticket.Deps{Tx: store, Clock: clock.System{}, IDs: idgen.UUIDv7{}, Logger: logger}),

		listReviews:   listreviews.New(listreviews.Deps{Tx: store}),
		getReview:     getreview.New(getreview.Deps{Tx: store}),
		resolveReview: resolvereview.New(resolvereview.Deps{Tx: store, Clock: clock.System{}, IDs: idgen.UUIDv7{}}),
		getAttachment: getattachment.New(getattachment.Deps{Tx: store, Blobs: blobs, Clock: clock.System{}, Logger: logger}),
		listAudit:     listaudit.New(listaudit.Deps{Tx: store}),
		getRouting: getrouting.New(getrouting.Deps{
			Tx: store, Clock: clock.System{}, Routing: rc, Policy: pc, LoadedAt: clock.System{}.Now(),
		}),
		ready: func(ctx context.Context) error { return pool.Ping(ctx) },
		tel:   tel,
	})
	api.pool = pool
	api.routes = rc
	api.poller = statsPoller(tel, postgres.NewStatsReader(pool), logger, nil)
	return api, nil
}

// newPool creates the pgx pool with the configured statement timeout. It does not connect.
func newPool(cfg config.Config) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(cfg.DBURL)
	if err != nil {
		return nil, fmt.Errorf("parse TT_DB_URL: %w", err)
	}
	if pc.ConnConfig.RuntimeParams == nil {
		pc.ConnConfig.RuntimeParams = map[string]string{}
	}
	pc.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(cfg.DBStatementTimeout.Milliseconds(), 10)
	pool, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}
	return pool, nil
}

// apiDeps are the collaborators buildAPI cannot create without a database.
type apiDeps struct {
	submit httpapi.TicketSubmitter
	get    httpapi.TicketGetter
	cancel httpapi.TicketCanceller

	listReviews   httpapi.ReviewLister
	getReview     httpapi.ReviewGetter
	resolveReview httpapi.ReviewResolver
	getAttachment httpapi.AttachmentReader
	listAudit     httpapi.AuditLister
	getRouting    httpapi.RoutingReader

	ready httpapi.ReadyCheck
	// tel serves /metrics and the request spans; nil serves neither.
	tel *telemetry.Telemetry
}

func buildAPI(cfg config.Config, logger *slog.Logger, d apiDeps) *API {
	keys := make([]httpapi.APIKey, len(cfg.APIKeys))
	for i, k := range cfg.APIKeys {
		keys[i] = httpapi.APIKey{Name: k.Name, Role: port.Role(k.Role), SHA256: k.SHA256}
	}
	var metrics http.Handler
	var middleware []func(http.Handler) http.Handler
	if d.tel != nil {
		metrics, middleware = d.tel.Handler(), []func(http.Handler) http.Handler{d.tel.HTTPMiddleware()}
	}
	handler := httpapi.NewHandler(httpapi.Deps{
		Metrics:    metrics,
		Middleware: middleware,
		Logger:     logger,
		IDs:        idgen.UUIDv7{},
		Keys:       keys,
		Ready:      d.ready, // nil without a database: /readyz answers 503
		Submit:     d.submit,
		Get:        d.get,
		Cancel:     d.cancel,

		ListReviews:   d.listReviews,
		GetReview:     d.getReview,
		ResolveReview: d.resolveReview,
		GetAttachment: d.getAttachment,
		ListAudit:     d.listAudit,
		GetRouting:    d.getRouting,
	})
	return &API{
		server: &http.Server{
			Addr:              cfg.HTTPAddr,
			Handler:           handler,
			ReadHeaderTimeout: readHeaderTimeout,
		},
		logger: logger,
		tel:    d.tel,
	}
}

// Run serves HTTP until ctx is cancelled, then shuts down gracefully and closes the database pool.
func (a *API) Run(ctx context.Context) error {
	if a.pool != nil {
		defer a.pool.Close()
	}
	if a.tel != nil {
		defer func() { _ = a.tel.Shutdown(context.WithoutCancel(ctx)) }()
	}
	if a.poller != nil {
		var polling sync.WaitGroup
		defer polling.Wait()
		pollCtx, stopPolling := context.WithCancel(ctx)
		defer stopPolling()
		polling.Go(func() { a.poller.Run(pollCtx) })
	}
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
