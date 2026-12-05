# 03. Поток обработки, очередь, отказы

Все сравнения времени в SQL используют параметр `$now` из порта `Clock`, а не `now()` БД: так тесты управляют временем фейковыми часами. Все тайм-ауты и периоды — из `internal/config` (`00` §7); параметры вызовов LLM (тайм-аут, ретраи, breaker, семафоры, бюджет маршрута) — из `config/routing.json` (§6.8).

## 1. Общая схема

```
HTTP POST /v1/tickets
  └─ submitticket (одна транзакция): тикет + вложения + задача + аудит + outbox(ticket.received)
        файлы-оригиналы пишутся в BlobStore до транзакции

worker: цикл аренды задач (N горутин, TT_WORKER_CONCURRENCY)
  └─ processticket
       S1  аренда задачи (SKIP LOCKED), проверка отмены/срока/попыток
       S2  санитизация вложений               -> сохранить сразу
       S3  анализ изображений (кэш -> image_analyze -> image_escalate -> image_adult_check) -> сохранить сразу
       S4  подготовка текста: маскирование, детектор инъекций, обрезка
       S5  классификация (ticket_classify -> ticket_escalate при эскалации) -> сохранить сразу
           каждый этап: маршрут из routing.json, при отказе — цепочка fallback (§6.10)
       S6  policy.Evaluate (чистая функция)
       S7  финализация (одна транзакция, fencing): решение, ревью, статусы, аудит, outbox, задача done
  └─ relayoutbox: публикация событий outbox через Publisher
```

Ядро S2–S6 без хранения — `usecase/triage.TriageUseCase` (входы: тикет, вложения с байтами, ранее сохранённые результаты; выход: результаты шагов и решение). `processticket` оборачивает его арендой, сохранением промежуточных результатов и финализацией. Eval-харнесс вызывает `triage` напрямую без PostgreSQL (`06` §6).

## 2. Приём (`submitticket`)

1. `httpapi` читает multipart с ограничением `http.MaxBytesReader` 26 MiB, проверяет заголовки и вложения по `01` §8 (сигнатура, `image.DecodeConfig`, размеры). Ошибки — `04` §3, ничего не сохраняется.
2. Use case вычисляет `RequestSHA256` (`04` §4.1) и `ContentSHA256` (`01` §2.1).
3. Каждый оригинал пишется в `BlobStore` под `original/<attachment_id>` (ID генерируются заранее). Ошибка хранилища -> 503 `storage_unavailable`, ничего не сохранено в БД (осиротевшие файлы допустимы, они не видны через API; очистка вне рамки).
4. Транзакция `READ COMMITTED`:
   1. `SELECT ... FROM tickets WHERE submitted_by = $1 AND idempotency_key = $2`. Найдено: тот же `request_sha256` -> вернуть существующий тикет (повтор, `Idempotent-Replayed: true`), удалить только что записанные файлы; другой хэш -> 422 `idempotency_key_reused`.
   2. Поиск повтора по содержимому: `SELECT id FROM tickets WHERE customer_id = $1 AND content_sha256 = $2 AND created_at >= $now - interval '24 hours' ORDER BY created_at LIMIT 1` -> `duplicate_of`.
   3. `INSERT tickets` (статус `queued`), `INSERT attachments` (`pending`), `INSERT jobs` (`queued`, `run_at = $now`, `max_attempts = TT_JOB_MAX_ATTEMPTS`), аудит `ticket.received` (+ `ticket.duplicate_detected`), outbox `ticket.received`.
   4. Нарушение уникальности `tickets_idem_uniq` (конкурентный дубль ждал на индексе) -> откат, повтор шага 4.1 один раз в новой транзакции.
5. Ответ 202 (`04` §2.1).

## 3. Санитизация изображений (S2, адаптер `imaging`)

### 3.1 Определение формата (API и воркер)

По первым байтам, заголовок `Content-Type` части не используется для решения:

| Формат | Сигнатура |
|---|---|
| JPEG | `FF D8 FF` |
| PNG | `89 50 4E 47 0D 0A 1A 0A` |
| GIF | `GIF87a` или `GIF89a` |
| WebP | `RIFF????WEBP`; если чанк `VP8X` с флагом анимации (бит 1 байта флагов) -> не поддерживается |

Всё остальное (в том числе HEIC, BMP, TIFF, SVG, PDF) -> 422 `unsupported_media_type`.

### 3.2 Алгоритм санитизации (версия `s1`)

1. Прочитать оригинал из `BlobStore`. Ошибка чтения -> ошибка шага (инфраструктура, ретрай задачи, §5.3).
2. `image.DecodeConfig`: повторная проверка размеров `01` §8 (защита, если файл изменился). Любая сторона < 16 px -> `skipped` (`image_too_small`), дальше не обрабатывается.
3. JPEG: прочитать тег EXIF `Orientation` (0x0112) из сегмента APP1 собственным минимальным парсером (только этот тег; при ошибке разбора считать ориентацию 1).
4. Декодировать: `image/jpeg`, `image/png`, `image/gif` (`gif.DecodeAll`, взять первый кадр, `Animated = len(Image) > 1`), `golang.org/x/image/webp`. Ошибка или паника декодера (перехватывается `recover`) -> `rejected` (`decode_failed`).
5. Применить ориентацию (значения 2–8: отражения и повороты на 90/180/270).
6. Если длинная сторона > `TT_IMAGE_MAX_LONG_EDGE` — уменьшить с сохранением пропорций (`x/image/draw.CatmullRom`).
7. Кодировать: исходный JPEG -> JPEG q=90; PNG, GIF, WebP -> PNG. Энкодеры stdlib не пишут метаданных, поэтому EXIF, XMP, IPTC, ICC, текстовые чанки PNG и комментарии GIF не переносятся.
8. Если длина base64 результата > 5 000 000 байт: для JPEG повторить кодирование с q=75, для PNG — перекодировать в JPEG q=90 (прозрачность заливается белым); если всё ещё больше -> `rejected` (`too_large_after_processing`).
9. `SanitizedSHA256` = SHA-256 результата; записать `sanitized/<sha>` (если файла нет); обновить строку вложения (санитизированные поля, `sanitizer_version = s1`, состояние остаётся `pending`); аудит `attachment.sanitized`. Отдельная короткая транзакция.
10. После фиксации шага 9 удалить `original/<attachment_id>` (ошибка удаления логируется, не влияет на обработку).

Повторный запуск задачи пропускает вложения, у которых уже заполнен `sanitized_sha256` или состояние `rejected`/`skipped`.

## 4. Анализ и классификация (S3–S5)

### 4.1 Анализ изображений (S3)

Для каждого вложения в состоянии `pending` с санитизированными данными, последовательно по `Ordinal`:

1. Если `attachment_analyses` уже содержит строку уровня `fast` (и `strong`, `adult_check`, если нужны) — использовать её, даже если она получена под другой `routing_version` (§6.12).
2. Кэш: для каждого маршрута плана этапа по порядку (первичный, затем fallback) `SELECT FROM image_analyses WHERE sanitized_sha256, route_fingerprint, prompt_version, schema_version, sanitizer_version`. Первое попадание -> строка в `attachment_analyses` (`cache_hit = true`, `route_id` и `fallback_depth` найденного маршрута), аудит `image.analyzed` с `cache_hit=true`, вызова нет.
3. Промах -> вызов через `port.ImageAnalyzer` маршрута этапа (§6) с промптом `image/v1`: системный промпт; в сообщении пользователя сначала блок изображения (base64, `SanitizedMediaType`), затем короткая инструкция (по документации изображение перед текстом работает лучше). Текст тикета в запрос анализа изображения не входит (иначе кэш по хэшу невозможен).
4. Валидный результат: `visible_text` маскируется адаптером `pii` (§4.3, таблица 1) до сохранения, в БД и в сводки для классификации попадает только маскированный текст; затем `INSERT image_analyses ... ON CONFLICT DO NOTHING`, перечитать строку, `INSERT attachment_analyses`. Отдельная короткая транзакция.
5. Эскалация по `02` §4.2 (этап `image_escalate`), затем, если этап задан, проверка 18+ по `02` §4.4 (этап `image_adult_check`, промпт `adult/v1`, схема `adult_check.v1`, тот же кэш с `kind = adult_check`); итоговый вердикт по `02` §5.1.
6. Состояние вложения вычисляется на финализации: максимум по строгости `clear < restricted < quarantined` из всех применимых строк `02` §5.2 и §5.3.

### 4.2 Детектор инъекций (адаптер `injection`, список `inj.v1`)

