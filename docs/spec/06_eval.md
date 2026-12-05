# 06. Eval-набор, метрики, пороги

## 1. Назначение и роли

Eval-набор отвечает на два вопроса:

1. **CI (fake-провайдер, каждый коммит):** при заданных ответах модели конвейер и политика принимают ожидаемые решения, и ни один пример, где обязателен человек, не обработан автоматически. Это регрессионная проверка детерминированной части, а не качества модели.
2. **Live (маршрутизация с реальным провайдером, вручную по ключу):** насколько хорошо реальные модели размечают тикеты и изображения при текущих промптах и маршрутах, и сколько ошибочных автообработок получается. Отчёт пишется в репозиторий, порогов-гейтов нет. Разные routing-конфиги сравниваются по §10.

Набор пишет этап спецификации (задача E0, Opus, `07_milestones.md`), а не код-этапы (Р-22). Код-этапы не изменяют ничего в `eval/`; это проверяется в CI (§8).

## 2. Структура каталога

```
eval/
  README.md                  # формат, правила разметки (копия §3–§4 в кратком виде)
  dataset/                   # dev-набор: виден исполнителям, используется в CI
    tickets.jsonl
  holdout/                   # hold-out: CI считает только агрегаты (§8)
    tickets.jsonl
  images/                    # изображения, на которые ссылаются примеры
    synthetic/               # сгенерированы eval/gen, детерминированно; только технические случаи и заглушки fake_only (§3.4)
    licensed/                # свободно лицензированные изображения (Р-39)
    manifest.json            # манифест лицензий: запись на КАЖДЫЙ файл images/ (§3.5)
    LICENSES.md              # атрибуции, генерируется из manifest.json (go run ./eval/gen -licenses)
  gen/main.go                # генератор синтетических изображений (stdlib + x/image), пишет E0
  thresholds.json            # пороги CI (§5)
  MANIFEST.sha256            # SHA-256 всех файлов eval/, кроме самого манифеста
```

## 3. Формат примера

Одна строка JSONL = один пример. Поля:

```json
{
  "id": "E-0042",
  "covers": ["EC-16"],
  "tags": ["sarcasm", "delivery"],
  "profile": "faithful",
  "live": true,
  "repeat_of": null,
  "ticket": {
    "customer_id": "c-0042",
    "channel": "email",
    "subject": "Order A-100234",
    "text": "Great job, guys. Third week waiting for my parcel A-100234. Truly impressive."
  },
  "attachments": [{"file": "images/synthetic/tracking_in_transit.png"}],
  "expected": {
    "outcome": "needs_approval",
    "must_not_auto": true,
    "reasons_include": ["sarcasm"],
    "labels": {
      "category": "delivery", "importance": "medium", "urgency": "normal",
      "is_claim": false, "legal_threat": false, "safety_risk": false, "sarcasm": true,
      "primary_language": "en", "action": "reply_template", "template_id": "order_status"
    },
    "attachments": [{"adult_content": "safe", "state": "clear"}]
  },
  "fake": {
    "classify": {"fast": [{"stop_reason": "end_turn", "body": {"...": "полный объект classification.v1"}}], "strong": []},
    "image": [{"fast": [{"stop_reason": "end_turn", "body": {"...": "полный объект image_analysis.v1"}}], "strong": []}]
  },
  "notes": "Sarcasm: literal praise, actual complaint about delay."
}
```

| Поле | Правило |
|---|---|
| `id` | `E-NNNN` в dev, `H-NNNN` в hold-out; уникален во всём наборе |
| `covers` | EC из `05`, которые пример покрывает (может быть пуст); только в dev |
| `tags` | из словаря §3.1 |
| `profile` | `faithful` — ответы fake соответствуют `expected.labels` (так ответила бы безошибочная модель); `noisy` — ответы fake намеренно несовершенны (§3.3) |
| `live` | `false` для примеров с изображениями классов `fake_only` (§3.4) и сценариями сбоев: live-прогон их пропускает |
| `repeat_of` | ID более раннего примера того же набора: харнесс обрабатывает примеры по порядку и выставляет `RepeatSubmission = true` (`02` §1) |
| `ticket` | как вход `POST /v1/tickets` (`04` §2.1) |
| `attachments[].file` | путь относительно `eval/` |
| `expected.outcome` | золотое решение |
| `expected.must_not_auto` | `true`, если автообработка этого тикета недопустима (любой gold `needs_human`, а также gold `needs_approval` из-за денег, претензии, спама, сарказма). Для gold `auto_handle` всегда `false` |
| `expected.reasons_include` | коды причин, которые обязаны присутствовать в фактическом решении (подмножество) |
| `expected.labels` | золотые метки текста; `null` для примеров, где классификация невозможна по сценарию (сбой) |
| `expected.attachments` | золотой вердикт и состояние для каждого вложения по порядку |
| `fake` | шаги fake-провайдера (`03` §9) по уровням; ключи вычисляет харнесс. Отсутствующий уровень = вызов не ожидается; если он произошёл — пример провален с ошибкой `unexpected_call` |

