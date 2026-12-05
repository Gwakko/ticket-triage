# 04. HTTP API

Базовый путь `/v1`. JSON в UTF-8, имена полей `snake_case`, время RFC 3339 в UTC, ID — UUID строкой. Источник правды — `api/openapi.yaml` (Р-25), набросок в §8; при расхождении этого файла и OpenAPI в M1 исправляется OpenAPI по этому файлу.

## 1. Аутентификация и роли

- `Authorization: Bearer <api_key>`. Ключ сравнивается по SHA-256 с записями `TT_API_KEYS` (`name:role:sha256hex`) за постоянное время (`crypto/subtle`).
- Нет заголовка или ключ не найден -> 401 `unauthenticated`. Роль не подходит -> 403 `forbidden`.
- Актор use case = `{KeyName, Role}`, пишется в аудит как `actor_type = api_key`, `actor_id = name`.

| Роль | Доступ |
|---|---|
| `intake` | `POST /v1/tickets`; `GET /v1/tickets/{id}` и `POST /v1/tickets/{id}/cancel` только для тикетов, где `submitted_by` = имя ключа (чужой тикет -> 404 `ticket_not_found`) |
| `reviewer` | `GET /v1/tickets/{id}` для любого тикета; всё под `/v1/reviews`, `/v1/attachments`, `/v1/audit`; `GET /v1/routing` |

`/healthz`, `/readyz`, `/metrics` — без аутентификации. Rate limiting вне рамки (`00` §2).

Каждый ответ содержит `X-Request-Id` (входящий, если он `^[A-Za-z0-9-]{1,64}$`, иначе новый UUIDv7).

## 2. Эндпоинты

### 2.1 `POST /v1/tickets` — приём тикета (роль `intake`)

Заголовки: `Idempotency-Key` (обязателен, `^[A-Za-z0-9._:-]{8,128}$`), `Content-Type: multipart/form-data`.

Части:

| Часть | Тип | Обязательна | Содержимое |
|---|---|---|---|
| `ticket` | `application/json` | да, ровно одна | `{"customer_id": "...", "channel": "email", "subject": "...", "text": "..."}`; `subject` необязателен; неизвестные поля -> 422 `validation_failed` |
| `attachments` | файл | 0–5 частей | изображение; имя файла из `Content-Disposition` |

Проверки по порядку (первая ошибка возвращается): размер запроса (413 `request_too_large`); `Idempotency-Key` (400 `missing_idempotency_key` / `invalid_idempotency_key`); часть `ticket` (400 `invalid_json`, 422 `validation_failed` с `fields`); `text` > 50 000 рун (422 `text_too_long`); пустой текст и нет вложений (422 `empty_ticket`); число вложений (422 `too_many_attachments`); каждое вложение по `01` §8 (413 `attachment_too_large`, 422 `unsupported_media_type`, `invalid_image`, `image_dimensions_exceeded`, в `fields` — `attachments[<index>]`).

Ответ 202:

```json
{
  "ticket_id": "0193a1d2-7c4e-7b8a-9f00-2c1e5a6b7d80",
  "status": "queued",
  "duplicate_of": null,
  "created_at": "2026-12-03T10:00:00Z"
}
```

Повтор с тем же ключом и тем же содержимым -> 202 с тем же телом (текущий `status` тикета) и заголовком `Idempotent-Replayed: true`. Тот же ключ, другое содержимое -> 422 `idempotency_key_reused`. Ключи разных API-ключей не пересекаются.

### 2.2 `GET /v1/tickets/{id}` — результат (`intake` свой, `reviewer` любой)

```json
{
  "ticket_id": "...",
  "status": "in_review",
  "channel": "email",
  "customer_id": "c-42",
  "created_at": "...", "decided_at": "...",
  "duplicate_of": null,
  "cancel_requested": false,
  "decision": {
    "outcome": "needs_approval",
    "reasons": ["action_requires_approval", "claim"],
    "priority": "high",
    "action": "refund",
    "template_id": null,
    "policy_version": "p1",
    "threshold_route": "anthropic.haiku.classify",
    "routing_versions": ["r1"]
  },
  "classification": {
    "tier": "fast", "provider": "anthropic", "model_id": "claude-haiku-5-5", "route_id": "anthropic.haiku.classify",
    "routing_version": "r1", "fallback_depth": 0,
    "prompt_version": "classify.v1", "schema_version": "classification.v1",
    "category": "refund_request", "importance": "medium", "urgency": "normal", "is_claim": true,
    "sentiment": "negative", "primary_language": "en", "product": null, "order_refs": ["A-100234"],
    "confidence": {"category": 0.93, "importance": 0.81, "action": 0.88}
  },
  "attachments": [
    {"attachment_id": "...", "ordinal": 0, "state": "clear"}
  ],
  "review": {"review_id": "...", "status": "open"}
}
```

