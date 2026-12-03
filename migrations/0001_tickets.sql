-- +goose Up

CREATE TABLE tickets (
  id                   uuid PRIMARY KEY,
  customer_id          text NOT NULL CHECK (customer_id ~ '^[A-Za-z0-9._:-]{1,64}$'),
  channel              text NOT NULL CHECK (channel IN ('email','chat','web_form','mobile_app')),
  subject              text NOT NULL DEFAULT '',
  body_text            text NOT NULL,
  attachment_count     smallint NOT NULL CHECK (attachment_count BETWEEN 0 AND 5),
  submitted_by         text NOT NULL,
  idempotency_key      text NOT NULL,
  request_sha256       bytea NOT NULL CHECK (length(request_sha256) = 32),
  content_sha256       bytea NOT NULL CHECK (length(content_sha256) = 32),
  duplicate_of         uuid REFERENCES tickets(id),
  status               text NOT NULL CHECK (status IN ('queued','processing','auto_handled','in_review','resolved','cancelled')),
  cancel_requested_at  timestamptz,
  processing_deadline  timestamptz NOT NULL,
  version              bigint NOT NULL DEFAULT 1,
  created_at           timestamptz NOT NULL,
  updated_at           timestamptz NOT NULL,
  decided_at           timestamptz,
  CONSTRAINT tickets_idem_uniq UNIQUE (submitted_by, idempotency_key),
  CONSTRAINT tickets_text_or_attachment CHECK (btrim(body_text) <> '' OR attachment_count > 0)
);
CREATE INDEX tickets_dup_lookup ON tickets (customer_id, content_sha256, created_at DESC);
CREATE INDEX tickets_status_created ON tickets (status, created_at);

CREATE TABLE attachments (
  id                    uuid PRIMARY KEY,
  ticket_id             uuid NOT NULL REFERENCES tickets(id),
  ordinal               smallint NOT NULL CHECK (ordinal BETWEEN 0 AND 4),
  filename              text NOT NULL,
  declared_media_type   text NOT NULL,
  detected_media_type   text NOT NULL CHECK (detected_media_type IN ('image/jpeg','image/png','image/gif','image/webp')),
  original_sha256       bytea NOT NULL,
  original_size         bigint NOT NULL CHECK (original_size BETWEEN 1 AND 10485760),
  width                 int NOT NULL, height int NOT NULL,
  animated              boolean NOT NULL,
  original_blob_key     text NOT NULL,
  sanitized_sha256      bytea, sanitized_media_type text, sanitized_width int, sanitized_height int, sanitized_size bigint,
  sanitized_blob_key    text,
  sanitizer_version     text,
  state                 text NOT NULL CHECK (state IN ('pending','clear','restricted','quarantined','rejected','skipped')),
  reject_code           text CHECK (reject_code IN ('decode_failed','too_large_after_processing','processing_failed')),
  skip_code             text CHECK (skip_code IN ('image_too_small')),
  final_verdict         text CHECK (final_verdict IN ('safe','suggestive','uncertain','explicit')),
  created_at            timestamptz NOT NULL,
  updated_at            timestamptz NOT NULL,
  UNIQUE (ticket_id, ordinal),
  CHECK ((state = 'rejected') = (reject_code IS NOT NULL)),
  CHECK ((state = 'skipped') = (skip_code IS NOT NULL))
);
CREATE INDEX attachments_sanitized_sha ON attachments (sanitized_sha256);

-- +goose Down

DROP TABLE attachments;
DROP TABLE tickets;
