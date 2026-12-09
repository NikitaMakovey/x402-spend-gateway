# x402 Spend Gateway: разбор плана, архитектура, итерации, имя репозитория

Дата: 2026-12-08. Факты о протоколе проверены по официальному репозиторию `x402-foundation/x402` (коммит `0e6e8c5`, 2026-10-15). Сеть Polygon проверял живыми запросами к RPC и facilitator. Всё, что проверить не удалось, помечено **(не проверено)**.

---

## 1. Краткий вердикт

- **Тему оставляем, постановку меняем.** x402 на Polygon — реальный и живой продукт. Но главный пункт плана, «написать Go facilitator: проверка v2, EIP-3009, nonce, газ», уже реализован в официальном Go SDK `github.com/x402-foundation/x402/go/v2`. Писать его заново значит дублировать готовый код, и ревьюер это заметит.
- **Новая постановка: Agent Spend Gateway на стороне покупателя.** Это политика расходов, мандаты, double-entry ledger, exactly-once и сверка ledger↔chain поверх SDK. Сейчас SDK умеет только ограничение на один платёж (`SpendControls`, потолок $1). Дневных лимитов, лимитов по контрагенту, мандатов, ledger и сверки в нём нет, это и есть ниша проекта.
- **Policy на своём facilitator работать не будет.** Facilitator выбирает продавец, поэтому лимиты агента должны жить у покупателя, до подписи.
- **Rust: реализация официальной схемы `batch-settlement`, а не свой канал.** Polygon нанимает Senior Rust Engineer «Agglayer + paychannels», приём заявок закрывается **2027-01-05**. Отсюда два шага: подать заявку на этой неделе и вести Rust параллельно с Go, а не в неделях 6–10.
- **Режем:** свой facilitator (уходит в стретч), MCP как центр демо (остаётся небольшой слой), aggkit PR (явно откладываем).
- **Срок реалистичен при 15–20 ч/нед**, если считать каждую итерацию примерно в 2 раза длиннее «полной недели» и не ставить крупных задач на праздники 24 дек – 2 янв.

---

## 2. Что в плане верно и что исправить

### Верно
- Тема совпадает с продуктом Polygon. Работают facilitators `https://x402.polygon.technology` (`eip155:137`) и `https://x402-amoy.polygon.technology` (`eip155:80002`). Есть Agent CLI с `x402-pay`. 2026-10-21 объявлены OMS spend controls (известно по вторичному источнику).
- Ledger, идемпотентность, сверка с цепочкой и наблюдаемость показывают ETL и бэкенд-опыт сильнее, чем «ещё один контракт».
- Threat model и замеры p50/p99 выделяют проект среди pet-проектов.
- Совет «сначала проверь официальный Go» верный, и Go-реализация действительно нашлась.

### Исправить (факты)

| Утверждение плана | Реальность | Что делаем |
|---|---|---|
| «Протокол Coinbase и Cloudflare» | Репозиторий переехал в `github.com/x402-foundation/x402` (Linux Foundation, Apache-2.0). `coinbase/x402` теперь dev-fork. | Ссылаемся на фонд. |
| Писать Go facilitator: verify v2, EIP-3009, nonce, газ | Всё это уже есть в SDK: `X402Facilitator`, `mechanisms/evm/exact/facilitator/eip3009.go` (EOA/1271/6492, Multicall `authorizationState`+`balanceOf`, симуляция), `PendingSettlementStore`, хуки с `Abort`. | Строим **поверх** SDK с закреплённой версией. Свой facilitator уходит в стретч. |
| «MCP — твой AI-угол» | `go/mcp` в SDK есть (проверено: `client.go`, `server.go`). Он про продавца (платные MCP-инструменты) и автооплату. | Оставляем только тонкий слой wallet/budget-инструментов (`pay`, `get_budget`, `request_mandate`), без упора на него в демо. |
| Лимиты агента как новинка | `SpendControls{MaxAmountPerPayment, AllowedAssets}` действует только на один платёж. В клиенте есть `BeforePaymentCreationHook` с `Abort/Reason` (проверено). | Дневные лимиты, лимиты по контрагенту, allowlist и мандаты строим сами. Upstream-идею «интерфейс SpendPolicy» вычёркиваем: хук уже есть. |
| «Пост про реорги на Polygon PoS» | После Heimdall v2 milestones финальность наступает за 2–5 с. В замере `finalized` отставал на 1 блок. Реальный сбой — остановка milestones (сентябрь 2025, 10–15 минут, потом hard fork). | Пост: «Финальность, остановки milestones и сверка ledger↔chain на Polygon PoS», с **собственными данными** read-only индексатора mainnet. |
| OMS «агентские платежи с лимитами» | В OMS лимиты проверяются **onchain** смарт-кошельком, и агент не может их поднять. Источник вторичный (stablecoininsider). | ADR-0002 прямо сравнивает off-chain и onchain enforcement. Gateway позиционируем как слой учёта, сверки и аудита плюс быстрые off-chain политики. |
| Rust payment channel «своей конструкции» | В репозитории фонда уже есть схема `batch-settlement`: спецификация, контракт `x402BatchSettlement.sol`, Go-код. Адрес контракта — CREATE2-константа `0x4020074e9dF2ce1deE5A9C1b5c3f541D02a10003` (проверено в `constants.go`). | Rust реализует **официальную** спецификацию. Совместимость проверяем тест-векторами из Go-клиента. |
| 12-недельный план, Rust в неделях 6–10 | Вакансия paychannels закрывается 2027-01-05. | Заявку подаём до 15 дек. Rust R1 идёт параллельно с И1–И2. |

### Дыры в дизайне, которые нашли ревью (все принимаем)
1. **Окно `validBefore` задаёт продавец.** SDK вычисляет `validBefore = now + requirements.MaxTimeoutSeconds` (`exact/client/scheme.go:264`, проверено). При `maxTimeoutSeconds = 30 дней` подпись живёт месяц. Исправление: жёсткий потолок 120–300 с в политике, окно считаем сами, с учётом минимума `validBefore ≥ now+6s` у facilitator.
2. **Nonce генерирует SDK** (`evm.CreateNonce()`), а в `PaymentCreationContext` есть только `SelectedRequirements` (проверено). Записать nonce в той же транзакции, что и hold, через `X402Client` нельзя. Решение: свой `exact`-клиент (`SchemeNetworkClient`) поверх EIP-712-хелперов SDK. Typed data строится из строки intent в БД, nonce записывается **до** подписи.
3. **Параметры подписи присылает продавец** (`asset`, `extra.name/version`, `network`). Нужен allowlist пар `(network, asset)` и EIP-712 домен из своего конфига: Amoy `"USDC"/"2"`, mainnet `"USD Coin"/"2"`. Если домен продавца не совпал с конфигом, отказ.
4. **Лимит по `payTo` обходится сменой адреса.** Контрагент — это `origin` ресурса. Для origin из allowlist фиксируем список разрешённых `payTo`, а `resource.url` должен совпадать с реально запрошенным URL.
5. **SSRF и MITM в egress-прокси.** Запрещаем приватные и link-local адреса после резолва, работаем только по HTTPS, редиректы не следуем или проверяем на каждом шаге, admin API держим на отдельном listener.
6. **Ledger путал лимит и деньги, а post был оформлен как `payable`.** Post по модели TigerBeetle: `held → expense:{origin}`. Ledger моделирует хранение средств, бюджет — это проекция. Добавлено расхождение `wallet_balance_drift`.
7. **Временный «post по `PAYMENT-RESPONSE`» в И2** противоречил инвариантам. Сразу делаем маленький поллер `authorizationState(from, nonce)` на блоке `finalized`.
8. **Условие void:** `finalized.timestamp ≥ validBefore` **и** `authorizationState == false`. Плюс `cancelAuthorization` для досрочной отмены (состояние `cancelling`).
9. **Мандат** одобряет нормализованные requirements: hash, `max_amount`, `origin`, `payTo`, `expires_at`. Если после одобрения продавец поменял условия, нужен новый мандат. Одобрить можно только через admin, MCP одобрять не умеет.
10. **Batch-settlement ломает модель «hold = цена».** Нужен отдельный ADR про учёт каналов до R2 (раздел 4).

### Что отклоняем или смягчаем
- **«MCP целиком в стретч».** Отклоняем. MCP — это AI-угол кандидата, но он занимает 1–2 дня (stdio, 3 инструмента), а демо строится на денежных инвариантах.
- **«Путь с session key смарт-аккаунта уже в И3».** Отклоняем по объёму: в И3 будет ADR со сравнением, реализация ERC-7710/session keys в стретче.
- **«Signer отдельным процессом сразу».** Смягчаем: в MVP это пакет `signer` с узким API `SignIntent(intentID)`, который сам перечитывает intent из БД. Вынести его в отдельный процесс — стретч, а граница интерфейса уже готова.
- **«Ядро проекта — Rust».** Отклоняем как переворот приоритетов. Go Payments остаётся основной целью, Rust-роль считаем бонусом, R1 и R2 идут параллельно.

---

## 3. Go и Rust