- `decision`, `classification`, `review` равны `null`, пока их нет. `classification` — эффективная (`02` §1.1).
- Роль `reviewer` дополнительно получает в `classification` поле `reason`, а в `attachments[]` — `filename`, `final_verdict`, `analysis` (`content_type`, `description`, `visible_text` маскированный, `adult_content`, `adult_confidence`, `minor_indicator`, `sensitive_flags`, `provider`, `model_id`, `route_id`, `routing_version`, `fallback_depth`, `prompt_version`; при этапе `image_adult_check` — вложенный объект `adult_check` с полями `adult_content`, `adult_confidence`, `minor_indicator` и той же метой).
- Поля `provider`, `model_id`, `route_id`, `routing_version`, `fallback_depth` (Р-30) видны обеим ролям в `classification`; это не секреты.
- Текст и тема тикета здесь не возвращаются (у `intake` они есть; ревьюер видит их в `GET /v1/reviews/{id}`).

### 2.3 `POST /v1/tickets/{id}/cancel` (`intake` свой)

Без тела. Ответы по `03` §8.3: 200 `{"ticket_id": "...", "status": "cancelled"}`, 202 `{"ticket_id": "...", "status": "processing", "cancel_requested": true}`, 409 `ticket_not_cancellable`. Идемпотентен по природе, `Idempotency-Key` не требуется.

### 2.4 `GET /v1/reviews` — очередь ревью (`reviewer`)

Параметры: `status` (`open` по умолчанию или `resolved`), `priority` (необязателен, одно значение), `limit` (1–100, по умолчанию 20), `cursor`.

Порядок: для `open` — `priority_rank DESC, created_at ASC, id ASC`; для `resolved` — `resolved_at DESC, id DESC`. Курсор — base64url JSON последнего ключа сортировки; неразбираемый или от другого `status` -> 400 `invalid_cursor`.

```json
{
  "items": [
    {"review_id": "...", "ticket_id": "...", "kind": "needs_human", "priority": "critical",
     "reasons": ["image_explicit"], "status": "open", "version": 1, "created_at": "..."}
  ],
  "next_cursor": "eyJyIjo0LC..."
}
```

### 2.5 `GET /v1/reviews/{id}` (`reviewer`)

Возвращает элемент очереди целиком: поля из §2.4 + `proposed` (метки), `resolution`, `final`, `attachment_verdicts`, `resolved_by`, `resolved_at`, `note`; объект `ticket` (`subject`, `text` — оригинальный, без маскирования, `channel`, `customer_id`, `created_at`, `duplicate_of`); `classifications` — массив всех уровней (`fast`, `strong`) в форме §2.2 для `reviewer`; `attachments` — как §2.2 для `reviewer`; `decision`. Просмотр не пишется в аудит (пишется только раскрытие карантина, §2.7).

### 2.6 `POST /v1/reviews/{id}/resolve` (`reviewer`)

Заголовок `Idempotency-Key` обязателен. Тело:

```json
{
  "expected_version": 1,
  "resolution": "overridden",
  "final": {
    "category": "delivery", "importance": "medium", "urgency": "normal",
    "is_claim": false, "action": "reply_template", "template_id": "order_status"
  },
  "attachment_verdicts": [{"attachment_id": "...", "verdict": "clear"}],
  "note": "Photo shows the parcel, not a damage claim."
}
```

| Правило | Ошибка |
|---|---|
| `resolution = approved` и передан `final` | 422 `validation_failed` (`final`: `must_be_absent`) |
| `resolution = overridden` без `final` или с невалидными значениями | 422 `validation_failed` |
| `template_id` не согласован с `action` (`01` §2.6 п. 4) | 422 `validation_failed` |
| вложение из `attachment_verdicts` не принадлежит тикету или не в `clear`/`restricted`/`quarantined` | 422 `validation_failed` |
| остальные правила | по `01` §2.6: `review_closed` 409, `version_conflict` 409, `approve_not_allowed` 422, `attachment_verdict_required` 422 |

