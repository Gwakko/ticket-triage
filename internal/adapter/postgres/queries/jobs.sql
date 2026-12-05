-- name: InsertJob :exec
INSERT INTO jobs (id, kind, ticket_id, status, attempts, max_attempts, run_at, created_at, updated_at)
VALUES (@id, @kind, @ticket_id, @status, 0, @max_attempts, @run_at, @created_at, @created_at);

-- name: LeaseNextJob :one
-- Every time comes from the caller (port.Clock); the database clock is never read.
WITH next AS (
  SELECT jobs.id FROM jobs
  WHERE jobs.kind = @kind
    AND ((jobs.status = 'queued' AND jobs.run_at <= @now)
      OR (jobs.status = 'running' AND jobs.lease_until < @now))
  ORDER BY jobs.run_at, jobs.id
  FOR UPDATE SKIP LOCKED
  LIMIT 1
)
UPDATE jobs j
SET status = 'running',
    attempts = j.attempts + 1,
    lease_owner = @owner,
    lease_token = @token,
    lease_until = @lease_until,
    updated_at = @now
FROM next
WHERE j.id = next.id
RETURNING j.id, j.kind, j.ticket_id, j.attempts, j.max_attempts, j.run_at,
          j.lease_owner, j.lease_token, j.lease_until, j.last_error_code;

-- name: ExtendJobLease :execrows
UPDATE jobs
SET lease_until = @lease_until, updated_at = @now
WHERE id = @id AND lease_token = @token AND status = 'running';

-- name: RescheduleJob :one
-- attempts_delta is 0 for a counted failure and 1 for a failure that must not count.
UPDATE jobs
SET status = 'queued',
    run_at = @run_at,
    attempts = GREATEST(attempts - @attempts_delta::smallint, 0::smallint),
    last_error_code = @last_error_code,
    lease_owner = NULL,
    lease_token = NULL,
    lease_until = NULL,
    updated_at = @now
WHERE id = @id AND lease_token = @token AND status = 'running'
RETURNING ticket_id, attempts;

-- name: ReleaseJob :execrows
UPDATE jobs
SET status = 'queued',
    run_at = @now,
    attempts = GREATEST(attempts - 1, 0::smallint),
    lease_owner = NULL,
    lease_token = NULL,
    lease_until = NULL,
    updated_at = @now
WHERE id = @id AND lease_token = @token AND status = 'running';

-- name: CompleteJob :execrows
UPDATE jobs
SET status = 'done', updated_at = @now
WHERE id = @id AND lease_token = @token AND status = 'running';

-- name: MarkJobDead :one
UPDATE jobs
SET status = 'dead', last_error_code = @last_error_code, updated_at = @now
WHERE id = @id AND lease_token = @token AND status = 'running'
RETURNING ticket_id, attempts;

-- name: CancelQueuedJobsForTicket :execrows
UPDATE jobs
SET status = 'cancelled', updated_at = @now
WHERE ticket_id = @ticket_id AND status = 'queued';

-- name: HoldJobLease :one
-- Fencing read (03 section 5.2): the share lock keeps the lease from being taken over until the
-- transaction ends.
SELECT id FROM jobs
WHERE id = @id AND lease_token = @token AND status = 'running'
FOR SHARE;

-- name: CancelLeasedJob :execrows
UPDATE jobs
SET status = 'cancelled', updated_at = @now
WHERE id = @id AND lease_token = @token AND status = 'running';

-- name: CompleteJobWithCode :execrows
-- Used when the step failed but the job finished with a decision: the failure code stays on the job.
UPDATE jobs
SET status = 'done', last_error_code = @last_error_code, updated_at = @now
WHERE id = @id AND lease_token = @token AND status = 'running';
