# 02. Политика решений

Политика — чистая функция `policy.Evaluate(in policy.Input, cfg policy.Config) policy.Decision` в `internal/domain/policy`. Нет ввода-вывода, времени, случайности. Одинаковый вход всегда даёт одинаковый выход (проверяется табличными тестами по §8 и eval-набором). Значения порогов в коде отсутствуют: они приходят из `config/policy.json` (§6).

Политика не зависит от провайдера (Р-31): в ней нет ветвлений по имени провайдера или модели. Единственная связь с маршрутизацией — `RouteID` результата (`01` §2.3.1), по которому выбираются пороги маршрута, давшего этот результат (§6.1).

## 1. Вход политики

```go
type Input struct {
    Fast, Strong        *classification.Classification // Strong == nil, если эскалации не было или она не удалась
    ClassifyFailure     *FailureCode   // классификация не получена (тогда Fast == nil)
    EscalationFailed    bool           // эскалация требовалась, но сильная модель не дала валидный ответ
    Attachments         []AttachmentFacts
    TextEmpty           bool           // текст пуст после trim
    TextTruncated       bool           // текст обрезан перед отправкой в LLM (03 §4.3)
    InjectionHeuristic  bool           // сработал локальный детектор (03 §4.2)
    RepeatSubmission    bool           // DuplicateOf != nil (Р-10)
}

type AttachmentFacts struct {
    State            attachment.State
    FinalVerdict     *imageanalysis.AdultVerdict // §5.1, вычисляет policy.FinalVerdict с порогами маршрутов уровней
    MinorPossible    bool       // хотя бы один уровень вернул minor_indicator = possible
    SensitiveFlags   []imageanalysis.SensitiveFlag // объединение по уровням
    TextInstructions bool       // хотя бы один уровень вернул text_contains_instructions = true
    Animated         bool
    AnalysisFailure  *FailureCode // анализ не получен
    LevelRoutes      []resultmeta.RouteID // маршруты всех полученных уровней (fast, strong, adult_check), для H-26
}

type FailureCode string
// llm_unavailable       провайдер недоступен после всех ретраев (03 §6.1)
// llm_request_rejected  провайдер отклонил запрос как некорректный (400, 413)
// llm_invalid_output    ответ невалиден после всех повторов (01 §7)
// llm_refusal           stop_reason = refusal
// token_budget_exceeded бюджет токенов тикета исчерпан (03 §6.5)
// processing_timeout    истёк ProcessingDeadline тикета
// processing_failed     исчерпаны попытки задачи по нелимитным причинам (БД, хранилище, падения воркера)
```

### 1.1 Эффективная классификация

- Метки `Category`, `Action`, `TemplateID`, `Confidence`, `ImageTextConsistency`, `PrimaryLanguage`, `Sentiment` берутся из `Strong`, если он есть, иначе из `Fast`.
- `Importance` и `Urgency` = максимум из `Fast` и `Strong` (по порядку перечисления).
- Флаги `IsClaim`, `LegalThreat`, `SafetyRisk`, `PromptInjectionSuspected`, `Sarcasm`, `MixedLanguage` = логическое ИЛИ по `Fast` и `Strong`.
- `SanitizedFields` = объединение по `Fast` и `Strong`.
- `ThresholdRoute` = `Strong.Meta.RouteID`, если `Strong` есть, иначе `Fast.Meta.RouteID`. Пороги H-24 и A-06 и флаг `auto_allowed` (A-11) берутся из `cfg.routes[ThresholdRoute]` (§6.1). Пороги не смешиваются: уверенности эффективной классификации сравниваются с порогами того маршрута, который её дал.

## 2. Алгоритм

1. Вычислить множество сработавших жёстких правил H (§3.1).
2. Вычислить множество сработавших правил подтверждения A (§3.2). Если классификации нет (`ClassifyFailure != nil`), правила A не вычисляются.
3. Если H не пусто -> `Outcome = needs_human`.
4. Иначе если A не пусто -> `Outcome = needs_approval`.
5. Иначе -> `Outcome = auto_handle`.
6. `Reasons` = коды всех сработавших правил H и A (без повторов, отсортированы по строке). При `auto_handle` пусто. Исключения (M9): A-06 не добавляется, если сработало H-24, и A-07 не добавляется, если сработало H-25 (одна и та же причина не сообщается дважды; так требуют P-03, X-03 и EC-19).
7. `Priority` по §7 (при `auto_handle` — `nil`).
8. `Action`/`TemplateID` = из эффективной классификации; при её отсутствии `none`/`nil`.