Транзакция: `SELECT review_items ... FOR UPDATE`, затем тикет `FOR UPDATE`.

1. Ревью закрыто: тот же `Idempotency-Key` и тот же хэш тела (SHA-256 канонического JSON тела) -> 200 с текущим представлением и `Idempotent-Replayed: true`; тот же ключ, другой хэш -> 422 `idempotency_key_reused`; другой ключ -> 409 `review_closed`.
2. Открыто: применить `review.Resolve`; вложения по `attachment_verdicts` (аудит `attachment.verdict_changed` при смене состояния); тикет -> `resolved`; аудит `review.resolved` с `changed_fields` (поля `final`, отличающиеся от `proposed`); outbox `ticket.review_resolved`.

Ответ 200 — представление §2.5.

### 2.7 `GET /v1/attachments/{id}/content` (`reviewer`)

Параметр `reveal` (`true`/`false`, по умолчанию `false`). Отдаются только санитизированные байты (оригиналы удалены).

| Состояние вложения | Ответ |
|---|---|
| `clear`, `restricted` | 200, тело — байты, `Content-Type` = `sanitized_media_type`, `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `Content-Disposition: inline` |
| `quarantined`, `reveal=false` | 403 `attachment_quarantined` |
| `quarantined`, `reveal=true` | 200 как выше + аудит `attachment.revealed` (в той же транзакции, до отдачи байтов) |
| `pending` | 409 `attachment_not_ready` |
| `rejected`, `skipped` | 404 `attachment_content_unavailable` |

Роль `intake` -> 403 `forbidden` в любом состоянии.

### 2.8 `GET /v1/audit` (`reviewer`)

Параметры: `ticket_id` (обязателен), `limit` (1–200, по умолчанию 50), `cursor` (последний `id`). Порядок `id ASC`.

```json
{"items": [{"id": 17, "occurred_at": "...", "actor_type": "system", "actor_id": "worker:host:12",
            "action": "ticket.decided", "ticket_id": "...", "review_id": null, "attachment_id": null,
            "details": {"outcome": "needs_human", "reasons": "image_explicit", "policy_version": "p1"}}],
 "next_cursor": "17"}
```

### 2.9 Служебные

`GET /healthz` — 200 всегда, пока процесс жив. `GET /readyz` — 200, если `SELECT 1` за 1 с проходит, иначе 503. `GET /metrics` — Prometheus.

### 2.10 `GET /v1/routing` — активная маршрутизация (`reviewer`, только чтение)

Маршруты задаются только файлом `config/routing.json` и меняются только перезапуском процессов с новым `routing_version` (Р-28). Эндпоинтов изменения нет: `POST`, `PUT`, `PATCH`, `DELETE` на `/v1/routing` -> 405 `method_not_allowed` с заголовком `Allow: GET`. Use case `getrouting`.

```json
{
  "source": "api_process",
  "routing_version": "r1",
  "routing_sha256": "9f2c...",
  "policy_version": "p1",
  "loaded_at": "2026-12-03T10:00:00Z",
  "stages": {
    "ticket_classify": {
      "chain": [
        {"route_id": "anthropic.haiku.classify", "provider": "anthropic", "adapter": "anthropic",
         "model": "claude-haiku-5-5", "capabilities": ["text","vision","structured_output","effort"],
         "params": {"effort": "low", "max_tokens": 4096}, "timeout_ms": 60000, "retries": 3,
         "token_budget": 40000, "max_inflight": 4,
         "thresholds": {"auto_allowed": true, "calibration": "prior",
                        "auto": {"category": 0.85, "action": 0.85, "importance": 0.80},
                        "approval": {"category": 0.70, "action": 0.70, "importance": 0.60}}}
      ]
    },
    "ticket_escalate": {"chain": [{"route_id": "anthropic.opus.escalate", "...": "..."}]},
    "image_analyze": {"chain": [{"route_id": "anthropic.haiku.image", "...": "...",
                                 "thresholds": {"calibration": "prior", "safe_min_confidence": 0.90}}]},
    "image_escalate": {"chain": [{"route_id": "anthropic.opus.image", "...": "..."}]},
    "image_adult_check": null
  },
  "routing_versions_in_use": [
    {"routing_version": "r1", "calls_24h": 120, "last_call_at": "2026-12-03T09:58:00Z"}
  ]
}
```

- `source = api_process`: показывается конфиг, загруженный процессом API при старте (воркеры читают тот же файл; compose монтирует один каталог `config/`). Чтобы расхождение было видно, `routing_versions_in_use` — различные `routing_version` из `llm_calls` за последние 24 часа по `$now` (индекс `llm_calls_routing_recent`), отсортированы по `last_call_at` убыванию.
- Не возвращаются: `api_key_env`, `endpoint`, `extra` провайдеров и любые значения секретов. Брейкеры и семафоры процесса API не показываются (у API их нет; состояние воркера — метрики).
- `stages.<stage> = null`, если этап выключен.

Роль `intake` -> 403 `forbidden`.

## 3. Ошибки

Формат RFC 9457, `Content-Type: application/problem+json`:

```json
{"type": "about:blank", "title": "Unprocessable Entity", "status": 422, "code": "validation_failed",
 "detail": "ticket.channel: must be one of email, chat, web_form, mobile_app",
 "fields": [{"field": "ticket.channel", "code": "invalid_enum"}],
 "request_id": "..."}
