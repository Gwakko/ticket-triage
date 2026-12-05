-- name: InsertClassification :execrows
INSERT INTO classifications (
  id, ticket_id, tier, provider, model_id, route_id, routing_version, fallback_depth,
  prompt_version, schema_version, copied_from, result, created_at
) VALUES (
  @id, @ticket_id, @tier, @provider, @model_id, @route_id, @routing_version, @fallback_depth,
  @prompt_version, @schema_version, @copied_from, @result, @created_at
)
ON CONFLICT (ticket_id, tier, prompt_version, schema_version) DO NOTHING;

-- name: ListClassificationsForTicket :many
SELECT * FROM classifications
WHERE ticket_id = @ticket_id AND prompt_version = @prompt_version AND schema_version = @schema_version
ORDER BY tier, id;
