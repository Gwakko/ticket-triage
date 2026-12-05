// Package jobrunner is the worker loop: a pool of goroutines that lease queue jobs, hand them to a
// pluggable port.JobHandler, keep the lease alive, schedule retries and release jobs on shutdown
// (docs/spec/03_pipeline_and_failures.md sections 5.1 to 5.3 and 8.4). It knows nothing about what
// a job does.
package jobrunner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Defaults of Config.
const (
	DefaultPollMin    = 200 * time.Millisecond
	DefaultPollMax    = 5 * time.Second
	DefaultCancelWait = 5 * time.Second

	// finishTimeout bounds the queue calls made after a handler returned.
	finishTimeout = 10 * time.Second
)

// Results the runner reports (the label values of tt_jobs_total).
const (
	resultRetry     = "retry"
	resultDead      = "dead"
	resultLeaseLost = "lease_lost"
)

var (
	errLeaseLost = errors.New("lease lost")
	errShutdown  = errors.New("worker shutdown")
)

// Config is the runner setup.
type Config struct {
	// Owner is stored with every lease, "worker:<hostname>:<pid>".
	Owner string
	// Concurrency is the number of jobs processed in parallel (TT_WORKER_CONCURRENCY).
	Concurrency int
	// Lease is the lease duration (TT_JOB_LEASE).
	Lease time.Duration
	// RenewEvery is the lease renewal period; zero means Lease/3.
	RenewEvery time.Duration
	// ShutdownGrace is how long running jobs may finish after shutdown starts (TT_WORKER_SHUTDOWN_GRACE).
	ShutdownGrace time.Duration
	// PollMin and PollMax bound the wait between empty lease attempts; zero means the defaults.
	PollMin, PollMax time.Duration
	// CancelWait is how long Run waits for handlers to return after their context was cancelled
	// at the end of the grace period; zero means DefaultCancelWait.
	CancelWait time.Duration
}

// Deps are the collaborators of a Runner.
type Deps struct {
	Queue   port.JobQueue
	Handler port.JobHandler
	Clock   port.Clock
	IDs     port.IDGen
	Rand    port.Random
	Logger  *slog.Logger
	// Metrics counts the attempts the runner ends itself (tt_jobs_total: retry, dead, lease_lost);
	// the handler counts the others. Nil means none.
	Metrics port.Metrics
	// After returns a channel that delivers after d. Nil means time.After. It drives polling,
	// lease renewal and the shutdown grace, so tests can control them.
	After func(d time.Duration) <-chan time.Time
}

// Runner leases jobs and runs the handler on them.
type Runner struct {
	d      Deps
	c      Config
	mu     sync.Mutex
	active map[uuid.UUID]port.LeasedJob
}

// New creates a Runner. Config zero values are replaced by the defaults.
func New(d Deps, c Config) *Runner {
	if d.After == nil {
		d.After = time.After
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.Metrics == nil {
		d.Metrics = port.NopTelemetry()
	}
	c.Concurrency = max(c.Concurrency, 1)
	if c.RenewEvery <= 0 {
		c.RenewEvery = c.Lease / 3
	}
	if c.PollMin <= 0 {
		c.PollMin = DefaultPollMin
	}
	if c.PollMax <= 0 {
		c.PollMax = DefaultPollMax
	}
	if c.CancelWait <= 0 {
		c.CancelWait = DefaultCancelWait
	}
	return &Runner{d: d, c: c, active: map[uuid.UUID]port.LeasedJob{}}
}

// Run processes jobs until ctx is cancelled (SIGTERM or SIGINT), then shuts down as in section 8.4:
// it stops leasing, waits for the running jobs up to ShutdownGrace, cancels their contexts and
// releases the jobs that did not finish (status queued, run_at = now, attempt not counted).
func (r *Runner) Run(ctx context.Context) error {
	// Jobs keep running after ctx is cancelled: they are cancelled only when the grace period ends.
	jobsCtx, cancelJobs := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancelJobs(nil)

	var wg sync.WaitGroup
	for range r.c.Concurrency {
		wg.Go(func() { r.loop(ctx, jobsCtx) })
	}
	r.d.Logger.Info("worker started", "owner", r.c.Owner, "concurrency", r.c.Concurrency)

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
	}
	r.d.Logger.Info("worker shutting down", "grace", r.c.ShutdownGrace.String())
	select {
	case <-done:
		return nil
	case <-r.d.After(r.c.ShutdownGrace):
	}

	cancelJobs(errShutdown)
	select {
	case <-done:
	case <-r.d.After(r.c.CancelWait):
		r.d.Logger.Warn("handlers did not stop after cancellation", "code", "shutdown_handlers_stuck")
	}
	r.releaseStragglers(ctx)
	return nil
}

