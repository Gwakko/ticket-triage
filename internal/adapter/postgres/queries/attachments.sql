-- name: InsertAttachment :exec
INSERT INTO attachments (
  id, ticket_id, ordinal, filename, declared_media_type, detected_media_type, original_sha256,
  original_size, width, height, animated, original_blob_key, state, created_at, updated_at
) VALUES (
  @id, @ticket_id, @ordinal, @filename, @declared_media_type, @detected_media_type, @original_sha256,
  @original_size, @width, @height, @animated, @original_blob_key, @state, @created_at, @updated_at
);

-- name: ListAttachmentsByTicket :many
SELECT id, ordinal, filename, state, final_verdict
FROM attachments
WHERE ticket_id = @ticket_id
ORDER BY ordinal;