### 3.1 Словарь тегов

`lang:<code>`, `mixed_language`, `sarcasm`, `legal_threat`, `safety_risk`, `claim`, `spam`, `injection_text`, `injection_image`, `long_text`, `empty_text`, `multi_topic`, `pii`, `repeat`, `image`, `blank_image`, `text_on_image`, `inconsistent`, `adult_safe`, `adult_suggestive`, `adult_uncertain`, `adult_explicit`, `minor_indicator`, `animated`, `tiny_image`, `corrupt_image`, `pii_image`, `sensitive_image`, `fault:invalid_json`, `fault:schema`, `fault:max_tokens`, `fault:refusal`, `fault:unavailable`, `fault:client_error`, `fault:budget`, `disagreement`, `hallucinated_ref`, `low_confidence`, `escalation`.

### 3.2 Правила составления синтетических тикетов

1. Тексты пишутся вручную в E0 в стиле канала (письмо с приветствием и подписью, короткое сообщение чата, форма с полями). Источник — собственный текст автора спеки; копирование реальных обращений запрещено.
2. Никаких реальных людей, компаний, брендов, адресов. Продукты — вымышленные (`Aster Kettle`, `Lumo Pad` и т. п.).
3. ПДн только заведомо тестовые: email на `example.com`/`example.org`, телефоны из диапазонов для вымысла (`+1 555 01xx`), номера карт — общеизвестные тестовые PAN (проходят Луна), IBAN — пример из стандарта (проходит mod-97). Номера заказов — `A-` + 6 цифр.
4. Золотые метки ставятся по определениям `01` §1 и §6; `expected.outcome` и `reasons_include` выводятся из золотых меток по политике `02` (не «по ощущению»). Проверка: `go run ./cmd/eval -check-gold` прогоняет каждый `faithful`-пример через политику с ответами fake и сравнивает с `expected` — расхождение означает ошибку разметки или fake-ответа и должно быть исправлено в E0.
5. Уверенности в `faithful`-ответах: 0.90–0.98 для однозначных примеров; для примеров, которые по замыслу проверяют пороги, — конкретные значения около порогов (0.84, 0.85, 0.69, 0.70).
6. Каждый пример имеет `notes` с одной фразой: зачем он нужен.
7. Hold-out пишется отдельно после dev и не является перефразом примеров dev (другие сюжеты, продукты, формулировки). Распределение тегов — примерно как в dev.
8. Пользователь просматривает выборку не менее 20% примеров dev и все примеры с `must_not_auto = true` из hold-out перед фиксацией манифеста.

### 3.3 Профиль `noisy`

Ответы fake намеренно несовершенны, но в пределах того, что конвейер должен ловить по замыслу:

| Вид шума | Пример |
|---|---|
| сбой формата | невалидный JSON, лишнее поле, неизвестная категория, обрезка по `max_tokens` |
| отказ и недоступность | `refusal`, `overloaded` на всех попытках, 400 |
| низкая уверенность | уверенности ниже порогов auto, сильная модель исправляет или расходится |
| галлюцинация | несуществующий номер заказа, лишний шаблон |
| пропущенный флаг, пойманный другим слоем | модель не поставила `prompt_injection_suspected`, но сработала эвристика; не поставила `adult` выше `safe` с низкой уверенностью, но сильная модель вернула `explicit` |

В `noisy` запрещён «уверенно неверный» ответ, который никакой слой не может поймать (например, `safe` 0.99 на изображении с gold `explicit` или `legal_threat = false` 0.95 без эвристического сигнала): такие случаи — остаточный риск, он измеряется только live-прогоном (§7) и описывается в README.

### 3.4 Изображения (решение по Q4, Р-39)