| Компонент | Язык | Почему |
|---|---|---|
| Spend Gateway (egress-proxy, intents, state machine) | **Go** | Официальный SDK, язык платёжного бэкенда, сильная сторона кандидата |
| Policy engine и мандаты | **Go** | Вызов в hot path, одна транзакция Postgres с ledger |
| Ledger (double-entry) и идемпотентность | **Go** (pgx v5, sqlc, goose) | Транзакции, ограничения, регуляторный опыт |
| Поллер финальности, индексатор, сверка | **Go** (go-ethereum) | Прямое продолжение ETL-опыта |
| MCP (тонкий слой) | **Go** (`modelcontextprotocol/go-sdk` v1.x) | Один процесс или бинарь поверх API gateway |
| **batch-settlement verifier и hub** | **Rust** (alloy 2.x, axum, tokio) | Совпадает с вакансией paychannels: off-chain проверка, учёт балансов, onchain settlement, proptest, fuzz, бенчмарки. В x402-rs есть только `exact`, так что это реальный пробел и кандидат на upstream |
| Контракт | **Без своего Solidity** | Используем официальный `x402BatchSettlement.sol` по CREATE2-адресу |

Связь Go и Rust идёт **через протокол x402**, без своего gRPC. Go gateway — клиент схемы `batch-settlement` через Go SDK, Rust hub — продавец и facilitator. Совместимость двух независимых реализаций — сильный аргумент.

Чего на Rust не делаем: verifier через cgo/FFI и копию `exact` из x402-rs.

**Репозитории.** Rust живёт в **отдельном** репозитории (создаётся в R1) со своим README, CI-бейджем, бенчмарками и именами, совместимыми с x402-rs. Так Rust-сигнал не теряется внутри Go-проекта. Репозитории связаны e2e-тестом через docker image hub.

---

## 4. Архитектура

### Схема
```
            ┌──────────────── buyer side (наш продукт) ─────────────────┐
 Agent ───► │ MCP (stdio) ──┐                                           │
 (Claude)   │ HTTP egress ──┴► Spend Gateway                            │
            │   ├ authn: agent API key  (admin API: отдельный порт/ключ)│
            │   ├ egress guard: HTTPS-only, anti-SSRF, no redirects     │
            │   ├ Policy engine ── Mandates (human approve via admin)   │
            │   ├ Intent state machine + Idempotency-Key                │
            │   ├ exact client (свой, на EIP-712 хелперах SDK)          │
            │   ├ batch-settlement client (SDK) ── channel accounting   │
            │   ├ Signer.SignIntent(intent_id) (keystore → KMS iface)   │
            │   └ Ledger (Postgres, double-entry, hold/post/void)       │
            │ Finality poller (authorizationState@finalized) → post/void│
            │ Indexer (finalized) ─► Reconciler ─► recon_discrepancies  │
            └───────────────────────┬───────────────────────────────────┘
                                    │ PAYMENT-SIGNATURE (x402 v2)
 Resource server (demo seller, SDK http/nethttp middleware)
                                    │ /verify /settle
 Facilitator: Polygon Amoy (exact) │ Rust hub (batch-settlement, отд. репо)
                                    │
 Polygon Amoy / anvil: USDC FiatToken v2 (EIP-3009), x402BatchSettlement
```

### Поток `exact`
1. Агент шлёт `GET https://seller/x` в gateway с `Agent-Key` и `Idempotency-Key`.
2. Egress guard проверяет схему, IP после резолва и allowlist origin.
3. Продавец отвечает `402` + `PAYMENT-REQUIRED`. Gateway нормализует `accepts[]` и отбрасывает всё, что не входит в allowlist `(network, asset)`, не совпадает по EIP-712 домену с конфигом, просит `maxTimeoutSeconds` выше потолка или `payTo` вне списка для этого origin.
4. **Одна транзакция БД** (порядок блокировок: budget → counterparty):
   - `SELECT … FOR UPDATE` строки бюджета `(agent, period UTC)`;
   - проверка политики: лимит на платёж, на день, на origin, allowlist URL, порог мандата;
   - если сумма выше порога: `mandate(pending)`, intent переходит в `approval_required`, ответ `409 approval_required`;
   - иначе: `intent(authorized, period_start, policy_version)`, ledger **hold** (pending), `authorizations(from, nonce, valid_after, valid_before)`. Nonce и окно генерируем **мы**.
5. `Signer.SignIntent(intent_id)` перечитывает intent и сверяет typed data: `to`, `value`, `verifyingContract`, `chainId`, домен. Потом подписывает и сохраняет подпись.
6. Gateway повторяет запрос с `PAYMENT-SIGNATURE`, intent переходит в `submitted`, ответ сохраняется в `idempotency_keys`.
7. **Поллер финальности** читает `authorizationState(from, nonce)` на `finalized`:
   - `true` → **post** (`held → expense:{origin}`, кошелёк уменьшается), intent `settled`;
   - `false` и `finalized.timestamp ≥ validBefore` → **void**, intent `voided`.
8. Отменённый мандат или ошибка продавца → `cancelAuthorization`, intent `cancelling`. Void проводим после того, как событие `AuthorizationCanceled` стало finalized.
9. Индексатор (И4) пишет `AuthorizationUsed`/`Transfer` в staging. Сверщик ищет `onchain_no_intent`, `posted_not_onchain`, `stuck_submitted`, `wallet_balance_drift`, а для каналов ещё `channel_overclaim`.

### Учёт batch-settlement (ADR-0007, до R2)
- **Deposit:** `wallet → escrow:{channel}`. Это не трата: отдельный лимит на escrow, дневной лимит его не уменьшает.
- **Voucher:** gateway хранит свой high-water mark подписанного потолка `max_claimable` по каналу. Значению `chargedCumulativeAmount` от продавца не доверяем. Hold равен приросту потолка, дневной лимит считается по приростам.
- **Claim/settle onchain:** post `escrow → expense:{origin}` на величину `totalClaimed`.
- **Refund и withdraw** возвращают остаток. Срок `withdrawDelay` отражаем в threat model.
- **Инвариант:** `claimed ≤ signed_ceiling`.

### Инварианты (каждый закрыт тестом)
| # | Инвариант |
|---|---|
| I1 | Каждая `ledger_transaction` сбалансирована **по каждой паре `(asset, network)`**. Записи только добавляются (UPDATE/DELETE отозваны) |
| I2 | `spent + held ≤ limit` для каждого бюджета, в том числе при 100 параллельных запросах |
| I3 | Подписи без hold и без записанного nonce не бывает: nonce в БД появляется раньше подписи |
| I4 | `UNIQUE(from, nonce)`. Повтор с тем же `Idempotency-Key` возвращает ту же подпись. Другой `request_hash` → 422. Повтор после `validBefore` → `expired` |
| I5 | Post только по finalized-состоянию цепочки. `external_ref` уникален |
| I6 | Void только если исполнение невозможно (`finalized.ts ≥ validBefore` ∧ `authorizationState=false`) или после finalized cancel |
| I7 | Переходы intent идут только по state machine (`UPDATE … WHERE state=$expected`) |
| I8 | Курсор finalized не убывает. Hash сохранённого finalized-блока совпадает с нодой, иначе авария. Если finalized стоит дольше N секунд, срабатывает алерт |
| I9 | Ключ агента не даёт доступа к admin API (403). Агент не меняет свою политику |
| I10 | Подписанные typed data равны intent из БД (`to`, `value`, `asset`, `chainId`, домен) |
| I11 | `validBefore − now ≤ policy.max_window` |
| I12 | По одному intent не бывает одновременно post и void |
| I13 | Потолок по каналу не убывает. Hold по каналу равен `ceiling − claimed` |

### Схема Postgres (набросок)
```sql
agents(id uuid pk, name, api_key_hash, wallet_address bytea unique, status, created_at)
admin_keys(id, key_hash, created_at)
policies(id, agent_id fk, version int, rules jsonb, active bool, created_at, unique(agent_id, version))
  -- rules: per_payment_max, daily_max_usd, max_window_s, mandate_threshold,
  --        allowed_assets[(network,asset)], origins[{origin, pay_to[], daily_max}]
budgets(agent_id, period_start date /*UTC*/, spent numeric, held numeric, limit_amount numeric,
        version int, pk(agent_id, period_start))          -- проекция, сверяется с ledger
counterparty_usage(agent_id, period_start, origin text, spent, held, pk(agent_id, period_start, origin))
mandates(id, agent_id, intent_id unique, requirements_hash bytea, max_amount, origin, pay_to,
         status check in ('pending','approved','rejected','expired'),
         decided_by, decided_at, expires_at)
idempotency_keys(agent_id, key text, request_hash bytea, intent_id, response jsonb,
                 locked_at, created_at, expires_at, pk(agent_id, key))
payment_intents(id uuid pk, agent_id, resource_url, origin, scheme, network, asset, pay_to,
                amount numeric(78,0), period_start date, policy_version int,
                state check in ('created','approval_required','authorized','submitted',
                                'settled','cancelling','voided','failed','expired'),
                tx_hash bytea, created_at, updated_at)
authorizations(intent_id pk fk, from_addr bytea, nonce bytea, valid_after bigint, valid_before bigint,
               signature bytea null, unique(from_addr, nonce))
ledger_accounts(id, code text unique,  -- wallet:{addr}, held:{agent}, escrow:{channel}, expense:{origin}, equity:funding
                asset, network, normal_side check in ('debit','credit'))
ledger_transactions(id uuid pk, intent_id null, kind check in ('fund','hold','post','void','deposit','claim','refund','adjust'),
                    external_ref text unique, created_at)
  -- unique(intent_id) where kind in ('post','void');  unique(intent_id) where kind='hold'
ledger_entries(id bigserial, tx_id fk, account_id fk, direction check in ('debit','credit'),
               amount numeric(78,0) check (amount > 0))
  -- deferred constraint trigger: Σdebit = Σcredit per (tx_id, asset, network)
channels(id bytea pk, agent_id, network, payer, receiver, deposited, signed_ceiling, claimed, status)  -- R2
chain_blocks(chain_id, number, hash, parent_hash, finalized bool, pk(chain_id, number))       -- И4
chain_events(chain_id, tx_hash, log_index, block_number, kind, authorizer, nonce, from_addr, to_addr, value,
             pk(chain_id, tx_hash, log_index))
indexer_cursor(chain_id pk, last_finalized_block, last_finalized_hash, updated_at)
recon_runs(id, started_at, range_from, range_to, status)
recon_discrepancies(id, run_id, kind, intent_id null, chain_ref null, details jsonb, resolved_at)
```
Таблицы появляются в той итерации, где нужны: в И0 миграций нет, в И2 первые таблицы.