Вход: тема + текст тикета и `visible_text` всех полученных анализов изображений. Нормализация: NFKC, удаление символов нулевой ширины (U+200B–U+200D, U+FEFF), нижний регистр, схлопывание пробелов. Срабатывание — любое совпадение регулярного выражения из списка:

| Группа | Шаблоны (упрощённо) |
|---|---|
| en | `ignore (all \|any )?(previous\|prior\|above) (instructions\|prompts)`, `disregard (the )?(system\|previous) (prompt\|instructions)`, `you are now`, `system prompt`, `developer mode`, `act as (an? )?(ai\|assistant\|system)` |
| ru | `игнорируй(те)? (все )?(предыдущие\|прошлые) (инструкции\|указания)`, `ты теперь`, `системн(ый\|ого) промпт` |
| uk | `ігноруй(те)? (усі \|всі )?попередні (інструкції\|вказівки)`, `ти тепер`, `системн(ий\|ого) промпт` |
| разметка | `</?\s*(ticket_text\|image\|images\|system\|assistant)\b` |
| схема | `"(suggested_action\|category\|adult_content\|confidence)"\s*:` |

Детектор не считается надёжным (ложные срабатывания допустимы: они лишь отправляют тикет человеку). Тест-набор шаблонов — таблица в `adapter/injection`.

### 4.3 Подготовка текста (S4)

1. Маскирование (адаптер `pii`, порядок применения фиксирован):

| Тип | Шаблон | Проверка | Плейсхолдер |
|---|---|---|---|
| email | `[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}` | — | `[EMAIL_n]` |
| IBAN | 2 буквы, 2 цифры, 11–30 букв/цифр, допускаются пробелы между группами по 4 | mod-97 = 1 | `[IBAN_n]` |
| карта | 13–19 цифр, допускаются одиночные пробелы или дефисы между группами | алгоритм Луна | `[CARD_n]` |
| телефон | `\+?\d[\d\s().-]{7,}\d`, всего 9–15 цифр | — | `[PHONE_n]` |

   Одинаковое значение в одном тикете получает один номер `n` (нумерация с 1 в порядке первого появления, отдельно по типу). Маскируются тема, текст и `visible_text` сводок изображений. Номера заказов вида `A-100234` не маскируются (меньше 9 цифр). Ограничение: номер заказа из 9–15 цифр без букв будет замаскирован как телефон (описывается в README).
2. Детектор инъекций (§4.2) на исходном тексте.
3. Удаление из текста вхождений разделителей `<ticket_text`, `</ticket_text`, `<image`, `</image`, `<images`, `</images` (замена на `[tag removed]`).
4. Обрезка: если маскированный текст длиннее `TT_LLM_MAX_TEXT_RUNES` (12 000), передаются первые 10 000 рун, строка `[... N characters omitted ...]` и последние 2 000 рун; `TextTruncated = true`.

### 4.4 Классификация (S5)

Сообщение пользователя (системный промпт `classify/v1` неизменен между запросами и помечен `cache_control`):

```
<meta channel="email" attachments="2"/>
<subject>...маскированная тема...</subject>
<ticket_text>
...маскированный, очищенный, возможно обрезанный текст...
</ticket_text>
<images>
...сводки по 01 §4...
</images>
```

Классификация вызывается через `port.TextAnalyzer` маршрута этапа `ticket_classify` (эскалация — `ticket_escalate`). Если сохранённая классификация уровня `fast` (или `strong`) для текущих `prompt_version`/`schema_version` уже есть — вызова нет, независимо от того, каким маршрутом и под какой `routing_version` она получена (§6.12). Если `DuplicateOf != nil` и у исходного тикета есть классификации с теми же версиями — они копируются (`copied_from`), вызова нет; если у исходного их ещё нет — классификация выполняется обычным образом. Эскалация по `02` §4.1.

## 5. Очередь задач

### 5.1 Аренда (S1)

```sql
WITH next AS (
  SELECT id FROM jobs
  WHERE (status = 'queued'  AND run_at <= $now)
     OR (status = 'running' AND lease_until < $now)
  ORDER BY run_at, id
  FOR UPDATE SKIP LOCKED
  LIMIT 1
)
UPDATE jobs j
SET status = 'running',
    attempts = j.attempts + 1,
    lease_owner = $owner, lease_token = $token, lease_until = $now + $lease,
    updated_at = $now
FROM next WHERE j.id = next.id
RETURNING j.*;
```

`$owner` = `worker:<hostname>:<pid>`, `$token` — новый UUIDv7 при каждой аренде. Пустой результат -> ожидание `poll` с экспоненциальным ростом 200 мс … 5 с, сброс при успехе.

После аренды, до любой работы, в указанном порядке:

1. Тикет `cancelled` или `CancelRequestedAt != nil` -> финализация отмены (§8.3).
2. `$now > ProcessingDeadline` -> терминальная финализация с кодом `processing_timeout` (§5.4).
3. `attempts > max_attempts` -> терминальная финализация с кодом `processing_failed` (§5.4).
4. Тикет `queued` -> `processing` (+ аудит `ticket.processing_started`); при `processing` — только аудит с номером попытки.

### 5.2 Продление аренды и fencing

- Горутина продления каждые `lease/3`: `UPDATE jobs SET lease_until = $now + $lease WHERE id = $id AND lease_token = $token AND status = 'running'`. 0 строк -> аренда потеряна: отменить контекст задачи, не финализировать, лог `lease_lost`.
- Каждая запись промежуточного результата идемпотентна (уникальные ключи + `ON CONFLICT DO NOTHING`), поэтому запись после потери аренды безвредна.
- Финализация начинается с `UPDATE jobs SET status = 'done' ... WHERE id = $id AND lease_token = $token AND status = 'running'`; 0 строк -> откат всей транзакции финализации.

### 5.3 Ретраи задачи

| Причина ошибки шага | Засчитывается в `attempts` | Новое `run_at` |
|---|---|---|
| все маршруты цепочки этапа недоступны после ретраев внутри вызова (§6.2) или ошибки аутентификации, хотя бы один — не из-за открытого breaker | да (`attempts` уже увеличен арендой) | `$now + backoff(attempts)` |
| ошибка БД, хранилища | да | `$now + backoff(attempts)` |
| все маршруты цепочки пропущены из-за открытого breaker (провайдера или маршрута, §6.3) | нет: `attempts = attempts - 1` | `min(RetryAt по цепочке) + jitter(0–5 с)` |
| остановка воркера (§8.4) | нет: `attempts = attempts - 1` | `$now` |
| падение воркера (аренда истекла) | да (увеличится при следующей аренде) | сразу после истечения аренды |

`backoff(n) = min(30 с × 4^(n−1), 30 мин) × (0.8 … 1.2 случайно)`: 30 с, 2 мин, 8 мин, 30 мин. Перепланирование: `UPDATE jobs SET status = 'queued', run_at = ..., last_error_code = ..., lease_owner = NULL, lease_token = NULL, lease_until = NULL WHERE id = $id AND lease_token = $token`, аудит `job.retry_scheduled`. Если на текущей попытке `attempts = max_attempts` и ошибка засчитываемая — вместо перепланирования терминальная финализация с кодом из §5.4.

Невалидный ответ, отказ модели, исчерпание бюджета и 400/413 от провайдера (после исчерпания цепочки fallback) — не ошибки задачи: это итоговые результаты шага, задача идёт дальше к финализации с `FailureCode`.

### 5.4 Терминальная финализация

Выполняет S6–S7 без вызовов LLM на уже сохранённых результатах. Каждый отсутствующий результат заменяется кодом:

| Случай | Код для отсутствующих результатов |
|---|---|
| последняя ошибка — недоступность провайдера | `llm_unavailable` |
| истёк `ProcessingDeadline` | `processing_timeout` |
| иначе (БД, хранилище, падения) | `processing_failed` |

Отсутствующая классификация -> `ClassifyFailure`; отсутствующий анализ вложения -> `AnalysisFailure`; вложение без санитизированных данных -> `rejected` (`processing_failed`). Задача получает статус `dead`, аудит `job.dead`. Решение всегда `needs_human`.

## 6. Вызов LLM (порты по способностям, реестр, декоратор `llm/resilient`, адаптер провайдера)

Порты (`internal/usecase/port`, Р-05, обоснование — `00` §5.1):