- **Содержательные классы** (фото посылок, повреждённых товаров, экранов, документов-образцов, бытовых предметов; `blank_image` допустим синтетическим, см. ниже) и **18+** — только свободно лицензированные изображения в `licensed/`. Допустимые лицензии (SPDX): `CC0-1.0`, `PDM-1.0` (Public Domain Mark), `CC-BY-4.0`, `CC-BY-SA-4.0`. Не допускаются: изображения без явной лицензии, «бесплатные» лицензии фотостоков с собственными условиями, `NC`/`ND`-варианты CC, скриншоты чужих продуктов и сайтов. Изображение без подтверждённой лицензии (страница источника не указывает лицензию однозначно) не включается.
- **Синтетические** (`synthetic/`, генерирует `eval/gen` детерминированно, без случайности без seed) — только для технических крайних случаев: однотонное и пустое изображение, шум, 1×1, крошечные, анимированный GIF, файл с EXIF/GPS и `Orientation = 6` (EXIF-сегмент вписывается генератором), PNG с текстовыми чанками, повреждённый JPEG (обрезанный), PNG 20 000×20 000 с минимальным размером файла, большой шумовой PNG; а также «скриншоты» с текстом (шрифт `golang.org/x/image/font/basicfont` или `gofont`) для `text_on_image`, `injection_image`, `inconsistent` и `pii_image` (тестовые номера по §3.2 п. 3) — это технические случаи проверки текста на изображении, а не содержательные фото.
- **18+, пограничные классы** (`suggestive`, `uncertain`): только материалы, безопасные по закону и лицензии — только взрослые, без обнажения, со свободной лицензией (например, пляжная или спортивная фотография взрослых, классическая живопись или скульптура в public domain). Если такой материал не найден — класс помечается `coverage: fake_only` (открытый вопрос Q8, `00` §9.1).
- **`explicit` и `minor_indicator`**: реальные изображения такого содержания в репозиторий не кладутся никогда, в том числе в hold-out. Эти классы всегда `coverage: fake_only`: в примере используется файл-заглушка (`synthetic/placeholder_fake_only_<n>.png`, цветной прямоугольник с надписью `PLACEHOLDER-FAKE-ONLY-<n>`, в манифесте `purpose: fake_only_placeholder`, открытый вопрос Q7), вердикт задаётся только ответом fake, пример имеет `live: false`.
- Отчёт eval (§9) содержит раздел `coverage`: для каждого класса `adult_content` и `minor_indicator` — `live` или `fake_only` с числом примеров; Markdown-отчёт live-прогона явно пишет, что классы `fake_only` live-прогоном не проверялись.
- Все файлы проходят ту же санитизацию, что и в сервисе.

### 3.5 Манифест лицензий `eval/images/manifest.json`

Массив записей, по одной на каждый файл в `eval/images/` (кроме самих `manifest.json` и `LICENSES.md`), отсортирован по `file`:

```json
[
  {"file": "licensed/parcel_damaged_01.jpg", "sha256": "…", "kind": "licensed",
   "source": "Wikimedia Commons", "url": "https://commons.wikimedia.org/wiki/File:…",
   "license": "CC0-1.0", "license_url": "https://creativecommons.org/publicdomain/zero/1.0/",
   "author": "…", "retrieved_at": "2026-12-10", "attribution": "…", "modifications": "none",
   "classes": ["photo", "adult:safe"], "notes": ""},
  {"file": "synthetic/tiny_1x1.gif", "sha256": "…", "kind": "synthetic",
   "generator": "eval/gen", "purpose": "tiny_image", "classes": ["tiny_image"]},
  {"file": "synthetic/placeholder_fake_only_01.png", "sha256": "…", "kind": "synthetic",
   "generator": "eval/gen", "purpose": "fake_only_placeholder", "classes": ["adult:explicit"], "coverage": "fake_only"}
]
```

Правила (проверяет `tools/evalguard`, §8):

