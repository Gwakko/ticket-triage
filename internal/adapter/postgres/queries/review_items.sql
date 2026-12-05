-- name: InsertReviewItem :exec
INSERT INTO review_items (
  id, ticket_id, kind, priority, priority_rank, status, version, proposed, created_at
) VALUES (
  @id, @ticket_id, @kind, @priority, @priority_rank, 'open', 1, @proposed, @created_at
);
