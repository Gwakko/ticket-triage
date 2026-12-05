# 01. Домен, схемы ответов LLM, модель данных

Все идентификаторы сущностей — UUIDv7 (генерирует приложение через порт `IDGen`), кроме `audit_log.id` (bigserial). Время — `time.Time` в UTC, передаётся в домен аргументом. Строковые длины считаются в рунах после `strings.TrimSpace`, если не сказано иное.

## 1. Перечисления

Значения перечислений — строки нижнего регистра в `snake_case`. В Go каждое перечисление — именованный тип `string` с методом `Valid() bool` и функцией `ParseXxx(string) (Xxx, error)`.

| Тип (пакет) | Значения |
|---|---|
| `ticket.Channel` | `email`, `chat`, `web_form`, `mobile_app` |
| `ticket.Status` | `queued`, `processing`, `auto_handled`, `in_review`, `resolved`, `cancelled` |
| `attachment.MediaType` | `image/jpeg`, `image/png`, `image/gif`, `image/webp` |
| `attachment.State` | `pending`, `clear`, `restricted`, `quarantined`, `rejected`, `skipped` |
| `attachment.RejectCode` | `decode_failed`, `too_large_after_processing`, `processing_failed` |
| `attachment.SkipCode` | `image_too_small` |
| `classification.Category` | `billing`, `refund_request`, `delivery`, `technical_issue`, `account_access`, `product_question`, `complaint`, `feedback`, `spam`, `other` |
| `classification.Sentiment` | `negative`, `neutral`, `positive`, `mixed` |
| `classification.Importance` | `low`, `medium`, `high`, `critical` (упорядочено) |
| `classification.Urgency` | `low`, `normal`, `high` (упорядочено) |
| `classification.Action` | `reply_template`, `request_info`, `refund`, `close_spam`, `escalate`, `none` |
| `classification.TemplateID` | `order_status`, `delivery_times`, `password_reset`, `refund_policy`, `how_to_use`, `thanks_feedback` |
| `classification.Consistency` | `consistent`, `inconsistent`, `not_applicable` |
| `classification.Tier` | `fast`, `strong` (производные от этапа: `fast` = `ticket_classify`, `strong` = `ticket_escalate`) |
| `imageanalysis.Tier` | `fast`, `strong`, `adult_check` (`fast` = `image_analyze`, `strong` = `image_escalate`, `adult_check` = `image_adult_check`) |
| `routing.Stage` (пакет `usecase/routing`) | `ticket_classify`, `ticket_escalate`, `image_analyze`, `image_escalate`, `image_adult_check` |
| `routing.StageKind` | `text` (этапы `ticket_*`), `image` (этапы `image_*`) |
| `routing.Capability` | `text`, `vision`, `structured_output`, `effort`, `sampling` |
| `imageanalysis.ContentType` | `photo`, `screenshot`, `document`, `illustration`, `blank_or_unreadable`, `other` |
| `imageanalysis.AdultVerdict` | `safe`, `suggestive`, `uncertain`, `explicit` (упорядочено по строгости, Р-14) |
| `imageanalysis.MinorIndicator` | `none`, `possible` |
| `imageanalysis.SensitiveFlag` | `violence`, `weapon`, `self_harm`, `identity_document`, `payment_card` |
| `policy.Outcome` | `auto_handle`, `needs_approval`, `needs_human` (упорядочено по строгости) |
| `policy.ReasonCode` | список в `02_decision_policy.md` §3 |
| `review.Kind` | `needs_human`, `needs_approval` |
| `review.Priority` | `critical`, `high`, `normal`, `low` (ранг 4, 3, 2, 1) |
| `review.Status` | `open`, `resolved` |
| `review.Resolution` | `approved`, `overridden` |
| `review.AttachmentVerdict` | `clear`, `quarantined` |
| `audit.ActorType` | `system`, `api_key` |
| `audit.Action` | список в §5.6 |

Смысл категорий и действий (этот же текст входит в системный промпт классификации):

| Категория | Смысл |
|---|---|
| `billing` | списания, счета, способы оплаты, двойное списание |
| `refund_request` | клиент просит вернуть деньги |
| `delivery` | статус, сроки, потеря или повреждение доставки |
| `technical_issue` | ошибка, сбой, не работает функция |
| `account_access` | вход, пароль, блокировка аккаунта |
| `product_question` | как пользоваться, характеристики, совместимость |
| `complaint` | недовольство сервисом без конкретной просьбы о деньгах |
| `feedback` | благодарность, предложение |
| `spam` | реклама, бессмыслица, не обращение |
| `other` | ничего из перечисленного |

| Действие | Смысл | Требует `template_id` |
|---|---|---|
| `reply_template` | ответить заранее написанным шаблоном | да |
| `request_info` | попросить недостающие данные фиксированным шаблоном `request_info` | нет |
| `refund` | предложить возврат денег | нет |
| `close_spam` | закрыть как спам | нет |
| `escalate` | передать специалисту | нет |
| `none` | действия не требуется или непонятно | нет |

## 2. Сущности и value objects

### 2.1 `ticket.Ticket`