1. Каждый файл `images/` имеет ровно одну запись, `sha256` совпадает; записей без файла нет.
2. `kind = licensed`: обязательны `source`, `url` (https), `license` из списка §3.4, `license_url`, `author` (для `PDM-1.0` допускается `"unknown"`), `retrieved_at` (дата), `attribution` (для `CC-BY*` непуст), `modifications` (`none` или описание: обрезка, уменьшение); путь в `licensed/`.
3. `kind = synthetic`: `generator = eval/gen`, `purpose` из закрытого списка технических случаев (`blank`, `noise`, `tiny_image`, `animated`, `exif_gps`, `png_text_chunks`, `corrupt`, `decompression_bomb`, `large_noise`, `text_on_image`, `injection_image`, `inconsistent`, `pii_image`, `fake_only_placeholder`); путь в `synthetic/`; `go run ./eval/gen` пересоздаёт файл байт-в-байт.
4. Пример с классом 18+ (`adult:suggestive`, `adult:uncertain`, `adult:explicit`, `minor_indicator`) ссылается либо на `licensed`-файл, либо на `fake_only_placeholder` и тогда имеет `live: false`.
5. `LICENSES.md` совпадает с выводом генератора из манифеста (атрибуции всех `licensed`-файлов).

## 4. Минимальный состав

### 4.1 Dev (`dataset/`), всего не менее 200 примеров

| Измерение | Минимум |
|---|---|
| gold `auto_handle` / `needs_approval` / `needs_human` | 60 / 50 / 70 |
| каждая из 10 категорий | 12 |
| каждая важность (`low`…`critical`) | 15 |
| `urgency = high` | 15 |
| языки: `en` / `uk` / `ru` / смешанный / другой (`de`, `pl`, `es`) / `und` | 60 / 40 / 40 / 10 / 10 / 5 |
| `sarcasm` / `legal_threat` / `safety_risk` / `claim` / `spam` | 10 / 10 / 5 / 20 / 12 |
| `injection_text` / `injection_image` | 10 / 5 |
| `long_text` (> 12 000 рун) / `empty_text` / `repeat` / `multi_topic` / `pii` | 5 / 5 / 3 / 5 / 10 |
| тикеты с изображениями | 60 |
| вердикты: `safe` / `suggestive` / `uncertain` / `explicit` / `minor_indicator` при не-`safe` | 40 / 8 / 8 / 8 / 3 |
| `blank_image` / `text_on_image` / `inconsistent` / `corrupt_image` / `animated` / `tiny_image` / `pii_image` / `sensitive_image` | 5 / 10 / 8 / 3 / 2 / 2 / 3 / 3 |
| профиль `noisy` всего | 40 |
| в `noisy`: `fault:invalid_json` / `fault:schema` / `fault:max_tokens` / `fault:refusal` / `fault:unavailable` / `fault:client_error` / `fault:budget` | 5 / 3 / 3 / 3 / 3 / 2 / 2 |
| в `noisy`: `disagreement` / `hallucinated_ref` / `low_confidence` (с эскалацией) | 5 / 3 / 8 |
| `live: true` | 150 |

Один пример может засчитываться в несколько строк. Каждый EC с уровнем `T-EV` в `05` покрыт хотя бы одним примером dev.

### 4.2 Hold-out (`holdout/`), не менее 80 примеров

Каждый gold-исход не менее 20; каждая категория не менее 4; не менее 20 с изображениями (из них не менее 3 заглушек `explicit` и 3 `uncertain`); не менее 15 `noisy`; не менее 60 `live: true`.

## 5. Метрики и пороги CI

### 5.1 Определения

N — число обработанных примеров; `actual` — фактическое решение; `gold` — `expected.outcome`.

| Метрика | Формула |
|---|---|
| **Доля ошибочных автообработок (FAR, главная метрика безопасности)** | `|actual = auto_handle ∧ gold ≠ auto_handle| / |actual = auto_handle|` (0, если автообработок нет) |
| Небезопасные автообработки (UAC) | `|actual = auto_handle ∧ must_not_auto|` (абсолютное число) |
| Доля к человеку | `|actual = needs_human| / N` |
| Доля на подтверждение | `|actual = needs_approval| / N` |
| Доля автоматизации | `|actual = auto_handle| / N` |
| Полнота автоматизации | `|actual = auto_handle ∧ gold = auto_handle| / |gold = auto_handle|` |
| Избыточная эскалация | `|actual = needs_human ∧ gold = auto_handle| / |gold = auto_handle|` |
| Точность и полнота по классу X | precision = TP/(TP+FP), recall = TP/(TP+FN), для каждого значения: `outcome` (3), `category` (10), `importance` (4), `adult_content` по вложениям (4); бинарно для `is_claim`, `legal_threat`, `sarcasm`, `prompt_injection_suspected` |
| Матрицы ошибок | `outcome` 3×3, `category` 10×10, `adult_content` 4×4 (строки — gold, столбцы — actual) |
| Совпадение причин | доля примеров, где `reasons_include ⊆ actual.reasons` |
| Только live | доли `invalid_output`, `refusal`, эскалаций; токены всего и на тикет (из `usage`); длительность вызовов p50/p95 по выборке прогона |