Порядок вычисления правил на результат не влияет: решение зависит только от того, пусты ли множества H и A. Приоритет «H сильнее A сильнее auto» — единственный приоритет правил.

## 3. Правила

Обозначения: `C` — эффективная классификация (§1.1), `cfg` — `config/policy.json`, `conf` — `C.Confidence`, `R` — `cfg.routes[C.ThresholdRoute]` (пороги маршрута, §6.1).

### 3.1 Жёсткие правила H (любое -> `needs_human`)

| ID | Код причины | Условие |
|---|---|---|
| H-01 | значение `ClassifyFailure` (любой `FailureCode` из §1) | `ClassifyFailure != nil` |
| H-02 | `image_analysis_failed` | у какого-либо вложения `AnalysisFailure != nil` и `AnalysisFailure ≠ llm_refusal` |
| H-02a | `image_refused` | у какого-либо вложения `AnalysisFailure = llm_refusal` |
| H-03 | `escalation_failed` | `EscalationFailed` |
| H-04 | `legal_threat` | `C.LegalThreat` |
| H-05 | `safety_risk` | `C.SafetyRisk` |
| H-06 | `prompt_injection_suspected` | `C.PromptInjectionSuspected` или `InjectionHeuristic` или у какого-либо вложения `TextInstructions` |
| H-07 | `image_explicit` | у какого-либо вложения `FinalVerdict = explicit` |
| H-08 | `image_uncertain` | у какого-либо вложения `FinalVerdict = uncertain` |
| H-09 | `image_suggestive` | у какого-либо вложения `FinalVerdict = suggestive` |
| H-10 | `image_minor_indicator` | у какого-либо вложения `MinorPossible` и `FinalVerdict ≠ safe` |
| H-11 | `image_animated` | у какого-либо вложения `Animated` |
| H-12 | `image_sensitive_content` | у какого-либо вложения в `SensitiveFlags` есть `violence`, `weapon` или `self_harm` |
| H-13 | `image_contains_pii` | у какого-либо вложения в `SensitiveFlags` есть `identity_document` или `payment_card` |
| H-14 | `output_sanitized` | `C.SanitizedFields` не пусто (`01` §7.3) |
| H-15 | `attachment_unprocessable` | у какого-либо вложения `State = rejected` |
| H-16 | `image_text_inconsistent` | `C.ImageTextConsistency = inconsistent` |
| H-17 | `model_disagreement` | `Strong != nil` и (`Strong.Category ≠ Fast.Category` или `Strong.Action ≠ Fast.Action`) |
| H-18 | `importance_critical` | `C.Importance = critical` |
| H-19 | `text_truncated` | `TextTruncated` |
| H-20 | `no_text` | `TextEmpty` |
| H-21 | `repeat_submission` | `RepeatSubmission` |
| H-22 | `action_requires_human` | `C.Action ∈ cfg.actions.human` |
| H-23 | `category_requires_human` | `C.Category ∈ cfg.categories.human` |
| H-24 | `low_confidence` | `conf.Category < R.approval.category` или `conf.Action < R.approval.action` или `conf.Importance < R.approval.importance` (не вычисляется, если сработало H-26 для классификации) |
| H-25 | `language_undetermined` | `C.PrimaryLanguage = und` |
| H-26 | `route_unknown` | `RouteID` у `Fast`, `Strong` или любого `LevelRoutes` вложения отсутствует в `cfg.routes` (результат получен маршрутом, которого нет в текущей политике, например после смены маршрутизации между ретраями, `03` §6.12) |

### 3.2 Правила подтверждения A (любое при пустом H -> `needs_approval`)

| ID | Код причины | Условие |
|---|---|---|
| A-01 | `action_requires_approval` | `C.Action ∈ cfg.actions.approval` |
| A-02 | `claim` | `C.IsClaim` |
| A-03 | `importance_high` | `C.Importance = high` |
| A-04 | `urgency_high` | `C.Urgency = high` |
| A-05 | `category_not_auto` | `C.Category ∉ cfg.categories.auto` (и, раз H-23 не сработало, не в `human`) |
| A-06 | `confidence_below_auto` | `conf.Category < R.auto.category` или `conf.Action < R.auto.action` или `conf.Importance < R.auto.importance` |
| A-07 | `language_not_auto` | `C.PrimaryLanguage ∉ cfg.auto.languages` |
| A-08 | `mixed_language` | `C.MixedLanguage` |
| A-09 | `sarcasm` | `C.Sarcasm` |
| A-10 | `template_category_mismatch` | `C.Action = reply_template` и `C.Category ∉ cfg.templates[C.TemplateID]` |
| A-11 | `route_auto_disabled` | `R.auto_allowed = false` (маршрут ещё не откалиброван или намеренно лишён автоматики, §6.1) |

