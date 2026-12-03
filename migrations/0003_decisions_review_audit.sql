-- +goose Up

CREATE TABLE decisions (
  id              uuid PRIMARY KEY,
  ticket_id       uuid NOT NULL UNIQUE REFERENCES tickets(id),
  outcome         text NOT NULL CHECK (outcome IN ('auto_handle','needs_approval','needs_human')),
  reasons         text[] NOT NULL,
  priority        text CHECK (priority IN ('critical','high','normal','low')),
  effective_tier  text,
  action          text NOT NULL,
  template_id     text,
  policy_version  text NOT NULL,
  policy_sha256   bytea NOT NULL,
  threshold_route text,
  routing_versions text[] NOT NULL DEFAULT '{}',
  created_at      timestamptz NOT NULL,
  CHECK ((outcome = 'auto_handle') = (cardinality(reasons) = 0)),
  CHECK ((outcome = 'auto_handle') = (priority IS NULL))
);

CREATE TABLE review_items (
  id                       uuid PRIMARY KEY,
  ticket_id                uuid NOT NULL UNIQUE REFERENCES tickets(id),
  kind                     text NOT NULL CHECK (kind IN ('needs_human','needs_approval')),
  priority                 text NOT NULL CHECK (priority IN ('critical','high','normal','low')),
  priority_rank            smallint NOT NULL,
  status                   text NOT NULL CHECK (status IN ('open','resolved')),
  version                  bigint NOT NULL DEFAULT 1,
  proposed                 jsonb NOT NULL,
  resolution               text CHECK (resolution IN ('approved','overridden')),
  final                    jsonb,
  attachment_verdicts      jsonb,
  resolved_by              text,
  resolved_at              timestamptz,
  note                     text NOT NULL DEFAULT '',
  resolve_idempotency_key  text,
  resolve_request_sha256   bytea,
  created_at               timestamptz NOT NULL,
  CHECK ((status = 'resolved') = (resolution IS NOT NULL AND final IS NOT NULL AND resolved_at IS NOT NULL))
);
CREATE INDEX review_open_queue ON review_items (priority_rank DESC, created_at, id) WHERE status = 'open';

CREATE TABLE audit_log (
  id             bigserial PRIMARY KEY,
  occurred_at    timestamptz NOT NULL,
  actor_type     text NOT NULL CHECK (actor_type IN ('system','api_key')),
  actor_id       text NOT NULL,
  action         text NOT NULL,
  ticket_id      uuid, review_id uuid, attachment_id uuid,
  details        jsonb NOT NULL DEFAULT '{}',
  CHECK (ticket_id IS NOT NULL OR review_id IS NOT NULL OR attachment_id IS NOT NULL)
);
CREATE INDEX audit_ticket ON audit_log (ticket_id, id);

-- +goose StatementBegin
CREATE FUNCTION audit_log_append_only() RETURNS trigger AS $$
BEGIN
  RAISE EXCEPTION 'audit_log is append-only';
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER audit_log_append_only
  BEFORE UPDATE OR DELETE ON audit_log
  FOR EACH ROW EXECUTE FUNCTION audit_log_append_only();

-- +goose Down

DROP TRIGGER audit_log_append_only ON audit_log;
DROP FUNCTION audit_log_append_only();
DROP TABLE audit_log;
DROP TABLE review_items;
DROP TABLE decisions;
