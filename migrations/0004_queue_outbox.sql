-- +goose Up

CREATE TABLE jobs (
  id               uuid PRIMARY KEY,
  kind             text NOT NULL CHECK (kind IN ('process_ticket')),
  ticket_id        uuid NOT NULL REFERENCES tickets(id),
  status           text NOT NULL CHECK (status IN ('queued','running','done','dead','cancelled')),
  attempts         smallint NOT NULL DEFAULT 0,
  max_attempts     smallint NOT NULL,
  run_at           timestamptz NOT NULL,
  lease_owner      text,
  lease_token      uuid,
  lease_until      timestamptz,
  last_error_code  text,
  created_at       timestamptz NOT NULL,
  updated_at       timestamptz NOT NULL
);
CREATE UNIQUE INDEX jobs_one_active_per_ticket ON jobs (ticket_id) WHERE status IN ('queued','running');
CREATE INDEX jobs_ready ON jobs (run_at) WHERE status = 'queued';
CREATE INDEX jobs_expired ON jobs (lease_until) WHERE status = 'running';

CREATE TABLE outbox (
  id               uuid PRIMARY KEY,
  event_type       text NOT NULL,
  aggregate_id     uuid NOT NULL,
  payload          jsonb NOT NULL,
  created_at       timestamptz NOT NULL,
  published_at     timestamptz,
  attempts         int NOT NULL DEFAULT 0,
  next_attempt_at  timestamptz NOT NULL,
  last_error       text
);
CREATE INDEX outbox_pending ON outbox (next_attempt_at) WHERE published_at IS NULL;

CREATE TABLE webhook_deliveries (
  id               uuid PRIMARY KEY,
  event_id         uuid NOT NULL REFERENCES outbox(id),
  recipient_id     text NOT NULL,
  status           text NOT NULL CHECK (status IN ('pending','delivered','dead')),
  attempts         int NOT NULL DEFAULT 0,
  next_attempt_at  timestamptz NOT NULL,
  last_http_status int,
  last_error_code  text,
  delivered_at     timestamptz,
  created_at       timestamptz NOT NULL,
  updated_at       timestamptz NOT NULL,
  UNIQUE (event_id, recipient_id)
);
CREATE INDEX webhook_deliveries_due ON webhook_deliveries (next_attempt_at) WHERE status = 'pending';

CREATE TABLE webhook_dead_letters (
  delivery_id      uuid PRIMARY KEY REFERENCES webhook_deliveries(id),
  event_id         uuid NOT NULL,
  recipient_id     text NOT NULL,
  reason           text NOT NULL CHECK (reason IN ('max_attempts','rejected_by_recipient','payload_too_large','recipient_removed','blocked_address')),
  attempts         int NOT NULL,
  last_http_status int,
  last_error_code  text,
  created_at       timestamptz NOT NULL
);

-- +goose Down

DROP TABLE webhook_dead_letters;
DROP TABLE webhook_deliveries;
DROP TABLE outbox;
DROP TABLE jobs;