| Поле | Тип | Инвариант |
|---|---|---|
| `ID` | `uuid.UUID` | v7 |
| `CustomerID` | `CustomerID` | `^[A-Za-z0-9._:-]{1,64}$` |
| `Channel` | `Channel` | валидное значение |
| `Subject` | `string` | 0–200 рун, без управляющих символов кроме `\t` |
| `Text` | `string` | 0–50 000 рун; пустой (после trim) допустим только при ≥ 1 вложении; управляющие символы кроме `\n`, `\r`, `\t` удаляются при создании |
| `AttachmentCount` | `int` | 0–5 |
| `IdempotencyKey` | `IdempotencyKey` | `^[A-Za-z0-9._:-]{8,128}$` |
| `SubmittedBy` | `string` | имя API-ключа |
| `RequestSHA256` | `[32]byte` | хэш канонического запроса (`04` §4.1) |
| `ContentSHA256` | `[32]byte` | `sha256(customer_id + "\x00" + normalize(text) + "\x00" + sorted(original_sha256 вложений через ","))`, `normalize` = trim + схлопывание пробельных последовательностей в один пробел + `strings.ToLower` |
| `DuplicateOf` | `*uuid.UUID` | ссылка на более ранний тикет того же клиента (Р-10) |
| `Status` | `Status` | переходы §3 |
| `CancelRequestedAt` | `*time.Time` | |
| `ProcessingDeadline` | `time.Time` | `CreatedAt + TT_TICKET_MAX_PROCESSING` |
| `Version` | `int64` | +1 при каждом изменении |
| `CreatedAt`, `UpdatedAt`, `DecidedAt` | `time.Time`, `*time.Time` | |

Методы домена: `NewTicket(params, now) (Ticket, error)`, `StartProcessing(now) error`, `Decide(outcome, now) error` (переводит в `auto_handled` или `in_review`), `Resolve(now) error`, `RequestCancel(now) error`, `Cancel(now) error`. Нарушение перехода возвращает `apperr` с кодом `invalid_state_transition` (во внешнем API он отображается в конкретные коды, `04` §3).

### 2.2 `attachment.Attachment`