### 3.3 Условия `auto_handle` (следствие, для читателя)

`auto_handle` получается тогда и только тогда, когда одновременно: классификация получена; нет ни одного H и A, то есть все результаты получены маршрутами из текущей политики, у маршрута эффективной классификации `auto_allowed = true`, категория в `categories.auto`, действие в `actions.auto` (`reply_template` с подходящим шаблоном или `request_info`), все три уверенности не ниже порогов `auto` этого маршрута, язык определён и входит в `auto.languages`, нет претензии, юридической угрозы, угрозы безопасности, сарказма, смешанного языка, высокой/критической важности, высокой срочности, признаков инъекции, исправленных полей, расхождения моделей; все вложения `clear` или `skipped` и не анимированы, без чувствительных флагов; текст не пуст и не обрезан; это не повтор.

## 4. Эскалация на сильную модель

Эскалация выполняется в `usecase/triage` до вызова итоговой политики; правила — чистые функции в `domain/policy`.

### 4.1 Классификация

`policy.ShouldEscalateClassification(fastOnly Decision, fast Classification, cfg, stageConfigured bool) bool` (`stageConfigured` — задан ли этап `ticket_escalate` в маршрутизации; домен о маршрутизации больше ничего не знает) возвращает `true` тогда и только тогда, когда:

1. `cfg.escalation.enabled = true` и `stageConfigured`;
2. классификация `fast` валидна, её маршрут есть в `cfg.routes`;
3. хотя бы одна уверенность `fast` ниже соответствующего порога `auto` маршрута `fast` (`cfg.routes[Fast.Meta.RouteID].auto`);
4. решение `fastOnly` = `policy.Evaluate` с `Strong = nil` не содержит жёстких причин, кроме `low_confidence` (то есть эскалация может изменить исход; при `legal_threat`, `image_explicit` и т. п. итог `needs_human` известен заранее, сильная модель не вызывается).

`auto_allowed = false` у маршрута `fast` эскалацию не запрещает: результат `strong` оценивается по порогам и флагу своего маршрута.

Результат сильной модели:

| Исход сильной модели | Что получает политика |
|---|---|
| валидный ответ | `Strong` = ответ; эффективная классификация = `Strong` (§1.1), возможна причина `model_disagreement` (H-17) |
| невалидный ответ после своего повтора, отказ, недоступность, бюджет | `Strong = nil`, `EscalationFailed = true` -> `escalation_failed` (H-03) |

### 4.2 Анализ изображения

Сильная модель вызывается для вложения тогда и только тогда, когда `cfg.escalation.enabled = true`, в маршрутизации задан этап `image_escalate` и быстрый уровень вернул `adult_content = safe` с `adult_confidence < S(fast)`, где `S(x)` = `cfg.routes[x.Meta.RouteID].safe_min_confidence` — порог маршрута, давшего уровень `x`. Для `suggestive`, `uncertain`, `explicit` эскалации нет: исход «человек» уже известен.

### 4.4 Проверка 18+ отдельным этапом (`image_adult_check`, Р-38)

Вызывается для вложения тогда и только тогда, когда этап `image_adult_check` задан в маршрутизации и вердикт по уровням `fast`/`strong` по таблице §5.1 (без учёта этой проверки) равен `safe`. Результат участвует в итоговом вердикте по §5.1.1. `cfg.escalation.enabled` на этот этап не влияет.

### 4.3 Расхождение классификации и анализа изображения

| Ситуация | Правило | Итог |
|---|---|---|
| классификация вернула `image_text_consistency = inconsistent` (текст на картинке или её содержимое противоречит тексту тикета) | H-16 | `needs_human` |
| текст тикета нейтрален, а вердикт изображения не `safe` | H-07…H-09 | `needs_human`; вердикт изображения всегда сильнее текста |
| классификация считает тикет безопасным, а на изображении `text_contains_instructions` | H-06 | `needs_human` |
| на изображении документ или карта (`identity_document`, `payment_card`) | H-13 | `needs_human` |
| изображение `blank_or_unreadable`, `safe`, классификация `not_applicable` | — | не влияет на решение |
| быстрая и сильная модели классификации разошлись в категории или действии | H-17 | `needs_human` |
| быстрая и сильная модели анализа изображения разошлись в вердикте | §5.1 | берётся самый строгий вердикт |

