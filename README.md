# lending-parser

Сервис на Go, который для заданного списка кошельков на каждом новом блоке Ethereum mainnet
собирает позиции в lending-протоколах **Aave v3** и **Morpho Blue**, считает USD-стоимость
и health factor исключительно из on-chain источников и сохраняет снапшоты в PostgreSQL.

> Тестовое задание: backend-парсер lending-позиций с upgrade-friendly архитектурой
> (легко добавляются новые протоколы и EVM-сети).

---

## Содержание

1. [Что внутри](#что-внутри)
2. [Быстрый старт](#быстрый-старт)
3. [Архитектура](#архитектура)
4. [On-chain pricing — почему так](#on-chain-pricing--почему-так)
5. [HTTP API](#http-api)
6. [Конфигурация](#конфигурация)
7. [Как добавить новый протокол](#как-добавить-новый-протокол)
8. [Как добавить новую EVM-сеть](#как-добавить-новую-evm-сеть)
9. [Тесты](#тесты)
10. [Структура проекта](#структура-проекта)
11. [Технические решения и компромиссы](#технические-решения-и-компромиссы)

---

## Что внутри

| Компонент | Назначение |
|---|---|
| `cmd/parser` | Точка входа: загрузка конфига, сборка зависимостей, запуск поллера и API |
| `internal/chain` | Абстракция EVM-сети: `eth_call`, подписка `newHeads` + fallback на HTTP-поллинг |
| `internal/protocols/aave` | Адаптер Aave v3 (Pool, PoolDataProvider, AaveOracle) |
| `internal/protocols/morpho` | Адаптер Morpho Blue (`position`, `market`, `idToMarketParams`, market oracle) |
| `internal/pricing` | Oracle-интерфейс + AaveOracle + Chainlink AggregatorV3 + MultiOracle (fallback-цепочка) |
| `internal/storage` | `Storage`-интерфейс с двумя реализациями: in-memory (тесты/демо) и PostgreSQL |
| `internal/poller` | Оркестратор: на каждом блоке fan-out `(протокол × кошелёк)` через errgroup + semaphore |
| `internal/api` | Минимальный HTTP API: `/healthz`, `/status`, `/positions/{address}` |
| `migrations/` | SQL-миграции схемы Postgres |

---

## Быстрый старт

### Через Docker Compose (рекомендуется)

```bash
# 1. (опционально) задать свой RPC
cp .env.example .env
# отредактировать RPC_URL — для серьёзной работы рекомендую Alchemy/Infura

# 2. поднять стек: Postgres + миграции + парсер
docker compose up --build

# 3. посмотреть статус и позиции
curl http://localhost:8080/status | jq
curl http://localhost:8080/positions/0x176F3DAb24a159341c0509bB36B833E7fdd0a132 | jq

# 4. остановить
docker compose down -v
```

В `config.yaml` по умолчанию прописан один публичный кошелёк с активной позицией
в Aave v3 (`0x176F…a132`, Justin Sun) — этого хватит, чтобы сразу увидеть
непустой ответ от парсера. Второй — `binance-7` как «контрольный пустой»: пайплайн
формально его опрашивает, но позиций у горячего кошелька биржи нет. Если у Justin
Sun'а на момент запуска все позиции закрыты — открой Etherscan, токен
[aEthUSDC](https://etherscan.io/token/0x98C23E9d8f34FEFb1B7BD6a91B7FF122F4e16F5c#balances) →
вкладка Holders → возьми любой EOA-адрес из топа и подставь в `wallets`.

Дефолтный RPC — `https://ethereum-rpc.publicnode.com`. Бесплатный, но с лимитами.
Для серьёзных запусков лучше подставить свой WS RPC (Alchemy/Infura), тогда
сервис будет ловить блоки через `eth_subscribe`, а не опрашивать каждые 12
секунд.

> Если при старте получаешь `dial tcp 0.0.0.0:443` — у тебя на машине DNS-блок
> (AdGuard, Pi-hole, корпоративный DNS) режет публичные крипто-RPC. Лекарство:
> либо ключ Alchemy/Infura, либо в `docker-compose.yml` дописать сервису
> `parser: dns: [1.1.1.1, 8.8.8.8]`.

### Локально без Docker

```bash
make build           # бинарник в bin/parser
LENDING_PARSER_STORAGE__DRIVER=memory ./bin/parser -config ./config.yaml
```

В режиме `memory` Postgres не нужен — все снапшоты живут в RAM до перезапуска.

---

## Архитектура

```
                                                  +-------------------+
                                                  |   PostgreSQL      |
                                                  |  positions log    |
                                                  |  latest_positions |
                                                  +---------^---------+
                                                            | SavePositions
+-----------+      newHeads / poll      +---------+         |
| Ethereum  | <-----------------------> | Poller  | --------+
|   RPC     |    HeaderByNumber, calls  |         |
+-----------+                           +----+----+
                                             | fan-out (protocol × wallet)
                              +--------------+--------------+
                              v                             v
                       +-------------+               +-------------+
                       | Aave v3     |               | Morpho Blue |
                       | adapter     |               | adapter     |
                       +------+------+               +------+------+
                              | GetPriceUSD                 |
                              v                             v
                       +----------------------------------------+
                       | MultiOracle: AaveOracle → Chainlink    |
                       +----------------------------------------+
```

**Принципы:**

- **Интерфейсы там, где границы.** `chain.Chain`, `protocols.Protocol`, `pricing.Oracle`,
  `storage.Storage` — конкретные реализации заменяются без касания остального кода.
- **Поллер ничего не знает про протоколы и pricing.** Он умеет только перебирать
  зарегистрированные `Protocol` и складывать результат в `Storage`. Это делает его
  тривиально тестируемым (см. `internal/poller/poller_test.go`).
- **Параллелизм с потолком.** Все RPC-вызовы внутри блока идут через общий
  `semaphore.Weighted(max_parallel_rpc)` — публичные ноды не любят, когда им
  устраивают шторм из десятков параллельных `eth_call`.
- **Изоляция отказов.** Падение одного адаптера или одного кошелька не валит
  весь блок: ошибка логируется, остальные результаты доезжают до базы.
- **Подписка с автодеградацией.** Если задан WebSocket — используется
  `eth_subscribe('newHeads')`. Если WS недоступен или порвался — автоматический
  fallback на HTTP-поллинг с `poll_period`. Вызывающему всё равно.

---

## On-chain pricing — почему так

В ТЗ прямо запрещено брать цены с off-chain API (CoinGecko и т.п.). Поэтому:

- **Aave v3-позиции**: цена идёт из `AaveOracle.getAssetPrice` (Aave-каноничный
  on-chain источник, под капотом — Chainlink + кастомные адаптеры). Цены
  возвращаются в `BASE_CURRENCY_UNIT` — на mainnet это 1e8 USD. Мы один раз при
  старте читаем `BASE_CURRENCY_UNIT` и нормализуем все цены к шкале 1e8.

- **Morpho Blue-позиции**: цена loan-токена берётся через инжектированный
  `pricing.Oracle` — по умолчанию это `MultiOracle(AaveOracle → Chainlink)`,
  т.е. сначала пробуем Aave (он знает большинство ликвидных токенов), а если
  токен не в Aave-резервах — спускаемся в свою Chainlink-карту. Цена
  collateral-токена считается из market oracle Morpho (`oracle.price()` в шкале
  1e36) и цены loan-токена с поправкой на разницу decimals — то есть **тоже
  целиком on-chain**.

- **Все цены в Position** хранятся в одной шкале — **1e8 USD** (Chainlink-style).
  Все суммы и health factor — в `*big.Int`, никаких float, никакой потери
  точности.

- **Health factor**:
  - Aave: берётся напрямую из `Pool.getUserAccountData(user)` (поле `healthFactor`, 1e18 WAD).
  - Morpho: считается локально по формуле из спецификации Morpho:
    ```
    maxBorrow_loan = collateral * oraclePrice / 1e36 * lltv / 1e18
    health_factor  = maxBorrow_loan / borrow_assets, scaled to 1e18
    ```
    При нулевом долге возвращаем `MaxUint256` как «бесконечность» — та же
    конвенция, что у Aave.

---

## HTTP API

| Endpoint | Описание |
|---|---|
| `GET /healthz` | Проверка живости (всегда `200 ok`, пока процесс отвечает) |
| `GET /status` | JSON со счётчиками блоков — см. ниже |
| `GET /positions/{address}` | Последние снапшоты позиций по кошельку, JSON-массив |

`/status` возвращает три поля:

```json
{
  "latest_block":           25165500,
  "latest_block_processed": 25165500,
  "latest_block_stored":    25165498
}
```

- `latest_block_processed` — самый свежий блок, для которого поллер завершил
  обход всех `(протокол × кошелёк)`. Тикает каждые ~12 секунд независимо от
  того, нашлись позиции или нет. Это **сигнал «парсер жив»**.
- `latest_block_stored` — `MAX(block_number)` из таблицы `positions`. Если все
  кошельки пустые — остаётся нулём, и это нормально.
- `latest_block` — `max(processed, stored)` для обратной совместимости.

Ответ `/positions/{address}` — массив объектов вида:

```json
{
  "protocol": "aave-v3",
  "network": "ethereum",
  "chain_id": 1,
  "wallet": "0x176F3DAb24a159341c0509bB36B833E7fdd0a132",
  "market": "0x87870bca3f3fd6335c3f4ce8392d69350b4fa4e2",
  "kind": "collateral",
  "token": "0xc02aaa39b223fe8d0a0e5c4f27ead9083c756cc2",
  "token_symbol": "WETH",
  "token_decimal": 18,
  "collateral_token": "0xc02aaa39b223fe8d0a0e5c4f27ead9083c756cc2",
  "debt_token": "0x0000000000000000000000000000000000000000",
  "amount": "1500000000000000000",
  "price_usd_1e8": "250000000000",
  "amount_usd_1e8": "375000000000",
  "health_factor_1e18": "2150000000000000000",
  "block_number": 19876543,
  "timestamp": "2026-05-24T12:34:56Z"
}
```

Большие числа сериализуются строками (`*big.Int` → `string`), чтобы JS-клиенты
не теряли точность.

---

## Конфигурация

Файл `config.yaml` — единый источник правды. Любое значение можно переопределить
переменной окружения с префиксом `LENDING_PARSER_` и `__` для вложенности:

```bash
LENDING_PARSER_CHAIN__RPC_URL=https://my-rpc
LENDING_PARSER_STORAGE__DRIVER=memory
LENDING_PARSER_LOG__LEVEL=debug
```

Ключевые секции:

- `chain` — RPC HTTP (обязательно) + опциональный WS + период HTTP-поллинга.
- `storage` — `memory` (in-RAM, без зависимостей) или `postgres` (с DSN).
- `wallets` — список адресов для мониторинга (с опциональными лейблами).
- `protocols.aave_v3` — адреса Pool / PoolDataProvider / AaveOracle.
- `protocols.morpho_blue` — адрес Morpho + список `MarketID` (bytes32) для мониторинга.
- `chainlink_feeds` — массив пар `(token → AggregatorV3 address)` для fallback-pricing.

Все адреса валидируются на старте (`common.IsHexAddress`); сервис не стартует
с битой конфигурацией.

---

## Как добавить новый протокол

1. Создать пакет `internal/protocols/<name>/`.
2. Реализовать `protocols.Protocol`:
   ```go
   type Protocol interface {
       Name() string
       FetchPositions(ctx context.Context, wallet common.Address, blockNumber uint64) ([]models.Position, error)
   }
   ```
3. Расширить `config.ProtocolsConfig` новой секцией (например, `compound_v3`).
4. В `cmd/parser/main.go` сконструировать адаптер из конфига и `registry.Register(...)`.

Поллер сам подхватит новый адаптер — никаких изменений в poller/storage/API не нужно.

Пример минимального адаптера:

```go
type Compound struct { /* ... */ }

func (c *Compound) Name() string { return "compound-v3" }

func (c *Compound) FetchPositions(ctx context.Context, wallet common.Address, block uint64) ([]models.Position, error) {
    // 1. читаем on-chain состояние через c.chain.CallContract
    // 2. формируем []models.Position для каждой ноги (collateral + debt)
    // 3. подставляем on-chain цену через c.pricing.GetPriceUSD
    return positions, nil
}
```

---

## Как добавить новую EVM-сеть

1. В `chain/` либо реализовать новый тип, либо использовать `Ethereum` (он работает
   с любой EVM-совместимой сетью — отличается только `ChainID`, RPC и наличие WS).
2. Добавить параметр сети в конфиг (можно расширить `ChainConfig` до массива).
3. В `main.go` для каждой сети поднять свою связку `Chain + Registry + Poller`.

Если новая сеть требует особой логики (например, нет надёжного `newHeads`, или
нестандартный RPC) — это решается внутри собственной реализации `chain.Chain`:
интерфейс минимален намеренно, чтобы такие квирки не протекали наружу.

---

## Тесты

Юнит-тесты покрывают:

- `internal/config` — загрузка YAML, валидация адресов, env-override.
- `internal/storage/memory` — append + latest-per-key семантика.
- `internal/protocols` — реестр и его инварианты (дубли, nil).
- `internal/pricing` — переход между decimals (8/6/18), MultiOracle-fallback (error/zero/all-fail).
- `internal/protocols/aave` — полный happy-path через **настоящий ABI**: мок-чейн
  принимает закодированные вызовы, отдаёт ABI-encoded ответы. Проверяется и
  пустой кошелёк, и математика `computeAmountUSD`.
- `internal/protocols/morpho` — `ParseMarketID`, `computeHealthFactor` (зеро-долг,
  зеро-коллатераль, конкретный численный пример), `mulDivPow10` с nil-safety.
- `internal/poller` — fan-out 2 протокола × 3 кошелька, изоляция падений, hook,
  валидация конструктора.

Интеграционный тест в `tests/integration/` прогоняет полный pipeline через
`poller.ProcessOnce` с мок-чейном и реальной in-memory storage, и проверяет,
что снапшоты блока N+1 корректно заменяют снапшоты блока N в latest-view.

Запуск:

```bash
make test            # юнит-тесты (race + count=1, без интеграционных)
make test-cover      # с покрытием
make test-integration
```

---

## Структура проекта

```
lending-parser/
├── cmd/parser/                  # main.go — точка входа
├── internal/
│   ├── api/                     # HTTP-сервер: /healthz, /status, /positions/{addr}
│   ├── chain/                   # EVM-абстракция, ethclient + WS/poll fallback
│   ├── config/                  # viper + валидация
│   ├── logger/                  # zap-обёртка
│   ├── models/                  # доменный тип Position
│   ├── poller/                  # оркестратор «на каждый блок»
│   ├── pricing/                 # Oracle-интерфейс + AaveOracle + Chainlink + MultiOracle
│   ├── protocols/               # реестр + адаптеры
│   │   ├── aave/                # Aave v3
│   │   └── morpho/              # Morpho Blue
│   └── storage/                 # memory + postgres
├── migrations/                  # SQL DDL
├── tests/integration/           # end-to-end pipeline test
├── config.yaml                  # пример конфигурации (mainnet)
├── docker-compose.yml           # Postgres + миграции + парсер
├── Dockerfile                   # multi-stage build на distroless
├── .env.example
├── Makefile
└── go.mod
```

---

## Технические решения и компромиссы

- **`*big.Int` повсеместно.** Все суммы — uint256, цены 1e8-scaled, health factor
  1e18-scaled (WAD). Float не используется нигде в продуктовой логике — иначе
  на больших суммах теряется точность.

- **Две таблицы вместо одной.** `positions` — append-only лог (аудит), `latest_positions`
  — материализованный «текущий снапшот». Это убирает оконные функции из горячего
  пути API: `SELECT ... WHERE wallet = ?` достаёт ответ напрямую.

- **Кэширование reserves list и token metadata.** `getReservesList` Aave и
  `decimals/symbol` ERC-20 кэшируются на 10 минут (метаданные — навсегда),
  иначе на 10 кошельках сервис бьёт публичный RPC раз в 12 секунд десятками
  лишних `eth_call`.

- **Семантика «частичных результатов».** Если один из вызовов внутри блока
  падает, мы логируем и пропускаем именно его, но другие позиции сохраняем.
  Альтернатива (атомарно «всё или ничего») приводит к дырам в истории при
  любом единичном RPC-сбое — это хуже.

- **Health factor для Aave берётся с цепочки.** Хотя его можно посчитать из
  баз/LT, удобнее и точнее использовать значение, которое сам Pool возвращает
  через `getUserAccountData` (там учтены текущие индексы и интерес).

- **Morpho health factor считается локально**, потому что Morpho-контракт его
  не публикует — он встроен в логику ликвидаций. Формула совпадает с
  `morpho-blue/src/libraries/MorphoLib.sol` (rounding-up для долгов, rounding-down
  для коллатераля).

- **WebSocket опционален.** На публичных RPC WS часто рвётся; HTTP-поллинг
  по 12 секунд (≈1 блок Ethereum) — приемлемая деградация. Между WS и HTTP
  переключение прозрачное для вызывающего кода.

- **API ограничен read-only.** В рамках задачи нет смысла в write-эндпоинтах.
  Если понадобятся — добавляются за пять минут через тот же `http.ServeMux`.