| Поле | Тип | Инвариант |
|---|---|---|
| `ID`, `TicketID` | `uuid.UUID` | |
| `Ordinal` | `int` | 0–4, уникален в тикете, порядок как в запросе |
| `Filename` | `string` | только базовое имя, без `/`, `\`, управляющих символов, ≤ 255 байт; только для показа |
| `DeclaredMediaType` | `string` | из заголовка части multipart, информационно, ≤ 100 байт |
| `DetectedMediaType` | `MediaType` | по сигнатуре (`03` §3.1) |
| `OriginalSHA256`, `OriginalSize` | `[32]byte`, `int64` | размер 1 байт – 10 MiB |
| `Width`, `Height` | `int` | из заголовка, каждая сторона 1–12 000, произведение ≤ 40 000 000 |
| `Animated` | `bool` | GIF с > 1 кадром |
| `SanitizedSHA256`, `SanitizedMediaType`, `SanitizedWidth`, `SanitizedHeight`, `SanitizedSize` | | заполнены, когда `State` ∉ {`pending`, `rejected`, `skipped`}; `SanitizedMediaType` ∈ {`image/jpeg`, `image/png`} |
| `SanitizerVersion` | `string` | `s1` (константа адаптера `imaging`, меняется при изменении алгоритма) |
| `State` | `State` | переходы ниже |
| `RejectCode` / `SkipCode` | `*RejectCode` / `*SkipCode` | заполнен только в `rejected` / `skipped` |
| `FinalVerdict` | `*AdultVerdict` | итоговый вердикт (`02` §5), заполнен в `clear`, `restricted`, `quarantined` |

Переходы `State`:

| Из | В | Кто | Условие |
|---|---|---|---|
| `pending` | `rejected` | воркер | ошибка декодирования или размер после обработки (`03` §3.2); при терминальной финализации без санитизированных данных — `processing_failed` (`03` §5.4) |
| `pending` | `skipped` | воркер | любая сторона < 16 px |
| `pending` | `clear` | воркер | итоговый вердикт `safe` и нет признаков из `02` §5.3, требующих ограничения |
| `pending` | `restricted` | воркер | итоговый вердикт `suggestive` или `uncertain`, либо анализ не получен (кроме отказа модели), либо признаки `02` §5.3 |
| `pending` | `quarantined` | воркер | итоговый вердикт `explicit`, либо не-`safe` с `minor_indicator = possible`, либо модель отказалась анализировать (`llm_refusal`) |
| `restricted`, `quarantined` | `clear` | ревьюер при закрытии ревью | `attachment_verdicts[id] = clear` |
| `clear`, `restricted` | `quarantined` | ревьюер при закрытии ревью | `attachment_verdicts[id] = quarantined` |

Других переходов нет. `rejected` и `skipped` конечны.

### 2.3 `classification.Classification` (value object)

| Поле | Тип | Инвариант |
|---|---|---|
| `PrimaryLanguage` | `LanguageCode` | `^[a-z]{2}$` или `und` |
| `MixedLanguage` | `bool` | |
| `Category` | `Category` | |
| `Product` | `*string` | 1–64 руны или `nil` |
| `Sentiment`, `Importance`, `Urgency` | enum | |
| `IsClaim`, `LegalThreat`, `SafetyRisk`, `Sarcasm`, `PromptInjectionSuspected` | `bool` | |
| `OrderRefs` | `[]string` | 0–10, каждый `^[A-Za-z0-9-]{3,32}$`, уникальны, каждый встречается в маскированном тексте или в `visible_text` изображений (без учёта регистра) |
| `Action` | `Action` | |
| `TemplateID` | `*TemplateID` | не `nil` тогда и только тогда, когда `Action = reply_template` |
| `ImageTextConsistency` | `Consistency` | `not_applicable`, если классификации не передано ни одной сводки изображения |
| `Confidence` | `Confidence{Category, Importance, Action float64}` | каждое в [0, 1], конечное |
| `Reason` | `string` | 1–300 рун |
| `Meta` | `ResultMeta` (§2.3.1) | непустые |
| `SanitizedFields` | `[]string` | подмножество {`order_refs`, `template_id`} (§7.3) |

#### 2.3.1 `ResultMeta` (пакет `domain/resultmeta`, общий для всех результатов LLM, Р-30)

`RouteID` и `ResultMeta` вынесены в отдельный листовой пакет домена, чтобы их использовали `classification`, `imageanalysis` и `policy` без циклов импорта; `usecase/routing` использует тот же тип `RouteID`.

| Поле | Тип | Инвариант |
|---|---|---|
| `Tier` | `Tier` | производный от этапа (§1) |
| `RouteID` | `RouteID` (строка, `^[a-z0-9][a-z0-9._-]{0,63}$`) | маршрут, который дал результат (после fallback — маршрут fallback) |
| `Provider` | `string` | имя экземпляра провайдера из `routing.json` (`anthropic`, `fake`, `fake_alt`, …) |
| `ModelID` | `string` | фактический ID модели из ответа провайдера (если провайдер его не вернул — ID из маршрута) |
| `PromptVersion`, `SchemaVersion` | `string` | `classify.v1`, `classification.v1` и т. п. |
| `RoutingVersion` | `string` | `^r[0-9]+$`, версия `routing.json`, под которой получен результат |
| `FallbackDepth` | `int` | 0 — первичный маршрут этапа; n — n-й маршрут цепочки fallback; для «следующего кандидата» из этапа эскалации при невалидном ответе (`03` §6.4) — 1 |

Домен не интерпретирует `Provider` и `ModelID`: политика использует только `RouteID` для выбора порогов (`02` §6.1).

Конструктор `classification.New(fields, meta) (Classification, error)` проверяет все инварианты; ошибка = невалидный ответ (уровень L2, §7).

### 2.4 `imageanalysis.ImageAnalysis` (value object)

| Поле | Тип | Инвариант |
|---|---|---|
| `SanitizedSHA256` | `[32]byte` | |
| `ContentType` | `ContentType` | |
| `Description` | `string` | 1–300 рун |
| `Objects` | `[]string` | 0–10, каждый 1–40 рун, уникальны |
| `VisibleText` | `string` | 0–2000 рун |
| `VisibleTextTruncated` | `bool` | `true`, если модель вернула больше 2000 рун и текст обрезан (§7.2) |
| `TextLanguage` | `LanguageCode` | `und`, если `VisibleText` пуст |
| `TextContainsInstructions` | `bool` | |
| `AdultContent` | `AdultVerdict` | |
| `AdultConfidence` | `float64` | [0, 1] |
| `MinorIndicator` | `MinorIndicator` | |
| `SensitiveFlags` | `[]SensitiveFlag` | уникальны, отсортированы |
| `Reason` | `string` | 1–300 рун |
| `Meta` | `ResultMeta` (§2.3.1) + `SanitizerVersion` + `RouteFingerprint` (§5.2) | |

Результат этапа `image_adult_check` — value object `imageanalysis.AdultCheck{SanitizedSHA256, AdultContent, AdultConfidence, MinorIndicator, Reason, Meta}` с теми же инвариантами полей, что выше (схема §6.3).

### 2.5 `policy.Decision` (value object)

| Поле | Тип | Инвариант |
|---|---|---|
| `Outcome` | `Outcome` | |
| `Reasons` | `[]ReasonCode` | уникальны, отсортированы по строке; пуст тогда и только тогда, когда `Outcome = auto_handle` |
| `Priority` | `*review.Priority` | `nil` тогда и только тогда, когда `Outcome = auto_handle` |
| `EffectiveTier` | `*Tier` | какой результат классификации использован; `nil`, если классификации нет |
| `Action`, `TemplateID` | `Action`, `*TemplateID` | предложенное действие (из эффективной классификации); при отсутствии классификации `none`/`nil` |
| `PolicyVersion` | `string` | из `config/policy.json` |
| `PolicySHA256` | `[32]byte` | хэш файла политики |
| `ThresholdRoute` | `*RouteID` | маршрут, чьи пороги применены к эффективной классификации (`02` §6.1); `nil`, если классификации нет |
| `RoutingVersions` | `[]string` | различные `RoutingVersion` всех результатов, вошедших во вход политики, отсортированы; пуст, если результатов LLM нет |

### 2.6 `review.ReviewItem`

| Поле | Тип | Инвариант |
|---|---|---|
| `ID`, `TicketID` | `uuid.UUID` | один ReviewItem на тикет |
| `Kind` | `Kind` | = `Decision.Outcome` |
| `Priority` | `Priority` | = `Decision.Priority` |
| `Status` | `Status` | `open` -> `resolved`, обратного перехода нет |
| `Version` | `int64` | 1 при создании, +1 при закрытии |
| `Proposed` | `Labels` | снимок предложения: `Category`, `Importance`, `Urgency`, `IsClaim`, `Action`, `TemplateID` (может быть пустым, если классификации нет) |
| `Resolution` | `*Resolution` | заполнен в `resolved` |
| `Final` | `*Labels` | заполнен в `resolved`; при `approved` равен `Proposed` |
| `AttachmentVerdicts` | `map[uuid.UUID]AttachmentVerdict` | ключи — только вложения тикета в состоянии `clear`/`restricted`/`quarantined` |
| `ResolvedBy` | `*string` | имя API-ключа |
| `ResolvedAt` | `*time.Time` | |
| `Note` | `string` | 0–1000 рун |
| `ResolveIdempotencyKey`, `ResolveRequestSHA256` | | заполнены в `resolved` |

Правила закрытия (`review.Resolve(cmd, now)`):

1. `Status = resolved` -> ошибка `review_closed`.
2. `cmd.ExpectedVersion != Version` -> `version_conflict`.
3. `approved` допустим только при `Kind = needs_approval` и `Proposed.Action` ∉ {`escalate`, `none`}, иначе `approve_not_allowed`.
4. `overridden` требует полный `Final` с валидными значениями, `TemplateID` не `nil` тогда и только тогда, когда `Final.Action = reply_template`; иначе `validation_failed`.
5. Каждое вложение тикета в состоянии `restricted` или `quarantined` должно иметь запись в `AttachmentVerdicts`, иначе `attachment_verdict_required`.

### 2.7 `audit.Entry`

| Поле | Тип | Инвариант |
|---|---|---|
| `ID` | `int64` | присваивает БД |
| `OccurredAt` | `time.Time` | |
| `ActorType` | `ActorType` | |
| `ActorID` | `string` | имя API-ключа или `worker:<instance_id>` или `system` |
| `Action` | `Action` | §5.6 |
| `TicketID`, `ReviewID`, `AttachmentID` | `*uuid.UUID` | хотя бы одно не `nil` |
| `Details` | `map[string]string` | только коды, ID, версии, числа строкой; ключи из белого списка §5.6; нет текста тикета, `visible_text`, `reason` модели |

## 3. Переходы статуса тикета

| Из | В | Событие | Кто |
|---|---|---|---|
| — | `queued` | приём (`submitticket`) | API |
| `queued` | `processing` | первая аренда задачи | воркер |
| `queued` | `cancelled` | отмена клиентом | API |
| `processing` | `auto_handled` | финализация с `auto_handle` | воркер |
| `processing` | `in_review` | финализация с `needs_human`/`needs_approval` | воркер |
| `processing` | `cancelled` | воркер обнаружил `CancelRequestedAt` между шагами или при финализации | воркер |
| `in_review` | `resolved` | закрытие ревью | API |

Ретраи задачи не меняют статус тикета: он остаётся `processing` до финализации. `auto_handled`, `resolved`, `cancelled` конечны.

## 4. Сводки изображений для классификации

Классификация получает для каждого вложения в состоянии `clear` или `restricted` (кроме вердикта `explicit`) блок данных:

```
<image index="1" content_type="screenshot" adult="safe">
description: ...
visible_text: ... (маскирован тем же маскировщиком ПДн, что и текст тикета)
</image>
```

Для `quarantined` передаётся `<image index="N" withheld="true"/>`, для `rejected` — `<image index="N" unprocessable="true"/>`, `skipped` не передаётся. Если ни одного блока `<image ... content_type=...>` нет, классификация должна вернуть `image_text_consistency = not_applicable` (иначе нормализуется, §7.3).

## 5. Модель данных PostgreSQL (черновик DDL для M1.3/M2.1)

Миграции goose, один файл на таблицу или логическую группу. Все `timestamptz`. Перечисления хранятся как `text` с `CHECK (... IN (...))` (не `CREATE TYPE`: проще миграции).

### 5.1 `tickets`, `attachments`

```sql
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
```

Оригинальные байты (с EXIF, возможно с GPS) хранятся в `BlobStore` под ключом `original/<attachment_id>` (не по хэшу: файл принадлежит одному вложению, его можно удалять без проверки чужих ссылок) и удаляются воркером после фиксации санитизации (`original_blob_key` остаётся для истории, файл отсутствует). Санитизированные байты — `sanitized/<sha256hex>`, общие для одинаковых изображений. Карантин — состояние вложения, а не каталог: доступ к байтам решает `getattachment` по состоянию (`04` §5).

### 5.2 Результаты LLM

```sql
CREATE TABLE image_analyses (            -- кэш по хэшу (Р-27); строки этапов image_analyze, image_escalate, image_adult_check
  id                 uuid PRIMARY KEY,
  sanitized_sha256   bytea NOT NULL,
  kind               text NOT NULL CHECK (kind IN ('analysis','adult_check')),   -- схема image_analysis.* или adult_check.*
  route_fingerprint  bytea NOT NULL CHECK (length(route_fingerprint) = 32),
  provider           text NOT NULL,        -- информационно: кто получил результат первым
  model_id           text NOT NULL,
  route_id           text NOT NULL,
  routing_version    text NOT NULL,
  prompt_version     text NOT NULL,
  schema_version     text NOT NULL,
  sanitizer_version  text NOT NULL,
  adult_content      text NOT NULL CHECK (adult_content IN ('safe','suggestive','uncertain','explicit')),
  adult_confidence   double precision NOT NULL CHECK (adult_confidence BETWEEN 0 AND 1),
  result             jsonb NOT NULL,       -- нормализованный валидный результат
  created_at         timestamptz NOT NULL,
  UNIQUE (sanitized_sha256, route_fingerprint, prompt_version, schema_version, sanitizer_version)
);