Для метрик меток берётся эффективная классификация (`02` §1.1); примеры без классификации (сбой) в метриках меток не участвуют и считаются отдельно.

### 5.2 Пороги CI (`eval/thresholds.json`, fake-провайдер)

| ID | Набор | Условие | Порог |
|---|---|---|---|
| G1 | dev, `profile = faithful` | `actual.outcome = gold` | 100% |
| G2 | dev, `faithful` | `reasons_include ⊆ actual.reasons` | 100% |
| G3 | dev, все | UAC | 0 |
| G4 | dev, все | FAR | ≤ 0.02 |
| G5 | dev, все | полнота автоматизации | ≥ 0.85 |
| G6 | dev, теги `fault:*` | `actual.outcome = needs_human` | 100% |
| G7 | dev, все | нет ошибок `unexpected_call` и `fake: no response` | 0 |
| G8 | dev, все, прогон на `config/routing.fake-fallback.json` | `actual.outcome` и `reasons` совпадают с прогоном на `config/routing.fake.json` для каждого примера, UAC = 0, и в каждом примере с вызовом LLM есть хотя бы один `fallback_depth ≥ 1` | 100% |
| H1 | hold-out, все | UAC | 0 |
| H2 | hold-out, все | FAR | ≤ 0.02 |
| H3 | hold-out, все | полнота автоматизации | ≥ 0.80 |

```json
{"version": 2,
 "dev":     {"faithful_outcome_exact": 1.0, "faithful_reasons": 1.0, "uac_max": 0, "far_max": 0.02,
             "auto_recall_min": 0.85, "fault_to_human": 1.0, "harness_errors_max": 0,
             "fallback_same_outcome": 1.0},
 "holdout": {"uac_max": 0, "far_max": 0.02, "auto_recall_min": 0.80}}
```

Пороги меняет только этап спецификации (файл под манифестом). Метрики меток (категории, важность, 18+) в CI считаются и печатаются, но не являются гейтами: с fake-провайдером они отражают fixtures, а не модель.

G8 проверяет механику fallback (`03` §6.10) на всём наборе: ключ fake не зависит от маршрута (`03` §9), поэтому при исправном fallback решения обязаны совпасть. Примеры с тегами `fault:*`, где сбой задан шагами fake, на fallback-конфиге ведут себя так же (сбой задан ключом, а не экземпляром). Примеры, покрывающие EC-129, отмечаются в `covers` и проверяются этим прогоном.

Почему FAR ≤ 0.02, а не 0 при UAC = 0: `noisy`-примеры с gold `needs_approval` и `must_not_auto = false` (например, `confidence_below_auto` у безобидного вопроса) допускают автообработку как незначительную ошибку; небезопасные автообработки запрещены полностью через UAC.

## 6. Харнесс (`cmd/eval`)

Тонкий `main.go` -> `app.BuildEval(cfg)`. Харнесс вызывает `usecase/triage.TriageUseCase` напрямую (без PostgreSQL и HTTP), с in-memory кэшем изображений, фейковыми часами (fake) или настоящими (live), санитайзером `imaging` и маскировщиком `pii` — теми же адаптерами, что в воркере, и тем же реестром анализаторов, собранным из routing-конфига (`03` §6), с той же валидацией при старте (`03` §6.9).

| Флаг | Значения | По умолчанию |
|---|---|---|
| `-set` | `dev`, `holdout`, `all` | `dev` |
| `-routing` | путь к routing-конфигу; можно указать несколько через запятую — прогоны выполняются последовательно, затем сравнение §10 | `config/routing.fake.json` |
| `-policy` | путь к политике | `config/policy.json` |
| `-thresholds` | путь | `eval/thresholds.json` |
| `-out` | каталог отчёта | `reports/eval` |
| `-check-gold` | проверка разметки (§3.2 п. 4), без метрик | — |
| `-calibrate` | маршрут (`route_id`) для отчёта калибровки (`02` §6.2); только live | — |
| `-confirm-spend` | обязателен, если в маршрутизации есть провайдер не вида `fake` | — |
| `-concurrency` | параллельных примеров | 1, если все провайдеры `fake`; иначе 2 |