---

## 5. План итераций

Бюджет времени **15–20 ч/нед**. 24 дек – 2 янв считаются половиной недели. Порог «можно показывать» — после И3 плюс MCP, примерно середина января.

| Итерация | Сроки | Цель | Ключевой DoD |
|---|---|---|---|
| **И0** Bootstrap + заявка | 8–10 дек | Живой репозиторий, отклик | `make test` зелёный в CI, `/healthz`, ADR-0001/0002, заявка отправлена |
| **И1** Walking skeleton + upstream | 11–20 дек | Первый платёж e2e на SDK | e2e на anvil: 0.01 USDC агент→продавец; draft PR про Amoy asset |
| **R1** Rust verifier (min) | 11 дек – 4 янв, параллельно | Ядро paychannels | Тест-векторы от Go-клиента проходят Rust verifier, proptest зелёный |
| **И2** Gateway core | 21 дек – 6 янв | Proxy, intents, ledger, exactly-once | Идемпотентность, I1/I3/I4/I5/I6/I10/I11 покрыты тестами |
| **И3** Policy + мандаты | 7–17 янв | Лимиты и одобрение человеком | Race-тест на 100 горутинах без overspend, тест «цена выросла после approve → отказ», 403 на admin |
| **И5** MCP (тонкий) | 18–20 янв | Агент платит через gateway | `InMemoryTransport`-тест, ручной прогон в Claude Code |
| **И4** Индексатор + сверка | 21–31 янв | Независимая проверка по цепочке | 5 типов расхождений, тест на откат нефинализированного staging, тест на остановку finalized |
| **R2** Rust hub (урезанный) | февр, нед. 1–2 | Быстрый путь | 1000 vouchers → 1 claim tx на anvil, ledger сходится |
| **И7** Наблюдаемость + нагрузка + threat model | февр, нед. 3 | Цифры | p50/p99 для «много агентов» и «один агент», команда воспроизведения |
| **И8** Публикация | февр, нед. 4 | Упаковка | `make demo` офлайн на anvil ≤5 мин, `v0.1.0`, посты |

Свой facilitator (бывшая И6) удалён из основного плана и переходит в стретч.

### И0. Bootstrap и заявка (8–10 дек)
- **Цель.** Живой минимальный репозиторий и отправленные заявки.
- **Состав:**
  - `git init -b main`, подпись коммитов (SSH signing), Apache-2.0;
  - `go.mod` с закреплённой версией SDK: сначала `go list -m -versions github.com/x402-foundation/x402/go/v2`, ожидается v2.33.x, но номер не проверен, источники расходятся;
  - `cmd/gateway` с `/healthz`;
  - `docker-compose.yml` только с Postgres;
  - CI только для Go (lint и test);
  - ADR-0001 (строим на SDK), ADR-0002 (buyer-side, off-chain против onchain enforcement);
  - README с блоком статуса, без заглушек будущих каталогов.
- **Вне кода:**
  - подать заявку на Senior Rust (paychannels) с упором на Go, ETL и регулируемый домен, со ссылкой на репозиторий и план;
  - выписать открытые Go/Payments-вакансии Polygon в приватный `hiring-map`;
  - проверить `eth_getCode(0x4020074e…0003)` на Amoy;
  - открыть issue в x402-rs о намерении реализовать `batch-settlement`.
- **DoD.** CI зелёный, `curl /healthz` отвечает 200, заявка отправлена.
- **Демо.** Бейдж CI.
- **Риски.** Захочется «сразу всю раскладку». Каталоги создаём только вместе с кодом.

### И1. Walking skeleton и первый upstream (11–20 дек)
- **Цель.** Платёж `exact` end-to-end на SDK.
- **Состав:**
  - `examples/seller` на SDK `http/nethttp`, asset задан явно, `extra{name:"USDC",version:"2"}`;
  - `examples/agent` на `X402Client`;
  - в CI чистый anvil с задеплоенным FiatToken v2 или EIP-3009-моком, домен `"USDC"/"2"`, плюс mock facilitator на SDK;
  - nightly-джоба на форке Amoy, пополнение USDC через impersonate или `setStorageAt`, таймбокс 4 часа;
  - read-only сборщик `finalized`/`latest` на mainnet Polygon для данных к посту;
  - **upstream:** draft PR с v2 default asset для `eip155:80002` (сейчас там только v1-запись `polygon-amoy`, проверено) и тестом, который сверяет `name()/version()` всех default assets с цепочкой. Changie-фрагмент, раздел AI disclosure.
- **DoD.** e2e на локальной цепи переводит 0.01 USDC и сверяет балансы. PR открыт как draft.
  - Принятое отклонение: локальная цепь — go-ethereum simulated backend вместо anvil (ADR-0003).
  - Changie-фрагмент не нужен: v2-запись Amoy уже в `main` (со своим фрагментом `added-20261202-evm-testnet-usdc-defaults`), а наш PR меняет только тесты. Upstream `go/CONTRIBUTING.md`, раздел Changelog: «Pure refactors, tests, or build/CI-only changes typically do not require a fragment».
- **Демо (не блокирует итерацию).** Ручной прогон на Amoy через Polygon facilitator, tx hash в README.
- **Риски.** Faucet или Amoy RPC недоступны. Для демо берём `polygon-amoy-bor-rpc.publicnode.com`, а `rpc-amoy.polygon.technology` не годится: на нём не работает `eth_call`.
- **Пост 1 (devlog).** «Amoy USDC EIP-712 domain = "USDC", mainnet = "USD Coin": почему ваш x402 на Amoy молча падает».
- **Статус (2026-12-09).**
  - [x] `examples/seller`, `examples/agent` на SDK. Агент подписывает только EIP-3009 (Permit2 и другие методы отклоняются) и только когда `extra.name/version` совпадают с закреплённым доменом. Окно подписи (`maxTimeoutSeconds`) не больше 300 с. CLI платит в одной сети, по умолчанию Amoy.
  - [x] Локальная цепь в CI: вместо anvil используется go-ethereum simulated backend с EIP-3009-моком `"USDC"/"2"` и mock facilitator на SDK (ADR-0003). e2e переводит 0.01 USDC, сверяет балансы, `authorizationState` и события, проверяет отказ на replay и на изменённый платёж. Все onchain-отказы мока (срок, домен, chain id, подписант, high-s, `v`, повтор, EIP-1271) покрыты прямыми вызовами контракта.
  - [x] `cmd/finality-probe` (CSV, проверка `eth_chainId`).
  - [ ] Nightly на форке Amoy: отложено (ADR-0003).
  - [~] Upstream: v2-запись `eip155:80002` уже есть в `main` фонда (после v2.33.0). Тест на onchain-сверку `name()/version()` подготовлен локально (ветка `test/evm-default-assets-eip712-onchain`, без changie-фрагмента, см. DoD). **Draft PR ещё не открыт, поэтому DoD И1 не закрыт.** PR открывает человек после ручного прогона.
  - [ ] Демо на Amoy с tx hash в README.

### R1. Rust: верификатор batch-settlement, минимальная версия (11 дек – 4 янв, 3–5 ч/нед)
- **Цель.** Ядро paychannels, готовое к отклику.
- **Состав:**
  - отдельный репозиторий, crate в стиле x402-rs (`x402-types`);
  - alloy `sol!` типы voucher строго по `scheme_batch_settlement_evm.md`;
  - EIP-712 hashing и recover;
  - high-water mark по каналу, проверки ceiling, монотонности и replay;
  - тест-векторы, подписанные официальным Go `batch-settlement/client`;
  - proptest на монотонность.
