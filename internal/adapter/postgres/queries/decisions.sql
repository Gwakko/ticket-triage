-- name: InsertDecision :exec
-- decisions.ticket_id is UNIQUE: a second finalization of a ticket fails here (03 section 8.2, the last line of defence).
INSERT INTO decisions (
  id, ticket_id, outcome, reasons, priority, effective_tier, action, template_id,
  policy_version, policy_sha256, threshold_route, routing_versions, created_at
) VALUES (
  @id, @ticket_id, @outcome, @reasons, @priority, @effective_tier, @action, @template_id,
  @policy_version, @policy_sha256, @threshold_route, @routing_versions, @created_at
);

-- name: GetDecisionByTicket :one
SELECT * FROM decisions WHERE ticket_id = @ticket_id;
