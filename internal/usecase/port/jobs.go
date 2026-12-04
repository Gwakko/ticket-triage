package port

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// LeasedJob is a queue job held by one worker under a lease.
type LeasedJob struct {
	ID            uuid.UUID
	Kind          string
	TicketID      uuid.UUID
	Attempts      int // counted attempts including the current lease
	MaxAttempts   int
	RunAt         time.Time
	LeaseOwner    string
	LeaseToken    uuid.UUID
	LeaseUntil    time.Time
	LastErrorCode string
}

// LeaseParams describes one lease request. All times come from the Clock; the queue never reads
// the database clock.
type LeaseParams struct {
	Owner      string
	Token      uuid.UUID // new UUIDv7 for every lease
	Now        time.Time
	LeaseUntil time.Time // Now + lease duration
}

// RescheduleParams puts a leased job back to the queue.
type RescheduleParams struct {
	ID        uuid.UUID
	Token     uuid.UUID
	Now       time.Time
	RunAt     time.Time
	ErrorCode string
	// Uncounted takes back the attempt taken by the lease (docs/spec/03_pipeline_and_failures.md
	// section 5.3: open breakers, worker shutdown).
	Uncounted bool
}

// JobQueue is the lease protocol of docs/spec/03_pipeline_and_failures.md sections 5.1 to 5.3 and 8.4.
// Every mutating method is fenced by the lease token: it reports false (and changes nothing) when
// the job is not running under that token any more.
type JobQueue interface {
	// Lease takes the next ready job (queued and due, or running with an expired lease). It reports
	// false when no job is ready.
	Lease(ctx context.Context, p LeaseParams) (LeasedJob, bool, error)
	// Extend moves the lease expiry of a job to leaseUntil.
	Extend(ctx context.Context, id, token uuid.UUID, now, leaseUntil time.Time) (bool, error)
	// Reschedule queues the job again at RunAt, clears the lease and appends the audit record
	// job.retry_scheduled in the same transaction.
	Reschedule(ctx context.Context, p RescheduleParams) (bool, error)
	// Release queues the job for immediate retry without counting the attempt and clears the lease
	// (worker shutdown).
	Release(ctx context.Context, id, token uuid.UUID, now time.Time) (bool, error)
	// Complete marks the job done.
	Complete(ctx context.Context, id, token uuid.UUID, now time.Time) (bool, error)
	// MarkDead marks the job dead with an error code and appends the audit record job.dead.
	MarkDead(ctx context.Context, id, token uuid.UUID, now time.Time, code string) (bool, error)
}

// JobHandler processes one leased job. The job is finished when Handle returns nil: the handler
// itself completes it (Complete, usually inside its finalization transaction). A returned error
// is classified by the runner: a *JobFailure decides counting and the next run time, any other
// error is a counted failure with the code JobCodeFailed.
//
// The context is cancelled when the lease is lost or the shutdown grace expires.
type JobHandler interface {
	Handle(ctx context.Context, job LeasedJob) error
}

// JobExhauster is optionally implemented by a JobHandler. It is called instead of rescheduling when
// a counted failure happens on the last attempt (terminal finalization, section 5.4). Without it
// the runner marks the job dead.
type JobExhauster interface {
	Exhausted(ctx context.Context, job LeasedJob, code string) error
}

// JobCodeFailed is the error code of a failure that carries no code of its own.
const JobCodeFailed = "processing_failed"

// JobFailure is the error a JobHandler returns to choose how the job is retried.
type JobFailure struct {
	Code string
	// Uncounted marks a failure that does not consume an attempt; RetryAt is then the earliest run
	// time (the runner adds jitter).
	Uncounted bool
	RetryAt   time.Time
	Err       error
}

func (f *JobFailure) Error() string {
	if f.Err == nil {
		return "job failed: " + f.Code
	}
	return "job failed: " + f.Code + ": " + f.Err.Error()
}

// Unwrap returns the cause.
func (f *JobFailure) Unwrap() error { return f.Err }

// CountedJobFailure is a failure that consumes the attempt; the job is retried with backoff.
func CountedJobFailure(code string, cause error) error {
	return &JobFailure{Code: code, Err: cause}
}

// UncountedJobFailure is a failure that does not consume the attempt; the job is retried at retryAt plus jitter.
func UncountedJobFailure(code string, retryAt time.Time, cause error) error {
	return &JobFailure{Code: code, Uncounted: true, RetryAt: retryAt, Err: cause}
}

// Random is the source of randomness for jitter.
type Random interface {
	// Float64 returns a number in [0, 1).
	Float64() float64
}
