-- name: InsertAuditEntry :exec
INSERT INTO audit_log (occurred_at, actor_type, actor_id, action, ticket_id, review_id, attachment_id, details)
VALUES (@occurred_at, @actor_type, @actor_id, @action, @ticket_id, @review_id, @attachment_id, @details);
