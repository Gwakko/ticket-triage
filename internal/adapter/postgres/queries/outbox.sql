-- name: InsertOutboxEvent :exec
INSERT INTO outbox (id, event_type, aggregate_id, payload, created_at, next_attempt_at)
VALUES (@id, @event_type, @aggregate_id, @payload, @created_at, @created_at);
