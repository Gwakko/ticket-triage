package app

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	blobfs "github.com/Gwakko/ticket-triage/internal/adapter/blobstore/fs"
	"github.com/Gwakko/ticket-triage/internal/adapter/clock"
	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/adapter/injection"
	"github.com/Gwakko/ticket-triage/internal/adapter/pii"
	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	logpublisher "github.com/Gwakko/ticket-triage/internal/adapter/publisher/log"
	webhookpublisher "github.com/Gwakko/ticket-triage/internal/adapter/publisher/webhook"
	"github.com/Gwakko/ticket-triage/internal/adapter/random"
	"github.com/Gwakko/ticket-triage/internal/adapter/telemetry"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/dispatchwebhooks"
	"github.com/Gwakko/ticket-triage/internal/usecase/jobrunner"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/processticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/relayoutbox"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

// Worker is the assembled queue worker.
type Worker struct {
	runner *jobrunner.Runner // nil when no job handler is configured
	relay  *relayoutbox.UseCase
	poll   time.Duration // outbox relay period (TT_OUTBOX_POLL)
	// dispatcher sends the webhook deliveries (nil unless TT_PUBLISHER=webhook), every dispatchPoll
	// (TT_WEBHOOK_DISPATCH_POLL).
	dispatcher   *dispatchwebhooks.UseCase
	dispatchPoll time.Duration
	logger       *slog.Logger
	pool         *pgxpool.Pool // nil when the worker runs without a database (tests)
	llm          *Analyzers
	tel          *telemetry.Telemetry
	poller       *telemetry.Poller
	metricsAddr  string       // TT_METRICS_ADDR; empty means no metrics server
	metricsLn    net.Listener // replaces the listener of metricsAddr (tests)
}

// Telemetry returns the metrics and the tracer of the worker.
func (w *Worker) Telemetry() *telemetry.Telemetry { return w.tel }

// Analyzers returns the assembled analyzer registry and guards, for the job handler (M4.3).
func (w *Worker) Analyzers() *Analyzers { return w.llm }

// WorkerOption customizes BuildWorker.
type WorkerOption func(*workerOptions)

type workerOptions struct {
	handler   port.JobHandler
	noHandler bool
	clock     port.Clock
	rand      port.Random
	publisher port.Publisher
	llm       []LLMOption
	webhooks  *config.Webhooks
	whSecrets config.SecretLookup
	whSender  port.WebhookSender
	logger    *slog.Logger
	tel       *telemetry.Telemetry
	metricsLn net.Listener
}

// WithWorkerTelemetry replaces the telemetry BuildWorker creates from TT_OTEL_EXPORTER (tests that
// read the spans through an in-memory exporter).
func WithWorkerTelemetry(t *telemetry.Telemetry) WorkerOption {
	return func(o *workerOptions) { o.tel = t }
}

// WithMetricsListener serves /metrics on ln instead of listening on TT_METRICS_ADDR (tests).
func WithMetricsListener(ln net.Listener) WorkerOption {
	return func(o *workerOptions) { o.metricsLn = ln }
}

// WithJobHandler plugs the handler that processes leased jobs instead of the default processticket
// handler (tests).
func WithJobHandler(h port.JobHandler) WorkerOption {
	return func(o *workerOptions) { o.handler = h }
}

// WithoutJobHandler builds no job handler at all: the worker leases nothing (tests of the relay and
// of the idle worker, and any run where queued tickets must stay untouched).
func WithoutJobHandler() WorkerOption {
	return func(o *workerOptions) { o.noHandler = true }
}

// WithClock replaces the system clock (tests).
func WithClock(c port.Clock) WorkerOption { return func(o *workerOptions) { o.clock = c } }

// WithRandom replaces the jitter source (tests).
func WithRandom(r port.Random) WorkerOption { return func(o *workerOptions) { o.rand = r } }

// WithPublisher replaces the event publisher chosen by TT_PUBLISHER (tests).
func WithPublisher(p port.Publisher) WorkerOption { return func(o *workerOptions) { o.publisher = p } }

// WithLogger replaces the logger BuildWorker creates from the configuration (tests that capture the
// log records of the API and the worker together).
func WithLogger(l *slog.Logger) WorkerOption { return func(o *workerOptions) { o.logger = l } }