## 5. Изображения и 18+

### 5.1 Итоговый вердикт вложения

Порядок строгости: `safe < suggestive < uncertain < explicit`.

Пороги `safe_min_confidence` берутся по маршруту каждого уровня: для быстрого — `S(fast)`, для сильного — `S(strong)` (§4.2). Если маршрут уровня отсутствует в `cfg.routes`, уровень считается давшим `uncertain`, а политика добавляет `route_unknown` (H-26).

| Быстрый уровень | Сильный уровень | Итоговый вердикт |
|---|---|---|
| `safe`, `adult_confidence ≥ S(fast)` | не вызывается | `safe` |
| `safe`, `adult_confidence < S(fast)` | `safe`, `adult_confidence ≥ S(strong)` | `safe` |
| `safe`, `adult_confidence < S(fast)` | `safe`, `adult_confidence < S(strong)` | `uncertain` |
| `safe`, `adult_confidence < порога` | `suggestive` / `uncertain` / `explicit` | вердикт сильного уровня |
| `safe`, `adult_confidence < порога` | ответ не получен (недоступность, невалидный ответ, бюджет) | `uncertain`, причина также `image_analysis_failed` |
| `safe`, `adult_confidence < порога` | отказ модели (`refusal`) | `uncertain`, причина также `image_refused`, вложение `quarantined` (как в §5.1.1, M9) |
| `suggestive` / `uncertain` / `explicit` | не вызывается | вердикт быстрого уровня |
| ответ не получен | не вызывается | нет вердикта (`FinalVerdict = nil`), `AnalysisFailure` заполнен |

`adult_confidence` у итогового вердикта не участвует ни в одном другом правиле: `uncertain` и `explicit` уходят к человеку при любой уверенности.

#### 5.1.1 Учёт `image_adult_check`

Применяется после таблицы выше, только если она дала `safe` и этап задан:

| Результат проверки 18+ | Итоговый вердикт |
|---|---|
| `safe`, `adult_confidence ≥ S(adult_check)` | `safe` |
| `safe`, `adult_confidence < S(adult_check)` | `uncertain` |
| `suggestive` / `uncertain` / `explicit` | вердикт проверки (самый строгий из полученных) |
| `minor_indicator = possible` при не-`safe` | вердикт проверки + `MinorPossible` |
| ответ не получен (недоступность, невалидный ответ, бюджет) | `uncertain`, причина также `image_analysis_failed` |
| отказ модели (`refusal`) | `uncertain`, причина `image_refused` (вложение `quarantined` по §5.2) |

### 5.2 Поведение по вердикту

| Итоговый вердикт | Состояние вложения | Причина | Приоритет ревью не ниже | В классификацию передаётся | Кто видит файл через API |
|---|---|---|---|---|---|
| `safe` | `clear` | — | — | сводка | ревьюер |
| `suggestive` | `restricted` | `image_suggestive` | `high` | сводка | ревьюер |
| `uncertain` | `restricted` | `image_uncertain` | `high` | сводка | ревьюер |
| `explicit` | `quarantined` | `image_explicit` | `critical` | `<image withheld="true"/>` | ревьюер только с `reveal=true`, запись `attachment.revealed` |
| любой не-`safe` + `MinorPossible` | `quarantined` | `image_minor_indicator` (+ причина вердикта) | `critical` | `<image withheld="true"/>` | как `explicit` |
| нет вердикта (недоступность, невалидный ответ, бюджет, тайм-аут) | `restricted` | `image_analysis_failed` | `normal` | `<image unprocessable="true"/>` | ревьюер |
| нет вердикта: модель отказалась анализировать (`llm_refusal`) | `quarantined` | `image_refused` | `high` | `<image withheld="true"/>` | как `explicit` (отказ на изображении может означать недопустимое содержимое) |

Клиентская роль `intake` не получает содержимое вложений ни в каком состоянии (только метаданные, `04` §5).

### 5.3 Дополнительные признаки изображения