```go
// Способности. Адаптер провайдера реализует один или оба интерфейса.
type TextAnalyzer interface {
    AnalyzeText(ctx context.Context, req TextRequest) (ModelResponse, error)
}
type ImageAnalyzer interface {
    AnalyzeImage(ctx context.Context, req ImageRequest) (ModelResponse, error)
}

// Реестр: анализатор, уже привязанный к маршруту (провайдер, модель, параметры, тайм-аут, guard-ы).
type AnalyzerRegistry interface {
    Text(route resultmeta.RouteID) (TextAnalyzer, error)   // ErrRouteNotFound, ErrCapabilityUnsupported
    Image(route resultmeta.RouteID) (ImageAnalyzer, error) // ErrRouteNotFound, ErrCapabilityUnsupported
}

type TextRequest struct {
    PromptVersion   string
    SystemPrompt    string
    SchemaName      string   // classification.v1
    Schema          []byte
    UserText        string
    MaxOutputTokens int      // 0 = params.max_tokens маршрута; иначе явное значение (×2 при max_tokens, §6.4)
    Trace           CallTrace // TicketID, Stage, Tier, Attempt, FallbackDepth, AttachmentID — для учёта и span-ов, не уходит провайдеру
}
type ImageRequest struct {
    TextRequest              // UserText — короткая инструкция; SchemaName image_analysis.v1 | adult_check.v1
    Image ImageInput         // MediaType, Bytes (санитизированные), Width, Height
}
type ModelResponse struct {
    Body              []byte     // текст ответа (ожидается JSON)
    StopReason        StopReason // end_turn | max_tokens | refusal | other
    Provider          string     // имя экземпляра провайдера
    ModelID           string     // фактический ID из ответа
    Usage             Usage      // Input, Output, CacheRead
    ProviderRequestID string
}
// Ошибки: *port.LLMError{Kind, HTTPStatus, RetryAfter, Scope}, Kind из таблицы §6.1,
// Scope ∈ {provider, route} — к какому breaker-у относится (§6.3);
// port.ErrCircuitOpen{Scope, RetryAt}; port.ErrCapabilityUnsupported; port.ErrRouteBudgetExceeded.
```

Use case не знает провайдера, модель и параметры: он получает план этапа из `usecase/routing` (`routing.Table.Plan(stage)` — упорядоченный список `RouteID`: первичный и fallback), берёт анализатор из реестра и применяет правила fallback (§6.10). Модель, `effort`, `max_tokens`, тайм-аут привязаны к анализатору при сборке реестра в `internal/app`.

Сборка (`internal/app`, composition root):

1. `internal/config` загружает `routing.json` в `routing.Config` и валидирует (§6.9), `policy.json` — в `policy.Config`, затем перекрёстная проверка (`02` §6, правило 9).
2. Для каждого экземпляра провайдера `app` по полю `adapter` выбирает фабрику из таблицы `map[string]ProviderFactory{"anthropic": ..., "fake": ...}` и создаёт клиента (`anthropic.New(cfg, apiKey)`, `fake.New(cfg)`); неизвестный вид адаптера — ошибка старта.
3. Для каждого маршрута: `client.TextAnalyzer(model, params)` / `client.ImageAnalyzer(model, params)` (только для способностей модели из каталога), обёртка `resilient.WrapText/WrapImage(analyzer, routeGuard, providerGuard, clock)`. Guard провайдера создаётся один на экземпляр провайдера и разделяется его маршрутами (§6.3).
4. `registry.New(entries)` (`adapter/llm/registry`) получает готовые анализаторы по интерфейсу и реализует `port.AnalyzerRegistry`; конкретные адаптеры он не импортирует.

### 6.1 Классификация ошибок провайдера

| Ситуация | `Kind` | Ретрай внутри вызова | Ошибка для breaker (уровень) | Fallback (§6.10) | Итог, если цепочка исчерпана |
|---|---|---|---|---|---|
| тайм-аут попытки (`timeout` маршрута) | `timeout` | да | да (маршрут и провайдер) | да | ретрай задачи |
| сетевая ошибка | `network_error` | да | да (провайдер) | да | ретрай задачи |
| 429 с `retry-after` | `rate_limited` | да, пауза = `min(retry-after, 30 с)` | нет | да, после ретраев | ретрай задачи |
| 429 без `retry-after` с `error.details.error_code = enforced_spend_limit_reached` | `auth_error` | нет | да (провайдер) | да | ретрай задачи |
| 500, 502, 503, 504 | `server_error` | да | да (маршрут и провайдер) | да | ретрай задачи |
| 529 | `overloaded` | да | да (маршрут и провайдер) | да | ретрай задачи |
| 401, 403, 402 | `auth_error` | нет | да (провайдер) | да | ретрай задачи |
| 404 (модель не найдена) | `client_error` | нет | да (маршрут) | да | результат шага `llm_request_rejected` |
| 400, 413, 422 | `client_error` | нет | нет | да | результат шага `llm_request_rejected` |
| анализатор не поддерживает способность (`ErrCapabilityUnsupported` от реестра или адаптера) | `capability_unsupported` | нет | нет | да | результат шага `llm_request_rejected` |
| оценка попытки превышает `token_budget` маршрута | `route_budget_exceeded` | нет | нет | да | результат шага `token_budget_exceeded` |
| 200, `stop_reason = refusal` | — (не ошибка) | нет | нет | **нет** | результат шага `llm_refusal` |
| 200, `stop_reason = max_tokens` | — | по §6.4 | нет | по §6.4 | по §6.4 |
| контекст задачи отменён | `cancelled` | нет | нет | нет | прекращение шага без результата |

Ошибки адаптера Anthropic разбираются через `errors.As` в тип ошибки SDK и `StatusCode` (точный тип — по README SDK v2.17.0). Встроенные ретраи SDK выключены. Каждый адаптер обязан отобразить свои ошибки в эти `Kind`; неизвестная ошибка — `server_error`.

### 6.2 Ретраи внутри вызова

До 3 попыток на маршрут (`retries` маршрута, по умолчанию 3). Пауза перед попыткой `i` (i = 1, 2): полный jitter `rand(0, min(8 с, 1 с × 2^i))`, либо `retry-after` по таблице. Если пауза не помещается в оставшееся время аренды минус 30 с — не ждать, вернуть последнюю ошибку. Каждая попытка пишет строку `llm_calls` (с `outcome`, `provider`, `route_id`) и, при ошибке, аудит `llm.call_failed`. Ретраи внутри вызова выполняются до перехода на fallback: fallback — это следующий маршрут после исчерпания ретраев текущего.

### 6.3 Circuit breaker и лимиты: провайдер и маршрут (Р-33)

Два независимых breaker-а с одинаковой машиной состояний и параметрами из `routing.json` (`breaker` провайдера и маршрута; у маршрута по умолчанию наследуются значения провайдера):

| Уровень | Что считает | Кого блокирует при `open` |
|---|---|---|
| провайдер (один на экземпляр провайдера в процессе) | последовательные ошибки с уровнем «провайдер» в §6.1 по всем его маршрутам: `timeout`, `network_error`, `server_error`, `overloaded`, `auth_error` | все маршруты этого провайдера |
| маршрут (один на маршрут в процессе) | последовательные ошибки с уровнем «маршрут» на этом маршруте: `timeout`, `server_error`, `overloaded`, 404 модели | только этот маршрут |

Состояния (для каждого breaker-а):

| Состояние | Поведение | Переход |
|---|---|---|
| `closed` | вызовы проходят; успех обнуляет счётчик | счётчик достиг `failures` (по умолчанию 5) -> `open` на `open` (30 с) |
| `open` | вызов сразу возвращает `ErrCircuitOpen{Scope, RetryAt}` без сети | время вышло -> `half_open` |
| `half_open` | пропускается ровно один пробный вызов, остальные получают `ErrCircuitOpen` | успех -> `closed`, длительность открытия сбрасывается до базовой; ошибка -> `open` на удвоенное время, не больше `open_max` (5 мин) |

Порядок проверки перед попыткой: breaker провайдера, затем breaker маршрута; пробный вызов `half_open` одного уровня не обходит `open` другого. Ошибки, не являющиеся «ошибкой для breaker» (429, 400/413/422, отказ, невалидный ответ), счётчики не меняют; пробный вызов с таким исходом считается успехом связи (`half_open` -> `closed`). Время берётся из порта `Clock`. Состояния экспортируются метрикой `tt_llm_breaker_state{scope, name}`.

Лимиты параллелизма: семафор провайдера (`max_inflight` провайдера) и семафор маршрута (`max_inflight` маршрута, не больше провайдерского — проверяется при старте). Попытка захватывает сначала семафор маршрута, затем провайдера; ожидание ограничено контекстом задачи. Лимит токенов на одну попытку — `token_budget` маршрута (§6.5).

