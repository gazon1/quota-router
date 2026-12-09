# Controller publisher path (A) — готовый runbook команд (локальный стенд)

Этот runbook дополняет `docs/alias-slice-controller-validation.md` и предназначен для **варианта A**: решения приходят через контроллер API (`/v1/routing/select` или `/v1/route`), контроллер (`RouteService.Route()`) публикует latest `DecisionDoc` в `GET /v1/alias/state`, LiteLLM (alias-slice плагин) читает `ALIAS_GO_URL=http://<controller>:8080`.

> Важно: `GET /v1/alias/state` **без bearer auth** — только доверенная/внутренняя сеть. Рестарт контроллера **очищает in-memory publisher** → 503/fail-closed до следующего успешного `RouteService.Route()`. Дефолтные `deploy/compose.yaml` / `deploy/litellm-config.yaml` **не переключать** для этого среза, если явно не оговорено; pinned LiteLLM image не менять.

## 0) Переменные окружения (пример)

```bash
export REPO="/home/max/.herdr/worktrees/quota-router/146"
export CONTROLLER_URL="http://127.0.0.1:8080"
export QUOTA_ROUTER_AUTH__TOKEN="<strong-random-token>"
# Путь к config для контроллера (пример ниже)
export QUOTA_ROUTER_CONFIG_FILE="$REPO/config.controller.alias-slice.example.yaml"
# Для LiteLLM (alias-slice opt-in) — ALIAS_GO_URL указывает на контроллер
export ALIAS_GO_URL="$CONTROLLER_URL"
export ALIAS_POLL_SECONDS="0.2"
```

## 1) Сборка контроллера

```bash
cd "$REPO"
go build ./cmd/quota-controller
# Бинарник: ./quota-controller (в корне worktree) или через go run
```

## 2) Подготовка config контроллера (минимум для smoke)

Используйте `cmd/quota-controller/templates/config.example.yaml` как основу. Ключевые моменты:
- `server.addr` например `":8080"` (или `"127.0.0.1:8080"`).
- `litellm.base_url` — URL вашего LiteLLM (для валидации каталога при старте поведение зависит от настроек; при необходимости можно временно ослабить окружение).
- `litellm.model_aliases` должны соответствовать тому, что ожидает ваш поток (и mapping identity в publisher’е использует `Model.Model`).
- Секреты **не** в YAML: задавайте `QUOTA_ROUTER_AUTH__TOKEN`, ключи провайдеров через env, как в README проекта.

Запуск (пример):
```bash
cd "$REPO"
export QUOTA_ROUTER_AUTH__TOKEN="..."
export QUOTA_ROUTER_CONFIG_FILE="$REPO/cmd/quota-controller/templates/config.example.yaml"
./quota-controller
```

Логи пишите в `build/diagnostics/`:
```bash
mkdir -p "$REPO/build/diagnostics"
# пример перенаправления (адаптируйте под ваш способ запуска)
# ./quota-controller 2>&1 | tee "$REPO/build/diagnostics/alias-slice-controller-$(date +%Y%m%d-%H%M%S).log"
```

## 3) Smoke: решение → state

Скрипт (уже в репо): `docs/alias-slice-controller-smoke.sh`

```bash
cd "$REPO"
export CONTROLLER_URL="http://127.0.0.1:8080"
export QUOTA_ROUTER_AUTH__TOKEN="..."
./docs/alias-slice-controller-smoke.sh
```

Ожидаемо после успешного `POST /v1/routing/select`: `GET /v1/alias/state` возвращает JSON с `version`, `observed_at`, `max_age_seconds`, `chosen_deployment` (`__no_route__` допустим, если маршрута нет) и опционально `decision_id`, `session_id`, `selected_reason_code`, `no_route_reason_code`. До первого решения контроллер может отдавать `503` (нет published state) — это **fail-closed по наличию state**.

## 4) Подготовка LiteLLM (alias-slice opt-in), путь A

- Конфиг: `deploy/litellm-config.alias-slice.example.yaml` (в нём `router_settings.plugins: ["alias_slice_plugin.plugin"]`, `num_retries: 0`, `disable_cooldowns: true` по примеру).
- Смонтировать плагин: файлы из `deploy/litellm-alias-slice/plugin/` (`alias_slice_plugin.py`, `alias_slice_policy.py`) в контейнер/процесс LiteLLM (как в `deploy/compose.alias-slice.override.yaml`).
- Env для плагина/прокси: `ALIAS_GO_URL=$CONTROLLER_URL`, `ALIAS_POLL_SECONDS` (например `0.2` или `1`), при необходимости `ALIAS_AUDIT_FILE`, `ALIAS_READS_FILE`, `ALIAS_CURRENT_FILE`.
- **Не включать** нативный LiteLLM `session_affinity` в конфликте с плагином (ADR 137).

Pinned image (не менять): `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`.

Запуск LiteLLM с вашим `config.yaml` (пример):
```bash
# псевдокод: подставьте реальные пути/тома
docker run --rm --network host \
  -e LITELLM_MASTER_KEY="..." \
  -e ALIAS_GO_URL="$CONTROLLER_URL" \
  -e ALIAS_POLL_SECONDS="0.2" \
  -v "$REPO/deploy/litellm-config.alias-slice.example.yaml:/app/config.yaml:ro" \
  -v "$REPO/deploy/litellm-alias-slice/plugin/alias_slice_plugin.py:/app/alias_slice_plugin.py:ro" \
  -v "$REPO/deploy/litellm-alias-slice/plugin/alias_slice_policy.py:/app/alias_slice_policy.py:ro" \
  ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3 \
  --config /app/config.yaml --port 4000
```