```

| Код | HTTP | Когда |
|---|---|---|
| `invalid_json` | 400 | часть `ticket` или тело не JSON |
| `missing_idempotency_key` | 400 | нет заголовка там, где обязателен |
| `invalid_idempotency_key` | 400 | формат заголовка |
| `invalid_cursor` | 400 | курсор |
| `invalid_parameter` | 400 | `limit`, `status`, `priority`, `reveal`, UUID в пути |
| `unauthenticated` | 401 | |
| `forbidden` | 403 | роль |
| `attachment_quarantined` | 403 | §2.7 |
| `ticket_not_found`, `review_not_found`, `attachment_not_found` | 404 | нет или недоступно роли |
| `attachment_content_unavailable` | 404 | §2.7 |
| `ticket_not_cancellable` | 409 | §2.3 |
| `review_closed` | 409 | §2.6 |
| `version_conflict` | 409 | §2.6 |
| `attachment_not_ready` | 409 | §2.7 |
| `method_not_allowed` | 405 | метод не поддерживается путём (в том числе любые изменения `/v1/routing`, §2.10) |
| `request_too_large` | 413 | весь запрос > 26 MiB |
| `attachment_too_large` | 413 | файл > 10 MiB |
| `unsupported_content_type` | 415 | не `multipart/form-data` / не `application/json` |
| `validation_failed` | 422 | поля |
| `text_too_long` | 422 | > 50 000 рун |
| `empty_ticket` | 422 | нет текста и вложений |
| `too_many_attachments` | 422 | > 5 |
| `unsupported_media_type` | 422 | не JPEG/PNG/GIF/WebP или анимированный WebP |
| `invalid_image` | 422 | заголовок изображения не читается |
| `image_dimensions_exceeded` | 422 | `01` §8 |
| `idempotency_key_reused` | 422 | тот же ключ, другое содержимое |
| `approve_not_allowed` | 422 | `01` §2.6 п. 3 |
| `attachment_verdict_required` | 422 | `01` §2.6 п. 5 |
| `db_unavailable` | 503 | БД недоступна или тайм-аут запроса |
| `storage_unavailable` | 503 | хранилище файлов |
| `internal_error` | 500 | остальное; детали только в логе |

## 4. Идемпотентность

### 4.1 Хэш запроса приёма

`RequestSHA256 = sha256(canonical)`, где `canonical` — UTF-8 строка:

```
customer_id=<value>\n
channel=<value>\n
subject=<value после trim>\n
text=<value как есть>\n
attachment=<ordinal>:<original_sha256 hex>:<filename>\n   (для каждого вложения по порядку)
```

### 4.2 Сводка

| Операция | Механизм | Повтор |
|---|---|---|
| `POST /v1/tickets` | `Idempotency-Key` + `RequestSHA256` в строке тикета (`UNIQUE (submitted_by, idempotency_key)`) | тот же ответ, без нового тикета и без вызова LLM |
| `POST /v1/tickets/{id}/cancel` | по состоянию | тот же результат |
| `POST /v1/reviews/{id}/resolve` | `Idempotency-Key` + хэш тела в строке ревью; `expected_version` | тот же ответ; иначе 409/422 по §2.6 |
| события outbox | `event_id` | потребитель дедуплицирует |

Ключ хранится бессрочно (очистка вне рамки).

## 5. Видимость данных по ролям (сводка)

| Данные | `intake` | `reviewer` |
|---|---|---|
| статус, решение, эффективные метки | свои тикеты | все |
| `reason` модели, анализы изображений | нет | да |
| текст и тема тикета через API | нет (у клиента они есть) | да (`GET /v1/reviews/{id}`) |
| байты вложений | нет | `clear`/`restricted`; `quarantined` только с `reveal=true` |
| аудит | нет | да |
| провайдер, модель, маршрут и версии результата классификации | свои тикеты | все |
| активная маршрутизация (`/v1/routing`) | нет | да, без секретов |

## 6. События outbox

Конверт (одинаков для `log` и `webhook`; для `webhook` подпись, заголовки и ретраи — `03` §10.2):

```json
{"event_id": "0193...", "event_type": "ticket.review_opened", "occurred_at": "...", "ticket_id": "...", "data": {}}
```

`event_id` — идемпотентный ключ события: одинаков при повторной публикации и у всех получателей webhook (передаётся также в `Idempotency-Key`).

| `event_type` | `data` |
|---|---|
| `ticket.received` | `channel`, `attachment_count`, `duplicate_of` |
| `ticket.classified` | эффективные метки (`category`, `importance`, `urgency`, `is_claim`, `action`, `template_id`, `primary_language`) и мета: `tier`, `provider`, `model_id`, `route_id`, `routing_version`, `fallback_depth`, `prompt_version`, `schema_version` |
| `ticket.auto_handled` | `category`, `action`, `template_id`, `primary_language`, `policy_version`, `routing_versions` |
| `ticket.review_opened` | `review_id`, `kind`, `priority`, `reasons`, `policy_version`, `routing_versions` |
| `ticket.review_resolved` | `review_id`, `resolution`, `final` (метки), `resolved_by` |
| `ticket.cancelled` | `previous_status` |
| `attachment.quarantined` | `attachment_id`, `reasons` |

Текст тикета, `visible_text`, `reason` модели в события не попадают.

## 7. Метки (`Labels`) в API

`{"category", "importance", "urgency", "is_claim", "action", "template_id"}` — значения перечислений из `01` §1; `template_id` — `null` или ID шаблона, согласованный с `action`.

## 8. Набросок OpenAPI (основные пути)

```yaml
openapi: 3.0.3
info: {title: ticket-triage API, version: 1.0.0}
servers: [{url: /v1}]
security: [{bearerAuth: []}]
components:
  securitySchemes:
    bearerAuth: {type: http, scheme: bearer}
  parameters:
    IdempotencyKey: {name: Idempotency-Key, in: header, required: true,
                     schema: {type: string, pattern: '^[A-Za-z0-9._:-]{8,128}$'}}
    Id: {name: id, in: path, required: true, schema: {type: string, format: uuid}}
  schemas:
    Problem:
      type: object
      required: [type, title, status, code, request_id]
      properties:
        type: {type: string}
        title: {type: string}
        status: {type: integer}
        code: {type: string}
        detail: {type: string}
        fields: {type: array, items: {type: object, required: [field, code],
                 properties: {field: {type: string}, code: {type: string}}}}
        request_id: {type: string}
    TicketInput:
      type: object
      additionalProperties: false
      required: [customer_id, channel, text]
      properties:
        customer_id: {type: string, pattern: '^[A-Za-z0-9._:-]{1,64}$'}
        channel: {type: string, enum: [email, chat, web_form, mobile_app]}
        subject: {type: string, maxLength: 200}
        text: {type: string}
    TicketAccepted:
      type: object
      required: [ticket_id, status, duplicate_of, created_at]
      properties:
        ticket_id: {type: string, format: uuid}
        status: {$ref: '#/components/schemas/TicketStatus'}
        duplicate_of: {type: string, format: uuid, nullable: true}
        created_at: {type: string, format: date-time}
    TicketStatus: {type: string, enum: [queued, processing, auto_handled, in_review, resolved, cancelled]}
    Labels:
      type: object
      additionalProperties: false
      required: [category, importance, urgency, is_claim, action, template_id]
      properties:
        category: {type: string, enum: [billing, refund_request, delivery, technical_issue, account_access,
                                        product_question, complaint, feedback, spam, other]}
        importance: {type: string, enum: [low, medium, high, critical]}
        urgency: {type: string, enum: [low, normal, high]}
        is_claim: {type: boolean}
        action: {type: string, enum: [reply_template, request_info, refund, close_spam, escalate, none]}
        template_id: {type: string, nullable: true,
                      enum: [order_status, delivery_times, password_reset, refund_policy, how_to_use, thanks_feedback]}
    Decision:
      type: object
      required: [outcome, reasons, priority, action, template_id, policy_version]
      properties:
        outcome: {type: string, enum: [auto_handle, needs_approval, needs_human]}
        reasons: {type: array, items: {type: string}}
        priority: {type: string, enum: [critical, high, normal, low], nullable: true}
        action: {type: string}
        template_id: {type: string, nullable: true}
        policy_version: {type: string}
        threshold_route: {type: string, nullable: true}
        routing_versions: {type: array, items: {type: string}}
    ResultMeta:
      type: object
      required: [tier, provider, model_id, route_id, routing_version, fallback_depth, prompt_version, schema_version]
      properties:
        tier: {type: string, enum: [fast, strong, adult_check]}
        provider: {type: string}
        model_id: {type: string}
        route_id: {type: string}
        routing_version: {type: string}
        fallback_depth: {type: integer, minimum: 0}
        prompt_version: {type: string}
        schema_version: {type: string}
    Routing: {type: object, description: 'поля по 04 §2.10'}
    Ticket: {type: object, description: 'поля по 04 §2.2'}
    ReviewSummary: {type: object, description: 'поля по 04 §2.4'}
    ReviewDetail: {type: object, description: 'поля по 04 §2.5'}
    ResolveRequest:
      type: object
      additionalProperties: false
      required: [expected_version, resolution]
      properties:
        expected_version: {type: integer, format: int64, minimum: 1}
        resolution: {type: string, enum: [approved, overridden]}
        final: {$ref: '#/components/schemas/Labels'}
        attachment_verdicts:
          type: array
          items: {type: object, required: [attachment_id, verdict],
                  properties: {attachment_id: {type: string, format: uuid},
                               verdict: {type: string, enum: [clear, quarantined]}}}
        note: {type: string, maxLength: 1000}
    AuditEntry: {type: object, description: 'поля по 04 §2.8'}
  responses:
    Problem: {description: error, content: {application/problem+json: {schema: {$ref: '#/components/schemas/Problem'}}}}
