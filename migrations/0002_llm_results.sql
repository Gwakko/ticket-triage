-- +goose Up

CREATE TABLE image_analyses (
  id                 uuid PRIMARY KEY,
  sanitized_sha256   bytea NOT NULL,
  kind               text NOT NULL CHECK (kind IN ('analysis','adult_check')),
  route_fingerprint  bytea NOT NULL CHECK (length(route_fingerprint) = 32),
  provider           text NOT NULL,
  model_id           text NOT NULL,
  route_id           text NOT NULL,
  routing_version    text NOT NULL,
  prompt_version     text NOT NULL,
  schema_version     text NOT NULL,
  sanitizer_version  text NOT NULL,
  adult_content      text NOT NULL CHECK (adult_content IN ('safe','suggestive','uncertain','explicit')),
  adult_confidence   double precision NOT NULL CHECK (adult_confidence BETWEEN 0 AND 1),
  result             jsonb NOT NULL,
  created_at         timestamptz NOT NULL,
  UNIQUE (sanitized_sha256, route_fingerprint, prompt_version, schema_version, sanitizer_version)
);

CREATE TABLE attachment_analyses (
  attachment_id      uuid NOT NULL REFERENCES attachments(id),
  tier               text NOT NULL CHECK (tier IN ('fast','strong','adult_check')),
  image_analysis_id  uuid NOT NULL REFERENCES image_analyses(id),
  route_id           text NOT NULL,
  routing_version    text NOT NULL,
  fallback_depth     smallint NOT NULL DEFAULT 0,
  cache_hit          boolean NOT NULL,
  PRIMARY KEY (attachment_id, tier)
);

CREATE TABLE classifications (
  id               uuid PRIMARY KEY,
  ticket_id        uuid NOT NULL REFERENCES tickets(id),
  tier             text NOT NULL CHECK (tier IN ('fast','strong')),
  provider         text NOT NULL,
  model_id         text NOT NULL,
  route_id         text NOT NULL,
  routing_version  text NOT NULL,
  fallback_depth   smallint NOT NULL DEFAULT 0,
  prompt_version   text NOT NULL,
  schema_version   text NOT NULL,
  copied_from      uuid REFERENCES classifications(id),
  result           jsonb NOT NULL,
  created_at       timestamptz NOT NULL,
  UNIQUE (ticket_id, tier, prompt_version, schema_version)
);

CREATE TABLE llm_calls (
  id                   uuid PRIMARY KEY,
  ticket_id            uuid NOT NULL REFERENCES tickets(id),
  step                 text NOT NULL CHECK (step IN ('image','classify','adult_check')),
  stage                text NOT NULL CHECK (stage IN ('ticket_classify','ticket_escalate','image_analyze','image_escalate','image_adult_check')),
  attachment_id        uuid REFERENCES attachments(id),
  tier                 text NOT NULL,
  provider             text NOT NULL,
  route_id             text NOT NULL,
  routing_version      text NOT NULL,
  fallback_depth       smallint NOT NULL DEFAULT 0,
  model_id             text NOT NULL,
  prompt_version       text NOT NULL,
  attempt              smallint NOT NULL,
  outcome              text NOT NULL CHECK (outcome IN ('ok','invalid_output','refusal','max_tokens','timeout','rate_limited','overloaded','server_error','client_error','auth_error','network_error','circuit_open','budget_exceeded','route_budget_exceeded','capability_unsupported')),
  http_status          int,
  input_tokens         int NOT NULL DEFAULT 0,
  output_tokens        int NOT NULL DEFAULT 0,
  cache_read_tokens    int NOT NULL DEFAULT 0,
  latency_ms           int NOT NULL,
  provider_request_id  text,
  created_at           timestamptz NOT NULL
);
CREATE INDEX llm_calls_ticket ON llm_calls (ticket_id);
CREATE INDEX llm_calls_routing_recent ON llm_calls (created_at DESC, routing_version);

-- +goose Down

DROP TABLE llm_calls;
DROP TABLE classifications;
DROP TABLE attachment_analyses;
DROP TABLE image_analyses;
