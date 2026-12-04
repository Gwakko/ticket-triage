-- name: InsertTicket :exec
INSERT INTO tickets (
  id, customer_id, channel, subject, body_text, attachment_count, submitted_by, idempotency_key,
  request_sha256, content_sha256, duplicate_of, status, cancel_requested_at, processing_deadline,
  version, created_at, updated_at, decided_at
) VALUES (
  @id, @customer_id, @channel, @subject, @body_text, @attachment_count, @submitted_by, @idempotency_key,
  @request_sha256, @content_sha256, @duplicate_of, @status, @cancel_requested_at, @processing_deadline,
  @version, @created_at, @updated_at, @decided_at
);

-- name: GetTicketByIdempotencyKey :one
SELECT * FROM tickets WHERE submitted_by = @submitted_by AND idempotency_key = @idempotency_key;

-- name: FindDuplicateTicket :one
SELECT id FROM tickets
WHERE customer_id = @customer_id AND content_sha256 = @content_sha256 AND created_at >= @since
ORDER BY created_at, id
LIMIT 1;

-- name: GetTicket :one
SELECT * FROM tickets WHERE id = @id;

-- name: GetTicketForUpdate :one
SELECT * FROM tickets WHERE id = @id FOR UPDATE;

-- name: UpdateTicketState :execrows
UPDATE tickets
SET status = @status,
    cancel_requested_at = @cancel_requested_at,
    decided_at = @decided_at,
    version = @version,
    updated_at = @updated_at
WHERE id = @id;