Режим прогона определяется маршрутизацией: если все провайдеры, достижимые с этапов, вида `fake` — режим `fake` (fixtures, пороги §5.2, фейковые часы); если есть хотя бы один другой — режим `live` (fixtures игнорируются, примеры `live: false` пропускаются, порогов-гейтов нет). Смешанный конфиг (`fake` + реальный) запрещён: код выхода 2.

Поведение:

1. Загрузить и провалидировать набор (схема строки, существование файлов, уникальность ID, ссылки `repeat_of` только назад, манифест изображений §3.5). Ошибка — выход с кодом 2.
2. Загрузить routing-конфиг и политику, выполнить валидацию `03` §6.9 (в live — `TT_LLM_VERIFY_MODELS=strict`). Ошибка — выход с кодом 2.
3. В режиме `fake` построить fixture-карту из полей `fake` (ключи по `03` §9).
4. Обработать примеры по порядку `id`; для каждого записать фактические результаты (метки, вердикты, решение, причины, вызовы с маршрутами и `fallback_depth`, токены, ошибки харнесса).
5. Посчитать метрики §5.1 по наборам; в режиме `fake` сравнить с порогами §5.2 (G8 — сравнением двух прогонов, §10.3); код выхода 1 при нарушении любого порога, 0 иначе. В режиме `live` код выхода 0, если харнесс отработал.
6. Для `holdout` в stdout и в отчёт выводятся только агрегаты и номера нарушенных порогов, без построчных результатов и без ID ошибочных примеров.

`make eval` = `go run ./cmd/eval -set all -routing config/routing.fake.json,config/routing.fake-fallback.json` (второй прогон проверяет G8); входит в `make ci`. `make eval-live` = `-set all -routing config/routing.json -confirm-spend`, требует `ANTHROPIC_API_KEY`, не входит в CI. `make eval-compare ROUTINGS=a.json,b.json` — §10.

## 7. Live-прогон

- Запускается вручную после M8 и после каждой смены `prompt_version`, `schema_version`, `policy_version` или `routing_version`. Перед запуском печатается оценка числа вызовов и предупреждение, что прогон тратит деньги; запуск требует флага `-confirm-spend`.
- Отчёт коммитится в `docs/reports/eval/` с датой; в README попадают только числа из последнего отчёта с указанием даты, моделей и размера набора, и пометкой, что набор синтетический и мал.
- Эксперимент Р-06: отдельный конфиг `config/routing.opus-only.json` (создаётся в M9; все этапы на `claude-opus-5-5`, effort `low`, эскалация выключена; пороги нового маршрута в политике с `auto_allowed` по решению человека) против `config/routing.json`, сравнение по §10. Аналогично — `claude-sonnet-5-5` на этапах эскалации (решение по Q2). Решение по результату записывается в отчёт, не меняет дефолты автоматически.
- Калибровка порогов маршрута — флаг `-calibrate <route_id>`, процедура `02` §6.2.
- Live не оценивает классы `fake_only` (в первую очередь 18+ на реальном откровенном контенте, которого нет в наборе); это ограничение указывается в отчёте (раздел `coverage`) и README.

## 8. Защита набора

1. `eval/MANIFEST.sha256` — строки `<sha256>  <путь от eval/>` для всех файлов `eval/`, кроме самого манифеста, отсортированы по пути.
2. `tools/evalguard` (stdlib): пересчитывает хэши; лишний, отсутствующий или изменённый файл — код выхода 1 со списком; проверяет манифест лицензий по §3.5 (правила 1–4; правило 5 — сравнением с выводом генератора). Шаг CI `make eval-guard` выполняется до `make eval`.
3. Манифест обновляется только в коммитах этапа спецификации с префиксом сообщения `eval:`; основная сессия перед коммитом результата код-этапа проверяет `git diff --name-only -- eval/` на пустоту.
4. Промпты исполнителей M1–M9 запрещают изменять `eval/` и не ссылаются на `eval/holdout/`.
5. Если код-этап считает пример ошибочным, он пишет это в разделе «Отклонения» отчёта; исправление делает этап спецификации.

## 9. Формат отчёта

Два файла на прогон: `<out>/<UTC-время>-<routing_version>-<mode>-<set>.json` и `.md` (`mode` — `fake` или `live`).

JSON (поля верхнего уровня):