paths:
  /tickets:
    post:
      operationId: submitTicket
      parameters: [{$ref: '#/components/parameters/IdempotencyKey'}]
      requestBody:
        required: true
        content:
          multipart/form-data:
            schema:
              type: object
              required: [ticket]
              properties:
                ticket: {$ref: '#/components/schemas/TicketInput'}
                attachments: {type: array, maxItems: 5, items: {type: string, format: binary}}
            encoding:
              ticket: {contentType: application/json}
      responses:
        '202': {description: accepted, headers: {Idempotent-Replayed: {schema: {type: string, enum: ['true']}}},
                content: {application/json: {schema: {$ref: '#/components/schemas/TicketAccepted'}}}}
        '400': {$ref: '#/components/responses/Problem'}
        '401': {$ref: '#/components/responses/Problem'}
        '413': {$ref: '#/components/responses/Problem'}
        '422': {$ref: '#/components/responses/Problem'}
        '503': {$ref: '#/components/responses/Problem'}
  /tickets/{id}:
    get:
      operationId: getTicket
      parameters: [{$ref: '#/components/parameters/Id'}]
      responses:
        '200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/Ticket'}}}}
        '404': {$ref: '#/components/responses/Problem'}
  /tickets/{id}/cancel:
    post:
      operationId: cancelTicket
      parameters: [{$ref: '#/components/parameters/Id'}]
      responses:
        '200': {description: cancelled}
        '202': {description: cancel requested}
        '409': {$ref: '#/components/responses/Problem'}
  /reviews:
    get:
      operationId: listReviews
      parameters:
        - {name: status, in: query, schema: {type: string, enum: [open, resolved], default: open}}
        - {name: priority, in: query, schema: {type: string, enum: [critical, high, normal, low]}}
        - {name: limit, in: query, schema: {type: integer, minimum: 1, maximum: 100, default: 20}}
        - {name: cursor, in: query, schema: {type: string}}
      responses:
        '200': {description: ok}
  /reviews/{id}:
    get:
      operationId: getReview
      parameters: [{$ref: '#/components/parameters/Id'}]
      responses:
        '200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/ReviewDetail'}}}}
  /reviews/{id}/resolve:
    post:
      operationId: resolveReview
      parameters: [{$ref: '#/components/parameters/Id'}, {$ref: '#/components/parameters/IdempotencyKey'}]
      requestBody: {required: true, content: {application/json: {schema: {$ref: '#/components/schemas/ResolveRequest'}}}}
      responses:
        '200': {description: resolved}
        '409': {$ref: '#/components/responses/Problem'}
        '422': {$ref: '#/components/responses/Problem'}
  /attachments/{id}/content:
    get:
      operationId: getAttachmentContent
      parameters:
        - {$ref: '#/components/parameters/Id'}
        - {name: reveal, in: query, schema: {type: boolean, default: false}}
      responses:
        '200': {description: image, content: {image/jpeg: {}, image/png: {}}}
        '403': {$ref: '#/components/responses/Problem'}
        '404': {$ref: '#/components/responses/Problem'}
        '409': {$ref: '#/components/responses/Problem'}
  /audit:
    get:
      operationId: listAudit
      parameters:
        - {name: ticket_id, in: query, required: true, schema: {type: string, format: uuid}}
        - {name: limit, in: query, schema: {type: integer, minimum: 1, maximum: 200, default: 50}}
        - {name: cursor, in: query, schema: {type: string}}
      responses:
        '200': {description: ok}
  /routing:
    get:
      operationId: getRouting
      responses:
        '200': {description: ok, content: {application/json: {schema: {$ref: '#/components/schemas/Routing'}}}}
        '403': {$ref: '#/components/responses/Problem'}