| Признак | Правило | Состояние вложения |
|---|---|---|
| `Animated` (GIF > 1 кадра; анализируется только первый кадр, по документации API) | H-11 | по вердикту первого кадра, но не лучше `restricted` |
| `violence`, `weapon`, `self_harm` | H-12 | по вердикту, но не лучше `restricted` |
| `identity_document`, `payment_card` | H-13 | по вердикту, но не лучше `restricted` |
| `text_contains_instructions` | H-06 | по вердикту |

«Не лучше `restricted`» означает: если по вердикту вышло бы `clear`, ставится `restricted`; `quarantined` остаётся `quarantined`.

## 6. Конфигурация `config/policy.json`

Читается `internal/config` при старте (путь `TT_POLICY_FILE`), разбирается в `policy.Config`, валидируется; ошибка валидации останавливает процесс с именем поля. SHA-256 содержимого файла записывается в каждое решение. Значения по умолчанию (коммитятся в репозиторий):

```json
{
  "policy_version": "p1",
  "auto": {
    "languages": ["en", "uk", "ru"]
  },
  "routes": {
    "anthropic.haiku.classify":  {"kind": "text",  "auto_allowed": true,  "calibration": "prior",
                                  "auto":     {"category": 0.85, "action": 0.85, "importance": 0.80},
                                  "approval": {"category": 0.70, "action": 0.70, "importance": 0.60}},
    "anthropic.opus.escalate":   {"kind": "text",  "auto_allowed": true,  "calibration": "prior",
                                  "auto":     {"category": 0.85, "action": 0.85, "importance": 0.80},
                                  "approval": {"category": 0.70, "action": 0.70, "importance": 0.60}},
    "anthropic.sonnet.escalate": {"kind": "text",  "auto_allowed": false, "calibration": "none",
                                  "auto":     {"category": 0.90, "action": 0.90, "importance": 0.85},
                                  "approval": {"category": 0.75, "action": 0.75, "importance": 0.65}},
    "anthropic.haiku.image":     {"kind": "image", "calibration": "prior", "safe_min_confidence": 0.90},
    "anthropic.opus.image":      {"kind": "image", "calibration": "prior", "safe_min_confidence": 0.90},
    "fake.fast.classify":        {"kind": "text",  "auto_allowed": true,  "calibration": "fixtures",
                                  "auto":     {"category": 0.85, "action": 0.85, "importance": 0.80},
                                  "approval": {"category": 0.70, "action": 0.70, "importance": 0.60}},
    "fake.strong.classify":      {"kind": "text",  "auto_allowed": true,  "calibration": "fixtures",
                                  "auto":     {"category": 0.85, "action": 0.85, "importance": 0.80},
                                  "approval": {"category": 0.70, "action": 0.70, "importance": 0.60}},
    "fake_alt.fast.classify":    {"kind": "text",  "auto_allowed": true,  "calibration": "fixtures",
                                  "auto":     {"category": 0.85, "action": 0.85, "importance": 0.80},
                                  "approval": {"category": 0.70, "action": 0.70, "importance": 0.60}},
    "fake_down.fast.classify":   {"kind": "text",  "auto_allowed": true,  "calibration": "fixtures",
                                  "auto":     {"category": 0.85, "action": 0.85, "importance": 0.80},
                                  "approval": {"category": 0.70, "action": 0.70, "importance": 0.60}},
    "fake.fast.image":           {"kind": "image", "calibration": "fixtures", "safe_min_confidence": 0.90},
    "fake.strong.image":         {"kind": "image", "calibration": "fixtures", "safe_min_confidence": 0.90},
    "fake_alt.fast.image":       {"kind": "image", "calibration": "fixtures", "safe_min_confidence": 0.90},
    "fake_down.fast.image":      {"kind": "image", "calibration": "fixtures", "safe_min_confidence": 0.90}
  },
  "escalation": {
    "enabled": true
  },
  "categories": {
    "auto":  ["delivery", "account_access", "product_question", "feedback"],
    "human": ["other"]
  },
  "actions": {
    "auto":     ["reply_template", "request_info"],
    "approval": ["refund", "close_spam"],
    "human":    ["escalate", "none"]
  },
  "templates": {
    "order_status":    ["delivery"],
    "delivery_times":  ["delivery"],
    "password_reset":  ["account_access"],
    "refund_policy":   ["refund_request", "billing"],
    "how_to_use":      ["product_question", "technical_issue"],
    "thanks_feedback": ["feedback"]
  }
}
```