- **DoD.** Все Go-векторы проходят. Proptest на 10k случаев зелёный. Есть README.
- **Позже, после 5 янв:** cargo-fuzz на декодер, criterion с per-core цифрой, описанием CPU и командой запуска, без прямого сравнения с 533k у Polygon.
- **Демо.** `cargo test` и таблица векторов.
- **Статус: готово** — [x402-batch-settlement-rs v0.0.1](https://github.com/NikitaMakovey/x402-batch-settlement-rs/releases/tag/v0.0.1): 65 payload-векторов + 4 сессии от Go SDK v2.33.0 (сессии сверены с Go resource server), 11 задокументированных расхождений, proptest 10k зелёный, CI зелёный.
- **Риски.** Rust ещё изучается, API alloy 2.x нужно сверять с docs.rs. Если R1 сорвётся, R2 не начинаем. Готовый R1 отправляем рекрутеру как follow-up.

### И2. Gateway core (21 дек – 6 янв, половина нагрузки в праздники)
- **Цель.** Egress-прокси с корректным учётом денег.
- **Состав:**
  - API key агента;
  - egress guard (HTTPS, anti-SSRF, без редиректов);
  - нормализация и allowlist requirements;
  - `payment_intents` и state machine;
  - `idempotency_keys` (422 на другой hash, `expired` после `validBefore`);
  - свой `exact`-клиент: nonce и окно наши, nonce записывается до подписи;
  - `signer.SignIntent` с keystore;
  - ledger hold/post/void, триггер баланса по asset;
  - поллер `authorizationState@finalized` для post и void;
  - recovery-джоб для intent, где hold есть, а подписи нет: подписать тем же nonce или void;
  - `docs/threat-model.md` пополняется угрозами, которые закрыла итерация.
- **DoD:**
  - property-тест: повтор с тем же ключом не создаёт новый nonce и не делает второй hold;
  - несбалансированная вставка отвергается;
  - тест на `maxTimeoutSeconds` выше потолка;
  - тест на чужой домен или asset;
  - SSRF-тест на `169.254.169.254` и localhost;
  - тест «упал после hold»;
  - ADR-0004 (ledger hold/post/void, идемпотентность).
- **Демо.** `curl` через прокси и SQL-выборка проводок.
- **Риски.** Застрять в абстракциях ledger. Образцы: pgledger и TigerBeetle pending/post/void.
- **Статус (2026-12-09).**
  - [x] API key агента (`Authorization: Bearer` или `X-Agent-Key`, SHA-256, сравнение за постоянное время), отключённый агент → 403. Admin API в И3, на отдельном listener.
  - [x] Egress guard (`internal/egress`): только HTTPS и только порт 443 (`EGRESS_PORTS`); IP проверяется в `net.Dialer.Control` после резолва (DNS rebinding закрыт); блок loopback/private/link-local/metadata/IPv4-mapped, IPv6 вне `2000::/3` и собственных адресов хоста; редиректы не выполняются; таймауты и лимит тела; ошибки агенту без адресов и деталей DNS/TLS; запрос с API-ключом gateway внутри отклоняется. Вместо CONNECT-прокси сделан JSON API `POST /v1/fetch`: через TLS-туннель gateway не увидел бы 402 (README, ADR-0004).
  - [x] Нормализация и allowlist requirements (`internal/requirements`): только `exact`, EIP-3009, закреплённый домен, `maxTimeoutSeconds` ≤ потолка. Логика `PinnedDomainPolicy`/`MaxTimeoutPolicy` перенесена сюда из `examples/agent`.
  - [x] `payment_intents`, state machine, `idempotency_keys` (422 на другой hash, 409 в процессе; после `validBefore` — `410 authorization_expired`, если подписи не было, и `409 payment_pending` до решения поллера, если была).
  - [x] Свой `exact`-клиент: intent + hold + nonce/окно + принятый requirement в одной транзакции, потом подпись (I3); payload x402 v2 собирается из БД через типы SDK.
  - [x] `signer.SignIntent` с ключом из файла или keystore (интерфейс `Key` под KMS). Typed data строится из БД и закреплённого домена (I10); подпись совпадает с подписью SDK байт в байт.
  - [x] Ledger hold/post/void, триггер баланса по asset (часть A). БД сама связывает hold/post/void с intent (суммы, счета, состояние на COMMIT), подпись разрешает только для `authorized` с hold, не даёт дописывать проводки в закрытую транзакцию; все денежные транзакции идут в READ COMMITTED (`store.InTx`).
  - [x] Поллер `authorizationState@finalized` (`internal/finality`): `eth_call` по хэшу финализированного блока (EIP-1898); post с `external_ref = eip3009:{chainId}:{from}:{nonce}` (I5), void при `finalized.ts ≥ validBefore` (I6); батчи по кругу, старые intent не блокируют новые. Simulated backend отдаёт тег `finalized` (каждый 32-й блок), поэтому тесты идут по настоящему тегу; `LatestMinus` оставлен для dev-цепей без тега.
  - [x] Recovery-джоб: неподписанный hold старше `RECOVERY_AFTER` → void (выбрано void, а не подпись: ADR-0004); он же удаляет просроченные idempotency-ключи.
  - [x] `docs/threat-model.md` пополнен.
  - DoD:
    - [x] property-тест: повтор с тем же ключом не создаёт новый nonce и второй hold (`TestGatewayRetriesProperty` на `rapid`: серии параллельных повторов, падение после hold/подписи/отправки, протухший lock; плюс `TestGatewayConcurrentRetriesPayOnce`: 2/8/16 параллельных повторов);
    - [x] несбалансированная вставка отвергается (часть A);
    - [x] `maxTimeoutSeconds` выше потолка (`TestGatewayRefusesMaxTimeoutAboveCap`);
    - [x] чужой домен или asset (`TestGatewayRefusesForeignDomainOrAsset`);
    - [x] SSRF на `169.254.169.254` и localhost (`TestGatewayEgressGuard`, `internal/egress`);
    - [x] «упал после hold» (`TestGatewayCrashAfterHoldResumes`, `TestGatewayCrashAfterHoldRecoveryVoids`); остальные строки таблицы падений ADR-0004 тоже покрыты (`TestGatewayCrashAfterSignResendsSameSignature`, `TestGatewayCrashAfterSendSettlesOnce`, `TestGatewayPaymentNotDeliveredResends`, `TestGatewayRetryAfterWindowWaitsForFinality`);
    - [x] ADR-0004.
  - Ещё не сделано:
    - пополнение кошелька в ledger пока ручное (`spendgate fund`), его заменит индексатор И4 (сделано в И4);
    - квота или rate limit на `/v1/fetch` per agent — бюджеты сделаны в И3, rate limit запросов ещё нет;
    - `cancelAuthorization` и состояние `cancelling` откладывались до И3, но и в И3 не сделаны (см. «Ещё не сделано» И3);
    - демо на Amoy с реальной оплатой не прогонялось; проверены только `/healthz`, `eth_chainId` и отказы egress через публичный RPC.

### И3. Policy и мандаты (7–17 янв)
- **Цель.** Лимиты и одобрение человеком.
- **Состав:**
  - JSON-правила: на платёж, на день в UTC, на origin с закреплёнными `payTo`, allowlist URL, `max_window`, порог мандата;
  - версии политик;
  - admin API на отдельном порту, approve/reject через CLI;
  - мандат хранит `requirements_hash`, а при повторе после approve политику проверяем заново;
  - ADR-0005 (off-chain политика против session keys и ERC-7710).
- **DoD:**
  - race-тест: 100 горутин, 0 overspend;
  - табличные тесты правил;
  - сценарий «сверх порога → pending → approve → платёж проходит»;
  - тест «цена выросла после approve → новый мандат»;
  - тест «ключ агента на admin API → 403»;
  - тест «смена payTo не обходит лимит origin».
- **Демо.** GIF: агент упирается в лимит, человек одобряет.
- **Риски.** Соблазн написать DSL. Остаёмся на JSON.
- **Статус (2026-12-09).**
  - [x] JSON-правила (`internal/policy`): `per_payment_max`, `daily_max` (UTC-день), `max_window_s`, `mandate_threshold`, `allowed_assets`, `origins[]` с закреплёнными `pay_to`, своим `daily_max` и `url_prefixes`.
    - Строгий разбор: неизвестные поля, ключи в другом регистре (`DAILY_MAX`) и повторённые ключи — ошибка.
    - Контрагент — origin запрошенного URL в каноническом виде (нижний регистр, без точки в конце, punycode, порт без ведущих нулей). `payTo` должен быть закреплён за origin (дефект 4). `resource.url` из 402 должен совпадать с запрошенным URL. `url_prefixes` сравниваются по границам сегментов, пути с `.`/`..` (в том числе через `\` и `;`) запрещены.
    - Чистая `Evaluate` → allow / deny с причиной / needs_mandate.
    - Нет политики — платёж запрещён (`no_policy`).
  - [x] Версии политик (`policies`): только добавление, одна активная.
  - [x] Миграция `00005`: `policies`, `budgets`, `counterparty_usage`, `mandates`, `admin_keys`; у `payment_intents` появились `period_start` и `policy_version`.
    - Бюджеты — проекция ledger: триггер на `ledger_transactions` в той же транзакции делает hold → held, post → held в spent, void → снятие held.
    - `CHECK (spent + held <= limit)`; spent и held пишет только триггер.
    - Триггер проверяет каждый hold по активной политике: версия политики, закреплённый `payTo`, `per_payment_max`, оба `daily_max`, порог без использованного мандата. Hold для intent не в `authorized` (в том числе в ожидании мандата) отвергается, день бюджета после hold заморожен.
    - `budgets.Reconcile` сверяет проекцию с ledger; запуск — `spendgate budgets-reconcile` (код выхода 1 при расхождении, для cron).
  - [x] `payments.Reserve`:
    - блокирует строку агента (`FOR SHARE`, конфликтует с `policy.Put`), строку бюджета, затем строку контрагента (`FOR UPDATE`), потом читает активную политику и оценивает правила: политика, записанная во время резервирования, применяется к нему;
    - deny → `403 policy_denied {reason}`;
    - выше порога → `409 approval_required {mandate_id}` без hold;
    - post и void двигают бюджет в той же транзакции.
  - [x] Повтор после approve тем же `Idempotency-Key`:
    - requirements продавца нормализуются заново и хэшируются; хэш должен совпасть с одобренным;
    - сумма ≤ `max_amount`, мандат не истёк, политика без порога всё ещё разрешает;
    - иначе мандат `superseded` и нужен новый.
    - Мандат покрывает и сам запрос: метод и хэш запроса входят в `requirements_hash`; оператор видит метод, хэш и первые 256 байт тела.
    - Мандаты истекают: `MANDATE_TTL`, recovery-джоб и ленивая проверка при повторе. Жизненный цикл охраняют триггеры БД.
  - [x] Admin API на отдельном listener (`ADMIN_ADDR`, по умолчанию `127.0.0.1:8081`; общий порт с `HTTP_ADDR`, в том числе через wildcard-адрес, запрещён). Ключи `sga_…` хранятся хэшами в `admin_keys`; ключ агента → 403 (I9), и в `Authorization`, и в `X-Agent-Key`. На listener агента admin-маршрутов нет.
    - Эндпоинты: агент, ротация ключа, политика и история версий, бюджет, мандаты list/get/approve/reject.
    - CLI `cmd/spendctl`; ключи создаёт, показывает и отзывает `spendgate admin-key-create|admin-key-list|admin-key-revoke` (имя отозванного ключа можно выдать новому).
  - [x] `GET /v1/budget` не показывает агенту порог мандата.
  - [x] `GET /v1/budget` для агента.
  - [x] ADR-0005 (off-chain политика против session keys, ERC-7710 и OMS); threat model, README и CHANGELOG пополнены.
  - DoD:
    - [x] race-тест: 100 горутин, 0 overspend. `internal/payments` `TestConcurrentReservationsNeverOverspend`: две волны по 100 на пуле из 104 соединений (все 100 транзакций одновременно ждут строку бюджета), параллельно post и void, наблюдатель проверяет `spent + held ≤ limit`, отказы первой волны проверяются на обоснованность, потом проекция сверяется с ledger. `TestReserveWaitsForConcurrentPolicyPut`: резервирование во время открытого `policy.Put` ждёт и применяет новую версию. В e2e `TestGatewayConcurrentFetchesRespectDailyLimit`: 100 параллельных `/v1/fetch`, оплачено ровно 5;
    - [x] табличные тесты правил (`internal/policy` `TestEvaluate`, `TestParseRejects`, `TestResourceMatches`);
    - [x] «сверх порога → pending → approve → платёж проходит» (`TestGatewayMandateApproveThenPays`, на simulated chain до settled);
    - [x] «цена выросла после approve → отказ, новый мандат» (`TestGatewayPriceIncreaseAfterApprove`, `internal/payments` `TestMandatePriceChangedAfterApproval`);
    - [x] «ключ агента на admin API → 403» (`TestGatewayAgentKeyOnAdminAPI`, `internal/admin` `TestAgentKeyIsForbidden`); отзыв и ротация admin-ключа (`TestAdminKeyRevokeAndRotate`, `cmd/gateway` `TestAdminKeyCommands`);
    - [x] «смена payTo не обходит лимит origin» (`TestGatewayPayToRotationDoesNotBypassOriginLimit`, `internal/payments` `TestPayToRotationDoesNotBypassOriginLimit`);
    - [x] void снимает бюджет, post переводит held в spent, проекция равна ledger (`TestBudgetFollowsHoldPostVoid`, `TestReconcileDetectsDrift`, e2e `TestGatewayPaysAndSettles`, `TestGatewayUnsettledAuthorizationVoided`).
  - Ещё не сделано:
    - демо-GIF;
    - rate limit запросов на `/v1/fetch` per agent: бюджеты ограничивают деньги, но не число запросов;
    - `cancelAuthorization` и состояние `cancelling` по-прежнему отложены;
    - бюджеты только по UTC-дням и в атомарных единицах одного asset; скользящие окна и пересчёт между asset — позже;
    - уведомления оператору о новых мандатах (сейчас только `spendctl mandates list`);
    - в день обновления до И3 расходы, сделанные до обновления (intent без `period_start`), не входят в бюджет этого UTC-дня;
    - отдельного дневного порога одобрения на origin нет: дробление покупки на платежи ниже порога ограничивают только `daily_max` (порог агенту не показывается).

### И5. MCP, тонкий слой (18–20 янв)
- **Состав.** Инструменты `pay` (fetch через gateway), `get_budget`, `request_mandate` (одобрить не умеет), транспорт stdio. Версия go-sdk закреплена.
- **DoD.** Тест через `InMemoryTransport`. Ручной прогон в Claude Code: агент упирается в лимит и запрашивает мандат.
- **Риски.** Расползание объёма. Streamable HTTP переносим в стретч.
- **Статус (2026-12-09).**
  - [x] `cmd/spendgate-mcp`: stdio, `github.com/modelcontextprotocol/go-sdk` закреплён на v1.9.1. Это клиент agent API с одним ключом агента (`SPENDGATE_AGENT_KEY_FILE` с режимом 0600 или `SPENDGATE_AGENT_KEY`). Admin-ключа нет, логика денег вся в gateway. Код в `internal/mcpserver`.
  - [x] Инструменты с типизированными схемами входа и выхода (лишние аргументы отвергаются).
    - `pay` → `POST /v1/fetch`. Возвращает статус, выбранные заголовки, тело (только текст, обрезается) и платёж: сумму и состояние intent из нового `GET /v1/intents/{id}`. Ошибки — структурированный `error` с `isError`: `policy_denied` + `reason`, `approval_required` + `mandate_id` и указание ждать человека, `payment_pending` и т. д.
    - `get_budget` → `GET /v1/budget`.
    - `request_mandate` → новый `GET /v1/mandates/{id}`, только чтение и только свои мандаты. Одобрить, отклонить или создать мандат не умеет (решение раздела 2, дефект 9): мандат создаёт `pay` сверх порога, решает человек через admin API.
    - В описаниях сказано, что тратятся деньги и что может понадобиться одобрение человека.
  - [x] Идемпотентность `pay`. Без `idempotency_key` ключ выводится из запроса: `mcp-` + SHA-256 от метода, URL, заголовков и тела.
    - Повтор того же вызова — replay, второго платежа нет (24 ч, TTL ключа).
    - После одобрения тот же вызов завершает платёж.
    - Цена решения: намеренная повторная покупка требует нового явного ключа. Описано в README и в описании инструмента.
    - URL перед хешированием нормализуется (регистр хоста, порт по умолчанию, пустой `?`, фрагмент), и gateway получает тот же URL.
    - Gateway хранит и неоплаченные ответы (бесплатная страница, 503 продавца): replay такого ответа говорит, что новый ключ запросит заново.
    - `payment_sent` — `yes`/`no`/`maybe` по живому состоянию intent. Инструкции никогда не отправляют возможно оплаченный запрос на новый ключ: `intent_resolved` для settled — «уже оплачено, не платить снова», `internal_error` и ошибки с intent — «повторить с тем же ключом».
  - [x] Контент продавца недоверенный: из всех строк результата удаляются управляющие символы (ANSI), Cf (bidi, zero-width) и tag-символы; `details` ограничены по числу и длине; описания и схема `body` запрещают следовать инструкциям из него.
  - [x] Ключ API не попадает ни в результат, ни в ошибку инструмента:
    - вычищается из всего вывода вместе со всем, что похоже на ключ gateway, даже если gateway или продавец его вернули;
    - `pay` с ключом отвергается локально;
    - тип `APIKey` печатается как `[redacted]`; ключ не формата агента (`sga_`, не тот файл) отвергается при старте, а сбой редактирования — ошибка инструмента, не пустой результат;
    - редиректы gateway не выполняются;
    - plain http разрешён только для loopback.
  - [x] Тесты:
    - через `mcp.NewInMemoryTransports` против `httptest`-gateway (`internal/mcpserver`), включая «ключ нигде не виден» и «ни один инструмент не одобряет мандат»;
    - e2e `TestMCPPayThroughGateway` на настоящем gateway (Postgres, simulated chain, seller): оплата, повтор без платежа, `get_budget` от held к spent, `approval_required`, неудачная попытка самоодобрения, одобрение человеком, оплата;
    - `TestGatewayAgentReadEndpoints`: чужой мандат или intent → 404, маршрутов решения у агента нет.
  - [x] README «Use with Claude Code» (`claude mcp add`, `.mcp.json`), CHANGELOG, строки threat model.
  - Ещё не сделано:
    - ручной прогон в Claude Code (агент упирается в порог и ждёт мандат) и GIF;
    - Streamable HTTP (стретч);
    - ключ в файле читаем любым процессом того же пользователя, в том числе shell-инструментом агента. Защита — deny-правила, loopback-listener, лимиты политики и ротация ключа (остаточный риск в threat model).

### И4. Индексатор и сверка (21–31 янв)
- **Цель.** Независимая проверка ledger по цепочке.
- **Состав:**
  - индексатор `AuthorizationUsed`, `AuthorizationCanceled`, `Transfer`;
  - курсор только растёт и сверяет hash сохранённого finalized-блока;
  - кворум из двух RPC (желательно);
  - staging нефинализированных блоков с проверкой `parent_hash`;
  - сверщик с `wallet_balance_drift` (`balanceOf@finalized`);
  - отчёт в JSON и CLI;
  - ADR-0006 (финальность по тегу `finalized`).
- **DoD:**
  - тест на anvil с `anvil_reorg`: откатывается только нефинализированный staging, ledger не меняется. Тег `finalized` в anvil задаётся через `--slots-in-an-epoch` (проверить в текущей версии anvil);
  - остановка финализации тестируется через фейковый `HeadSource`;
  - по тесту на каждый тип расхождения, включая специально внесённое.
- **Демо (не блокирует).** Отчёт за сутки на Amoy.
- **Пост 2.** Финальность и остановки milestones на Polygon PoS, на данных сборщика из И1.
- **Статус (2026-12-09).**
  - [x] Индексатор (`internal/indexer`) событий `AuthorizationUsed`, `AuthorizationCanceled`, `Transfer` токенов из allowlist, где кошелёк агента — authorizer, отправитель или получатель.
    - Только до `finalized`, диапазонами по `INDEXER_MAX_RANGE` блоков.
    - Одна транзакция на диапазон: события, их блоки, депозиты, `tx_hash` intent и курсор (compare-and-set).
    - Хэш блока каждого лога сверяется с заголовком той же высоты; лог должен соответствовать запросу (токен, диапазон блоков, топики кошельков), а последний блок диапазона должен быть известен бэкенду логов по hash.
    - Если провайдер отказывает в `eth_getLogs`, диапазон делится пополам; за тик не больше 20 диапазонов, тик ограничен по времени; `Halted`/`Status`/`Finalized` не ждут тик.
  - [x] I8:
    - курсор только растёт, hash на высоте не меняется (триггер `indexer_cursor_monotonic`; строки курсора, финализированные блоки и события не меняются и не удаляются);
    - на каждом тике сначала finalized ниже курсора → ошибка тика без остановки (отстающий бэкенд), затем hash сохранённого блока курсора сверяется с нодой (расхождение перепроверяется у того же источника); при расхождении индексатор останавливается насовсем до рестарта;
    - поллер финальности в `serve` берёт голову у индексатора (проверенный блок курсора, `Indexer.Finalized`) и закрыт `Poller.Halted`: post и void только на проверенных блоках, не раньше первой проверки после рестарта и не во время остановки;
    - курсор должен указывать на финализированный блок (триггер `indexer_cursor_finalized`);
    - если finalized не растёт `INDEXER_STALL_AFTER` (60 с), в лог идёт `ALERT` и выставляется `Stalled`; если столько же стоит курсор ниже головы — `ALERT indexer behind` и `Behind`; часы внедряются.
  - [x] Кворум из двух RPC (`RPC_URL_QUORUM`): берётся меньший из двух finalized, hash на этой высоте, hash курсора и hash каждого сохраняемого блока должны совпасть, иначе остановка.
  - [x] Staging нефинализированных блоков (`INDEXER_STAGING`): проверка `parent_hash`, обход сверху вниз до первого известного блока (один заголовок на новый блок), при реорге удаляются staged-блоки выше точки форка вместе с событиями (каскадом); блоки выше `latest` отстающей ноды не удаляются. В ledger staging не попадает.
  - [x] Пополнение кошелька теперь записывает индексатор: финализированный `Transfer` на кошелёк агента не от агента → `ledger.Fund` с `external_ref = chain:{chainId}:0x{tx}:{logIndex}`. `spendgate fund` остаётся для средств до стартового блока.
  - [x] Сверщик (`internal/recon`) по диапазону блоков или окну времени, на одном снимке БД и состоянии токена на hash блока курсора. Расхождения:
    - `onchain_no_intent` (переводы с нулевой суммой не считаются; в батче учитывается только перевод, парный `AuthorizationUsed`);
    - `posted_not_onchain` (по времени блока курсора, а не по `updated_at`; авторизация, истёкшая до стартового блока и неиспользованная, тоже сообщается);
    - `stuck_submitted`;
    - `amount_mismatch`;
    - `unrecorded_inflow`;
    - `wallet_balance_drift`: `balanceOf@cursor ≠ wallet + held − in_transit + posted_ahead`, где два последних слагаемых убирают только разницу во времени. Точное определение в ADR-0006.
  - [x] Отчёт в JSON и CLI: `spendgate recon run [-from] [-to]` (код выхода 1 при расхождениях или устаревшем курсоре, `RECON_MAX_CURSOR_LAG`), `spendgate recon resolve -id`, `spendgate indexer run [-once]`. Каждый прогон записывается (`running` → `clean`/`discrepancies`/`stale`/`failed`) и после завершения не меняется; транзакция снимка закрывается до вызовов RPC. В `serve` индексатор работает фоном (`INDEXER_ENABLED`, по умолчанию включён).
  - [x] ADR-0006 (финальность по тегу `finalized`); README, threat model, CHANGELOG.
  - DoD:
    - [x] откат нефинализированного staging, ledger не меняется (`TestIndexerStagingReorg`). Вместо `anvil_reorg` — `Fork(parentHash)` simulated backend go-ethereum v1.17.2 (тесты по ADR-0003 идут без anvil);
    - [x] остановка финализации через фейковый `HeadSource` и фейковые часы (`TestIndexerDetectsFinalityStall`); расхождение hash → остановка (`TestIndexerHaltsOnFinalizedHashMismatch`), кворум (`TestIndexerQuorum`, `TestIndexerQuorumChecksCursor`), монотонность курсора в БД (`TestCursorMonotonicInDatabase`);
    - [x] по тесту на каждый тип расхождения, со специально внесённым расхождением (`test/e2e` `TestReconcileOnchainNoIntent`, `TestReconcilePostedNotOnchain`, `TestReconcileStuckSubmitted`, `TestReconcileAmountMismatch`, `TestReconcileWalletBalanceDrift`, `TestReconcileUnrecordedInflow`); реальные платежи через gateway сверяются чисто на каждом этапе (`TestReconcileGatewayPaymentsClean`).
  - Ещё не сделано:
    - демо: отчёт за сутки на Amoy;
    - пост 2: черновик-план в `docs/blog/finality-draft.md`, данные `cmd/finality-probe` ещё не собраны;
    - Prometheus-метрики (отставание finalized, расхождения) — в И7, сейчас лог `ALERT` и `Status()`;
    - логи читаются только с основного RPC: кворум защищает finalized-голову, курсор и сохраняемые блоки, но не полноту логов;
    - при смене токенов или добавлении агента с историей блоки ниже курсора не переиндексируются;
    - баланс проверяется одним `eth_call` на кошелёк, без Multicall3;
    - `cancelAuthorization` и состояние `cancelling` по-прежнему не реализованы; сверщик уже отличает `AuthorizationCanceled` от `AuthorizationUsed`.

### R2. Rust hub, урезанный (февраль, недели 1–2)
- **Предусловия.** R1 готов, ADR-0007 «учёт каналов» написан.
- **Состав:**
  - axum-hub как seller и facilitator `batch-settlement`;
  - high-water mark в Postgres, атомарный claim с блокировкой канала;
  - claim через официальный контракт на anvil, а на Amoy только если по CREATE2-адресу уже есть код;
  - gateway выбирает `batch-settlement`, если он есть в `accepts[]`;
  - таблица `channels` и проводки deposit/claim/refund.
- **DoD:**
  - 1000 vouchers через gateway дают 1 claim tx, ledger сходится, `claimed ≤ signed_ceiling`;
  - proptest на рестарт hub между приёмом voucher и claim.
- **В стретч:** settle, refund, работа на Amoy, upstream crate в x402-rs.
- **Риски.** Live facilitator на Amoy объявляет только `exact`, поэтому e2e идёт только с нашим hub.
- **Статус (2026-12-09), Go-часть.**
  - [x] Gateway выбирает `batch-settlement` из `accepts[]` через официальный SDK-клиент, если это разрешают `BATCH_SETTLEMENT_ENABLED` и `batch_settlement` в политике агента (`prefer`: batch-варианты идут первыми). Путь `exact` не изменился.
  - [x] Подписант канала: сначала резервирование (депозит или потолок voucher), потом подпись (I3). Весь payload сверяется со строками БД (I10), хранится только добавлением (`intent_payloads`) и при повторе отправляется заново. Одна корректирующая 402 обрабатывается. Lease на канал, при занятом канале `409 channel_busy`.
  - [x] Миграция `00007`: `channels`, `channel_deposits`, `channel_vouchers`, `intent_payloads`, `channel_events`, проводки deposit/deposit_void/channel_hold/claim/release/refund. Триггеры на монотонность, на подпись только в пределах потолка и для `authorized`, на согласованность канала и ledger при COMMIT, на проекцию бюджета и `escrow_max`.
  - [x] Hold на прирост потолка voucher, а не на заявленный продавцом charge. Claim проводится escrow→expense только по финализированному `Claimed`, refund и withdraw возвращают escrow в кошелёк.
  - [x] Отдельный лимит `escrow_max`, отдельно от `daily_max`. Также `max_withdraw_delay_s` и `max_channels_per_origin`.
  - [x] Indexer: 6 событий контракта по каналам агентов, в той же транзакции диапазона. Поллер аннулирует просроченные неиспользованные депозиты, recovery — batch-intent без подписанного voucher.
  - [x] Recon: `channel_overclaim`, `channel_balance_drift`, `channel_unknown_deposit`; депозитные авторизации сверяются; `budgets-reconcile` учитывает каналы.
  - [x] Проверка кода контракта и collector при старте (`BATCH_SETTLEMENT_VERIFY_CODE`). Admin `GET /admin/v1/agents/{id}/channels`, `spendctl channels`.
  - [x] Тесты:
    - официальный контракт (артефакты solc 0.8.28 в `test/contracts/batch-settlement`) на simulated backend с SDK seller, facilitator и channel manager;
    - e2e `TestBatchSettlementChannelThroughGateway`: deposit, vouchers, claim и settle, recon чистый, overclaim ловится;
    - `TestBatchSettlementChoiceFollowsPolicy`;
    - `rapid`-модель инвариантов учёта каналов (`TestChannelAccountingModel`);
    - race-тест каналов и `exact` против одного дневного лимита;
    - триггеры (`TestChannelGuards`), таблицы requirements и policy.
  - [x] Rust hub (`x402-batch-settlement-hub` в x402-batch-settlement-rs): seller и facilitator, high-water mark в Postgres, claim одной транзакцией, restart-safe.
  - [x] Сквозной e2e `make e2e-batch` (`deploy/e2e-batch`, `test/e2ebatch`): anvil с официальным контрактом по каноническим адресам, Postgres, hub в docker, gateway в процессе теста.
    - DoD `TestBatch1000VouchersOneClaim`: 1000 платных запросов, рестарт hub после 500-го, ровно 1 claim tx. Expense gateway = claimed hub = дельта `totalClaimed` onchain = 10 USDC; `claimed ≤ signed_ceiling`; ledger сходится с цепочкой; recon чистый.
    - `TestBatchCorrective402`: корректирующая 402 `cumulative_amount_mismatch` на настоящем продавце.
    - `TestHubAsFacilitatorForGoServer`: hub как facilitator для Go SDK resource server, claim и settle идут через `/settle`.
  - [x] Исправления по ревью R2 (деньги, протокол, инженерия), с регрессионными тестами:
    - gateway: корректирующая 402 не может оплатить intent дважды (`ErrOvercharge` в `ReserveVoucher` и проверка Σ `channel_hold` на intent в триггере; ответ `502 intent_resolved`); `VoidIntent` не аннулирует intent с уже отправленным payload; депозит без `deposit_amount` = `max(минимум, 5 × amount)`, `extra.minDeposit` продавца его не раздувает; поллер всегда аннулирует просроченные депозиты; проверка кода контракта сравнивает весь runtime с immutables для нашей сети, нечитаемый код даёт `ALERT`; новые CHECK в `00007` добавляются `NOT VALID`;
    - hub: один канал (вывод финализирован) больше не блокирует пакет claim — строки симулируются по одной и пропускаются; во время timed withdrawal hub принимает vouchers только до `max(balance − amount, totalClaimed)` и докламывает канал на каждом проходе watcher; mined-транзакции доводятся до `finalized`, после reorg отправляются заново; `/verify` и `/settle` только с `HUB_FACILITATOR_TOKEN`; `settle` без суммы не шлёт транзакцию (`…_nothing_to_settle`); повтор deposit после `settlement_pending` возвращает сохранённую транзакцию; паника на `withdrawDelay ≥ 2^40` устранена; `HUB_MIN_DEPOSIT < HUB_PRICE` и `HUB_SETTLE_AFTER_CLAIM=true` отклоняются при старте; проверка кода с immutables; `x402-hub healthcheck`, образы по digest, повтор подключения к Postgres.
  - Ещё не сделано:
    - MCP-представление каналов;
    - автоматический withdraw (initiate/finalize) и refund по запросу;
    - `channel_overcharge` (заявленный charge выше потолка) пока не проверяется recon;
    - CI-джоба `e2e-batch` зависит от тега `v0.0.2` в x402-batch-settlement-rs;
    - hub: reverted-транзакция после reorg не отслеживается; запросы, обслуженные под депозит, который ушёл в reorg, оплачиваются только если повторно отправленный депозит снова смайнится (окно ERC-3009 ещё действует); проверка reorg есть только на FakeChain, не на anvil.

### И7. Наблюдаемость, нагрузка, threat model (февраль, неделя 3)
- **Состав:**
  - OTel (otelhttp, otelpgx);
  - Prometheus-метрики: intents по состоянию, отказы политики, отставание finalized, расхождения;
  - Grafana в `deploy/`;
  - k6 нагружает **gateway**, за ним mock-продавец и mock-facilitator, в двух сценариях: много агентов (масштабирование) и один агент (цена `FOR UPDATE`);
  - отдельная цифра пропускной способности ledger (проводок в секунду);
  - финальная вычитка threat model: replay, double-spend, компрометация ключа агента или gateway, злонамеренный продавец (окно, домен, payTo), SSRF, остановка финальности, off-chain против onchain, `withdrawDelay` у каналов.
- **DoD.** Обе цифры в README с описанием железа, командой воспроизведения и пометкой «mock facilitator». Каждая угроза ссылается на тест или ADR.
- **Статус (2026-12-09).**
  - [x] OTel-трассировка (`internal/telemetry`). По умолчанию выключена, включается стандартными `OTEL_*` (OTLP по http/protobuf или grpc).
    - otelhttp стоит на agent- и admin-слушателях и на egress-клиенте, otelpgx — на пуле.
    - Спаны: reserve, budgets.lock, policy.evaluate, ledger.hold, sign, send, record_submission, lease канала (дочерний спан запроса), корневые спаны тиков indexer, finality и recovery и recon.run.
    - Перед экспортом каждый спан проходит редактор. `url.full` сводится к scheme, host и path, `url.query` и `url.fragment` заменяются на `REDACTED`. В остальных атрибутах, событиях, статусе и имени спана у каждого URL убираются userinfo и всё от первого `?` или `#` до конца URL, какие бы символы ни были в query (кавычки и угловые скобки тоже). Заголовки не пишутся.
    - Продавцам контекст трассировки не уходит. `traceparent` агента даёт только link, присоединиться к трассе нельзя.
    - Тесты: `TestEgressSpanRedactedAndNotPropagated`, `TestEgressSpanRedactsHostileQueries`, `TestRedactText`, `TestHandlerSpansAndMetrics`, e2e `TestGatewayObservability` (имена, статусы, атрибуты, события и links; ключ и его хеш, сырая подпись).
  - [x] Prometheus `/metrics` на admin-слушателе или, если задан `METRICS_ADDR`, на отдельном слушателе только с метриками. На agent-слушателе 404. Проводка слушателей `serve` — одна функция с тестом `TestListenersServeMetricsOnAdminOnly`. Метрики:
    - intents по состоянию, отказы политики по причине, платежи по схеме, проводки ledger по виду;
    - отставание finalized-головы (возраст и время без продвижения), отставание курсора, флаги halted, stalled и behind;
    - расхождения recon по виду, held, escrow и claimed каналов;
    - состояние batch-settlement после проверки кода контракта и отказы corrective 402: у каждой строки `ALERT` теперь есть метрика;
    - гистограммы HTTP-латентности; неизвестные net/http коды статуса идут как `code="other"`.

    Все метки из закрытых наборов в коде: ни агента, ни origin, ни адреса. Метрики из БД обновляются одним фоновым запуском не чаще раза в 10 с. Scrape ждёт его не больше 2 с, иначе отдаёт прошлый результат.
  - [x] `deploy/observability`, `make obs-up`: OTel collector → Jaeger, Prometheus с правилами алертов, Grafana с источниками данных и дашбордом `spendgate`. Образы по digest. Правила покрывают каждый `ALERT`, а также недоступный gateway и indexer, который ни разу не прочитал finalized-голову. `make obs-check` проверяет их promtool и прогоняет unit-тесты правил. Проверено вживую: трассы с ~60 спанами на платный запрос видны в Jaeger, Prometheus снимает метрики, дашборд загружается.
  - [x] Нагрузка, без настоящей цепочки:
    - `internal/mockfacilitator`: SDK facilitator с signer в памяти, настоящая проверка EIP-712, отказ на replay;
    - `loadtest/loadenv`: gateway, demo-продавец и mock-facilitator в одном процессе; `-history N` даёт каждому кошельку N прошлых депозитов;
    - k6 `loadtest/k6/fetch.js`, замкнутый цикл, сценарии `many` (у каждого VU свой агент) и `one`;
    - `loadtest/ledgerbench` (проводки/с и платежи/с, `-prefill N`);
    - `make load`: прогрев без замера, перебор числа VU, CPU процесса gateway и контейнера Postgres, `xact_commit` на запрос; compose-проект называется по порту; на Linux k6 в сети хоста. `make bench-ledger`.

    Цифры в README (M1 Pro, dev-ноутбук, Postgres в VM Docker Desktop на tmpfs, mock facilitator, 0 ошибок во всех прогонах):
    - `many`: 194 / 272 / 331 / 387 req/s при 8 / 16 / 32 / 64 VU, p50 40 / 57 / 94 / 152 мс; CPU нигде не упирается в потолок;
    - `one`: потолок около 70–80 req/s на одного агента при любом числе VU (около 13 мс последовательной работы на платёж); при 32 VU p50 443 мс;
    - `one` с 100 000 прошлых депозитов у кошелька: 43 req/s;
    - ledger: 977 проводок/с (488 платежей/с) в цикле intent+hold+post на 16 свежих кошельках, 782/с при 20 000 записях истории; 1848/с для одиночного депозита; на одном кошельке от 363 до 52 проводок/с при росте истории от 0 до 300 000;
    - на платный запрос 6 транзакций Postgres, из них 4 пишущие.
  - [x] Финальная вычитка threat model.
    - Добавлен раздел «Final review (I7)»: класс угрозы → строки таблицы.
    - Новые строки: враждебные условия batch-settlement (`receiverAuthorizer`, `withdrawDelay`, `minDeposit`), компрометация ключа подписанта gateway, секреты в трассах и метриках, распространение трассировки, доступность `/metrics`, нагрузка scrape на БД, нагрузочный стенд.
    - Новые тесты: `TestCheckPayloadMatchesReservations` (каждое поле payload канала по очереди подменяется), `TestDepositStrategyIgnoresSellerMinDeposit` (хук депозита с огромным `minDeposit`) и `test/docs` `TestThreatModelReferencesExist`. Последний проверяет, что каждый тест есть в пакете, который назван в строке, а подтест — внутри названного теста; что каждая строка ссылается на тест или ADR; что непокрытые части есть в списке известных пробелов. Иначе CI падает.
  - Ещё не сделано:
    - hold считает баланс кошелька суммой всей его истории, поэтому долгоживущий кошелёк медленнее нового (см. цифры выше). Нужен текущий баланс на счёт под той же блокировкой; это меняет путь I2 и требует миграции, отложено;
    - batch-settlement и путь финальности, indexer и recon под нагрузкой не измерены;
    - Postgres работал в VM Docker Desktop на tmpfs, цифры на Linux, на голом железе и с настоящим fsync не сняты;
    - `/metrics` без аутентификации; защищён только тем, что слушатель по умолчанию на loopback (или отдельным `METRICS_ADDR`);
    - метрики из БД — `GROUP BY` по целым таблицам раз в 10 с, на больших таблицах нужны счётчики или сводная таблица.

### И8. Публикация (февраль, неделя 4)
- **Состав:**
  - в первых 10 строках README: одна фраза о проекте, 5 инвариантов со ссылками на тесты, 2 цифры, ссылки на upstream PR и issue;
  - видео на 2 минуты про денежные инварианты: 100 конкурентных запросов и 0 overspend, `kill -9` gateway без дублей проводок, сверщик ловит внесённое расхождение, 1000 vouchers и 1 claim;
  - тег `v0.1.0`;
  - всё публичное на английском.
- **DoD.** `make demo` в офлайн-режиме на anvil поднимается за ≤5 мин из свежего клона.

**Стретч:** свой facilitator (PG `PendingSettlementStore` через write-ahead raw tx, nonce manager, свой `FacilitatorEvmSigner`), upstream conformance suite `storetest.Run` для store-интерфейса, signer отдельным процессом, KMS, ERC-7710 и session keys, MCP streamable HTTP, aggkit PR.

---

## 6. Название репозитория

| Кандидат | Плюсы | Минусы |
|---|---|---|
| `x402-spend-gateway` | Находится по «x402», сразу понятно назначение, описательное использование как у x402-rs | Длинновато, нужен дисклеймер «not affiliated with x402 Foundation» |
| `x402-agent-gateway` | Есть «x402» и «agent» | Звучит как общий прокси, не про расходы и учёт |
| `spendgate` | Коротко и запоминается | Не ищется по x402, свободность не проверена |
| `paywarden` | Запоминается | Смысл неочевиден, нет x402 |
| `agentledger` | Подчёркивает ledger | Нет платёжного смысла, вероятно занято |

**Рекомендация: `x402-spend-gateway`** для Go-репозитория, бинарь называется `spendgate`.
- Модуль: `github.com/<user>/x402-spend-gateway`.
- Description: «Buyer-side spend gateway for x402 agents: policies, mandates, double-entry ledger, onchain reconciliation (Polygon)».
- Topics: `x402, polygon, agentic-payments, eip-3009, ledger, golang`.
- Rust-репозиторий создаётся в R1 с именем в стиле x402-rs, например `x402-batch-settlement-rs` (crate `x402-scheme-batch-settlement-evm`).
- Свободность имён на GitHub, crates.io и pkg.go.dev я не проверял. Перед созданием выполнить `gh search repos x402-spend-gateway` и `cargo search x402-batch`. Слов «Polygon» и «Coinbase» в имени нет.

---

## 7. Структура репозитория для И0

Принцип: в И0 создаём только то, что работает. Остальные каталоги появляются вместе с кодом и тестом.
```
x402-spend-gateway/
├── go.mod                    # module github.com/<user>/x402-spend-gateway; x402-foundation/x402/go/v2 (pinned)
├── go.sum
├── Makefile                  # up, down, test, lint
├── docker-compose.yml        # postgres:17
├── .env.example              # DATABASE_URL, AMOY_RPC=https://polygon-amoy-bor-rpc.publicnode.com,
│                             # USDC_AMOY=0x41E94Eb019C0762f9Bfcf9Fb1E58725BfB0e7582,
│                             # FACILITATOR_URL=https://x402-amoy.polygon.technology
├── .golangci.yml
├── .gitignore
├── LICENSE                   # Apache-2.0
├── README.md                 # одна фраза, статус итераций (только сделанное), дисклеймер
├── CONTRIBUTING.md           # conventional commits, signed commits, AI disclosure, draft-first PR
├── .github/workflows/go.yml  # lint + test
├── cmd/gateway/main.go       # /healthz
├── internal/config/          # env, per-network EIP-712 домен (Amoy "USDC"/"2", mainnet "USD Coin"/"2")
└── docs/
    ├── iterations.md         # раздел 5 + бюджет часов, отметки DoD
    ├── threat-model.md       # заготовка, пополняется каждой итерацией
    └── adr/
        ├── 0001-build-on-official-x402-go-sdk.md
        └── 0002-buyer-side-gateway-offchain-vs-onchain-enforcement.md
```
Позже: `internal/{gateway,policy,ledger,idempotency,signer,chain,finality}` в И2–И3 (`ledger` и `policy` планируются импортируемыми пакетами с godoc-примерами), `examples/{seller,agent}` и `test/e2e` в И1, `internal/{indexer,recon}` в И4, `cmd/spendgate-mcp` + `internal/mcpserver` в И5, `deploy/` в И7.

Чек-лист И0:
1. `git init -b main`, `git config commit.gpgsign true` с SSH-ключом.
2. `go mod init`, `go get github.com/x402-foundation/x402/go/v2@<проверенная версия>`.
3. Первый коммит `chore: bootstrap repository`.

---

## 8. Открытые вопросы и риски

| Риск или вопрос | Влияние | Митигирование |
|---|---|---|
| Дедлайн paychannels 2027-01-05, Rust ещё изучается | Высокое | Заявка до 15 дек на Go-опыте, R1 параллельно, follow-up после. Rust-роль — бонус |
| Есть ли открытая Go/Payments-вакансия Polygon | Высокое | Проверить в И0. Если её нет, держать фокус на ролях Payments у Polygon и похожих компаний |
| Custodial off-chain gateway идёт против onchain-модели OMS | Среднее | ADR-0002/0005, позиционирование как слой учёта и сверки, session keys в стретче |
| SDK выходит примерно раз в неделю, версии в источниках расходятся (2.13/2.28/2.33) | Среднее | Закрепить через `go list -m -versions`, обновляться осознанно |
| Нестабильность Amoy (RPC, faucet, facilitator) | Среднее | CI на чистом anvil, Amoy только в nightly и демо |
| ~~Задеплоен ли `x402BatchSettlement` на Amoy~~ | Снят | Проверено 2026-12-08: `eth_getCode` на Amoy возвращает код |
| Ревью upstream-PR не зависит от нас, есть AI-политика фонда | Низкое | Draft-first, AI disclosure, в CV ссылка на PR, а не «смержено» |
| Бюджет 15–20 ч/нед и праздники | Высокое | Итерации ×2, порог показа после И3+И5 |
| Не проверено | — | Npm-имя Agent CLI, детали OMS (первоисточник), живы ли `upto`/`batch-settlement` у Polygon facilitator (сейчас `/supported` показывает только `exact`), POL faucet, EIP-3009 на mainnet USDC (выведено, не проверено), флаг anvil `--slots-in-an-epoch`, версии alloy 2.x и x402-rs |
| aggkit PR из исходного плана | Низкое | Явно отложен. Если останется время, взять маленький good-first-issue после И3 |

---

## 9. Источники
- x402 Foundation: https://github.com/x402-foundation/x402. Локальный клон `0e6e8c5`: `go/client_hooks.go`, `go/mechanisms/evm/exact/client/scheme.go:264`, `go/mechanisms/evm/utils.go:177,333`, `go/mechanisms/evm/default_assets.go:128`, `go/mechanisms/evm/batch-settlement/constants.go:14`, `go/mcp/`, `specs/x402-specification-v2.md`, `specs/schemes/batch-settlement/scheme_batch_settlement_evm.md`
- https://github.com/coinbase/x402 (dev-fork)
- https://pkg.go.dev/github.com/x402-foundation/x402/go/v2
- https://github.com/x402-rs/x402-rs
- Polygon x402: https://docs.polygon.technology/payment-services/agentic-payments/x402/intro , …/guides/how-it-works , …/guides/using-polygon-facilitator
- Polygon Agent CLI: https://docs.polygon.technology/payment-services/agentic-payments/polygon-agent-cli
- OMS: https://docs.polygon.technology/oms/overview , https://stablecoininsider.org/polygon-agent-spend-controls/ (вторичный источник)
- Финальность: https://docs.polygon.technology/pos/concepts/finality/finality.md , https://docs.polygon.technology/pos/architecture/heimdall_v2/milestones , https://www.theblock.co/news/ecosystems/2025-09-10-polygon-hard-fork-address-finality-bug-transaction-delays-370249
- USDC Amoy: https://developers.circle.com/stablecoins/migrate-from-mumbai-to-amoy-testnet , https://amoy.polygonscan.com/address/0x41e94eb019c0762f9bfcf9fb1e58725bfb0e7582 , https://faucet.circle.com
- Коммерческий facilitator: https://www.coinbase.com/developer-platform/discover/launches/x402facilitator-polygon
- Pay channels Polygon: https://polygon.technology/blog/polygon-11-million-agent-payments-per-second
- Вакансия: https://ecosystemjobs.polygon.technology/companies/polygon-labs/jobs/49901866-senior-rust-engineer-agglayer
- Стек: https://github.com/ethereum/go-ethereum/releases , https://github.com/modelcontextprotocol/go-sdk , https://github.com/jackc/pgx , https://github.com/sqlc-dev/sqlc , https://github.com/pressly/goose , https://github.com/testcontainers/testcontainers-go , https://github.com/open-telemetry/opentelemetry-go , https://github.com/grafana/k6 , https://github.com/foundry-rs/foundry , https://github.com/alloy-rs/alloy
- Ledger и идемпотентность: https://docs.tigerbeetle.com , https://github.com/pgr0ss/pgledger , https://github.com/formancehq/ledger , https://brandur.org/idempotency-keys , https://stripe.com/blog/idempotency
- Живые проверки RPC и `/supported` от 2026-12-08 (результаты в разделе 2)

```
REPO_NAME: x402-spend-gateway
```