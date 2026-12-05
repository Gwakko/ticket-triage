-- name: FindImageAnalysis :one
SELECT * FROM image_analyses
WHERE sanitized_sha256 = @sanitized_sha256 AND route_fingerprint = @route_fingerprint
  AND prompt_version = @prompt_version AND schema_version = @schema_version
  AND sanitizer_version = @sanitizer_version AND kind = @kind;

-- name: InsertImageAnalysis :execrows
INSERT INTO image_analyses (
  id, sanitized_sha256, kind, route_fingerprint, provider, model_id, route_id, routing_version,
  prompt_version, schema_version, sanitizer_version, adult_content, adult_confidence, result, created_at
) VALUES (
  @id, @sanitized_sha256, @kind, @route_fingerprint, @provider, @model_id, @route_id, @routing_version,
  @prompt_version, @schema_version, @sanitizer_version, @adult_content, @adult_confidence, @result, @created_at
)
ON CONFLICT (sanitized_sha256, route_fingerprint, prompt_version, schema_version, sanitizer_version) DO NOTHING;

-- name: InsertAttachmentAnalysis :execrows
INSERT INTO attachment_analyses (
  attachment_id, tier, image_analysis_id, route_id, routing_version, fallback_depth, cache_hit
) VALUES (
  @attachment_id, @tier, @image_analysis_id, @route_id, @routing_version, @fallback_depth, @cache_hit
)
ON CONFLICT (attachment_id, tier) DO NOTHING;

-- name: ListAttachmentAnalysesForTicket :many
SELECT aa.attachment_id, aa.tier, aa.route_id AS level_route_id, aa.routing_version AS level_routing_version,
       aa.fallback_depth AS level_fallback_depth, aa.cache_hit,
       ia.kind, ia.sanitized_sha256, ia.route_fingerprint, ia.provider, ia.model_id, ia.prompt_version,
       ia.schema_version, ia.sanitizer_version, ia.result
FROM attachment_analyses aa
JOIN attachments a ON a.id = aa.attachment_id
JOIN image_analyses ia ON ia.id = aa.image_analysis_id
WHERE a.ticket_id = @ticket_id
  AND ((ia.kind = 'analysis' AND ia.prompt_version = @analysis_prompt AND ia.schema_version = @analysis_schema)
    OR (ia.kind = 'adult_check' AND ia.prompt_version = @adult_prompt AND ia.schema_version = @adult_schema))
ORDER BY a.ordinal, aa.tier;

-- name: ListAllAttachmentAnalysesForTicket :many
SELECT aa.attachment_id, aa.tier, aa.route_id AS level_route_id, aa.routing_version AS level_routing_version,
       aa.fallback_depth AS level_fallback_depth, aa.cache_hit,
       ia.kind, ia.sanitized_sha256, ia.route_fingerprint, ia.provider, ia.model_id, ia.prompt_version,
       ia.schema_version, ia.sanitizer_version, ia.result
FROM attachment_analyses aa
JOIN attachments a ON a.id = aa.attachment_id
JOIN image_analyses ia ON ia.id = aa.image_analysis_id
WHERE a.ticket_id = @ticket_id
ORDER BY a.ordinal, aa.tier;