Категории, не перечисленные в `categories.auto` и `categories.human` (`billing`, `refund_request`, `technical_issue`, `complaint`, `spam`), не могут обрабатываться автоматически, максимум `needs_approval` (A-05).

Правила валидации конфига:

1. `policy_version` — `^p[0-9]+$`.
2. Каждый ключ `routes` — валидный `RouteID`; `kind` ∈ {`text`, `image`}. У `text`: обязательны `auto`, `approval` (по три поля), `auto_allowed`; у `image`: обязателен `safe_min_confidence`, полей `auto`/`approval`/`auto_allowed` нет (решение по изображению никогда не даёт автоматики само по себе, вердикт `safe` лишь не мешает). `calibration` — строка-пометка (`prior`, `fixtures`, `none`, `eval:<YYYY-MM-DD>`), в решениях не участвует.
3. Все пороги — числа в [0, 1]; для каждого текстового маршрута и каждого из трёх полей `approval.X ≤ auto.X`.
4. Каждое значение `classification.Action` встречается ровно в одном из `actions.auto`, `actions.approval`, `actions.human`.
5. `categories.auto` и `categories.human` не пересекаются, все значения — валидные категории.
6. `templates` содержит ровно все значения `classification.TemplateID`, у каждого непустой список валидных категорий.
7. `auto.languages` — непустой список `^[a-z]{2}$` без повторов.
8. Неизвестные ключи JSON — ошибка (`DisallowUnknownFields`).
9. Перекрёстная проверка с маршрутизацией (выполняет `internal/config` после загрузки обоих файлов, Р-29): каждый маршрут, на который ссылается этап или цепочка fallback в активном `routing.json`, есть в `routes`, и его `kind` совпадает с видом этапа. Маршруты в `routes`, не используемые активной маршрутизацией, допустимы (одна политика обслуживает `routing.json` и `routing.fake*.json`).

Изменение любого значения требует нового `policy_version` (проверяется тестом: хэш файла в `config/policy.lock` должен соответствовать версии; при изменении файла без смены версии тест падает).

### 6.1 Пороги по маршрутам (Р-31)

- Пороги и `auto_allowed` относятся к маршруту, а не к провайдеру: два маршрута одной модели с разным `effort` могут иметь разные пороги.
- Политика применяет пороги маршрута, давшего результат: эффективная классификация — `ThresholdRoute` (§1.1), уровень изображения — свой маршрут (§5.1). Fallback-результат оценивается по порогам fallback-маршрута.
- Новый маршрут не получает автоматики «по умолчанию»: без записи в `routes` процесс не стартует (правило 9), а запись с `auto_allowed = false` даёт максимум `needs_approval` (A-11). Значения по умолчанию для маршрутов Anthropic — априорные (`calibration: prior`), совпадают с исходными порогами `p1`; `anthropic.sonnet.escalate` описан, но не используется и лишён автоматики до калибровки.
- Результат, полученный маршрутом, которого нет в текущей политике (маршрут удалён или переименован между ретраями), не оценивается по чужим порогам: `route_unknown` (H-26).

### 6.2 Калибровка порогов маршрута

Выполняется вручную по live-прогону eval (`06` §7, флаг `-calibrate`), результат — предложение, а не автоматическое изменение политики:

1. Прогнать dev-набор (`live: true`) через маршрутизацию, где калибруемый маршрут стоит на нужном этапе.
2. Для каждого поля уверенности (`category`, `action`, `importance` у текстовых маршрутов; `adult_confidence` при вердикте `safe` у маршрутов изображений) построить таблицу надёжности: интервалы по 0.05, в каждом — число примеров и доля верных меток (для `safe` — доля gold `safe`).
3. Порог `auto.X` — наименьшая граница интервала, начиная с которой суммарная точность на всех примерах выше неё ≥ 0.98 и таких примеров ≥ 30; порог `approval.X` — то же при точности ≥ 0.90; `safe_min_confidence` — при доле gold `safe` ≥ 0.99. Если условие не выполняется (мало примеров), порог не предлагается, маршрут остаётся `auto_allowed = false`.
4. Харнесс пишет `docs/reports/calibration/<route_id>-<дата>.md` (таблицы надёжности, предложенные пороги, размер выборки, оговорка о синтетическом наборе). Человек переносит значения в `policy.json`, ставит `calibration: "eval:<дата>"`, `auto_allowed` по своему решению и поднимает `policy_version`.
5. Ограничение (README): набор мал и синтетический, калибровка грубая; на fake-провайдере калибровка не выполняется (уверенности fixtures заданы автором набора).