```

Пути `/healthz`, `/readyz`, `/metrics` — вне `/v1`, без `security`, регистрируются вручную. В M1 схемы `Ticket`, `ReviewSummary`, `ReviewDetail`, `AuditEntry` расписываются полностью по §2; `Routing` — в M7.1 по §2.10. Ответ 405 для неподдерживаемых методов формирует middleware (`problem+json`, код `method_not_allowed`), в OpenAPI не описывается.

## Amendments (M9)

Поправки по итогам ревью спеки против кода (`docs/reports/M9.md`); код считается согласованным поведением.

1. Неизвестный путь (вопрос M1 №4): 404 `application/problem+json` с кодом `not_found`. Код намеренно не внесён в таблицу ошибок раздела 3 (её сверяет тест `TestCodes_AreExactlyTheSpecTable`); это ответ маршрутизатора, а не use case.
2. 405 (вопрос M1 №5): на известном пути `/v1` неподдерживаемый метод проверяется после аутентификации: без ключа 401, затем 405 `method_not_allowed` с `Allow`, затем проверка роли.
3. `Routing` (вопрос M1 №1): схема расписана полностью в `api/openapi.yaml` по §2.10 (M7.1); `max_inflight` — маршрута, иначе провайдера; `loaded_at` — время старта процесса API.
4. `ReviewDetail.proposed` — `nullable` (`01` Amendments п. 5). Для роли `intake` `GET /v1/tickets/{id}` содержит ключи `final_verdict: null` и `analysis: null`.
5. Неизвестные поля тела `POST /v1/reviews/{id}/resolve` (верхний уровень) -> 422 `unknown_field`; `limit = 0` в списках -> 400 `invalid_parameter`.
6. Приём: повреждённое multipart-тело -> 400 `invalid_json`; часть `ticket` отсутствует или повторена -> 422 `validation_failed`; часть `ticket` с типом, отличным от `application/json`, -> 415 `unsupported_content_type` (отсутствующий тип допустим); часть `ticket` больше 1 MiB -> 413 `request_too_large`. Проверки вложений выполняет use case через порт `ImageInspector`, порядок проверок §2.1 сохранён.
7. `/metrics` у API отдаётся на том же порту, что и `/v1`, без аутентификации (§1); это решение пользователя, ограничение описано в README.
8. Событие `attachment.quarantined` (§6): `reasons` — причины решения с префиксом `image_` плюс `attachment_unprocessable`. Перевод вложения в карантин ревьюером пишет только `attachment.verdict_changed`, без `attachment.quarantined`.