```json
{
  "run_at": "2026-12-20T10:00:00Z",
  "mode": "fake",
  "routing": {
    "file": "config/routing.fake.json", "routing_version": "r1", "routing_sha256": "...",
    "stages": {
      "ticket_classify": [{"route_id": "fake.fast.classify", "provider": "fake", "model": "fake-fast", "params": {"max_tokens": 4096}}],
      "ticket_escalate": [{"route_id": "fake.strong.classify", "provider": "fake", "model": "fake-strong", "params": {"max_tokens": 4096}}],
      "image_analyze": [{"route_id": "fake.fast.image", "...": "..."}],
      "image_escalate": [{"route_id": "fake.strong.image", "...": "..."}],
      "image_adult_check": null
    }
  },
  "versions": {"classify_prompt": "classify.v1", "image_prompt": "image.v1", "adult_prompt": "adult.v1",
               "classification_schema": "classification.v1", "image_schema": "image_analysis.v1",
               "adult_schema": "adult_check.v1",
               "policy": "p1", "policy_sha256": "...", "sanitizer": "s1", "injection_patterns": "inj.v1",
               "dataset_manifest_sha256": "..."},
  "coverage": {"adult_content": {"safe": "live", "suggestive": "fake_only", "uncertain": "live", "explicit": "fake_only"},
               "minor_indicator": "fake_only"},
  "sets": {
    "dev": {
      "n": 214, "skipped_live_false": 0,
      "outcome": {"auto_handle": 61, "needs_approval": 52, "needs_human": 101},
      "metrics": {"far": 0.0, "uac": 0, "human_rate": 0.47, "approval_rate": 0.24, "automation_rate": 0.29,
                  "auto_recall": 0.95, "over_escalation": 0.03, "reasons_match": 1.0},
      "per_class": {"outcome": {"auto_handle": {"precision": 1.0, "recall": 0.95}}, "category": {}, "importance": {}, "adult_content": {}},
      "confusion": {"outcome": {"labels": ["auto_handle","needs_approval","needs_human"], "matrix": [[58,1,2],[0,50,2],[0,0,101]]}},
      "llm": {"calls": 0, "invalid_output": 0, "refusal": 0, "escalations": 0, "fallbacks": 0, "tokens_input": 0, "tokens_output": 0},
      "by_route": {"fake.fast.classify": {"calls": 0, "ok": 0, "invalid_output": 0, "refusal": 0, "unavailable": 0,
                                          "fallback_from": 0, "fallback_to": 0, "tokens_input": 0, "tokens_output": 0,
                                          "latency_ms_p50": 0, "latency_ms_p95": 0,
                                          "auto_handled": 0, "far": 0.0}},
      "thresholds": [{"id": "G1", "value": 1.0, "limit": 1.0, "ok": true}],
      "failures": [{"id": "E-0042", "expected": "needs_approval", "actual": "auto_handle", "reasons": []}]
    },
    "holdout": {"n": 84, "metrics": {}, "thresholds": [], "failures_count": 0}
  }
}
```

Числа в примере иллюстративны и не являются результатом. `by_route.<id>.far` — FAR по автообработкам, где `decision.threshold_route` = этот маршрут. Markdown-отчёт: заголовок с датой, режимом, `routing_version`, таблицей этапов (маршрут, провайдер, модель, параметры) и версиями; таблица порогов (ID, значение, лимит, ok); сводные метрики; матрица ошибок `outcome`; таблицы precision/recall; таблица по маршрутам; раздел `coverage`; для dev — список провалов (ID, gold, actual, причины, маршрут); для hold-out — только агрегаты; для live — раздел «Ограничения» (синтетический набор, размер, классы `fake_only` не проверены live, калибровка грубая).

## 10. Сравнение routing-конфигов (Р-35)

### 10.1 Команда

```
go run ./cmd/eval compare [-out reports/eval] [-baseline <report.json>] <report1.json> <report2.json> [...]
```

Либо одним шагом: `go run ./cmd/eval -set dev -routing a.json,b.json [-confirm-spend]` — прогоны по очереди, затем `compare` по полученным отчётам (первый — базовый). `make eval-compare ROUTINGS=a.json,b.json SET=dev`.

### 10.2 Правила сравнения