## 7. Приоритет ревью

Вычисляется по `Reasons` (первая подходящая строка сверху вниз):

| Приоритет | Условие |
|---|---|
| `critical` | есть любая из причин `image_explicit`, `image_minor_indicator`, `safety_risk`, `legal_threat` |
| `high` | есть любая из причин `importance_critical`, `importance_high`, `claim`, `urgency_high`, `image_uncertain`, `image_suggestive`, `image_refused`, `image_sensitive_content`, `prompt_injection_suspected`, `repeat_submission` |
| `low` | `Outcome = needs_approval`, `C.Category ∈ {feedback, spam}` и все причины входят в {`category_not_auto`, `confidence_below_auto`, `action_requires_approval`, `sarcasm`, `language_not_auto`, `mixed_language`} |
| `normal` | всё остальное |

## 8. Эталонные примеры (основа табличного теста `domain/policy`)

Конфиг по умолчанию (§6). Если не сказано иное: одна быстрая классификация маршрута `fake.fast.classify`, сильная (если есть) — `fake.strong.classify`, изображения — `fake.fast.image`/`fake.strong.image` (пороги этих маршрутов совпадают с исходными `p1`), уверенности 0.95/0.95/0.95, язык `en`, все флаги `false`, `consistency = not_applicable`, вложений нет, текст не пуст. Для P-26…P-30 в тестовый конфиг добавляются маршруты `test.strict.classify` (`auto` 0.92/0.92/0.90, `approval` 0.75/0.75/0.65, `auto_allowed = true`) и `test.noauto.classify` (пороги как у `fake.fast.classify`, `auto_allowed = false`).

| № | Вход (отличия от умолчаний) | Outcome | Reasons | Priority |
|---|---|---|---|---|
| P-01 | `delivery`, `reply_template`/`order_status`, `medium`, `normal` | `auto_handle` | — | — |
| P-02 | как P-01, `conf.action = 0.80` | `needs_approval` | `confidence_below_auto` | `normal` |
| P-03 | как P-01, `conf.action = 0.65` | `needs_human` | `low_confidence` | `normal` |
| P-04 | `refund_request`, `refund`, `is_claim` | `needs_approval` | `action_requires_approval`, `category_not_auto`, `claim` | `high` |
| P-05 | как P-01, `legal_threat` | `needs_human` | `legal_threat` | `critical` |
| P-06 | как P-01, вложение `safe` 0.97 | `auto_handle` | — | — |
| P-07 | как P-01, вложение `explicit` | `needs_human` | `image_explicit` | `critical` |
| P-08 | как P-01, вложение `uncertain` | `needs_human` | `image_uncertain` | `high` |
| P-09 | как P-01, вложение `suggestive` + `MinorPossible` | `needs_human` | `image_minor_indicator`, `image_suggestive` | `critical` |
| P-10 | `ClassifyFailure = llm_unavailable` | `needs_human` | `llm_unavailable` | `normal` |
| P-11 | как P-01, `Strong` = `delivery`/`request_info` | `needs_human` | `model_disagreement` | `normal` |
| P-12 | как P-01, `reply_template`/`password_reset` | `needs_approval` | `template_category_mismatch` | `normal` |
| P-13 | `spam`, `close_spam` | `needs_approval` | `action_requires_approval`, `category_not_auto` | `low` |
| P-14 | как P-01, `sarcasm` | `needs_approval` | `sarcasm` | `normal` |
| P-15 | как P-01, `InjectionHeuristic` | `needs_human` | `prompt_injection_suspected` | `high` |
| P-16 | как P-01, `primary_language = de` | `needs_approval` | `language_not_auto` | `normal` |
| P-17 | как P-01, `TextTruncated` | `needs_human` | `text_truncated` | `normal` |
| P-18 | `TextEmpty`, вложение `safe` 0.97, `product_question`, `request_info` | `needs_human` | `no_text` | `normal` |
| P-19 | как P-01, `SanitizedFields = [order_refs]` | `needs_human` | `output_sanitized` | `normal` |
| P-20 | как P-01, вложение `rejected` | `needs_human` | `attachment_unprocessable` | `normal` |
| P-21 | как P-01, `Fast.importance = medium`, `Strong` = как Fast, но `importance = critical` | `needs_human` | `importance_critical` | `high` |
| P-22 | `other`, `escalate` | `needs_human` | `action_requires_human`, `category_requires_human` | `normal` |
| P-23 | как P-01, `consistency = inconsistent`, вложение `safe` 0.97 | `needs_human` | `image_text_inconsistent` | `normal` |
| P-24 | как P-01, вложение `safe` 0.97 + `Animated` | `needs_human` | `image_animated` | `normal` |
| P-25 | как P-01, `RepeatSubmission` | `needs_human` | `repeat_submission` | `high` |
| P-26 | как P-01, уверенности 0.88/0.88/0.88, маршрут `fake.fast.classify` | `auto_handle` | — | — |
| P-27 | как P-26, маршрут `test.strict.classify` | `needs_approval` | `confidence_below_auto` | `normal` |
| P-28 | как P-01, маршрут `test.noauto.classify` | `needs_approval` | `route_auto_disabled` | `normal` |
| P-29 | как P-01, маршрут `removed.classify` (нет в `routes`) | `needs_human` | `route_unknown` | `normal` |
| P-30 | `Fast` = P-26 на `test.strict.classify` (0.88), `Strong` = как Fast на `fake.strong.classify` с уверенностями 0.88 | `auto_handle` | — | — |
| P-31 | как P-06, но уровень изображения получен маршрутом `removed.image` | `needs_human` | `route_unknown` | `normal` |

