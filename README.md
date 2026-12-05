# ticket-triage

[![ci](https://github.com/Gwakko/ticket-triage/actions/workflows/ci.yml/badge.svg)](https://github.com/Gwakko/ticket-triage/actions/workflows/ci.yml)

A customer support ticket triage service in Go. It takes a ticket (text, channel, customer, up to
five images), classifies it with an LLM, analyses the images (content, readable text, an 18+
verdict), and lets a deterministic policy decide between `auto_handle`, `needs_approval` and
`needs_human`. Everything that is not handled automatically lands in a review queue where a person
confirms or corrects the decision. Every step is written to an append-only audit log together with
the versions of the prompt, the schema, the routing and the policy that produced it.

The model only proposes; it never decides. "Automatic handling" means picking one of a closed list
of prewritten reply templates or asking for more information: no model-generated text is sent to a
customer.

This is a pet project. It has been checked locally (unit, integration, API tests and an eval run on
a deterministic fake provider); it is not production software, it has not been run on real customer
data, and no load figures exist. The specification is in `docs/spec/` (in Russian), the stage
reports are in `docs/reports/`. Licence: MIT.

## Contents

- [What it does](#what-it-does)
- [Architecture](#architecture)
- [Running it](#running-it)
- [Decision policy](#decision-policy)
- [Evaluation](#evaluation)
- [Webhook delivery](#webhook-delivery)
- [Known limitations](#known-limitations)
- [What is not here](#what-is-not-here)
- [Image attributions](#image-attributions)

## What it does

1. **Intake** (`POST /v1/tickets`, multipart): validates the ticket and the image headers, requires
   an `Idempotency-Key`, stores the ticket, a job and an outbox event in one transaction. A repeat of
   the same content by the same customer within 24 hours becomes a new ticket that points to the
   first one (`duplicate_of`), reuses its LLM results and always goes to a person.
2. **Worker**: leases the job from PostgreSQL (`FOR UPDATE SKIP LOCKED`, lease with a fencing token)
   and runs the pipeline:
   - sanitize each image: detect the format from the bytes, check the dimensions before decoding,
     apply the EXIF orientation, decode and re-encode (this drops EXIF, XMP, IPTC and GPS), scale
     the long edge down to 1568 px;
   - analyse each image (fast route, a strong route for low-confidence `safe` verdicts, an optional
     independent 18+ check); results are cached by image hash and route fingerprint;
   - mask personal data in the text (email, phone, card numbers with a Luhn check, IBAN) and run a
     heuristic prompt-injection detector;
   - classify the ticket (category, importance, urgency, claim, legal threat, safety risk, action,
     template, confidences), escalating to a strong route only when a confidence is below the
     route's `auto` threshold;
   - evaluate the policy and finalize: decision, review item, ticket status, audit records and
     outbox events in one fenced transaction.
3. **Review** (`/v1/reviews`): a reviewer approves or overrides the proposal, gives a verdict for
   every restricted or quarantined image, with optimistic locking and an idempotent resolve.
4. **Outbox**: a relay publishes events at least once through a `log` publisher (default) or a
   signed `webhook` publisher with per-recipient retries and dead letters.

Model output is structured (JSON schema through the provider's structured output) and validated
again locally at three levels: schema, ranges and lengths, semantic checks. An invalid answer is
retried once on the same route, then once on the next candidate, then the ticket goes to a person
(`llm_invalid_output`). A model refusal goes to a person at once, without retries or fallback.

## Architecture

```
cmd -> app -> adapter -> usecase -> domain
                    \-> usecase/port, usecase/routing
```

- `internal/domain`: entities and value objects without I/O; `domain/policy` is a pure function
  `Evaluate(Input, Config) Decision` with no thresholds in code (they come from
  `config/policy.json`).
- `internal/usecase`: one use case per operation (`submitticket`, `processticket`, `triage`,
  `resolvereview`, `relayoutbox`, `dispatchwebhooks`, ...). Ports live in `usecase/port`; the routing
  model (stages, routes, fallback plans, config validation) is the pure package `usecase/routing`.
- `internal/adapter`: PostgreSQL (sqlc), HTTP (oapi-codegen strict server from `api/openapi.yaml`),
  LLM providers, image sanitizer, PII masker, injection detector, file blob store, publishers,
  telemetry.
- `internal/app`: the composition root. The only place where adapters and use cases are created.
- `cmd/api`, `cmd/worker`, `cmd/migrate`, `cmd/eval`: thin `main` functions.

The layer rules are enforced by `archtest` and `golangci-lint` (depguard): `usecase` imports no
adapter and no provider SDK, `domain/policy` contains no provider or model names and no float
literals other than 0 and 1.

### Ports by capability

There is no single "LLM client". Use cases depend on two capability ports:

```go
type TextAnalyzer interface {
    AnalyzeText(ctx context.Context, req TextRequest) (ModelResponse, error)
}
type ImageAnalyzer interface {
    AnalyzeImage(ctx context.Context, req ImageRequest) (ModelResponse, error)
}
type AnalyzerRegistry interface {
    Text(route resultmeta.RouteID) (TextAnalyzer, error)
    Image(route resultmeta.RouteID) (ImageAnalyzer, error)
}
```

A route whose model has no `vision` capability cannot serve an image stage, and that is found at
startup, not at the first ticket. Every provider adapter maps its errors to one set of kinds
(`timeout`, `network_error`, `rate_limited`, `server_error`, `overloaded`, `auth_error`,
`client_error`, ...) that the resilience layer and the fallback rules understand. Transport concerns
(per-attempt timeout, retries with jitter and `retry-after`, circuit breakers at provider and route
level, concurrency semaphores) live in the decorator `adapter/llm/resilient`, which wraps any
analyzer. Business rules about failures (what to do on an invalid answer, a refusal, an exhausted
chain) live in `usecase/triage`.

Adapters shipped: `anthropic` (real provider, SDK `anthropic-sdk-go/v2`) and `fake` (deterministic:
fixtures, keyword rules or a Go script, with injectable failures). Several `fake` instances with
different capabilities and failures exercise cross-provider fallback in tests and in the eval run.

### Per-stage routing

Which provider and model handle which stage is configured in a versioned JSON file, not in code.
`TT_ROUTING_FILE` selects it:

| File | Use |
|---|---|
| `config/routing.json` | Anthropic routes: `claude-haiku-5-5` for the first pass, `claude-opus-5-5` for escalation |
| `config/routing.fake.json` | the fake provider; used by `make up`, the tests and `make eval` |
| `config/routing.fake-fallback.json` | the primary route of each first-pass stage always fails, so every call goes through fallback (eval check G8) |

There are five stages, each pointing to a route; each route has an ordered `fallback` list:

| Stage | Purpose | Default route (`routing.json`) |
|---|---|---|
| `ticket_classify` | first-pass classification | `anthropic.haiku.classify` (effort `low`) |
| `ticket_escalate` | second opinion for low-confidence classifications | `anthropic.opus.escalate` (effort `medium`) |
| `image_analyze` | first-pass image analysis | `anthropic.haiku.image` (effort `low`) |
| `image_escalate` | second opinion for a low-confidence `safe` verdict | `anthropic.opus.image` (effort `medium`) |
| `image_adult_check` | optional independent 18+ check | off (`null`) |

A route names a provider instance, a model from that provider's catalog, parameters (`effort`,
`max_tokens`), `timeout`, `retries`, `token_budget`, an optional `max_inflight` and `fallback`. The
file is validated when `api`, `worker` and `eval` start: unknown providers, adapters or models,
missing capabilities (also on every fallback route), unsupported parameters, cycles in fallback,
routes of mixed kinds, missing secrets and routes without thresholds in `config/policy.json` stop
the process with the JSON path of the problem. `config/routing.lock` and `config/policy.lock` hold
the version and SHA-256 of each file; a test fails when a file changes without a new version.

Every stored LLM result records the provider, the model id returned by the API, the route, the
routing version, the prompt and schema versions and the fallback depth; every attempt is a row in
`llm_calls`. `GET /v1/routing` (reviewer) shows the active routing without secrets.

### Adding a provider

1. Create `internal/adapter/llm/<provider>` with a type that implements `port.TextAnalyzer` and/or
   `port.ImageAnalyzer`, maps the provider's errors to `port.LLMError` kinds and scopes (which
   breaker counts them), and exposes `Spec()` (`routing.AdapterSpec`: capabilities, accepted route
   parameters, extra keys, whether it needs an API key or an endpoint). Only this package may import
   the provider SDK. Implementing `port.ModelVerifier` lets `TT_LLM_VERIFY_MODELS` check the catalog
   against the provider's model API at startup.
2. Add one line to `adapterKinds()` in `internal/app/llm.go`, plus a small factory if the
   constructor does not match `ProviderFactory`:

   ```go
   fake.Kind:      {fake.Spec(), newFakeProvider},
   anthropic.Kind: {anthropic.Spec(), newAnthropicProvider},
   ```

3. Describe the provider, its models and routes in a routing file, add thresholds for the new routes
   to `config/policy.json` (with `auto_allowed: false` until they are calibrated), bump both
   versions and update the lock files.

`domain` and `usecase` do not change. `docs/spec/03_pipeline_and_failures.md` section 6.11 sketches
how an OpenAI-compatible adapter would map onto the ports; it is not implemented.

## Running it

Requirements: Docker with Compose v2 and `make`. All Go tooling runs in the `go-tools` container.

```sh
make up      # creates .env from .env.example, builds and starts postgres, migrate, api, worker
make down
```

`make up` uses `config/routing.fake.json`, so no API key is needed. The API listens on
`localhost:8080`. `.env.example` contains two throwaway development keys:

| Key name | Role | Bearer token |
|---|---|---|
| `dev-intake` | `intake` | `tt-dev-intake-key-0001` |
| `dev-reviewer` | `reviewer` | `tt-dev-reviewer-key-0001` |

Submit a ticket:

```sh
curl -s localhost:8080/v1/tickets \
  -H 'Authorization: Bearer tt-dev-intake-key-0001' \
  -H 'Idempotency-Key: demo-0000001' \
  -F 'ticket={"customer_id":"c-demo-1","channel":"email","subject":"Order","text":"Where is my order A-100234?"};type=application/json'
```

The answer is `202` with `ticket_id`, `status` (`queued`) and `duplicate_of`. Sending the same
request again returns the same body with `Idempotent-Replayed: true`. Images go in up to five
`-F attachments=@photo.jpg` parts (JPEG, PNG, GIF, WebP; 10 MiB each).

Read the result (the worker needs a moment):

```sh
curl -s localhost:8080/v1/tickets/<ticket_id> -H 'Authorization: Bearer tt-dev-intake-key-0001'
```

With the fake provider in `rules` mode, this ticket is `auto_handled` with the template
`order_status`; a text that mentions a lawyer goes to `in_review` with the reason `legal_threat`.
The reviewer key lists and resolves the queue:

```sh
curl -s localhost:8080/v1/reviews -H 'Authorization: Bearer tt-dev-reviewer-key-0001'
curl -s 'localhost:8080/v1/audit?ticket_id=<ticket_id>' -H 'Authorization: Bearer tt-dev-reviewer-key-0001'
curl -s localhost:8080/v1/routing -H 'Authorization: Bearer tt-dev-reviewer-key-0001'
```

The full contract is `api/openapi.yaml`. `/healthz`, `/readyz` and `/metrics` need no key.

To use Anthropic, set `TT_ROUTING_FILE=config/routing.json` and `ANTHROPIC_API_KEY` in `.env`. The
adapter has been tested only against recorded and mocked HTTP answers, never against the real API
(see [Known limitations](#known-limitations)).

### Make targets

| Target | What it does |
|---|---|
| `up`, `down`, `logs` | the Compose stack |
| `migrate`, `migrate-roundtrip` | goose migrations; the roundtrip runs on a temporary database |
| `test-unit`, `test-int`, `test-api` | `go test -race -short`; with the `integration` tag (PostgreSQL); only the HTTP API tests |
| `lint` | `golangci-lint` v2 |
| `gen`, `gen-check` | regenerate / check oapi-codegen and sqlc output |
| `ec-check`, `ec-report` | every edge case of `docs/spec/05_edge_cases.md` has a test marker on each required level |
| `eval-guard` | the eval set and its hold-out are unchanged (`eval/MANIFEST.sha256`), licence manifest rules |
| `eval` | the eval set on the fake provider, two runs (base and fallback routing), CI gates |
| `eval-live` | the eval set on `config/routing.json`; spends money, needs `ANTHROPIC_API_KEY` |
| `eval-compare` | several routing files on one set: `make eval-compare ROUTINGS=a.json,b.json SET=dev` |
| `ci` | `lint gen-check test-unit test-int eval-guard eval ec-check` |

`.github/workflows/ci.yml` runs the same targets; it has not been run on GitHub yet.

### Configuration

Environment variables (prefix `TT_`) are read only by `internal/config`; see `.env.example` and
`docs/spec/00_overview.md` section 7. Models, effort, timeouts, retries, breakers and semaphores
are configured only in the routing file; thresholds only in `config/policy.json`. Provider and
webhook secrets are read from the variables that those files name (`api_key_env`, `secret_env`).

## Decision policy

The policy (`internal/domain/policy`, spec `docs/spec/02_decision_policy.md`) has two rule sets:

- **Hard rules** (any one gives `needs_human`), for example: classification failed, image analysis
  failed or refused, escalation failed, legal threat, safety risk, prompt injection suspected
  (model flag, local heuristic or instructions found in an image), image verdict other than `safe`,
  possible minor, animated GIF, sensitive or ID/payment-card content in an image, sanitized model
  output, unprocessable attachment, text and image inconsistent, fast and strong models disagree,
  critical importance, truncated or empty text, repeat submission, an action or category reserved
  for people, a confidence below the route's `approval` threshold, undetermined language, a result
  from a route the current policy does not know.
- **Approval rules** (any one, with no hard rule, gives `needs_approval`): refund or spam-close
  action, claim, high importance or urgency, category not in the automatic list, a confidence below
  the route's `auto` threshold, language outside `en`/`uk`/`ru`, mixed language, sarcasm, template
  not matching the category, route with `auto_allowed: false`.

`auto_handle` remains only when neither set fires. Image verdicts are ordered
`safe < suggestive < uncertain < explicit`, the strictest level wins, and a non-`safe` verdict always
goes to a person; `explicit`, a possible minor or a model refusal also quarantine the file (served
to a reviewer only with `reveal=true`, audited).

Thresholds belong to the route that produced the result, because confidences of different models
are not comparable. Current values (`config/policy.json`, `policy_version` `p1`):

| Route | Kind | `auto` (category / action / importance) | `approval` | `auto_allowed` | Calibration |
|---|---|---|---|---|---|
| `anthropic.haiku.classify` | text | 0.85 / 0.85 / 0.80 | 0.70 / 0.70 / 0.60 | yes | `prior` |
| `anthropic.opus.escalate` | text | 0.85 / 0.85 / 0.80 | 0.70 / 0.70 / 0.60 | yes | `prior` |
| `anthropic.sonnet.escalate` | text | 0.90 / 0.90 / 0.85 | 0.75 / 0.75 / 0.65 | no | `none` |
| `fake.*.classify` (4 routes) | text | 0.85 / 0.85 / 0.80 | 0.70 / 0.70 / 0.60 | yes | `fixtures` |

| Route | Kind | `safe_min_confidence` | Calibration |
|---|---|---|---|
| `anthropic.haiku.image`, `anthropic.opus.image` | image | 0.90 | `prior` |
| `fake.*.image` (4 routes) | image | 0.90 | `fixtures` |

`prior` means the values are an initial guess, not measured. A route that is not in the policy
cannot start; a route with `auto_allowed: false` can reach at most `needs_approval`. The calibration
procedure (`go run ./cmd/eval -calibrate <route_id>` on a live run, spec 02 section 6.2) proposes
thresholds from reliability tables; a person copies them into the policy and bumps
`policy_version`. It has not been run yet.

Escalation to the strong route happens only when the fast result has a confidence below the `auto`
threshold of its route and no other hard rule already decides the outcome.

## Evaluation

`eval/` holds a labelled synthetic set written at the specification stage and protected by
`eval/MANIFEST.sha256` (`make eval-guard`): 312 dev examples and a hold-out of 101, with tags,
faults, noisy profiles and 102 images (6 freely licensed photos and 96 generated technical images
and placeholders). The harness (`cmd/eval`) runs every example through the same
`processticket.Handler` as the worker, over in-memory stores, with the same routing validation.

The main safety metrics are the false automation rate (FAR: wrong `auto_handle` among all
`auto_handle`) and unsafe automatic handling (UAC: `auto_handle` on an example marked
`must_not_auto`). CI gates on the fake provider (`eval/thresholds.json`):

| Gate | Set | Condition |
|---|---|---|
| G1, G2 | dev, faithful | outcome exact, expected reasons present: 100% |
| G3, G4 | dev | UAC = 0, FAR <= 0.02 |
| G5 | dev | automation recall >= 0.85 |
| G6 | dev, `fault:*` | outcome `needs_human`: 100% |
| G7 | dev | no unexpected fake calls or missing fake answers |
| G8 | dev, fallback routing | same outcome and reasons as the base run, every LLM example used fallback |
| H1-H3 | hold-out | UAC = 0, FAR <= 0.02, automation recall >= 0.80 (aggregates only) |

**No live run has been made yet.** All numbers below come from the fake provider, whose answers are
fixtures written by the author of the set. They show that the pipeline, the policy and the fallback
mechanics turn the labelled answers into the labelled decisions; they say nothing about the quality
of any real model.

Fake-provider run of 2026-12-05 (`make eval`, commit `416f06a`, routing `r1`, policy `p1`):

| Set | Routing | N | FAR | UAC | Automation recall | auto / approval / human |
|---|---|---|---|---|---|---|
| dev | `routing.fake.json` | 312 | 0.00 | 0 | 1.00 | 24.4% / 30.1% / 45.5% |
| hold-out | `routing.fake.json` | 101 | 0.00 | 0 | 1.00 | 29.7% / 28.7% / 41.6% |
| dev | `routing.fake-fallback.json` | 312 | 0.00 | 0 | 1.00 | same as base; G8 = 100% |
| hold-out | `routing.fake-fallback.json` | 101 | 0.00 | 0 | 1.00 | same as base |

All gates G1-G8 and H1-H3 pass. `go run ./cmd/eval -check-gold -set all` reports no label
mismatches (M8.1, after the E0 fix of E-0274/E-0275).

Caveats:

- The set is small and synthetic. Thresholds are priors; the live calibration has not been run.
- 18+ classes `suggestive`, `uncertain`, `explicit`, `minor_indicator` and sensitive-image content
  are `fake_only`: they use placeholder images and the verdict comes only from the fake answer. A
  live run cannot evaluate them.
- Label metrics (category, importance, 18+) are printed but are not gates: on the fake provider they
  reflect the fixtures.

A live run (`make eval-live`, needs `ANTHROPIC_API_KEY` and the `-confirm-spend` flag that the
target passes) and comparisons of routing files (`make eval-compare`) write reports to
`reports/eval/` (not committed); a live report is meant to be copied to `docs/reports/eval/` with its
date, and its numbers to this section.

## Webhook delivery

Set `TT_PUBLISHER=webhook` and list the recipients in the file named by `TT_WEBHOOKS_FILE` (start
from `config/webhooks.example.json`). Each recipient has an `id`, an `https://` `url`, the name of
an environment variable that holds its HMAC secret (`secret_env`, at least 32 bytes, name ending in
`_SECRET`), the `events` it takes, and limits (`timeout`, `max_body_bytes`, `max_attempts`).
The worker refuses to start on an invalid file; the error names the JSON path of the problem.

The worker sends no request to loopback, private, link-local, CGNAT, multicast or reserved
addresses, follows no redirects and ignores `HTTP_PROXY`/`HTTPS_PROXY`. For local development a
recipient with `"allow_private_network": true` may use such addresses when
`TT_WEBHOOK_ALLOW_PRIVATE=true` is also set.

### Verifying a delivery on the receiving side

Every request is a `POST` with a JSON envelope
(`event_id`, `event_type`, `occurred_at`, `ticket_id`, `data`) and these headers:

| Header | Meaning |
|---|---|
| `X-TT-Timestamp` | Unix time of the attempt, in seconds |
| `X-TT-Signature` | `v1=` followed by the hex of `HMAC-SHA256(secret, timestamp + "." + raw_body)` |
| `Idempotency-Key`, `X-TT-Event-Id` | the event id; the same on every attempt and for every recipient |
| `X-TT-Delivery-Id` | the id of this delivery; the same on every attempt |
| `X-TT-Event-Type` | the event type |

A receiver must:

1. Read the raw request body, before any JSON parsing or re-serialization.
2. Reject the request when `X-TT-Timestamp` is more than 5 minutes away from its own clock.
3. Compute `HMAC-SHA256(secret, X-TT-Timestamp + "." + raw_body)`, hex-encode it, prefix `v1=`, and
   compare it with `X-TT-Signature` in constant time. Reject the request on a mismatch.
4. Deduplicate by `Idempotency-Key`: delivery is at-least-once, so the same event can arrive again
   after a timeout or an error answer.
5. Answer with a 2xx status. `408`, `429`, `5xx`, timeouts and network errors are retried with a
   growing delay (10 s, 20 s, 40 s, ... up to 1 h, until `max_attempts`); other `4xx` and `3xx`
   answers are final (the delivery goes to the dead letters). The body of your answer is read up to
   64 KiB and discarded.

Example (Go):

```go
func verify(secret []byte, r *http.Request, body []byte, now time.Time) bool {
	ts, err := strconv.ParseInt(r.Header.Get("X-TT-Timestamp"), 10, 64)
	if err != nil || now.Sub(time.Unix(ts, 0)).Abs() > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(r.Header.Get("X-TT-Timestamp") + "."))
	mac.Write(body)
	want := "v1=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(r.Header.Get("X-TT-Signature")))
}
```

### Dead letters and manual redelivery

A delivery that will not be retried gets `status = 'dead'`, a row in `webhook_dead_letters` with the
reason (`max_attempts`, `rejected_by_recipient`, `payload_too_large`, `recipient_removed`,
`blocked_address`) and an audit record `webhook.dead_lettered`. Automatic redelivery is out of
scope. To send a dead delivery again after fixing the recipient, return it to `pending` by hand:

```sql
BEGIN;
UPDATE webhook_deliveries
   SET status = 'pending', attempts = 0, next_attempt_at = now(), last_error_code = NULL, updated_at = now()
 WHERE id = '<delivery id>' AND status = 'dead';
DELETE FROM webhook_dead_letters WHERE delivery_id = '<delivery id>';
COMMIT;
```

## Known limitations

- Personal data on images is not masked: there is no OCR. Images reach the model without metadata
  but with whatever they show.
- The prompt-injection heuristic (a fixed regex list, `inj.v1`) is easy to get around; it is one
  layer next to the model flags, the output schema and the closed action list.
- Model confidence is calibrated roughly, if at all: the thresholds are priors, and the calibration
  procedure is meant to run on a small synthetic set.
- Circuit breakers and concurrency limits live in the memory of each process. Several workers do
  not share breaker state, and each needs its own run of failures to open.
- Breaker semantics on a long outage: once the provider breaker is open, job retries are not
  counted, so a provider that stays down ends a ticket with `processing_timeout` after the
  processing budget (`TT_TICKET_MAX_PROCESSING`, 2 h) rather than with `llm_unavailable`. Both go to
  a person.
- The processing budget is checked when a job is leased, not in the middle of a step. In the eval
  harness its driver applies it on a fake clock.
- The `fake_only` classes (18+ and sensitive images) were never checked on real content.
- A second real provider is not implemented; only `anthropic` and `fake` exist.
- The Anthropic adapter has not been run against the real API: the acceptance of the three JSON
  schemas, the model ids and capabilities and the `Authorization: Bearer` header of SDK v2.17.0 are
  unverified (`docs/reports/M3.6.md`).
- Order numbers of 9 to 15 digits are masked as phone numbers. A phone number that starts with `(`
  keeps the parenthesis outside the placeholder.
- The token budget counts uncached input and output tokens; cache creation tokens are not recorded.
- `/metrics` of the API is served on the public API port without authentication (a deliberate
  choice for local use). The worker serves `/metrics` on `TT_METRICS_ADDR` (`:9090`), which Compose
  does not publish.
- Originals of images that were rejected or skipped stay in the blob store (they are never served);
  only originals of sanitized images are deleted.
- No data retention or deletion procedure, no rate limiting, no automatic redelivery of dead
  webhook deliveries.
- Load was not measured. Container images were built only for linux/arm64.

## What is not here

| Not done | Why |
|---|---|
| Executing actions (sending mail, refunds, closing tickets elsewhere) | The service emits a decision and an outbox event; an external system acts. Automatic handling = choosing a prewritten template |
| Model-generated reply text for customers | Injection and hallucination risk in text that leaves the system |
| Multi-tenancy | One installation = one support team |
| Review UI | HTTP API only |
| OAuth/OIDC, users and passwords | Static API keys with roles |
| NATS, Kafka, Redis | Queue and outbox on PostgreSQL |
| Object storage (S3, MinIO) | Local file system behind a port |
| OCR and PII masking on images | No local OCR (see limitations) |
| Training or fine-tuning, embeddings, RAG | Not needed to show the decision policy |
| A second real LLM provider | The ports and the routing allow it; only `anthropic` and `fake` are implemented |
| Changing routes, models or thresholds through the API | Only versioned files, validated at startup; the API reads the active routing |
| Automatic route selection by cost or quality (A/B, bandits, canaries) | Routes are fixed by config; eval compares configurations and a person decides |
| Video, PDF, audio attachments | JPEG, PNG, GIF and WebP images only |
| Horizontal scaling with a shared circuit breaker | Breakers are per process; the queue itself is safe with several workers |
| Deployment, Kubernetes, alerts, dashboards | Docker Compose locally and a GitHub Actions workflow; metrics and traces exist, dashboards do not |
| Editing a resolved review | A resolved review is immutable |
| Data retention and deletion on request | Out of scope |

## Image attributions

The eval set uses six third-party photos under CC0-1.0, CC-BY-4.0 and CC-BY-SA-4.0 and generated images with no
third-party rights. Sources, authors, licences and modifications are listed in
[`eval/images/LICENSES.md`](eval/images/LICENSES.md) (generated from `eval/images/manifest.json` by
`go run ./eval/gen -licenses`).
