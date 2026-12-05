-- name: InsertLLMCall :exec
INSERT INTO llm_calls (
  id, ticket_id, step, stage, attachment_id, tier, provider, route_id, routing_version, fallback_depth,
  model_id, prompt_version, attempt, outcome, http_status, input_tokens, output_tokens,
  cache_read_tokens, latency_ms, provider_request_id, created_at
) VALUES (
  @id, @ticket_id, @step, @stage, @attachment_id, @tier, @provider, @route_id, @routing_version, @fallback_depth,
  @model_id, @prompt_version, @attempt, @outcome, @http_status, @input_tokens, @output_tokens,
  @cache_read_tokens, @latency_ms, @provider_request_id, @created_at
);

-- name: SumLLMCallTokens :one
SELECT COALESCE(SUM(input_tokens + output_tokens), 0)::bigint AS used FROM llm_calls WHERE ticket_id = @ticket_id;

-- name: RoutingVersionsSince :many
-- Routing versions of the calls made at or after @since, newest last call first (04 section 2.10;
-- index llm_calls_routing_recent).
SELECT routing_version, count(*)::bigint AS calls, max(created_at)::timestamptz AS last_call_at
FROM llm_calls
WHERE created_at >= @since
GROUP BY routing_version
ORDER BY max(created_at) DESC, routing_version;