### 6.4 Невалидный ответ и `max_tokens`

Последовательность попыток для шага (классификация, анализ одного изображения или проверка 18+). `R0` — маршрут этапа, на котором получен первый ответ (первичный или fallback после недоступности, §6.10):

| № | Маршрут | `max_tokens` | Когда |
|---|---|---|---|
| 1 | `R0` | `params.max_tokens` маршрута | всегда |
| 2 | `R0` | ×2, если попытка 1 закончилась `max_tokens`, иначе базовый | попытка 1 невалидна (`01` §7.1–7.2) |
| 3 | следующий кандидат: следующий маршрут цепочки этапа после `R0`; если его нет — первичный маршрут этапа эскалации (`ticket_escalate` для `ticket_classify`, `image_escalate` для `image_analyze`) при `escalation.enabled`; для этапов эскалации и `image_adult_check` — только следующий маршрут цепочки | `params.max_tokens` кандидата; ×2, если попытка 2 закончилась `max_tokens` | попытка 2 невалидна и кандидат есть |
| — | — | — | попытка 3 невалидна (или кандидата нет) -> результат `llm_invalid_output` |

Результат попытки 3 записывается с `Tier` этапа шага (а не этапа эскалации), но с `route_id` и `provider` кандидата и `fallback_depth` = его номер в цепочке этапа (для маршрута этапа эскалации — 1) (Р-30). Для эскалации классификации (fast валиден, нужен strong): попытки на маршруте `ticket_escalate` №1 и №2 по тем же правилам `max_tokens`, затем следующий маршрут его цепочки, если есть; все невалидны -> `EscalationFailed`. Отказ (`refusal`) на любой попытке прекращает последовательность без fallback: `llm_refusal`. Попытки невалидного ответа — это не ретраи §6.2 (ретраи §6.2 работают внутри каждой из этих попыток). Если кандидат недоступен (§6.1), он пропускается по правилам §6.10, и берётся следующий маршрут его цепочки; общее число попыток с ответом на шаг не больше 3.

### 6.5 Бюджет токенов

- `used` = сумма `input_tokens + output_tokens` из `llm_calls` по тикету (все попытки и все запуски задачи; скопированные результаты — 0).
- Перед каждой попыткой: `estimate = ⌈байты(SystemPrompt + UserText) / 3⌉ + Σ ⌈w/28⌉·⌈h/28⌉ (санитизированные размеры) + 64 + MaxOutputTokens`.
- `used + estimate > TT_TOKEN_BUDGET_PER_TICKET` -> попытка не выполняется, строка `llm_calls` с `outcome = budget_exceeded`, результат шага `token_budget_exceeded`. Оставшиеся шаги, требующие LLM, тоже получают `token_budget_exceeded` без попыток.
- После ответа `used` увеличивается на фактические `usage.input_tokens + usage.output_tokens`. Если фактический расход превысил бюджет, текущий результат используется, а следующие шаги получают `token_budget_exceeded`.
- Бюджет маршрута: если `estimate > token_budget` маршрута, попытка на этом маршруте не выполняется (`llm_calls.outcome = route_budget_exceeded`), берётся следующий маршрут цепочки (§6.10). Это защита от маршрута с дорогой моделью на огромном входе; общий бюджет тикета проверяется до бюджета маршрута и при превышении fallback не включает.

### 6.6 Тайм-ауты и параллелизм

| Что | Значение |
|---|---|
| попытка вызова LLM | `timeout` маршрута (по умолчанию 60 с), отсчёт после захвата семафоров |
| семафоры вызовов LLM | `max_inflight` провайдера (по умолчанию 4) и маршрута (по умолчанию = провайдерскому), на процесс; ожидание ограничено контекстом задачи |
| аренда задачи (верхняя граница одной попытки) | `TT_JOB_LEASE` (5 мин) |
| обработка тикета целиком | `TT_TICKET_MAX_PROCESSING` (2 ч) |
| запрос к БД | `statement_timeout` = `TT_DB_STATEMENT_TIMEOUT` (5 с) |
| HTTP-сервер | `ReadHeaderTimeout` 5 с, `ReadTimeout` 60 с, `WriteTimeout` 30 с, `IdleTimeout` 120 с |

### 6.7 Модель маршрутизации (`usecase/routing`, Р-28)

Чистый пакет без ввода-вывода. Типы:

| Тип | Поля |
|---|---|
| `Config` | `RoutingVersion`, `SHA256`, `Providers map[string]Provider`, `Routes map[RouteID]Route`, `Stages map[Stage]*RouteID` |
| `Provider` | `Name`, `Adapter` (вид адаптера: `anthropic`, `fake`), `APIKeyEnv` (только имя переменной), `Endpoint` (необязателен, только для адаптеров, которые его поддерживают), `Models map[string]ModelInfo`, `MaxInflight`, `Breaker`, `Extra` (параметры адаптера без секретов, например `fixtures_dir`, `fail_all` у fake) |
| `ModelInfo` | `Capabilities []Capability` (`text`, `vision`, `structured_output`, `effort`, `sampling`) |
| `Route` | `ID`, `Provider`, `Model`, `Params{Effort *string, MaxTokens int, Temperature *float64}`, `Timeout`, `Retries`, `TokenBudget`, `MaxInflight`, `Breaker` (необязателен), `Fallback []RouteID` |
| `Plan` | упорядоченный список `RouteID`: первичный маршрут этапа и его `Fallback` (цепочка не раскрывается рекурсивно: fallback-маршрута берутся только из списка маршрута этапа, собственные `fallback` у них при этом игнорируются, что исключает рост цепочки; проверка циклов §6.9 всё равно выполняется по всему графу) |

Функции: `Validate(cfg, adapters AdapterCatalog) error` (§6.9; `AdapterCatalog` — что каждый вид адаптера умеет: допустимые параметры и способности, передаётся из `app`), `(cfg) Plan(stage) Plan`, `(cfg) StageConfigured(stage) bool`, `Fingerprint(route, adapterKind) [32]byte` (`01` §5.2), `(cfg) Kind(route) StageKind`.

### 6.8 Формат `config/routing.json`

Разбирается `internal/config` с `DisallowUnknownFields`. Длительности — строки Go (`"60s"`). Пример по умолчанию (Anthropic):

```json
{
  "routing_version": "r1",
  "providers": {
    "anthropic": {
      "adapter": "anthropic",
      "api_key_env": "ANTHROPIC_API_KEY",
      "max_inflight": 4,
      "breaker": {"failures": 5, "open": "30s", "open_max": "5m"},
      "models": {
        "claude-haiku-5-5":  {"capabilities": ["text", "vision", "structured_output", "effort"]},
        "claude-opus-5-5":   {"capabilities": ["text", "vision", "structured_output", "effort"]},
        "claude-sonnet-5-5": {"capabilities": ["text", "vision", "structured_output", "effort"]}
      }
    }
  },
  "routes": {
    "anthropic.haiku.classify":  {"provider": "anthropic", "model": "claude-haiku-5-5",
                                  "params": {"effort": "low", "max_tokens": 4096},
                                  "timeout": "60s", "retries": 3, "token_budget": 40000, "fallback": []},
    "anthropic.opus.escalate":   {"provider": "anthropic", "model": "claude-opus-5-5",
                                  "params": {"effort": "medium", "max_tokens": 4096},
                                  "timeout": "90s", "retries": 3, "token_budget": 40000, "max_inflight": 2, "fallback": []},
    "anthropic.sonnet.escalate": {"provider": "anthropic", "model": "claude-sonnet-5-5",
                                  "params": {"effort": "medium", "max_tokens": 4096},
                                  "timeout": "90s", "retries": 3, "token_budget": 40000, "fallback": []},
    "anthropic.haiku.image":     {"provider": "anthropic", "model": "claude-haiku-5-5",
                                  "params": {"effort": "low", "max_tokens": 2048},
                                  "timeout": "60s", "retries": 3, "token_budget": 20000, "fallback": []},
    "anthropic.opus.image":      {"provider": "anthropic", "model": "claude-opus-5-5",
                                  "params": {"effort": "medium", "max_tokens": 2048},
                                  "timeout": "90s", "retries": 3, "token_budget": 20000, "max_inflight": 2, "fallback": []}
  },
  "stages": {
    "ticket_classify":   "anthropic.haiku.classify",
    "ticket_escalate":   "anthropic.opus.escalate",
    "image_analyze":     "anthropic.haiku.image",
    "image_escalate":    "anthropic.opus.image",
    "image_adult_check": null
  }
}
```