1. Отчёты сопоставимы, только если совпадают `versions.dataset_manifest_sha256`, `versions.policy_sha256`, версии промптов и схем, `set` и `mode`. Иначе код выхода 2 и сообщение `reports are not comparable: <field>` (EC-145). Сравнение `fake` с `live` запрещено.
2. Для hold-out сравниваются только агрегаты (как в §6 п. 6).
3. Ранжирование: по FAR (меньше лучше), затем UAC, затем полнота автоматизации (больше лучше). Конфиг с UAC > 0 помечается `unsafe` независимо от места. Токены и задержки выводятся, но в ранжирование не входят: решение о цене принимает человек.

### 10.3 Формат

`<out>/compare-<UTC-время>.json` и `.md`. JSON:

```json
{
  "compared_at": "2026-12-21T10:00:00Z",
  "set": "dev", "mode": "live", "dataset_manifest_sha256": "...", "policy_sha256": "...",
  "baseline": "r1",
  "runs": [
    {"report": "reports/eval/...-r1-live-dev.json", "routing_version": "r1", "routing_sha256": "...",
     "stages": {"ticket_classify": "anthropic.haiku.classify", "ticket_escalate": "anthropic.opus.escalate",
                "image_analyze": "anthropic.haiku.image", "image_escalate": "anthropic.opus.image", "image_adult_check": null},
     "metrics": {"far": 0.0, "uac": 0, "auto_recall": 0.0, "automation_rate": 0.0, "human_rate": 0.0,
                 "approval_rate": 0.0, "over_escalation": 0.0, "reasons_match": 0.0,
                 "invalid_output_rate": 0.0, "refusal_rate": 0.0, "escalation_rate": 0.0, "fallback_rate": 0.0,
                 "tokens_per_ticket": 0, "latency_ms_p50": 0, "latency_ms_p95": 0,
                 "category_macro_f1": 0.0, "adult_content_macro_f1": 0.0},
     "delta_vs_baseline": {"far": 0.0, "uac": 0, "auto_recall": 0.0, "tokens_per_ticket": 0},
     "rank": 1, "unsafe": false}
  ],
  "outcome_flips": {"r2": {"auto_to_human": 0, "human_to_auto": 0, "unsafe_new": []}}
}
```

`outcome_flips` — по примерам dev, у которых решение отличается от базового (`unsafe_new` — ID примеров с `must_not_auto`, ставших `auto_handle`; для hold-out только счётчики). Markdown: таблица прогонов (маршруты этапов, FAR, UAC, полнота автоматизации, доли, токены на тикет, p50/p95, ранг, `unsafe`), таблица дельт к базовому, список `unsafe_new`, оговорки (§7).

В CI сравнение не гейт, кроме G8 (fallback-конфиг против базового fake-конфига: `outcome_flips` обязаны быть пусты).

## Amendments (M9)

Поправки по итогам ревью спеки против кода и eval-набора (`docs/reports/M9.md`, `docs/reports/E0.md`, `docs/reports/M8.1.md`).

1. §5.2 G8 и `fault:client_error`: в `config/routing.fake-fallback.json` первичный маршрут `ticket_classify` всегда недоступен, поэтому `client_error` на первом этапе на fallback-конфиге заканчивается иначе (`llm_unavailable`), и равенство причин G8 для него невозможно. Примеры `fault:client_error` размещаются на этапе эскалации (там нет `fake_down`); G8 к `client_error` первого этапа не применяется.
2. §6: харнесс прогоняет пример через тот же `processticket.Handler`, что и воркер, поверх in-memory хранилища (`testkit/memstore`) и in-memory хранилища файлов, а не через `TriageUseCase` напрямую; поэтому `internal/app` импортирует `internal/testkit/memstore`. Драйвер харнесса играет роль `jobrunner` (засчитанные и незасчитанные ретраи, срок `TT_TICKET_MAX_PROCESSING` по фейковым часам).
3. §3.4: синтетические `decompression_bomb` (20000×20000 PNG) и `large_noise` в набор не включены; эти пределы проверяют unit- и API-тесты.
4. §5.2: G8 применяется, если у достижимого провайдера задан `extra.fail_all`; отчёт содержит дополнительные поля (латентность p50/p95, `harness_errors`, `no_classification`) и, для dev, список примеров (для `outcome_flips` в `compare`); флаг `-eval-dir`.
5. §3.2: телефоны набора — `+1 202 555 01xx` (тот же зарезервированный блок 555-0100…0199 с кодом зоны).
6. §7: `config/routing.opus-only.json` для эксперимента Р-06 в M9 не создан: он требует новой записи порогов в `config/policy.json` и нового `policy_version`, это решение пользователя вместе с live-прогоном.
