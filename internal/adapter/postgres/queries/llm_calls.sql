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
