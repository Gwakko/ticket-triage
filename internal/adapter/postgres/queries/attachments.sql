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

-- name: ListAttachmentRecordsByTicket :many
SELECT * FROM attachments
WHERE ticket_id = @ticket_id
ORDER BY ordinal;

-- name: SaveAttachmentSanitized :execrows
UPDATE attachments SET
  sanitized_sha256 = @sanitized_sha256, sanitized_media_type = @sanitized_media_type,
  sanitized_width = @sanitized_width, sanitized_height = @sanitized_height, sanitized_size = @sanitized_size,
  sanitized_blob_key = @sanitized_blob_key, sanitizer_version = @sanitizer_version, animated = @animated,
  updated_at = @updated_at
WHERE id = @id AND state = 'pending';

-- name: MarkAttachmentRejected :execrows
UPDATE attachments SET state = 'rejected', reject_code = @reject_code, updated_at = @updated_at
WHERE id = @id AND state = 'pending';

-- name: MarkAttachmentSkipped :execrows
UPDATE attachments SET state = 'skipped', skip_code = @skip_code, updated_at = @updated_at
WHERE id = @id AND state = 'pending';

-- name: SetAttachmentOutcome :execrows
UPDATE attachments SET state = @state, final_verdict = @final_verdict, updated_at = @updated_at
WHERE id = @id AND state = 'pending' AND sanitized_sha256 IS NOT NULL;

-- name: GetAttachment :one
SELECT * FROM attachments WHERE id = @id;

-- name: SetAttachmentReviewState :execrows
UPDATE attachments SET state = @to_state, updated_at = @updated_at
WHERE id = @id AND state = @from_state;
