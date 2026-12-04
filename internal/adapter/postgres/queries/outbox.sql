-- name: InsertOutboxEvent :exec
INSERT INTO outbox (id, event_type, aggregate_id, payload, created_at, next_attempt_at)
VALUES (@id, @event_type, @aggregate_id, @payload, @created_at, @created_at);

-- name: LockPendingOutbox :many
SELECT id, event_type, aggregate_id, payload, created_at, attempts
FROM outbox
WHERE published_at IS NULL AND next_attempt_at <= @now
ORDER BY created_at, id
LIMIT @max_rows
FOR UPDATE SKIP LOCKED;

-- name: MarkOutboxPublished :execrows
UPDATE outbox SET published_at = @now WHERE id = @id AND published_at IS NULL;

-- name: MarkOutboxFailed :execrows
UPDATE outbox
SET attempts = @attempts, next_attempt_at = @next_attempt_at, last_error = @last_error
WHERE id = @id AND published_at IS NULL;