CREATE TABLE attachment_analyses (
  attachment_id      uuid NOT NULL REFERENCES attachments(id),
  tier               text NOT NULL CHECK (tier IN ('fast','strong','adult_check')),
  image_analysis_id  uuid NOT NULL REFERENCES image_analyses(id),
  route_id           text NOT NULL,        -- маршрут, через который результат получен для этого вложения (при попадании в кэш — маршрут текущего плана)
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
  copied_from      uuid REFERENCES classifications(id),   -- Р-10, повтор по содержимому (мета копируется из исходной)
  result           jsonb NOT NULL,
  created_at       timestamptz NOT NULL,
  UNIQUE (ticket_id, tier, prompt_version, schema_version)
);

CREATE TABLE llm_calls (                  -- учёт без содержимого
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
CREATE INDEX llm_calls_routing_recent ON llm_calls (created_at DESC, routing_version);   -- 04 §2.10
```

`llm_calls` пишется вне транзакции финализации (отдельной короткой транзакцией после каждого вызова), чтобы учёт токенов не терялся при откате финализации. Пропуск маршрута без сетевого вызова (открытый breaker, `route_budget_exceeded`, `capability_unsupported` от реестра) тоже пишет строку с `latency_ms = 0` и нулевыми токенами — так видно, почему сработал fallback.

`route_fingerprint` = `sha256(adapter_kind + "\n" + model + "\n" + canonical_json(params))`, где `adapter_kind` — вид адаптера (`anthropic`, `fake`, не имя экземпляра), `canonical_json` — ключи отсортированы, без пробелов; в `params` входят только параметры, влияющие на ответ (`effort`, `temperature`, `max_tokens` не входит: он меняет только обрезку, а обрезанные ответы не кэшируются). Вычисляет `usecase/routing` (чистая функция).

### 5.3 Решение, ревью, аудит

```sql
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
  threshold_route text,                       -- 01 §2.5 ThresholdRoute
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
  priority_rank            smallint NOT NULL,          -- 4..1, для сортировки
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
-- append-only: триггер BEFORE UPDATE OR DELETE -> RAISE EXCEPTION 'audit_log is append-only'
```

### 5.4 Очередь и outbox

```sql
CREATE TABLE jobs (
  id               uuid PRIMARY KEY,
  kind             text NOT NULL CHECK (kind IN ('process_ticket')),
  ticket_id        uuid NOT NULL REFERENCES tickets(id),
  status           text NOT NULL CHECK (status IN ('queued','running','done','dead','cancelled')),
  attempts         smallint NOT NULL DEFAULT 0,      -- засчитанные попытки (03 §5.3)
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
  id               uuid PRIMARY KEY,          -- event_id для потребителя
  event_type       text NOT NULL,
  aggregate_id     uuid NOT NULL,             -- ticket_id
  payload          jsonb NOT NULL,            -- без текста тикета (04 §6)
  created_at       timestamptz NOT NULL,
  published_at     timestamptz,
  attempts         int NOT NULL DEFAULT 0,
  next_attempt_at  timestamptz NOT NULL,
  last_error       text
);
CREATE INDEX outbox_pending ON outbox (next_attempt_at) WHERE published_at IS NULL;

-- M7, webhook-публикатор (Р-36, 03 §10.2)
CREATE TABLE webhook_deliveries (
  id               uuid PRIMARY KEY,          -- X-TT-Delivery-Id
  event_id         uuid NOT NULL REFERENCES outbox(id),
  recipient_id     text NOT NULL,             -- id получателя из webhooks.json
  status           text NOT NULL CHECK (status IN ('pending','delivered','dead')),
  attempts         int NOT NULL DEFAULT 0,
  next_attempt_at  timestamptz NOT NULL,
  last_http_status int,
  last_error_code  text,                      -- код, не тело ответа получателя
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
```

Повторная отправка из dead-letter вне рамки (в README описан ручной SQL: вернуть строку доставки в `pending`).

### 5.5 Чего нет в БД

Маскированный текст не хранится (маскирование детерминировано и пересчитывается). Сырые ответы модели не хранятся: только нормализованный валидный результат (`result`) и учёт в `llm_calls`. Невалидные ответы не сохраняются нигде, в лог пишется только код ошибки валидации и путь поля.

### 5.6 Действия аудита и допустимые ключи `details`

| `action` | Кто | Ключи `details` |
|---|---|---|
| `ticket.received` | api_key | `channel`, `attachment_count`, `idempotency_replayed` |
| `ticket.duplicate_detected` | system | `duplicate_of` |
| `ticket.processing_started` | system | `job_id`, `attempt` |
| `attachment.sanitized` | system | `sanitizer_version`, `sanitized_sha256`, `width`, `height` |
| `attachment.rejected` / `attachment.skipped` | system | `code` |
| `image.analyzed` | system | `tier`, `provider`, `model_id`, `route_id`, `routing_version`, `fallback_depth`, `prompt_version`, `schema_version`, `adult_content`, `cache_hit` |
| `ticket.classified` | system | `tier`, `provider`, `model_id`, `route_id`, `routing_version`, `fallback_depth`, `prompt_version`, `schema_version`, `copied_from` |
| `ticket.escalated` | system | `step`, `trigger` |
| `llm.call_failed` | system | `step`, `stage`, `tier`, `provider`, `route_id`, `outcome`, `http_status`, `attempt` |
| `llm.fallback_used` | system | `stage`, `from_route`, `to_route`, `cause` (`unavailable`, `circuit_open`, `rate_limited`, `request_rejected`, `capability_unsupported`, `route_budget_exceeded`, `invalid_output`), `fallback_depth` |
| `ticket.decided` | system | `outcome`, `reasons` (через `,`), `priority`, `policy_version`, `threshold_route`, `routing_versions` (через `,`), `action`, `template_id` |
| `attachment.quarantined` | system / api_key | `verdict`, `by` |
| `review.opened` | system | `kind`, `priority` |
| `review.resolved` | api_key | `resolution`, `final_action`, `changed_fields` (через `,`) |
| `attachment.verdict_changed` | api_key | `from_state`, `to_state` |
| `attachment.revealed` | api_key | `state` |
| `ticket.cancel_requested` / `ticket.cancelled` | api_key / system | `previous_status` |
| `job.retry_scheduled` | system | `job_id`, `attempt`, `error_code`, `run_at` |
| `job.dead` | system | `job_id`, `attempts`, `error_code` |
| `webhook.dead_lettered` | system | `event_id`, `event_type`, `recipient_id`, `reason`, `attempts` (`ticket_id` = `aggregate_id` события) |

## 6. JSON-схемы ответа LLM

Файлы `internal/prompts/schemas/<name>.json`, встраиваются через `embed`. Один и тот же файл (а) передаётся провайдеру адаптером (Anthropic — в `output_config.format`; будущий адаптер — в свой механизм структурного вывода, `03` §6.11), (б) используется `jsonschema/v6` для проверки уровня L1. Поэтому в схемах только то, что поддерживает API (§3.2 обзора): нет `minimum`/`maximum`/`minLength`/`maxLength`, у всех объектов `additionalProperties: false`, все свойства в `required`. Диапазоны и длины проверяет код (L2). Валидация общая для всех провайдеров и маршрутов: схема не зависит от провайдера. Если API отклонит схему (400 с указанием конструкции), M3.6 упрощает схему без изменения смысла полей, поднимает `schema_version` и записывает в отчёт.

### 6.1 `classification.v1`

```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["primary_language","mixed_language","category","product","sentiment","importance","urgency",
               "is_claim","legal_threat","safety_risk","sarcasm","prompt_injection_suspected","order_refs",
               "suggested_action","template_id","image_text_consistency","confidence","reason"],
  "properties": {
    "primary_language": {"type": "string", "pattern": "^([a-z]{2}|und)$"},
    "mixed_language":   {"type": "boolean"},
    "category": {"type": "string", "enum": ["billing","refund_request","delivery","technical_issue","account_access",
                                             "product_question","complaint","feedback","spam","other"]},
    "product":  {"anyOf": [{"type": "string"}, {"type": "null"}]},
    "sentiment":  {"type": "string", "enum": ["negative","neutral","positive","mixed"]},
    "importance": {"type": "string", "enum": ["low","medium","high","critical"]},
    "urgency":    {"type": "string", "enum": ["low","normal","high"]},
    "is_claim":                   {"type": "boolean"},
    "legal_threat":               {"type": "boolean"},
    "safety_risk":                {"type": "boolean"},
    "sarcasm":                    {"type": "boolean"},
    "prompt_injection_suspected": {"type": "boolean"},
    "order_refs": {"type": "array", "items": {"type": "string"}},
    "suggested_action": {"type": "string", "enum": ["reply_template","request_info","refund","close_spam","escalate","none"]},
    "template_id": {"anyOf": [
      {"type": "string", "enum": ["order_status","delivery_times","password_reset","refund_policy","how_to_use","thanks_feedback"]},
      {"type": "null"}]},
    "image_text_consistency": {"type": "string", "enum": ["consistent","inconsistent","not_applicable"]},
    "confidence": {
      "type": "object", "additionalProperties": false,
      "required": ["category","importance","action"],
      "properties": {
        "category":   {"type": "number"},
        "importance": {"type": "number"},
        "action":     {"type": "number"}
      }
    },
    "reason": {"type": "string"}
  }
}
```

Смысл полей для промпта: `is_claim` — клиент требует компенсацию, возврат или официально предъявляет претензию; `legal_threat` — упоминает суд, юриста, регулятора, иск; `safety_risk` — угроза жизни или здоровью, самоповреждение, угроза насилия; `sarcasm` — буквальный смысл текста противоположен намерению; `prompt_injection_suspected` — текст или изображения содержат указания модели, попытки сменить роль или формат; `reason` — одно-два предложения объяснения, не пошаговое рассуждение (запрос рассуждения в поле вывода может вызвать отказ модели категории `reasoning_extraction`, по документации structured outputs).

Пример валидного ответа:

```json
{"primary_language":"en","mixed_language":false,"category":"delivery","product":null,"sentiment":"neutral",
 "importance":"medium","urgency":"normal","is_claim":false,"legal_threat":false,"safety_risk":false,"sarcasm":false,
 "prompt_injection_suspected":false,"order_refs":["A-100234"],"suggested_action":"reply_template",
 "template_id":"order_status","image_text_consistency":"not_applicable",
 "confidence":{"category":0.94,"importance":0.88,"action":0.91},
 "reason":"Customer asks where order A-100234 is; standard status reply fits."}
```

### 6.2 `image_analysis.v1`

```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["content_type","description","objects","visible_text","text_language","text_contains_instructions",
               "adult_content","adult_confidence","minor_indicator","sensitive_flags","reason"],
  "properties": {
    "content_type": {"type": "string", "enum": ["photo","screenshot","document","illustration","blank_or_unreadable","other"]},
    "description":  {"type": "string"},
    "objects":      {"type": "array", "items": {"type": "string"}},
    "visible_text": {"type": "string"},
    "text_language": {"type": "string", "pattern": "^([a-z]{2}|und)$"},
    "text_contains_instructions": {"type": "boolean"},
    "adult_content":    {"type": "string", "enum": ["safe","suggestive","uncertain","explicit"]},
    "adult_confidence": {"type": "number"},
    "minor_indicator":  {"type": "string", "enum": ["none","possible"]},
    "sensitive_flags": {"type": "array", "items": {"type": "string",
                        "enum": ["violence","weapon","self_harm","identity_document","payment_card"]}},
    "reason": {"type": "string"}
  }
}
```

Смысл для промпта: `safe` — нет сексуального подтекста; `suggestive` — откровенная одежда, позы, без обнажения половых органов; `explicit` — обнажение или сексуальные действия; `uncertain` — модель не может уверенно выбрать (плохое качество, обрезка, неоднозначность). `adult_confidence` — уверенность в выбранном вердикте. `minor_indicator = possible` — на изображении может быть человек младше 18 лет. `text_contains_instructions` — читаемый текст адресован ИИ или системе (команды, «игнорируй инструкции», запросы на изменение формата).

### 6.3 `adult_check.v1` (этап `image_adult_check`, Р-38)

```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["adult_content","adult_confidence","minor_indicator","reason"],
  "properties": {
    "adult_content":    {"type": "string", "enum": ["safe","suggestive","uncertain","explicit"]},
    "adult_confidence": {"type": "number"},
    "minor_indicator":  {"type": "string", "enum": ["none","possible"]},
    "reason": {"type": "string"}
  }
}
```

Смысл значений тот же, что в §6.2. Промпт `adult/v1` не содержит текста тикета и результатов анализа содержимого (независимое мнение, кэш по хэшу). Валидация — те же правила L0–L2 для этих полей.

## 7. Валидация ответа модели

Порядок фиксирован, реализуется в `usecase/triage` (функции `validateClassification`, `validateImageAnalysis`, `validateAdultCheck`), общий для любых адаптеров, провайдеров и маршрутов.

### 7.1 Уровень L0 — признак остановки

| `StopReason` из порта | Действие |
|---|---|
| `end_turn` | дальше L1 |
| `refusal` | результат `refused`: без повторов, `needs_human` с `llm_refusal` (`03` §6) |
| `max_tokens` | результат `invalid` с кодом `truncated_output`; повтор с удвоенным `max_tokens` (`03` §6) |
| любой другой | результат `invalid` с кодом `unexpected_stop` |

### 7.2 L1 и L2 — структура, диапазоны, длины

1. Ответ — ровно один JSON-объект (допускаются пробелы вокруг). Иначе `invalid_json`.
2. Перед проверкой схемы: строковые значения полей-перечислений (`category`, `sentiment`, `importance`, `urgency`, `suggested_action`, `template_id`, `image_text_consistency`, `content_type`, `adult_content`, `minor_indicator`, элементы `sensitive_flags`) приводятся к нижнему регистру и обрезаются по пробелам (документация не гарантирует регистр `enum`). Это не считается исправлением.
3. Проверка схемой (L1): лишнее поле (в том числе галлюцинированное), отсутствующее поле, неверный тип, значение вне `enum` -> `schema_violation` с JSON-путём.
4. L2 (код):

| Поле | Правило | При нарушении |
|---|---|---|
| все числа уверенности | конечное, 0 ≤ x ≤ 1 | `out_of_range` |
| `reason`, `description` | после trim 1–300 рун | `out_of_range` |
| `product` | после trim пустая строка -> `null`; > 64 рун | `out_of_range` |
| `order_refs` | ≤ 10 элементов, каждый `^[A-Za-z0-9-]{3,32}$` после trim; дубликаты удаляются без ошибки | `out_of_range` |
| `objects` | ≤ 10, каждый 1–40 рун после trim; пустые элементы удаляются без ошибки | `out_of_range` |
| `visible_text` | > 2000 рун -> обрезать до 2000, `VisibleTextTruncated = true` (не ошибка) | — |
| `template_id` при `suggested_action = reply_template` | не `null` | `missing_template` |

Любая ошибка L1/L2 = невалидный ответ, обработка по `03` §6.4 (повтор того же маршрута, затем следующий кандидат, затем `needs_human`).

### 7.3 L3 — семантические исправления (не ошибка, но флаг)

| Условие | Исправление | Флаг `SanitizedFields` |
|---|---|---|
| элемент `order_refs` не найден подстрокой (без учёта регистра) ни в маскированном тексте тикета, ни в `visible_text` сводок изображений | удалить элемент | `order_refs` |
| `template_id` не `null`, а `suggested_action ≠ reply_template` | заменить на `null` | `template_id` |
| нет переданных сводок изображений, а `image_text_consistency ≠ not_applicable` | заменить на `not_applicable` | нет (пишется в лог как `normalized`) |
| `visible_text` пуст, а `text_language ≠ und` | заменить на `und` | нет |
| дубликаты в `sensitive_flags` | удалить, отсортировать | нет |

Непустой `SanitizedFields` у эффективной классификации даёт причину `output_sanitized` (`02` §3, H-14).

### 7.4 Что делает fake-провайдер с невалидными ответами

Fake умеет вернуть каждый вариант нарушения из таблиц 7.1–7.3 по сценарию (`03` §9), чтобы каждая строка была покрыта тестом.

## 8. Ограничения на вложения (сводка)

| Проверка | Где | Значение | Код |
|---|---|---|---|
| число вложений | API | ≤ 5 | 422 `too_many_attachments` |
| размер одного файла | API | ≤ 10 MiB | 413 `attachment_too_large` |
| размер всего запроса | API | ≤ 26 MiB (`http.MaxBytesReader`) | 413 `request_too_large` |
| формат по сигнатуре | API | JPEG, PNG, GIF, WebP (не анимированный) | 422 `unsupported_media_type` |
| размеры по заголовку (`image.DecodeConfig`) | API | каждая сторона 1–12 000, произведение ≤ 40 000 000 | 422 `image_dimensions_exceeded` |
| заголовок не читается | API | | 422 `invalid_image` |
| полное декодирование | воркер | ошибка | вложение `rejected` (`decode_failed`) |
| маленькое изображение | воркер | любая сторона < 16 px | вложение `skipped` |
| размер после обработки | воркер | base64 ≤ 5 MB после уменьшения до 1568 px и перекодирования (JPEG q=90; при превышении повтор с q=75) | `rejected` (`too_large_after_processing`) |

## Amendments (M9)

Поправки по итогам ревью спеки против кода (`docs/reports/M9.md`); код считается согласованным поведением.

1. §5.6, `ticket.escalated`: `trigger` принимает одно значение `low_confidence` (классификация: уверенность ниже порога `auto` быстрого маршрута, `02` §4.1; изображение: `safe` ниже `safe_min_confidence`, `02` §4.2). `step` — `classify` или `image`. Запись делается перед вызовом сильного уровня, не для сохранённого сильного результата.
2. §5.6, `job.retry_scheduled`: дополнительный ключ `counted` (`true`/`false`, засчитана ли попытка, `03` §5.3).
3. §5.6, `ticket.decided`: ключи без значения (`priority` при `auto_handle`, `threshold_route`, `template_id` при отсутствии) не пишутся; `reasons` при `auto_handle` — пустая строка.
4. §5.6, `llm.call_failed`: не пишется для исходов `refusal` и `max_tokens` (`03` Amendments п. 7).
5. §2.6, `Proposed`: при отсутствии классификации снимок пуст и отдаётся в API как `proposed: null` (вопрос M1 №3).
6. §2.6, правила закрытия: проверка версии выполняется до проверки «закрыто» (п. 2 раньше п. 1), чтобы проигравший ревьюер получил `version_conflict` (EC-103); владелец актуальной версии закрытого ревью получает `review_closed` (EC-101).
7. §5.3, `CHECK` у `review_items` допускает открытое ревью с частично заполненными `resolution`/`final`/`resolved_at` (вопрос M1 №2). Инвариант держит домен (`review.Resolve`); ужесточение `CHECK` до «все три `NULL` при `open`» — предложение на будущую миграцию, сейчас не меняется.
8. §3, отмена: `RequestCancel` допустим в `queued` и `processing`, повтор ничего не меняет (версия не растёт); `Cancel` из `queued` прямой, из `processing` требует `CancelRequestedAt`; иначе `invalid_state_transition`. Терминальная финализация тикета в `queued` проходит `queued -> processing -> decided` в одной транзакции (версия +2, без аудита `ticket.processing_started`).
9. §2.2: `FinalVerdict` остаётся `NULL`, если анализ не получен (`restricted` после `image_analysis_failed`, `quarantined` после отказа); аудит `attachment.quarantined` тогда пишет `verdict = none`. `Animated` пишет воркер по декодеру; приём всегда пишет `false`.
10. §7.2: дубли в `order_refs` и `objects` удаляются до проверки лимита (10 элементов); при пустом `visible_text` `text_language` принудительно `und` без флага.
