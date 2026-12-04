-- name: InsertJob :exec
INSERT INTO jobs (id, kind, ticket_id, status, attempts, max_attempts, run_at, created_at, updated_at)
VALUES (@id, @kind, @ticket_id, @status, 0, @max_attempts, @run_at, @created_at, @created_at);