func (r *Runner) loop(ctx, jobsCtx context.Context) {
	wait := r.c.PollMin
	for ctx.Err() == nil {
		job, ok := r.lease(jobsCtx)
		if !ok {
			r.sleep(ctx, wait)
			wait = min(wait*2, r.c.PollMax)
			continue
		}
		wait = r.c.PollMin
		r.process(jobsCtx, job)
	}
}

func (r *Runner) lease(ctx context.Context) (port.LeasedJob, bool) {
	token, err := r.d.IDs.NewID()
	if err != nil {
		r.d.Logger.Error("lease token", "code", "id_generation_failed")
		return port.LeasedJob{}, false
	}
	now := r.d.Clock.Now()
	job, ok, err := r.d.Queue.Lease(ctx, port.LeaseParams{
		Owner: r.c.Owner, Token: token, Now: now, LeaseUntil: now.Add(r.c.Lease),
	})
	if err != nil {
		r.d.Logger.Error("lease failed", "code", codeOf(err))
		return port.LeasedJob{}, false
	}
	return job, ok
}

func (r *Runner) sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-r.d.After(d):
	}
}

func (r *Runner) process(jobsCtx context.Context, job port.LeasedJob) {
	jctx, cancel := context.WithCancelCause(jobsCtx)
	defer cancel(nil)

	r.track(job)
	defer r.untrack(job.ID)

	var renewal sync.WaitGroup
	renewal.Go(func() { r.renew(jctx, cancel, job) })

	err := r.handle(jctx, job)
	cancel(nil) // stop the renewal; the first cause (lease lost, shutdown) is kept
	renewal.Wait()
	if err == nil {
		return
	}

	log := r.d.Logger.With("job_id", job.ID.String(), "ticket_id", job.TicketID.String(), "attempt", job.Attempts)
	finishCtx, finish := context.WithTimeout(context.WithoutCancel(jobsCtx), finishTimeout)
	defer finish()
	switch cause := context.Cause(jctx); {
	case errors.Is(cause, errLeaseLost):
		r.d.Metrics.Job(resultLeaseLost)
		log.Warn("job failed after the lease was lost", "code", "lease_lost")
	case errors.Is(cause, errShutdown):
		r.release(finishCtx, log, job)
	default:
		r.fail(finishCtx, log, job, err)
	}
}

// handle runs the handler and turns a panic into an error.
func (r *Runner) handle(ctx context.Context, job port.LeasedJob) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = port.CountedJobFailure(port.JobCodeFailed, fmt.Errorf("handler panic: %v", p))
		}
	}()
	return r.d.Handler.Handle(ctx, job)
}

// renew extends the lease every RenewEvery. Losing the lease cancels the job context.
func (r *Runner) renew(ctx context.Context, cancel context.CancelCauseFunc, job port.LeasedJob) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.d.After(r.c.RenewEvery):
		}
		now := r.d.Clock.Now()
		ok, err := r.d.Queue.Extend(ctx, job.ID, job.LeaseToken, now, now.Add(r.c.Lease))
		switch {
		case err != nil:
			if ctx.Err() == nil {
				r.d.Logger.Warn("lease renewal failed", "job_id", job.ID.String(), "code", codeOf(err))
			}
		case !ok:
			r.d.Logger.Warn("lease lost", "job_id", job.ID.String(), "ticket_id", job.TicketID.String(), "code", "lease_lost")
			cancel(errLeaseLost)
			return
		}
	}
}