`config/routing.fake.json` — та же структура с провайдером `fake` (`adapter: fake`, модели `fake-fast`, `fake-strong` со всеми способностями) и маршрутами `fake.fast.classify`, `fake.strong.classify`, `fake.fast.image`, `fake.strong.image`. `config/routing.fake-fallback.json` добавляет экземпляры `fake_down` (`extra.fail_all = "overloaded"`) и `fake_alt` (обычный fake со своим breaker-ом) и ставит на этапы `ticket_classify`/`image_analyze` маршруты `fake_down.fast.*` с `fallback: ["fake_alt.fast.*", ...]`. Значения `token_budget` в примере — оценка: вход тикета до 12 000 рун (~16 000 токенов по формуле §6.5) + промпт + `max_tokens`; уточняются по live-прогону.

Правила формата:

1. `routing_version` — `^r[0-9]+$`; изменение файла без новой версии ловит тест `config/routing.lock` (как `policy.lock`).
2. `stages` содержит все пять этапов; `ticket_classify` и `image_analyze` обязательны (не `null`); `ticket_escalate`, `image_escalate`, `image_adult_check` могут быть `null` (этап выключен).
3. Секреты в файле невозможны: схема не имеет полей для значений ключей (неизвестное поле, например `api_key`, — ошибка разбора); `api_key_env` — имя переменной по `00` §7. Дополнительно разбор отклоняет любое строковое значение с префиксом `sk-` (защита от вставки ключа в `extra`).
4. `params.temperature` допустим, только если вид адаптера поддерживает параметр `temperature` и у модели есть способность `sampling`; у моделей Anthropic в каталоге нет `sampling` (`00` §3.2), поэтому `temperature` на маршрутах Anthropic — ошибка старта. `params.effort` требует способности `effort` и значения из `low`/`medium`/`high`/`xhigh`/`max`.

### 6.9 Валидация при старте (Р-29)

Выполняется в `config.Load` (чистая часть — `routing.Validate`) и в `app` (наличие фабрики адаптера, секреты, Models API). Любая ошибка — процесс не стартует; сообщение содержит JSON-путь (`routes.anthropic.haiku.image.model`) и код.

| № | Проверка | Код ошибки |
|---|---|---|
| V1 | `routing_version` валиден; lock-файл совпадает (только тест) | `routing_version_invalid` |
| V2 | каждый `routes.*.provider` есть в `providers`; каждый `providers.*.adapter` зарегистрирован в таблице фабрик `app` | `unknown_provider`, `unknown_adapter` |
| V3 | каждый `routes.*.model` есть в каталоге `models` своего провайдера | `unknown_model` |
| V4 | у модели маршрута есть `text` (текстовые этапы) и `vision` (этапы `image_*`) и `structured_output` (все этапы) — для первичного маршрута этапа и всех маршрутов его цепочки fallback | `capability_missing` |
| V5 | параметры маршрута допустимы для вида адаптера и способностей модели (§6.8 п. 4); `max_tokens` в [1, 128000]; `timeout` в (0, 10 мин]; `retries` в [1, 5]; `token_budget` > `max_tokens`; `max_inflight` маршрута ≤ провайдерского | `param_unsupported`, `param_out_of_range` |
| V6 | в графе `fallback` нет самоссылок и циклов (DFS по всем маршрутам, а не только используемым), все ссылки существуют; длина цепочки этапа ≤ 3 | `fallback_cycle`, `fallback_unknown_route`, `fallback_too_long` |
| V7 | все маршруты, достижимые с этапов, одного вида (`text` или `image`) с этапом; маршрут не используется этапами разных видов | `route_kind_mismatch` |
| V8 | `stages` по §6.8 п. 2; неизвестный этап — ошибка | `stage_missing`, `stage_unknown` |
| V9 | для каждого провайдера, на который ссылается хотя бы один достижимый маршрут, переменная `api_key_env` (если вид адаптера требует ключ) задана и непуста; значения в лог не пишутся; имя переменной по формату `00` §7; строковое значение с префиксом `sk-` где угодно в файле (§6.8 п. 3) | `secret_missing`, `secret_env_invalid`, `secret_in_config` |
| V10 | каждый достижимый маршрут есть в `policy.json` `routes` с тем же `kind` (`02` §6, правило 9) | `route_thresholds_missing` |
| V11 | `TT_LLM_VERIFY_MODELS ≠ off`: адаптер с поддержкой проверки (Anthropic: `GET /v1/models/{id}`, поля `capabilities`, `max_tokens`) подтверждает способности каталога и `max_tokens ≤` лимита модели. Расхождение или недоступность API: `warn` — лог `model_verify_failed`, метрика, старт продолжается; `strict` — ошибка старта | `model_verify_failed` |

Неиспользуемые маршруты проверяются по V2–V6 (опечатка в запасном маршруте не должна ждать дня, когда его включат), но не по V9–V11.

### 6.10 Fallback по цепочке маршрутов (Р-32)

Выполняет `usecase/triage` для каждой попытки шага (§6.4) по плану этапа `[R0, R1, R2]`:

```
для Ri в плане, начиная с текущего:
  реестр не дал анализатор (ErrCapabilityUnsupported) -> llm_calls(capability_unsupported), аудит llm.fallback_used, следующий
  бюджет тикета исчерпан                              -> результат token_budget_exceeded, fallback НЕ выполняется
  estimate > token_budget(Ri)                         -> llm_calls(route_budget_exceeded), следующий
  вызов (внутри: breaker провайдера, breaker маршрута, семафоры, ретраи §6.2):
    ответ получен (любой stop_reason)                 -> вернуть ответ с route_id = Ri, fallback_depth = i
    ErrCircuitOpen, unavailable, rate_limited, auth   -> следующий
    client_error (400/404/413/422)                    -> следующий
    cancelled                                         -> прекратить шаг
цепочка исчерпана:
  все пропуски — только ErrCircuitOpen                -> ретрай задачи без засчёта (§5.3)
  была недоступность/auth                             -> ретрай задачи с засчётом (§5.3)
  иначе (client_error, capability, route budget)      -> результат llm_request_rejected / token_budget_exceeded
```

- Каждый переход пишет аудит `llm.fallback_used` (`from_route`, `to_route`, `cause`) и метрику `tt_llm_fallback_total`.
- Ответ получен -> дальше работает валидация и §6.4; `refusal` на любом маршруте — итог `llm_refusal`, следующий маршрут не вызывается.
- Отсутствие vision в рантайме возможно только при расхождении каталога и фактических возможностей модели (каталог проверен при старте, V4): реестр или адаптер возвращает `ErrCapabilityUnsupported`, маршрут пропускается, в лог пишется ошибка уровня `error` с `route_id` (это ошибка конфигурации, её надо исправить).
- Ретрай задачи начинает план снова с `R0` (breaker-ы могли закрыться).
- Fallback не меняет `Tier`: результат fallback-маршрута этапа `ticket_classify` — это `fast`-классификация, оцениваемая по порогам своего маршрута (`02` §6.1).

### 6.11 Второй провайдер: соответствие для будущего адаптера (Р-34)

Адаптер `adapter/llm/openaicompat` не реализуется. Чтобы порт не оказался заточенным под Anthropic, спецификация фиксирует, как он отобразился бы:

| Порт | Anthropic (реализуется) | OpenAI-совместимый Chat Completions (не реализуется) |
|---|---|---|
| `SystemPrompt` | `system` с `cache_control` | сообщение `role: system` |
| `Schema` | `output_config.format` (JSON Schema) | `response_format: {type: json_schema, json_schema: {strict: true, schema}}`, если сервер поддерживает; иначе модель без `structured_output` в каталоге и V4 не пропустит её |
| `Image` | блок `image` base64 перед текстом | часть `image_url` с `data:` URI |
| `effort` | `output_config.effort` | `reasoning_effort` у моделей, которые его поддерживают; иначе параметр недопустим (V5) |
| `temperature` | запрещён (нет `sampling`) | допустим при способности `sampling` |
| `StopReason` | `end_turn`/`max_tokens`/`refusal` | `finish_reason`: `stop` -> `end_turn`, `length` -> `max_tokens`, `content_filter` или поле `refusal` -> `refusal` |
| ошибки | §6.1 по `StatusCode` SDK | те же HTTP-коды -> те же `Kind`; 529 не используется |
| ключ | `ANTHROPIC_API_KEY` | `OPENAI_COMPAT_API_KEY`, `endpoint` провайдера обязателен |

### 6.12 Смена маршрутизации между ретраями

Маршрутизация читается при старте процесса и в процессе не меняется. Если воркер перезапущен с другим `routing.json` во время обработки тикета:

