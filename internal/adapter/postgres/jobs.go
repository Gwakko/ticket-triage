package postgres

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const (
	jobKindProcessTicket = "process_ticket"
	jobStatusQueued      = "queued"

	auditJobRetryScheduled = "job.retry_scheduled"
	auditJobDead           = "job.dead"
)

// jobRepo implements port.JobRepo on one query handle (a transaction). Every time is a parameter
// taken from the caller's Clock; no query reads the database clock.
type jobRepo struct{ q *sqlcgen.Queries }

var _ port.JobRepo = jobRepo{}

func (r jobRepo) EnqueueProcessTicket(ctx context.Context, j port.NewJob) error {
	return r.q.InsertJob(ctx, sqlcgen.InsertJobParams{
		ID:          j.ID,
		Kind:        jobKindProcessTicket,
		TicketID:    j.TicketID,
		Status:      jobStatusQueued,
		MaxAttempts: int16(j.MaxAttempts), //nolint:gosec // validated small positive configuration value
		RunAt:       j.RunAt,
		CreatedAt:   j.CreatedAt,
	})
}

func (r jobRepo) CancelQueuedForTicket(ctx context.Context, ticketID uuid.UUID, now time.Time) (bool, error) {
	n, err := r.q.CancelQueuedJobsForTicket(ctx, sqlcgen.CancelQueuedJobsForTicketParams{TicketID: ticketID, Now: now})
	return n > 0, err
}