// WithWebhooks supplies the recipients instead of reading TT_WEBHOOKS_FILE (tests).
func WithWebhooks(w config.Webhooks) WorkerOption { return func(o *workerOptions) { o.webhooks = &w } }

// WithWebhookSecrets replaces the lookup of recipient secrets, which is the process environment
// by default (tests).
func WithWebhookSecrets(l config.SecretLookup) WorkerOption {
	return func(o *workerOptions) { o.whSecrets = l }
}

// WithWebhookSender replaces the HTTP sender of webhook deliveries (tests).
func WithWebhookSender(s port.WebhookSender) WorkerOption {
	return func(o *workerOptions) { o.whSender = s }
}

// WithLLMOptions passes options to BuildAnalyzers (tests).
func WithLLMOptions(opts ...LLMOption) WorkerOption {
	return func(o *workerOptions) { o.llm = append(o.llm, opts...) }
}

// BuildWorker assembles the worker from the configuration: the database pool and the job runner
// with TT_WORKER_CONCURRENCY goroutines and the outbox relay. rc is the validated routing
// configuration (LoadRouting) and pc the validated policy (LoadPolicy); the pair is cross-checked
// first (V10: a route without thresholds stops the start). The analyzer registry is built from it before anything else is
// opened, so a missing secret or a failed model check (V9, V11) stops the start. ctx bounds the
// model checks only. The job handler is the processticket handler built from the registry, the
// repositories and the configuration, unless WithJobHandler replaces it. Without a handler
// (WithoutJobHandler, or a routing without the stage ticket_classify) the worker leases nothing,
// so queued tickets stay untouched.
func BuildWorker(ctx context.Context, cfg config.Config, rc routing.Config, pc policy.Config, opts ...WorkerOption) (*Worker, error) {
	if err := checkPolicy(rc, pc); err != nil {
		return nil, err
	}
	o := workerOptions{clock: clock.System{}, rand: random.Source{}}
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
	var webhooks *config.Webhooks
	if o.publisher == nil {
		switch cfg.Publisher {
		case config.PublisherLog:
			o.publisher = logpublisher.New(logger)
		case config.PublisherWebhook:
			wh, err := loadWebhooks(cfg, &o)
			if err != nil {
				return nil, err
			}
			webhooks = &wh
			o.publisher = webhookpublisher.NewPublisher(webhookSubscriptions(wh), idgen.UUIDv7{}, o.clock)
		default:
			return nil, fmt.Errorf("TT_PUBLISHER=%s: unknown publisher", cfg.Publisher)
		}
	}
	llmOpts := append([]LLMOption{WithModelVerifyFailureHook(func(provider string, route resultmeta.RouteID, _ string) {
		tel.ModelVerifyFailure(provider, rc.Routes[route].Model)
	})}, o.llm...)
	llm, err := BuildAnalyzers(ctx, cfg, rc, o.clock, logger, llmOpts...)
	if err != nil {
		return nil, fmt.Errorf("build llm registry: %w", err)
	}
	tel.SetBreakerSource(func() []telemetry.BreakerReading { return breakerReadings(llm) })
	pool, err := newPool(cfg)
	if err != nil {
		return nil, err
	}
	store := postgres.NewStore(pool)
	w := &Worker{logger: logger, pool: pool, poll: cfg.OutboxPoll, llm: llm, tel: tel,
		poller: statsPoller(tel, postgres.NewStatsReader(pool), logger, recipientIDs(webhooks)), metricsAddr: cfg.MetricsAddr, metricsLn: o.metricsLn}
	w.relay = relayoutbox.New(relayoutbox.Deps{Tx: store, Publisher: o.publisher, Clock: o.clock, Logger: logger})
	if webhooks != nil {
		w.dispatcher = dispatchwebhooks.New(dispatchwebhooks.Deps{
			Tx: store, Sender: webhookSender(cfg, *webhooks, &o), Clock: o.clock, Recipients: dispatchRecipients(*webhooks),
			Concurrency: cfg.WebhookDispatchConcurrency, Logger: logger,
			OnResult: tel.WebhookDelivery, Tracer: tel,
		})
		w.dispatchPoll = cfg.WebhookDispatchPoll
	}
	if o.handler == nil && !o.noHandler {
		h, err := buildProcessHandler(cfg, rc, pc, llm, store, o.clock, logger, tel)
		if err != nil {
			pool.Close()
			return nil, err
		}
		o.handler = h
	}
	if o.handler != nil {
		w.runner = jobrunner.New(jobrunner.Deps{
			Queue:   postgres.NewJobQueue(store),
			Handler: o.handler,
			Clock:   o.clock,
			IDs:     idgen.UUIDv7{},
			Rand:    o.rand,
			Logger:  logger,
			Metrics: tel,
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
	if w.tel != nil {
		defer func() { _ = w.tel.Shutdown(context.WithoutCancel(ctx)) }()
	}
	ln := w.metricsLn
	if ln == nil {
		var err error
		if ln, err = listenMetrics(w.metricsAddr); err != nil {
			return err
		}
	}
	var side sync.WaitGroup // the metrics server and the poller of the gauges
	defer side.Wait()
	sideCtx, stopSide := context.WithCancel(ctx)
	defer stopSide()
	if ln != nil {
		side.Go(func() { serveMetrics(sideCtx, metricsServer(w.tel), ln, w.logger) })
	}
	if w.poller != nil {
		side.Go(func() { w.poller.Run(sideCtx) })
	}
	// The relay finishes its current batch after ctx is cancelled (03 section 8.4); Run waits for it.
	var relay sync.WaitGroup
	relay.Go(func() { w.relay.Run(ctx, w.poll) })
	defer relay.Wait()
	if w.dispatcher != nil {
		// Like the relay, the dispatcher finishes its batch after ctx is cancelled.
		relay.Go(func() { w.dispatcher.Run(ctx, w.dispatchPoll) })
	}

	if w.runner == nil {
		w.logger.Warn("no job handler configured, the worker leases no jobs")
		<-ctx.Done()
		return nil
	}
	return w.runner.Run(ctx)
}

// buildProcessHandler builds the default job handler (M4.3). A routing without the stage
// ticket_classify gives no handler (nil, nil): such a worker has nothing it could process.
func buildProcessHandler(cfg config.Config, rc routing.Config, pc policy.Config, llm *Analyzers, store *postgres.Store, clk port.Clock, logger *slog.Logger, tel port.Telemetry) (port.JobHandler, error) {
	if !rc.StageConfigured(routing.StageTicketClassify) {
		logger.Warn("stage ticket_classify is not configured, the worker leases no jobs")
		return nil, nil
	}
	images, err := buildImageDeps(cfg, rc, logger)
	if err != nil {
		return nil, err
	}
	h, err := processticket.New(processticket.Deps{
		Tx: store, Clock: clk, IDs: idgen.UUIDv7{}, Logger: logger, Images: images,
		Config: processticket.Config{TokenBudget: cfg.TokenBudgetPerTicket},
		Policy: pc, Telemetry: tel,
		Triage: triage.Deps{
			Registry: llm.Registry, Routing: rc, Masker: pii.New(), Injection: injection.New(),
			Clock: clk, Logger: logger, Config: triage.Config{MaxTextRunes: cfg.LLMMaxTextRunes},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("build job handler: %w", err)
	}
	return h, nil
}

// buildImageDeps wires the attachment pipeline of the worker: the blob store of TT_BLOB_DIR and the
// sanitizer with TT_IMAGE_MAX_LONG_EDGE. It is off (nil) when no blob directory is configured or the
// routing has no stage image_analyze: such a worker leaves attachments pending.
func buildImageDeps(cfg config.Config, rc routing.Config, logger *slog.Logger) (*processticket.ImageDeps, error) {
	if cfg.BlobDir == "" {
		return nil, nil
	}
	if !rc.StageConfigured(routing.StageImageAnalyze) {
		logger.Warn("stage image_analyze is not configured, attachments are not analyzed")
		return nil, nil
	}
	blobs, err := blobfs.New(cfg.BlobDir)
	if err != nil {
		return nil, fmt.Errorf("open blob store: %w", err)
	}
	return &processticket.ImageDeps{Blobs: blobs, Sanitizer: imaging.NewService(cfg.ImageMaxLongEdge)}, nil
}

// recipientIDs are the ids of the enabled webhook recipients; nil without webhooks.
func recipientIDs(wh *config.Webhooks) []string {
	if wh == nil {
		return nil
	}
	var ids []string
	for _, r := range wh.Recipients {
		if r.Enabled {
			ids = append(ids, r.ID)
		}
	}
	return ids
}