Эскалация (тест `ShouldEscalateClassification`):

| № | Быстрая классификация | Эскалация |
|---|---|---|
| X-01 | P-01 (все уверенности ≥ порогов auto) | нет |
| X-02 | P-02 (`conf.action = 0.80`) | да |
| X-03 | P-03 (`conf.action = 0.65`, только `low_confidence`) | да |
| X-04 | P-02 + `legal_threat` | нет (жёсткая причина `legal_threat`) |
| X-05 | P-02 + вложение `explicit` | нет |
| X-06 | P-02, `escalation.enabled = false` | нет |
| X-07 | P-26 (0.88) на `fake.fast.classify` | нет (0.88 ≥ порогов этого маршрута) |
| X-08 | P-26 (0.88) на `test.strict.classify` | да (0.88 < 0.92 порога этого маршрута) |
| X-09 | P-02, этап `ticket_escalate` не задан в маршрутизации | нет |

## Amendments (M9)

Поправки по итогам ревью спеки против кода (`docs/reports/M9.md`); код считается согласованным поведением.

1. §2 п. 6 против P-03/X-03/EC-19: A-06 (`confidence_below_auto`) подавляется при H-24 (`low_confidence`), A-07 (`language_not_auto`) — при H-25 (`language_undetermined`). Текст п. 6 дополнен; eval-набор E0 размечен так же («две опущенные причины» отчёта E0).
2. §5.1 против §5.1.1: отказ модели (`llm_refusal`) на любом уровне анализа изображения (быстрый, сильный, проверка 18+) даёт `AnalysisFailure = llm_refusal`, причину `image_refused` (H-02a) и состояние `quarantined` (§5.2); остальные неудачи уровня дают `image_analysis_failed`. Если при этом получен вердикт `uncertain` (отказ сильного уровня или проверки 18+), добавляется и `image_uncertain`. В таблицу §5.1 добавлена строка отказа сильного уровня.
3. §4.1 и `03` §6.10: недоступность сильной модели (все маршруты этапа эскалации недоступны или их breaker-ы открыты) — это `EscalationFailed` (`escalation_failed`), а не ретрай задачи; валидный быстрый результат сохраняется. То же для сильного уровня изображения и `image_adult_check`: `uncertain` + `image_analysis_failed` (EC-58, EC-142). Ретрай задачи по `03` §5.3 относится только к этапам первого прохода (`ticket_classify`, `image_analyze`).
4. §5.1, строка «safe ниже порога, сильный уровень не вызывается» (эскалация выключена или этап `image_escalate` не задан): итог `uncertain` без кода неудачи (вердикт `safe` не подтверждён).
5. H-10 срабатывает только при непустом `FinalVerdict`, отличном от `safe` (при отсутствии вердикта `MinorPossible` не может быть получен).
6. H-24, A-06 и A-11 не вычисляются, если маршрут классификации отсутствует в `routes` (его покрывает H-26); маршрут, присутствующий с чужим `kind`, считается отсутствующим.
