-- name: InsertReviewItem :exec
INSERT INTO review_items (
  id, ticket_id, kind, priority, priority_rank, status, version, proposed, created_at
) VALUES (
  @id, @ticket_id, @kind, @priority, @priority_rank, 'open', 1, @proposed, @created_at
);

-- name: GetReviewItem :one
SELECT * FROM review_items WHERE id = @id;

-- name: GetReviewItemForUpdate :one
SELECT * FROM review_items WHERE id = @id FOR UPDATE;

-- name: GetReviewItemByTicket :one
SELECT * FROM review_items WHERE ticket_id = @ticket_id;

-- name: ResolveReviewItem :execrows
UPDATE review_items SET
  status = 'resolved', version = @version, resolution = @resolution, final = @final,
  attachment_verdicts = @attachment_verdicts, resolved_by = @resolved_by, resolved_at = @resolved_at,
  note = @note, resolve_idempotency_key = @resolve_idempotency_key, resolve_request_sha256 = @resolve_request_sha256
WHERE id = @id AND status = 'open';

-- name: ListOpenReviews :many
-- Queue order of 04 section 2.4: priority_rank DESC, created_at ASC, id ASC (index review_open_queue).
SELECT r.*, COALESCE(d.reasons, '{}')::text[] AS reasons
FROM review_items r
LEFT JOIN decisions d ON d.ticket_id = r.ticket_id
WHERE r.status = 'open'
  AND (sqlc.narg(priority)::text IS NULL OR r.priority = sqlc.narg(priority)::text)
  AND (sqlc.narg(after_rank)::smallint IS NULL
       OR r.priority_rank < sqlc.narg(after_rank)::smallint
       OR (r.priority_rank = sqlc.narg(after_rank)::smallint
           AND (r.created_at > sqlc.narg(after_at)::timestamptz
                OR (r.created_at = sqlc.narg(after_at)::timestamptz AND r.id > sqlc.narg(after_id)::uuid))))
ORDER BY r.priority_rank DESC, r.created_at ASC, r.id ASC
LIMIT @row_limit;

-- name: ListResolvedReviews :many
-- Queue order of 04 section 2.4: resolved_at DESC, id DESC.
SELECT r.*, COALESCE(d.reasons, '{}')::text[] AS reasons
FROM review_items r
LEFT JOIN decisions d ON d.ticket_id = r.ticket_id
WHERE r.status = 'resolved'
  AND (sqlc.narg(priority)::text IS NULL OR r.priority = sqlc.narg(priority)::text)
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR r.resolved_at < sqlc.narg(after_at)::timestamptz
       OR (r.resolved_at = sqlc.narg(after_at)::timestamptz AND r.id < sqlc.narg(after_id)::uuid))
ORDER BY r.resolved_at DESC, r.id DESC
LIMIT @row_limit;
