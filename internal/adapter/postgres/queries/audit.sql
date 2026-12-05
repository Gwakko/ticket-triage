-- name: InsertAuditEntry :exec
INSERT INTO audit_log (occurred_at, actor_type, actor_id, action, ticket_id, review_id, attachment_id, details)
VALUES (@occurred_at, @actor_type, @actor_id, @action, @ticket_id, @review_id, @attachment_id, @details);

-- name: ListAuditByTicket :many
SELECT * FROM audit_log
WHERE ticket_id = @ticket_id AND id > @after_id
ORDER BY id
LIMIT @row_limit;