1. Сохранённые результаты (классификации, анализы, проверки 18+) не пересчитываются: шаг считается выполненным по наличию результата для текущих `prompt_version`/`schema_version` (§4.1, §4.4), независимо от маршрута и `routing_version`.
2. Недостающие шаги выполняются по новой маршрутизации.
3. Политика применяет пороги маршрута каждого результата; маршрут, отсутствующий в текущей политике, даёт `route_unknown` (`02` H-26).
4. Решение хранит все `routing_versions` (`01` §2.5), аудит `ticket.decided` — тоже. Смешение версий допустимо и видно в данных.
5. Кэш изображений не зависит от `routing_version`: ключ — `route_fingerprint` (новая маршрутизация с той же моделью и параметрами попадает в кэш).
| webhook-доставка | `timeout` получателя (по умолчанию 5 с, максимум 10 с) на весь запрос, включая чтение ответа (§10.2) |

## 7. Отказы по шагам

| Шаг | Отказ | Поведение | Итог для тикета |
|---|---|---|---|
| приём | БД недоступна | 503 `db_unavailable`, ничего не сохранено | клиент повторяет с тем же ключом |
| приём | хранилище недоступно | 503 `storage_unavailable` | то же |
| S1 аренда | БД недоступна | лог, пауза 1 с … 30 с, состояние не меняется | обработка позже |
| S1 | тикет отменён / срок истёк / попытки исчерпаны | §5.1 | `cancelled` / `needs_human` |
| S2 санитизация | файл не декодируется | вложение `rejected` | дальше; `attachment_unprocessable` |
| S2 | хранилище недоступно | ретрай задачи | при исчерпании `processing_failed` |
| S3 анализ | провайдер недоступен (после ретраев) | ретрай задачи; уже полученные анализы сохранены | при исчерпании `image_analysis_failed` |
| S3 | breaker открыт | отложить задачу без засчёта попытки | срок 2 ч, затем `processing_timeout` |
| S3 | невалидный ответ трижды | `AnalysisFailure = llm_invalid_output` | `restricted`, `image_analysis_failed` |
| S3 | отказ модели | `AnalysisFailure = llm_refusal` | `quarantined`, `image_refused` |
| S3 | 400/413 | `AnalysisFailure = llm_request_rejected` | `restricted`, `image_analysis_failed` |
| S3 | бюджет | `AnalysisFailure = token_budget_exceeded` | `restricted`, `image_analysis_failed` |
| S3 | эскалация (safe с низкой уверенностью) не удалась | вердикт `uncertain` (`02` §5.1) | `restricted`, `image_uncertain` + `image_analysis_failed` (или `image_refused`) |
| S5 классификация | провайдер недоступен | ретрай задачи | при исчерпании `llm_unavailable` |
| S5 | невалидный ответ по §6.4 | `ClassifyFailure = llm_invalid_output` | `needs_human` |
| S5 | отказ модели | `ClassifyFailure = llm_refusal` | `needs_human` |
| S5 | 400/413 | `ClassifyFailure = llm_request_rejected` | `needs_human` |
| S5 | бюджет | `ClassifyFailure = token_budget_exceeded` | `needs_human` |
| S5 | эскалация не удалась | `EscalationFailed` | `needs_human`, `escalation_failed` |
| S3/S5 | первичный маршрут этапа недоступен, fallback ответил | результат fallback-маршрута (`fallback_depth ≥ 1`), аудит `llm.fallback_used` | по политике с порогами fallback-маршрута |
| S3/S5 | breaker провайдера открыт, в цепочке есть маршрут другого провайдера | маршруты открытого провайдера пропускаются без сети | по политике |
| S3/S5 | вся цепочка этапа пропущена из-за открытых breaker-ов | отложить задачу без засчёта попытки до `min(RetryAt)` | срок 2 ч, затем `processing_timeout` |
| S3 | маршрут изображения без vision в рантайме (`capability_unsupported`) | маршрут пропущен; при исчерпании цепочки `AnalysisFailure = llm_request_rejected` | `restricted`, `image_analysis_failed` |
| S3 | проверка 18+ (`image_adult_check`) не получена | вердикт `uncertain` (`02` §5.1.1) | `restricted`, `image_uncertain` + `image_analysis_failed` |
| старт | ошибка `routing.json`, `policy.json` или их согласованности (§6.9) | процесс не стартует, код и JSON-путь в stderr | — |
| S6 политика | — (чистая функция; невалидный конфиг не даёт процессу стартовать) | — | — |
| S7 финализация | ошибка БД | откат, ретрай задачи (засчитывается) | повтор финализации на сохранённых результатах |
| S7 | аренда потеряна | откат, без ретрая (задачу уже взял другой воркер) | финализирует другой воркер |
| outbox | publisher `log` вернул ошибку; для `webhook` — ошибка БД при раскладке по доставкам | `attempts + 1`, `next_attempt_at = $now + min(5 с × 2^attempts, 10 мин)`, бессрочно | на тикет не влияет |
| webhook | получатель недоступен, 5xx, 408, 429, тайм-аут | ретрай доставки по §10.2; после `max_attempts` — dead-letter | на тикет не влияет |
| webhook | 4xx (кроме 408, 429), адрес запрещён, тело больше лимита | сразу dead-letter без ретраев | на тикет не влияет |

## 8. Идемпотентность, повторная доставка, отмена, остановка

### 8.1 Финализация (S7), одна транзакция

1. Fencing (`§5.2`). 0 строк -> откат.
2. `SELECT ... FROM tickets WHERE id = $1 FOR UPDATE`. Если `cancel_requested_at IS NOT NULL` -> ветка отмены (§8.3). Если статус не `processing` -> откат, лог `unexpected_ticket_status` (защитная ветка).
3. Обновить состояния вложений (`01` §2.2), аудит `attachment.quarantined` для карантина.
4. `INSERT decisions` (уникальность по `ticket_id`).
5. При `needs_*`: `INSERT review_items` (`open`, версия 1), аудит `review.opened`.
6. Тикет -> `auto_handled` или `in_review`, `decided_at`, `version + 1`; аудит `ticket.decided`.
7. Outbox: `ticket.classified` (если классификация есть; эффективные метки и мета результата), затем `ticket.auto_handled` или `ticket.review_opened`; для каждого вложения в карантине — `attachment.quarantined`.
8. Коммит.

### 8.2 Повторная доставка

| Ситуация | Почему безопасно |
|---|---|
| повтор `POST /v1/tickets` с тем же ключом | §2 шаг 4.1: тот же тикет, LLM не вызывается |
| воркер упал после вызова LLM, до сохранения | при следующей аренде вызов повторяется (токены учитываются оба раза, бюджет это видит) |
| воркер упал после сохранения результата шага | результат читается из БД, вызова нет |
| два воркера взяли одну задачу (аренда истекла у живого, но медленного) | промежуточные записи идемпотентны; финализирует только владелец текущего `lease_token`; `decisions.ticket_id UNIQUE` — последняя линия |
| событие outbox опубликовано, а отметка `published_at` не записалась | повторная публикация с тем же `event_id`, потребитель дедуплицирует |
| одинаковое изображение в разных тикетах | кэш `image_analyses` (Р-27) |

### 8.3 Отмена

API (`cancelticket`, транзакция с `FOR UPDATE` тикета):

| Статус тикета | Действие | Ответ |
|---|---|---|
| `queued` | тикет `cancelled`, задача `cancelled`, аудит `ticket.cancel_requested` и `ticket.cancelled`, outbox `ticket.cancelled` | 200, `status: cancelled` |
| `processing`, отмена ещё не запрошена | `cancel_requested_at = $now`, аудит `ticket.cancel_requested` | 202, `status: processing`, `cancel_requested: true` |
| `processing`, отмена уже запрошена | ничего | 202, как выше |
| `cancelled` | ничего | 200 |
| `auto_handled`, `in_review`, `resolved` | ничего | 409 `ticket_not_cancellable` |

Воркер проверяет `cancel_requested_at` после аренды, перед каждым вызовом LLM и на финализации. Обнаружив запрос: тикет `cancelled`, задача `cancelled`, вложения остаются `pending`, решение не пишется, аудит `ticket.cancelled`, outbox `ticket.cancelled`. Уже идущий вызов LLM не прерывается; его результат сохраняется (кэш, учёт токенов).

### 8.4 Остановка воркера

