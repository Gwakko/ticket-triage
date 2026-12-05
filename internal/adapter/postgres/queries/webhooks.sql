-- name: InsertWebhookDelivery :execrows
INSERT INTO webhook_deliveries (id, event_id, recipient_id, status, attempts, next_attempt_at, created_at, updated_at)
VALUES (@id, @event_id, @recipient_id, 'pending', 0, @now, @now, @now)
ON CONFLICT (event_id, recipient_id) DO NOTHING;

-- name: LockDueWebhookDeliveries :many
SELECT d.id, d.recipient_id, d.attempts, d.event_id,
       o.event_type, o.aggregate_id, o.payload, o.created_at AS event_created_at
FROM webhook_deliveries d
JOIN outbox o ON o.id = d.event_id
WHERE d.status = 'pending' AND d.next_attempt_at <= @now
ORDER BY d.next_attempt_at, d.id
LIMIT @max_rows
FOR UPDATE OF d SKIP LOCKED;

-- name: LeaseWebhookDelivery :execrows
UPDATE webhook_deliveries
SET next_attempt_at = @until, updated_at = @now
WHERE id = @id AND status = 'pending';

-- name: MarkWebhookDelivered :execrows
UPDATE webhook_deliveries
SET status = 'delivered', attempts = @attempts, last_http_status = @http_status, last_error_code = NULL,
    delivered_at = @now, updated_at = @now
WHERE id = @id AND status = 'pending';

-- name: MarkWebhookRetry :execrows
UPDATE webhook_deliveries
SET attempts = @attempts, next_attempt_at = @next_attempt_at, last_http_status = sqlc.narg(http_status),
    last_error_code = @error_code, updated_at = @now
WHERE id = @id AND status = 'pending';

-- name: MarkWebhookDead :execrows
UPDATE webhook_deliveries
SET status = 'dead', attempts = @attempts, last_http_status = sqlc.narg(http_status),
    last_error_code = @error_code, updated_at = @now
WHERE id = @id AND status = 'pending';

-- name: InsertWebhookDeadLetter :exec
INSERT INTO webhook_dead_letters (delivery_id, event_id, recipient_id, reason, attempts, last_http_status, last_error_code, created_at)
VALUES (@delivery_id, @event_id, @recipient_id, @reason, @attempts, sqlc.narg(http_status), @error_code, @now);