// fail schedules the retry of a failed job, or ends it when the attempts are used up.
func (r *Runner) fail(ctx context.Context, log *slog.Logger, job port.LeasedJob, cause error) {
	code, uncounted, retryAt := classify(cause)
	now := r.d.Clock.Now()

	if uncounted {
		runAt := retryAt.Add(Jitter(r.d.Rand))
		r.reschedule(ctx, log, port.RescheduleParams{
			ID: job.ID, Token: job.LeaseToken, Now: now, RunAt: runAt, ErrorCode: code, Uncounted: true,
		})
		return
	}
	if job.Attempts >= job.MaxAttempts {
		r.exhaust(ctx, log, job, code, now)
		return
	}
	r.reschedule(ctx, log, port.RescheduleParams{
		ID: job.ID, Token: job.LeaseToken, Now: now,
		RunAt: now.Add(Backoff(job.Attempts, r.d.Rand)), ErrorCode: code,
	})
}

func (r *Runner) reschedule(ctx context.Context, log *slog.Logger, p port.RescheduleParams) {
	ok, err := r.d.Queue.Reschedule(ctx, p)
	switch {
	case err != nil:
		log.Error("reschedule failed, the job returns when its lease expires", "code", codeOf(err))
	case !ok:
		r.d.Metrics.Job(resultLeaseLost)
		log.Warn("job was not rescheduled: lease no longer held", "code", "lease_lost")
	default:
		r.d.Metrics.Job(resultRetry)
		log.Info("job rescheduled", "code", p.ErrorCode, "counted", !p.Uncounted, "run_at", p.RunAt.UTC().Format(time.RFC3339))
	}
}

func (r *Runner) exhaust(ctx context.Context, log *slog.Logger, job port.LeasedJob, code string, now time.Time) {
	if h, ok := r.d.Handler.(port.JobExhauster); ok {
		if err := h.Exhausted(ctx, job, code); err != nil {
			log.Error("terminal finalization failed, the job returns when its lease expires", "code", codeOf(err))
		}
		return
	}
	ok, err := r.d.Queue.MarkDead(ctx, job.ID, job.LeaseToken, now, code)
	switch {
	case err != nil:
		log.Error("marking the job dead failed", "code", codeOf(err))
	case !ok:
		r.d.Metrics.Job(resultLeaseLost)
		log.Warn("job was not marked dead: lease no longer held", "code", "lease_lost")
	default:
		r.d.Metrics.Job(resultDead)
		log.Warn("job is dead: attempts exhausted", "code", code)
	}
}

func (r *Runner) release(ctx context.Context, log *slog.Logger, job port.LeasedJob) {
	ok, err := r.d.Queue.Release(ctx, job.ID, job.LeaseToken, r.d.Clock.Now())
	switch {
	case err != nil:
		log.Error("release failed, the job returns when its lease expires", "code", codeOf(err))
	case ok:
		log.Info("job released on shutdown")
	}
}

func (r *Runner) track(job port.LeasedJob) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active[job.ID] = job
}

func (r *Runner) untrack(id uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, id)
}

// releaseStragglers releases the jobs whose handlers did not return after cancellation. The
// release is fenced, so it is harmless if a handler finishes the job meanwhile.
func (r *Runner) releaseStragglers(ctx context.Context) {
	r.mu.Lock()
	jobs := make([]port.LeasedJob, 0, len(r.active))
	for _, j := range r.active {
		jobs = append(jobs, j)
	}
	r.mu.Unlock()
	if len(jobs) == 0 {
		return
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	for _, j := range jobs {
		r.release(finishCtx, r.d.Logger.With("job_id", j.ID.String()), j)
	}
}

// classify extracts the retry decision from a handler error.
func classify(err error) (code string, uncounted bool, retryAt time.Time) {
	var f *port.JobFailure
	if errors.As(err, &f) {
		code = f.Code
		if code == "" {
			code = port.JobCodeFailed
		}
		return code, f.Uncounted, f.RetryAt
	}
	return port.JobCodeFailed, false, time.Time{}
}

// codeOf returns a log-safe code for an error: never the message, which may carry data.
func codeOf(err error) string {
	if c, ok := apperr.CodeOf(err); ok {
		return string(c)
	}
	return "internal_error"
}