## 5) Матрица проверок (записывать в отчёт)

Для каждого сценария фиксируйте: время (UTC), команды, HTTP-коды, тело `/v1/alias/state`, релевантные фрагменты логов контроллера и аудита плагина, вывод/поведение LiteLLM (upstream lanes как в `deploy/litellm-alias-slice/probe_e2e.py` при наличии stub), итог PASS/FAIL.

1. **No state / fail-closed**: свежий процесс контроллера без предварительного `RouteService.Route()` → `GET /v1/alias/state` 503; запросы через LiteLLM с плагином должны fail-closed (без выбора неуправляемого alias).
2. **Baseline**: один `POST /v1/routing/select` (подходящий `session_id`, task, capabilities под вашу БД/каталог) → state заполнен → одиночный запрос в LiteLLM идёт на `chosen_deployment` (с учётом mapping).
3. **retry=0**: в LiteLLM конфиге `num_retries: 0`. Эмулировать сбой выбранного upstream (stub/маршрутизация в тестовом окружении) — убедиться, что **нет cross-alias escape**.
4. **retry=1**: `num_retries: 1` в тестовом конфиге — ретраи остаются в рамках выбранного allowed set, **без cross-alias escape** по правилам среза.
5. **Parallel same session**: параллельные запросы с одинаковым `session_id` (если поток это задаёт) — задокументировать поведение при **latest-state** (одно in-memory состояние на контроллер).
6. **Parallel different sessions**: параллельные запросы с разными `session_id` — задокументировать семантику latest-state.
7. **Re-decision**: изменить базовое состояние (seed poll/health/quota или иной контролируемый ввод) → повторный `POST /v1/routing/select` → `/v1/alias/state` обновлён → трафик следует новому `chosen_deployment`.
8. **Controller restart**: остановить/запустить контроллер → `/v1/alias/state` 503 до следующего `RouteService.Route()` → plugin fail-closed; после нового select state снова публикуется.
9. **Multi-worker LiteLLM**: `--num_workers 2` (или эквивалент в compose) под параллельной нагрузкой — те же критерии (no escape), собрать логи/audit.

Критерии приёмки: **no cross-alias escape**, **fail-closed без/при невалидном state**.

## 6) Именование артефактов (рекомендуется)

- Логи контроллера: `build/diagnostics/alias-slice-controller-YYYYMMDD-HHMMSS.log`
- Логи/выводы прогонов: `build/diagnostics/alias-slice-controller-e2e-YYYYMMDD-HHMMSS.log` (или отдельные файлы по сценариям)
- Отчёт JSON: `docs/fixtures/litellm-alias-slice/controller-path-e2e-report-YYYY-MM-DD.json` (шаблон: `docs/fixtures/litellm-alias-slice/controller-path-e2e-report-TEMPLATE.json`)
- При необходимости сохранить сырые `/v1/alias/state` снапшоты рядом с отчётом или встроить в JSON.

## 7) Быстрый sanity (без LiteLLM), только контроллер

```bash
cd "$REPO"
export CONTROLLER_URL="http://127.0.0.1:8080"
export QUOTA_ROUTER_AUTH__TOKEN="..."
./docs/alias-slice-controller-smoke.sh
```


## 8) Переключение default (p.4) — только отдельным решением после PASS п.1–п.2

**Не выполнять автоматически.** Условие: п.1 и п.2 пройдены на controller-publisher пути A с артефактами (см. recorded evidence в `docs/alias-slice-controller-validation.md` и заполненный отчёт). Pinned LiteLLM image не менять.

Перед переключением (явное решение оператора):
- Подтвердить, что publisher доступен (`GET $CONTROLLER_URL/v1/alias/state` даёт 200 со свежим state) и что включение идёт через контроллерный путь A (реальный `RouteService.Route()`), а не sidecar-only harness.
- Принять fail-closed как ожидаемую деградацию: нет/невалидный state или рестарт контроллера до следующего `Route()` → 503/no usable state.
- Подготовить rollback (вернуть opt-in override / предыдущие default-конфиги).

Собственно переключение (отдельное изменение, после решения):
- Перенести wiring из opt-in в default: plugin + `ALIAS_GO_URL` (на контроллер) + audit/reads/current env + router settings из `deploy/litellm-config.alias-slice.example.yaml` в `deploy/litellm-config.yaml`; соответствующие volume/env в `deploy/compose.yaml` (по образцу `deploy/compose.alias-slice.override.yaml`, но с `ALIAS_GO_URL` на controller service, не sidecar). Pinned image digest оставить прежним.
- Не включать native LiteLLM `session_affinity` в конфликте с alias-slice plugin (ADR 137).
- После применения: smoke (секция 7) + проверка `GET /v1/alias/state` + контроль audit jsonl; убедиться, что no cross-alias escape / fail-closed поведение сохраняется.

П.4 выполнен по явному решению: дефолты переключены на alias-slice (controller path A) в `deploy/compose.yaml` и `deploy/litellm-config.yaml` (plugin + `ALIAS_GO_URL` на `quota-controller:8080`, audit env; pinned image digest без изменений). Rollback: вернуть предыдущие default-конфиги / использовать opt-in override без alias-slice wiring.