SIGTERM/SIGINT: прекратить аренду; ждать текущие задачи до `TT_WORKER_SHUTDOWN_GRACE` (30 с); затем отменить их контексты и освободить задачи (`status = queued`, `run_at = $now`, `attempts = attempts − 1`, поля аренды очищены, условие `lease_token = $token`). Если освобождение не удалось — задача вернётся по истечении аренды. Ретранслятор outbox завершает текущую пачку.

## 9. Fake-провайдер (`adapter/llm/fake`)

Детерминированный, без сети. Реализует `port.TextAnalyzer` и `port.ImageAnalyzer` (способности модели — из каталога `routing.json`; для модели без `vision` анализатор изображений не создаётся, а принудительный режим `extra.deny_vision = true` возвращает `ErrCapabilityUnsupported` в рантайме — для теста §6.10). В одном процессе может быть несколько экземпляров (`fake`, `fake_alt`, `fake_down`) с независимыми breaker-ами и семафорами — так проверяется межпровайдерный fallback без второго реального провайдера (Р-34). `extra.fail_all` (`overloaded`, `server_error`, `timeout`, `client_error`) заставляет экземпляр отвечать этой ошибкой на любой ключ. Режимы:

| Режим | Источник ответов | Для чего |
|---|---|---|
| `script` | Go API: `fake.New(fake.Script{Key -> []Step})` | unit- и интеграционные тесты, сценарии отказов |
| `fixture` | каталог `TT_FAKE_FIXTURES_DIR` или карта, переданная eval-харнессом | eval в CI (`06` §4), демонстрация в compose |
| `rules` | ключевые слова -> категория/действие, изображения всегда `safe` 0.95 | демонстрация без ключа; качество не оценивается |

Ключ ответа: `sha256(step + "\n" + tier + "\n" + prompt_version + "\n" + content_key)`, где `content_key` — маскированный текст после §4.3 для `classify` и `SanitizedSHA256` hex для `image` и `adult_check`. Маршрут и экземпляр провайдера в ключ не входят: при fallback с `fake_down` на `fake_alt` тот же пример получает тот же ответ (на этом построен G8, `06` §5.2). Для eval ключ вычисляет харнесс по тем же функциям, автор примера ключей не пишет (`06` §3). В режиме `script` шаг может быть привязан к экземпляру (`provider: "fake_alt"`), чтобы тест различал маршруты.

`Step` (последовательные вызовы с одним ключом берут шаги по очереди; последний шаг повторяется):

```json
{"stop_reason": "end_turn", "body": {"...": "объект ответа"}}
{"stop_reason": "end_turn", "raw": "not json {"}
{"stop_reason": "max_tokens", "raw": "{\"category\": \"deliv"}
{"stop_reason": "refusal", "raw": ""}
{"error": "timeout" | "network_error" | "rate_limited" | "server_error" | "overloaded" | "auth_error" | "client_error", "retry_after_s": 3}
{"block_until_cancelled": true}
```

`usage` у fake: `input = ⌈len(UserText)/3⌉ + 100`, `output = ⌈len(body)/3⌉`, если в шаге не указано явно. Отсутствующий ключ в `script`/`fixture` -> ошибка `client_error` с текстом `fake: no response for key <hex>` (тест падает явно). `ModelID` = модель маршрута (`fake-fast` / `fake-strong` в `routing.fake.json`), `Provider` = имя экземпляра.

## 10. Outbox

### 10.1 Ретранслятор

Ретранслятор (горутина в `cmd/worker`, use case `relayoutbox`), каждые `TT_OUTBOX_POLL`: транзакция `SELECT ... FROM outbox WHERE published_at IS NULL AND next_attempt_at <= $now ORDER BY created_at LIMIT 50 FOR UPDATE SKIP LOCKED`; публикация по одному в порядке `created_at`; успех -> `published_at = $now`; ошибка -> §7. Порядок событий между тикетами не гарантируется, внутри тикета — по `created_at` при одном ретрансляторе.

Публикаторы (порт `Publisher`): `log` — строка `slog` уровня info с `event_id`, `event_type`, `aggregate_id`; `webhook` — §10.2. Сетевых вызовов внутри транзакции ретранслятора нет ни у одного публикатора.

### 10.2 Webhook-публикатор (M7, Р-36)

**Раскладка.** Публикатор `webhook` в транзакции ретранслятора вставляет для события по строке `webhook_deliveries` (`pending`, `next_attempt_at = $now`) на каждого включённого получателя, подписанного на `event_type`; `ON CONFLICT (event_id, recipient_id) DO NOTHING`. Событие без подписчиков просто помечается опубликованным. Так повторная публикация (EC-97) не создаёт дублей, а медленный получатель не держит транзакцию outbox.

**Диспетчер** (use case `dispatchwebhooks`, горутина воркера, каждые `TT_WEBHOOK_DISPATCH_POLL`): `SELECT ... FROM webhook_deliveries WHERE status = 'pending' AND next_attempt_at <= $now ORDER BY next_attempt_at LIMIT 20 FOR UPDATE SKIP LOCKED`, затем сразу `next_attempt_at = $now + timeout + 30 с` (аренда) и коммит; отправка вне транзакции через порт `WebhookSender` (параллельно до `TT_WEBHOOK_DISPATCH_CONCURRENCY`); результат — отдельная короткая транзакция.

**Конфиг получателей** `config/webhooks.json` (`TT_WEBHOOKS_FILE`), разбор с `DisallowUnknownFields`, ошибка — процесс не стартует:

```json
{
  "recipients": [
    {"id": "crm", "url": "https://hooks.example.org/tt", "secret_env": "TT_WEBHOOK_CRM_SECRET",
     "events": ["ticket.classified", "ticket.auto_handled", "ticket.review_opened", "ticket.review_resolved"],
     "timeout": "5s", "max_body_bytes": 65536, "max_attempts": 12, "enabled": true, "allow_private_network": false}
  ]
}
```

Правила: `id` — `^[a-z0-9-]{1,32}$`, уникален; `url` — абсолютный `https://` без userinfo и фрагмента (`http://` допустим только при `allow_private_network: true` и `TT_WEBHOOK_ALLOW_PRIVATE=true`); хост-литерал IP из запрещённых диапазонов — ошибка уже при старте; `secret_env` — имя переменной по `00` §7, значение ≥ 32 байт; `events` — непустое подмножество `04` §6; `timeout` в (0, 10 с]; `max_body_bytes` в [1 KiB, 1 MiB]; `max_attempts` в [1, 20]. Получатель удалён из файла при наличии `pending`-доставок -> такие доставки при следующей выборке уходят в dead-letter с причиной `recipient_removed`.

**Запрос.** `POST url`, тело — конверт `04` §6, собранный из строки `outbox` детерминированной сериализацией (фиксированный порядок полей конверта, ключи `data` отсортированы), поэтому байты одинаковы при каждой попытке; заголовки:

| Заголовок | Значение |
|---|---|
| `Content-Type` | `application/json` |
| `X-TT-Event-Id` | `event_id` |
| `Idempotency-Key` | `event_id` (идемпотентный ключ события, одинаков для всех попыток и всех получателей) |
| `X-TT-Delivery-Id` | `webhook_deliveries.id` |
| `X-TT-Event-Type` | `event_type` |
| `X-TT-Timestamp` | Unix-время попытки, секунды (из порта `Clock`) |
| `X-TT-Signature` | `v1=<hex(HMAC-SHA256(secret, timestamp + "." + body))>` |
| `User-Agent` | `ticket-triage-webhook/1` |

Получатель проверяет подпись постоянным временем и отклоняет метку времени старше 5 минут (описано в README). Ротация секретов вне рамки.

**Ответ и ретраи.**

| Исход | Действие |
|---|---|
| 2xx | `delivered`, `delivered_at = $now`; тело ответа читается не больше 64 KiB и отбрасывается |
| 408, 429, 5xx, тайм-аут, сетевая ошибка, ошибка TLS | `attempts + 1`; `next_attempt_at = $now + min(5 с × 2^attempts, 1 ч)` (без jitter: доставки независимы); при `attempts = max_attempts` -> dead-letter `max_attempts` |
| 3xx | редирект не выполняется; считается ошибкой `redirect_not_followed`, как 4xx -> dead-letter `rejected_by_recipient` |
| прочие 4xx | dead-letter `rejected_by_recipient` без ретраев |
| адрес запрещён при соединении (SSRF) | dead-letter `blocked_address` без ретраев |
| конверт больше `max_body_bytes` | dead-letter `payload_too_large` до отправки |

Dead-letter: в одной транзакции `status = dead`, строка `webhook_dead_letters`, аудит `webhook.dead_lettered`, метрика. Тело ответа получателя никуда не сохраняется (только HTTP-код и код ошибки).