func (r jobRepo) HoldsLease(ctx context.Context, id, token uuid.UUID) (bool, error) {
	_, err := r.q.HoldJobLease(ctx, sqlcgen.HoldJobLeaseParams{ID: id, Token: &token})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (r jobRepo) CancelLeased(ctx context.Context, id, token uuid.UUID, now time.Time) (bool, error) {
	n, err := r.q.CancelLeasedJob(ctx, sqlcgen.CancelLeasedJobParams{ID: id, Token: &token, Now: now})
	return n == 1, err
}

func (r jobRepo) Lease(ctx context.Context, p port.LeaseParams) (port.LeasedJob, bool, error) {
	row, err := r.q.LeaseNextJob(ctx, sqlcgen.LeaseNextJobParams{
		Owner:      text(p.Owner),
		Token:      &p.Token,
		LeaseUntil: &p.LeaseUntil,
		Now:        p.Now,
		Kind:       jobKindProcessTicket,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return port.LeasedJob{}, false, nil
	}
	if err != nil {
		return port.LeasedJob{}, false, err
	}
	job := port.LeasedJob{
		ID:            row.ID,
		Kind:          row.Kind,
		TicketID:      row.TicketID,
		Attempts:      int(row.Attempts),
		MaxAttempts:   int(row.MaxAttempts),
		RunAt:         row.RunAt,
		LeaseOwner:    row.LeaseOwner.String,
		LastErrorCode: row.LastErrorCode.String,
	}
	if row.LeaseToken != nil {
		job.LeaseToken = *row.LeaseToken
	}
	if row.LeaseUntil != nil {
		job.LeaseUntil = *row.LeaseUntil
	}
	return job, true, nil
}

func (r jobRepo) Extend(ctx context.Context, id, token uuid.UUID, now, leaseUntil time.Time) (bool, error) {
	n, err := r.q.ExtendJobLease(ctx, sqlcgen.ExtendJobLeaseParams{ID: id, Token: &token, Now: now, LeaseUntil: &leaseUntil})
	return n == 1, err
}

func (r jobRepo) Reschedule(ctx context.Context, p port.RescheduleParams) (bool, error) {
	var delta int16
	if p.Uncounted {
		delta = 1
	}
	row, err := r.q.RescheduleJob(ctx, sqlcgen.RescheduleJobParams{
		ID: p.ID, Token: &p.Token, Now: p.Now, RunAt: p.RunAt,
		LastErrorCode: text(p.ErrorCode), AttemptsDelta: delta,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = r.audit(ctx, p.Now, auditJobRetryScheduled, row.TicketID, map[string]string{
		"job_id":     p.ID.String(),
		"error_code": p.ErrorCode,
		"attempt":    strconv.Itoa(int(row.Attempts)),
		"counted":    strconv.FormatBool(!p.Uncounted),
		"run_at":     p.RunAt.UTC().Format(time.RFC3339),
	})
	return err == nil, err
}

func (r jobRepo) Release(ctx context.Context, id, token uuid.UUID, now time.Time) (bool, error) {
	n, err := r.q.ReleaseJob(ctx, sqlcgen.ReleaseJobParams{ID: id, Token: &token, Now: now})
	return n == 1, err
}

func (r jobRepo) Complete(ctx context.Context, id, token uuid.UUID, now time.Time) (bool, error) {
	n, err := r.q.CompleteJob(ctx, sqlcgen.CompleteJobParams{ID: id, Token: &token, Now: now})
	return n == 1, err
}

func (r jobRepo) CompleteWithCode(ctx context.Context, id, token uuid.UUID, now time.Time, code string) (bool, error) {
	n, err := r.q.CompleteJobWithCode(ctx, sqlcgen.CompleteJobWithCodeParams{ID: id, Token: &token, Now: now, LastErrorCode: text(code)})
	return n == 1, err
}

func (r jobRepo) MarkDead(ctx context.Context, id, token uuid.UUID, now time.Time, code string) (bool, error) {
	row, err := r.q.MarkJobDead(ctx, sqlcgen.MarkJobDeadParams{ID: id, Token: &token, Now: now, LastErrorCode: text(code)})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = r.audit(ctx, now, auditJobDead, row.TicketID, map[string]string{
		"job_id":     id.String(),
		"error_code": code,
		"attempts":   strconv.Itoa(int(row.Attempts)),
	})
	return err == nil, err
}

func (r jobRepo) audit(ctx context.Context, at time.Time, action string, ticketID uuid.UUID, details map[string]string) error {
	return auditRepo(r).Append(ctx, port.AuditEntry{
		OccurredAt: at,
		ActorType:  port.ActorTypeSystem,
		ActorID:    port.ActorIDSystem,
		Action:     action,
		TicketID:   &ticketID,
		Details:    details,
	})
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

// JobQueue implements port.JobQueue on a pool: every operation is its own short transaction, so a
// state change and its audit record are atomic.
type JobQueue struct{ store *Store }

var _ port.JobQueue = (*JobQueue)(nil)

// NewJobQueue creates the queue on the store's pool.
func NewJobQueue(store *Store) *JobQueue { return &JobQueue{store: store} }

// Lease takes the next ready job, see port.JobQueue.
func (q *JobQueue) Lease(ctx context.Context, p port.LeaseParams) (job port.LeasedJob, ok bool, err error) {
	err = q.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		job, ok, err = tx.Jobs.Lease(ctx, p)
		return err
	})
	return job, ok, err
}

// Extend extends the lease, see port.JobQueue.
func (q *JobQueue) Extend(ctx context.Context, id, token uuid.UUID, now, leaseUntil time.Time) (ok bool, err error) {
	err = q.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		ok, err = tx.Jobs.Extend(ctx, id, token, now, leaseUntil)
		return err
	})
	return ok, err
}

// Reschedule queues the job again, see port.JobQueue.
func (q *JobQueue) Reschedule(ctx context.Context, p port.RescheduleParams) (ok bool, err error) {
	err = q.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		ok, err = tx.Jobs.Reschedule(ctx, p)
		return err
	})
	return ok, err
}

// Release gives the job back without counting the attempt, see port.JobQueue.
func (q *JobQueue) Release(ctx context.Context, id, token uuid.UUID, now time.Time) (ok bool, err error) {
	err = q.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		ok, err = tx.Jobs.Release(ctx, id, token, now)
		return err
	})
	return ok, err
}

// Complete marks the job done, see port.JobQueue.
func (q *JobQueue) Complete(ctx context.Context, id, token uuid.UUID, now time.Time) (ok bool, err error) {
	err = q.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		ok, err = tx.Jobs.Complete(ctx, id, token, now)
		return err
	})
	return ok, err
}

// MarkDead marks the job dead, see port.JobQueue.
func (q *JobQueue) MarkDead(ctx context.Context, id, token uuid.UUID, now time.Time, code string) (ok bool, err error) {
	err = q.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		ok, err = tx.Jobs.MarkDead(ctx, id, token, now, code)
		return err
	})
	return ok, err
}
