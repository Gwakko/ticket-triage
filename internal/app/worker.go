package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gwakko/ticket-triage/internal/adapter/clock"
	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/adapter/random"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/jobrunner"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Worker is the assembled queue worker.
type Worker struct {
	runner *jobrunner.Runner // nil when no job handler is configured
	logger *slog.Logger
	pool   *pgxpool.Pool // nil when the worker runs without a database (tests)
}

// WorkerOption customizes BuildWorker.
type WorkerOption func(*workerOptions)

type workerOptions struct {
	handler port.JobHandler
	clock   port.Clock
	rand    port.Random
}

// WithJobHandler plugs the handler that processes leased jobs. The triage handler arrives with
// processticket (M4.3); tests pass their own.
func WithJobHandler(h port.JobHandler) WorkerOption {
	return func(o *workerOptions) { o.handler = h }
}

// WithClock replaces the system clock (tests).
func WithClock(c port.Clock) WorkerOption { return func(o *workerOptions) { o.clock = c } }

// WithRandom replaces the jitter source (tests).
func WithRandom(r port.Random) WorkerOption { return func(o *workerOptions) { o.rand = r } }

// BuildWorker assembles the worker from the configuration: the database pool and the job runner
// with TT_WORKER_CONCURRENCY goroutines. Without a job handler the worker leases nothing, so
// queued tickets stay untouched until a handler exists.
func BuildWorker(cfg config.Config, opts ...WorkerOption) (*Worker, error) {
	o := workerOptions{clock: clock.System{}, rand: random.Source{}}
	for _, opt := range opts {
		opt(&o)
	}
	logger := newLogger(cfg, os.Stderr)
	pool, err := newPool(cfg)
	if err != nil {
		return nil, err
	}
	w := &Worker{logger: logger, pool: pool}
	if o.handler != nil {
		w.runner = jobrunner.New(jobrunner.Deps{
			Queue:   postgres.NewJobQueue(postgres.NewStore(pool)),
			Handler: o.handler,
			Clock:   o.clock,
			IDs:     idgen.UUIDv7{},
			Rand:    o.rand,
			Logger:  logger,
		}, jobrunner.Config{
			Owner:         workerOwner(),
			Concurrency:   cfg.WorkerConcurrency,
			Lease:         cfg.JobLease,
			ShutdownGrace: cfg.WorkerShutdownGrace,
		})
	}
	return w, nil
}

// workerOwner is "worker:<hostname>:<pid>".
func workerOwner() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	return fmt.Sprintf("worker:%s:%d", host, os.Getpid())
}

// Run works until ctx is cancelled, then shuts down gracefully (03 section 8.4) and closes the pool.
func (w *Worker) Run(ctx context.Context) error {
	if w.pool != nil {
		defer w.pool.Close()
	}
	if w.runner == nil {
		w.logger.Warn("no job handler configured, the worker leases no jobs")
		<-ctx.Done()
		return nil
	}
	return w.runner.Run(ctx)
}
