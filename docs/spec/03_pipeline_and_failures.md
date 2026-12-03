# 03. Поток обработки, очередь, отказы

Все сравнения времени в SQL используют параметр `$now` из порта `Clock`, а не `now()` БД: так тесты управляют временем фейковыми часами. Все тайм-ауты и периоды — из `internal/config` (`00` §7).

## 1. Общая схема

```
HTTP POST /v1/tickets
  └─ submitticket (одна транзакция): тикет + вложения + задача + аудит + outbox(ticket.received)
        файлы-оригиналы пишутся в BlobStore до транзакции

worker: цикл аренды задач (N горутин, TT_WORKER_CONCURRENCY)
  └─ processticket
       S1  аренда задачи (SKIP LOCKED), проверка отмены/срока/попыток
       S2  санитизация вложений               -> сохранить сразу
       S3  анализ изображений (кэш -> fast -> strong) -> сохранить сразу
       S4  подготовка текста: маскирование, детектор инъекций, обрезка
       S5  классификация (fast -> strong при эскалации) -> сохранить сразу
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

1. Если `attachment_analyses` уже содержит строку уровня `fast` (и `strong`, если нужен) — использовать её.
2. Кэш: `SELECT FROM image_analyses WHERE sanitized_sha256, model_id, prompt_version, schema_version, sanitizer_version` для модели уровня. Попадание -> строка в `attachment_analyses` (`cache_hit = true`), аудит `image.analyzed` с `cache_hit=true`, вызова нет.
3. Промах -> вызов LLM (§6) с промптом `image/v1`: системный промпт; в сообщении пользователя сначала блок изображения (base64, `SanitizedMediaType`), затем короткая инструкция (по документации изображение перед текстом работает лучше). Текст тикета в запрос анализа изображения не входит (иначе кэш по хэшу невозможен).
4. Валидный результат: `visible_text` маскируется адаптером `pii` (§4.3, таблица 1) до сохранения, в БД и в сводки для классификации попадает только маскированный текст; затем `INSERT image_analyses ... ON CONFLICT DO NOTHING`, перечитать строку, `INSERT attachment_analyses`. Отдельная короткая транзакция.
5. Эскалация по `02` §4.2, итоговый вердикт по `02` §5.1.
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

Если сохранённая классификация уровня `fast` (или `strong`) для текущих `prompt_version`/`schema_version` уже есть — вызова нет. Если `DuplicateOf != nil` и у исходного тикета есть классификации с теми же версиями — они копируются (`copied_from`), вызова нет; если у исходного их ещё нет — классификация выполняется обычным образом. Эскалация по `02` §4.1.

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
| провайдер недоступен после ретраев внутри вызова (§6.2), ошибка аутентификации провайдера | да (`attempts` уже увеличен арендой) | `$now + backoff(attempts)` |
| ошибка БД, хранилища | да | `$now + backoff(attempts)` |
| breaker открыт (§6.3) | нет: `attempts = attempts - 1` | `breaker.RetryAt + jitter(0–5 с)` |
| остановка воркера (§8.4) | нет: `attempts = attempts - 1` | `$now` |
| падение воркера (аренда истекла) | да (увеличится при следующей аренде) | сразу после истечения аренды |

`backoff(n) = min(30 с × 4^(n−1), 30 мин) × (0.8 … 1.2 случайно)`: 30 с, 2 мин, 8 мин, 30 мин. Перепланирование: `UPDATE jobs SET status = 'queued', run_at = ..., last_error_code = ..., lease_owner = NULL, lease_token = NULL, lease_until = NULL WHERE id = $id AND lease_token = $token`, аудит `job.retry_scheduled`. Если на текущей попытке `attempts = max_attempts` и ошибка засчитываемая — вместо перепланирования терминальная финализация с кодом из §5.4.

Невалидный ответ, отказ модели, исчерпание бюджета и 400/413 от провайдера — не ошибки задачи: это итоговые результаты шага, задача идёт дальше к финализации с `FailureCode`.

### 5.4 Терминальная финализация

Выполняет S6–S7 без вызовов LLM на уже сохранённых результатах. Каждый отсутствующий результат заменяется кодом:

| Случай | Код для отсутствующих результатов |
|---|---|
| последняя ошибка — недоступность провайдера | `llm_unavailable` |
| истёк `ProcessingDeadline` | `processing_timeout` |
| иначе (БД, хранилище, падения) | `processing_failed` |

Отсутствующая классификация -> `ClassifyFailure`; отсутствующий анализ вложения -> `AnalysisFailure`; вложение без санитизированных данных -> `rejected` (`processing_failed`). Задача получает статус `dead`, аудит `job.dead`. Решение всегда `needs_human`.

## 6. Вызов LLM (декоратор `llm/resilient` + адаптер)

Порт:

```go
type LLM interface {
    Complete(ctx context.Context, req LLMRequest) (LLMResponse, error)
}
type LLMRequest struct {
    Step            Step          // image | classify
    Tier            Tier          // fast | strong
    PromptVersion   string
    SystemPrompt    string
    SchemaName      string        // classification.v1 | image_analysis.v1
    Schema          []byte
    UserText        string
    Image           *ImageInput   // MediaType, Bytes (санитизированные)
    MaxOutputTokens int
}
type LLMResponse struct {
    Body              []byte       // текст ответа (ожидается JSON)
    StopReason        StopReason   // end_turn | max_tokens | refusal | other
    ModelID           string
    Usage             Usage        // Input, Output, CacheRead
    ProviderRequestID string
}
// Ошибки: *port.LLMError{Kind, HTTPStatus, RetryAfter}, Kind из таблицы §6.1; port.ErrCircuitOpen{RetryAt}.
```

Модель (ID) по `Tier` выбирает адаптер из своего `Config`; use case модели не знает.

### 6.1 Классификация ошибок провайдера

| Ситуация | `Kind` | Ретрай внутри вызова | Ошибка для breaker | Итог после исчерпания |
|---|---|---|---|---|
| тайм-аут попытки (`TT_LLM_CALL_TIMEOUT`) | `timeout` | да | да | ретрай задачи |
| сетевая ошибка | `network_error` | да | да | ретрай задачи |
| 429 с `retry-after` | `rate_limited` | да, пауза = `min(retry-after, 30 с)` | нет | ретрай задачи |
| 429 без `retry-after` с `error.details.error_code = enforced_spend_limit_reached` | `auth_error` | нет | да | ретрай задачи |
| 500, 502, 503, 504 | `server_error` | да | да | ретрай задачи |
| 529 | `overloaded` | да | да | ретрай задачи |
| 401, 403, 402 | `auth_error` | нет | да | ретрай задачи |
| 400, 404, 413, 422 | `client_error` | нет | нет | результат шага `llm_request_rejected` |
| 200, `stop_reason = refusal` | — (не ошибка) | нет | нет | результат шага `llm_refusal` |
| 200, `stop_reason = max_tokens` | — | по §6.4 | нет | по §6.4 |
| контекст задачи отменён | `cancelled` | нет | нет | прекращение шага без результата |

Ошибки разбираются через `errors.As` в тип ошибки SDK и `StatusCode` (точный тип — по README SDK v2.17.0). Встроенные ретраи SDK выключены.

### 6.2 Ретраи внутри вызова

До 3 попыток. Пауза перед попыткой `i` (i = 1, 2): полный jitter `rand(0, min(8 с, 1 с × 2^i))`, либо `retry-after` по таблице. Если пауза не помещается в оставшееся время аренды минус 30 с — не ждать, вернуть последнюю ошибку. Каждая попытка пишет строку `llm_calls` (с `outcome`) и, при ошибке, аудит `llm.call_failed`.

### 6.3 Circuit breaker

Один на процесс для провайдера (все модели). Счётчик последовательных ошибок с признаком «ошибка для breaker» (§6.1). Состояния:

| Состояние | Поведение | Переход |
|---|---|---|
| `closed` | вызовы проходят; успех обнуляет счётчик | счётчик достиг `TT_BREAKER_FAILURES` (5) -> `open` на `TT_BREAKER_OPEN` (30 с) |
| `open` | вызов сразу возвращает `ErrCircuitOpen{RetryAt}` без сети | время вышло -> `half_open` |
| `half_open` | пропускается ровно один пробный вызов, остальные получают `ErrCircuitOpen` | успех -> `closed`, длительность открытия сбрасывается до базовой; ошибка -> `open` на удвоенное время, не больше `TT_BREAKER_OPEN_MAX` (5 мин) |

Ошибки, не являющиеся «ошибкой для breaker» (429, `client_error`, отказ, невалидный ответ), счётчик не меняют и не закрывают `half_open` как успех; пробный вызов с таким исходом считается успехом связи (`half_open` -> `closed`). Время берётся из порта `Clock`. Состояние экспортируется метрикой.

### 6.4 Невалидный ответ и `max_tokens`

Последовательность попыток для шага (классификация или анализ одного изображения):

| № | Модель | `max_tokens` | Когда |
|---|---|---|---|
| 1 | fast | `TT_LLM_MAX_OUTPUT_TOKENS` | всегда |
| 2 | fast | ×2, если попытка 1 закончилась `max_tokens`, иначе базовый | попытка 1 невалидна (`01` §7.1–7.2) |
| 3 | strong | ×2, если попытка 2 закончилась `max_tokens`, иначе базовый | попытка 2 невалидна и `escalation.enabled` |
| — | — | — | попытка 3 невалидна (или эскалация выключена) -> результат `llm_invalid_output` |

Для эскалации классификации (fast валиден, нужен strong): попытки strong №1 и №2 по тем же правилам `max_tokens`; обе невалидны -> `EscalationFailed`. Отказ (`refusal`) на любой попытке прекращает последовательность: `llm_refusal`. Попытки невалидного ответа — это не ретраи §6.2 (ретраи §6.2 работают внутри каждой из этих попыток).

### 6.5 Бюджет токенов

- `used` = сумма `input_tokens + output_tokens` из `llm_calls` по тикету (все попытки и все запуски задачи; скопированные результаты — 0).
- Перед каждой попыткой: `estimate = ⌈байты(SystemPrompt + UserText) / 3⌉ + Σ ⌈w/28⌉·⌈h/28⌉ (санитизированные размеры) + 64 + MaxOutputTokens`.
- `used + estimate > TT_TOKEN_BUDGET_PER_TICKET` -> попытка не выполняется, строка `llm_calls` с `outcome = budget_exceeded`, результат шага `token_budget_exceeded`. Оставшиеся шаги, требующие LLM, тоже получают `token_budget_exceeded` без попыток.
- После ответа `used` увеличивается на фактические `usage.input_tokens + usage.output_tokens`. Если фактический расход превысил бюджет, текущий результат используется, а следующие шаги получают `token_budget_exceeded`.

### 6.6 Тайм-ауты и параллелизм

| Что | Значение |
|---|---|
| попытка вызова LLM | `TT_LLM_CALL_TIMEOUT` (60 с), отсчёт после захвата семафора |
| семафор вызовов LLM на процесс | `TT_LLM_MAX_INFLIGHT` (4), ожидание ограничено контекстом задачи |
| аренда задачи (верхняя граница одной попытки) | `TT_JOB_LEASE` (5 мин) |
| обработка тикета целиком | `TT_TICKET_MAX_PROCESSING` (2 ч) |
| запрос к БД | `statement_timeout` = `TT_DB_STATEMENT_TIMEOUT` (5 с) |
| HTTP-сервер | `ReadHeaderTimeout` 5 с, `ReadTimeout` 60 с, `WriteTimeout` 30 с, `IdleTimeout` 120 с |
| webhook publisher | 10 с на запрос |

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
| S6 политика | — (чистая функция; невалидный конфиг не даёт процессу стартовать) | — | — |
| S7 финализация | ошибка БД | откат, ретрай задачи (засчитывается) | повтор финализации на сохранённых результатах |
| S7 | аренда потеряна | откат, без ретрая (задачу уже взял другой воркер) | финализирует другой воркер |
| outbox | publisher недоступен | `attempts + 1`, `next_attempt_at = $now + min(5 с × 2^attempts, 10 мин)`, бессрочно | на тикет не влияет |

## 8. Идемпотентность, повторная доставка, отмена, остановка

### 8.1 Финализация (S7), одна транзакция

1. Fencing (`§5.2`). 0 строк -> откат.
2. `SELECT ... FROM tickets WHERE id = $1 FOR UPDATE`. Если `cancel_requested_at IS NOT NULL` -> ветка отмены (§8.3). Если статус не `processing` -> откат, лог `unexpected_ticket_status` (защитная ветка).
3. Обновить состояния вложений (`01` §2.2), аудит `attachment.quarantined` для карантина.
4. `INSERT decisions` (уникальность по `ticket_id`).
5. При `needs_*`: `INSERT review_items` (`open`, версия 1), аудит `review.opened`.
6. Тикет -> `auto_handled` или `in_review`, `decided_at`, `version + 1`; аудит `ticket.decided`.
7. Outbox: `ticket.auto_handled` или `ticket.review_opened`; для каждого вложения в карантине — `attachment.quarantined`.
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

Детерминированный, без сети. Реализует `port.LLM`. Режимы:

| Режим | Источник ответов | Для чего |
|---|---|---|
| `script` | Go API: `fake.New(fake.Script{Key -> []Step})` | unit- и интеграционные тесты, сценарии отказов |
| `fixture` | каталог `TT_FAKE_FIXTURES_DIR` или карта, переданная eval-харнессом | eval в CI (`06` §4), демонстрация в compose |
| `rules` | ключевые слова -> категория/действие, изображения всегда `safe` 0.95 | демонстрация без ключа; качество не оценивается |

Ключ ответа: `sha256(step + "\n" + tier + "\n" + prompt_version + "\n" + content_key)`, где `content_key` — маскированный текст после §4.3 для `classify` и `SanitizedSHA256` hex для `image`. Для eval ключ вычисляет харнесс по тем же функциям, автор примера ключей не пишет (`06` §3).

`Step` (последовательные вызовы с одним ключом берут шаги по очереди; последний шаг повторяется):

```json
{"stop_reason": "end_turn", "body": {"...": "объект ответа"}}
{"stop_reason": "end_turn", "raw": "not json {"}
{"stop_reason": "max_tokens", "raw": "{\"category\": \"deliv"}
{"stop_reason": "refusal", "raw": ""}
{"error": "timeout" | "network_error" | "rate_limited" | "server_error" | "overloaded" | "auth_error" | "client_error", "retry_after_s": 3}
{"block_until_cancelled": true}
```

`usage` у fake: `input = ⌈len(UserText)/3⌉ + 100`, `output = ⌈len(body)/3⌉`, если в шаге не указано явно. Отсутствующий ключ в `script`/`fixture` -> ошибка `client_error` с текстом `fake: no response for key <hex>` (тест падает явно). `ModelID` = `fake-fast` / `fake-strong`.

## 10. Outbox

Ретранслятор (горутина в `cmd/worker`, use case `relayoutbox`), каждые `TT_OUTBOX_POLL`: транзакция `SELECT ... FROM outbox WHERE published_at IS NULL AND next_attempt_at <= $now ORDER BY created_at LIMIT 50 FOR UPDATE SKIP LOCKED`; публикация по одному в порядке `created_at`; успех -> `published_at = $now`; ошибка -> §7 (последняя строка). Транзакция держится на время пачки (≤ 50 × 10 с в худшем случае для webhook). Порядок событий между тикетами не гарантируется, внутри тикета — по `created_at` при одном ретрансляторе.

Публикаторы: `log` — строка `slog` уровня info с `event_id`, `event_type`, `aggregate_id`; `webhook` — `POST TT_WEBHOOK_URL`, тело = конверт (`04` §6), заголовки `X-TT-Event-Id`, `X-TT-Event-Type`, `X-TT-Signature: sha256=<hex(HMAC-SHA256(TT_WEBHOOK_SECRET, body))>`; успех — любой 2xx.

## 11. Наблюдаемость

Метрики Prometheus (`/metrics` у api и worker, worker слушает `TT_METRICS_ADDR`, по умолчанию `:9090`):

| Метрика | Тип | Метки |
|---|---|---|
| `tt_tickets_received_total` | counter | `channel`, `replayed` |
| `tt_decisions_total` | counter | `outcome` |
| `tt_decision_reasons_total` | counter | `reason` |
| `tt_llm_calls_total` | counter | `step`, `tier`, `outcome` |
| `tt_llm_tokens_total` | counter | `step`, `tier`, `kind` (`input`, `output`, `cache_read`) |
| `tt_llm_call_duration_seconds` | histogram | `step`, `tier` |
| `tt_llm_breaker_state` | gauge | — (0 closed, 1 half_open, 2 open) |
| `tt_image_cache_total` | counter | `result` (`hit`, `miss`) |
| `tt_jobs_total` | counter | `result` (`done`, `retry`, `dead`, `cancelled`, `lease_lost`) |
| `tt_jobs_ready` | gauge | — (опрос раз в 15 с) |
| `tt_outbox_pending` | gauge | — (опрос раз в 15 с) |
| `tt_reviews_open` | gauge | `priority` (опрос раз в 15 с) |

Трассировка OpenTelemetry: span `process_ticket` (атрибуты `ticket.id`, `job.attempt`), дочерние `sanitize_image`, `analyze_image`, `classify`, `llm.call` (`step`, `tier`, `model`, `prompt_version`, `outcome`, токены), `policy.evaluate`, `finalize`; HTTP-span-ы сервера. Содержимое тикетов и ответов в атрибуты не пишется. Экспортёр `none` или `stdout`.

Логи: `request_id`, `ticket_id`, `job_id`, `step`, `tier`, коды исходов, длительности. Запрещено: текст, тема, `visible_text`, `reason`, тело ответа модели, API-ключи (`00` §5 п. 5; проверяется тестом-перехватчиком логов в M4 и M6).