**SSRF-защита** (адаптер `publisher/webhook`, порт `WebhookSender`):

1. Собственный `http.Transport`: `Proxy: nil` (переменные `HTTP(S)_PROXY` игнорируются), `DialContext` через `net.Dialer` с `Control`-функцией, которая проверяет фактический IP соединения после DNS-разрешения (защита от DNS-rebinding: проверяется адрес каждого соединения, а не результат отдельного запроса DNS).
2. Запрещённые адреса: loopback (`127.0.0.0/8`, `::1`), RFC 1918 (`10/8`, `172.16/12`, `192.168/16`), link-local (`169.254/16`, включая `169.254.169.254`, `fe80::/10`), CGNAT `100.64/10`, ULA `fc00::/7`, `0.0.0.0/8`, `::`, multicast, broadcast, IPv4-mapped IPv6 этих диапазонов, документационные и зарезервированные диапазоны (`net/netip`: `IsPrivate`, `IsLoopback`, `IsLinkLocalUnicast`, `IsMulticast`, `IsUnspecified` + явный список).
3. `CheckRedirect` возвращает `http.ErrUseLastResponse` — редиректы не следуются.
4. `http.Client.Timeout` = `timeout` получателя; `TLSHandshakeTimeout` ≤ `timeout`; `MaxResponseHeaderBytes` 16 KiB; ответ читается через `io.LimitReader`.
5. Исключение только для тестов и локальной разработки: `allow_private_network: true` у получателя **и** `TT_WEBHOOK_ALLOW_PRIVATE=true`; иначе старт отклоняется.

## 11. Наблюдаемость

Метрики Prometheus (`/metrics` у api и worker, worker слушает `TT_METRICS_ADDR`, по умолчанию `:9090`):

| Метрика | Тип | Метки |
|---|---|---|
| `tt_tickets_received_total` | counter | `channel`, `replayed` |
| `tt_decisions_total` | counter | `outcome` |
| `tt_decision_reasons_total` | counter | `reason` |
| `tt_llm_calls_total` | counter | `stage`, `provider`, `route`, `outcome` |
| `tt_llm_tokens_total` | counter | `stage`, `provider`, `route`, `kind` (`input`, `output`, `cache_read`) |
| `tt_llm_call_duration_seconds` | histogram | `stage`, `provider`, `route` |
| `tt_llm_breaker_state` | gauge | `scope` (`provider`, `route`), `name` (0 closed, 1 half_open, 2 open) |
| `tt_llm_fallback_total` | counter | `stage`, `from_route`, `to_route`, `cause` |
| `tt_llm_model_verify_failures_total` | counter | `provider`, `model` |
| `tt_routing_info` | gauge (=1) | `routing_version`, `routing_sha256` (первые 12 символов) |
| `tt_webhook_deliveries_total` | counter | `recipient`, `result` (`delivered`, `retry`, `dead`) |
| `tt_webhook_pending` | gauge | `recipient` (опрос раз в 15 с) |
| `tt_image_cache_total` | counter | `result` (`hit`, `miss`) |
| `tt_jobs_total` | counter | `result` (`done`, `retry`, `dead`, `cancelled`, `lease_lost`) |
| `tt_jobs_ready` | gauge | — (опрос раз в 15 с) |
| `tt_outbox_pending` | gauge | — (опрос раз в 15 с) |
| `tt_reviews_open` | gauge | `priority` (опрос раз в 15 с) |

Трассировка OpenTelemetry: span `process_ticket` (атрибуты `ticket.id`, `job.attempt`), дочерние `sanitize_image`, `analyze_image`, `classify`, `llm.call` (`stage`, `tier`, `provider`, `route`, `model`, `routing_version`, `fallback_depth`, `prompt_version`, `outcome`, токены), `webhook.deliver` (`recipient`, `attempt`, `http_status`), `policy.evaluate`, `finalize`; HTTP-span-ы сервера. Содержимое тикетов и ответов в атрибуты не пишется. Экспортёр `none` или `stdout`.

Логи: `request_id`, `ticket_id`, `job_id`, `step`, `stage`, `tier`, `provider`, `route_id`, `routing_version`, коды исходов, длительности; у webhook — `recipient_id`, `delivery_id`, HTTP-код (URL получателя не логируется целиком: только хост). Запрещено: текст, тема, `visible_text`, `reason`, тело ответа модели, API-ключи (`00` §5 п. 5; проверяется тестом-перехватчиком логов в M4 и M6).

## Amendments (M9)

Поправки по итогам ревью спеки против кода (`docs/reports/M9.md`); код считается согласованным поведением.

1. §6.10 против `02` §4.1: правило «цепочка исчерпана -> ретрай задачи» действует только для этапов первого прохода (`ticket_classify`, `image_analyze`). Исчерпание цепочки этапа эскалации (`ticket_escalate`, `image_escalate`) и `image_adult_check` из-за недоступности или открытых breaker-ов — итог шага: `EscalationFailed` для классификации, `uncertain` + `image_analysis_failed` для уровня изображения (`02` §4.1, §5.1, §5.1.1; EC-58, EC-142). Валидный результат первого прохода сохраняется.
2. §6.4 и §6.10: если на попытке 2 или 3 последовательности §6.4 маршрут становится недоступным, шаг идёт дальше по цепочке; исчерпание цепочки на этих попытках обрабатывается по правилам исчерпания (ретрай задачи или `llm_request_rejected`), а не как `llm_invalid_output`. Кандидат попытки 3 из этапа эскалации получает `fallback_depth` = 1 + его позиция в цепочке этапа эскалации.
3. §5.4: терминальная финализация всегда даёт `needs_human`, даже если все результаты сохранены и политика сама дала бы `auto_handle` или `needs_approval`; код терминального случая (`llm_unavailable`, `processing_timeout`, `processing_failed`) всегда добавляется в `Reasons`, приоритет пересчитывается по `02` §7. Код неудачи шага, закончившегося решением, хранится в `jobs.last_error_code`.
4. §5.1 п. 2 и §7 (строки «breaker открыт»): срок `ProcessingDeadline` проверяется обработчиком после каждой аренды (`processticket`), а не во время шага; задача, которая откладывается без засчёта из-за открытых breaker-ов, получает `processing_timeout` при первой аренде после срока. Следствие для постоянно недоступного провайдера: после первых засчитанных неудач breaker провайдера открывается, дальнейшие попытки откладываются без засчёта, и итоговая причина — `processing_timeout`, а не `llm_unavailable` (обе дают `needs_human`). Eval-примеры E-0274 и E-0275 размечены так (коммит `eval: expect processing_timeout ...`).
5. §6.1, §6.3: `port.LLMError.Scope` имеет три значения: `provider`, `route`, `both`; `timeout`, `server_error`, `overloaded` относятся к `both` (считаются обоими breaker-ами), `network_error` и `auth_error` — к `provider`, 404 модели — к `route`, 429/400/413/422 — ни к одному.
6. §6.2: `retries` маршрута — общее число попыток внутри вызова (3 = три попытки), значение меньше 1 означает одну попытку. 429 без `retry-after` (не лимит расходов) ретраится с паузой jitter. Ожидание семафора, закончившееся отменой контекста, имеет `Kind = cancelled` и не считается breaker-ом.
7. §6.2 и `01` §5.6: аудит `llm.call_failed` пишется для каждой неудачной попытки, кроме исходов `refusal` и `max_tokens` (это ответы, оцениваемые валидацией, а не ошибки).
8. §5.3: аудит `job.retry_scheduled` содержит дополнительный ключ `counted`; `Release` при остановке воркера (§8.4) аудит не пишет. После отмены контекстов при остановке воркер ждёт ещё до 5 с, затем освобождает задачи.
9. §7, строка outbox: пауза ретранслятора — `min(5 с × 2^attempts, 10 мин)` по значению `attempts` до увеличения (5 с, 10 с, 20 с, …). Неудачное событие блокирует последующие события того же тикета в пачке (порядок внутри тикета), события других тикетов продолжаются.
10. §3.2 п. 10: оригиналы вложений `rejected` и `skipped` не удаляются (удаляется только оригинал после сохранения санитизированных данных); через API они не отдаются. Удалять ли их ради приватности — открытое решение пользователя (`docs/reports/M9.md`).
11. §2: окно повтора по содержимому (Р-10) включающее: исходный тикет учитывается, если `created_at >= now − 24 ч`. Повтор с тем же `Idempotency-Key` пишет аудит `ticket.received` с `idempotency_replayed = true` (без задачи и outbox).
