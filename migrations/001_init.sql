-- 001_init.sql — схема для хранения lending-позиций.
--
-- Две таблицы:
--   * positions          — историческая запись (snapshot по каждому блоку, append-only).
--   * latest_positions   — материализованный «последний снимок» для быстрых SELECT-ов из API.
--
-- Большие целые (uint256) храним как NUMERIC(78,0) — Postgres достаточно для 2^256.
-- USD-цены и USD-суммы шкалированы 1e8, health_factor шкалирован 1e18 (WAD).

BEGIN;

CREATE TABLE IF NOT EXISTS positions (
    id                 BIGSERIAL PRIMARY KEY,
    protocol           TEXT          NOT NULL,
    network            TEXT          NOT NULL,
    chain_id           BIGINT        NOT NULL,
    wallet             TEXT          NOT NULL,
    market             TEXT          NOT NULL,
    kind               TEXT          NOT NULL,  -- 'collateral' | 'debt'
    token              TEXT          NOT NULL,
    token_symbol       TEXT          NOT NULL DEFAULT '',
    token_decimals     SMALLINT      NOT NULL DEFAULT 18,
    collateral_token   TEXT          NOT NULL DEFAULT '',
    debt_token         TEXT          NOT NULL DEFAULT '',
    amount             NUMERIC(78,0) NOT NULL,
    price_usd_1e8      NUMERIC(78,0) NOT NULL,
    amount_usd_1e8     NUMERIC(78,0) NOT NULL,
    health_factor_1e18 NUMERIC(78,0) NOT NULL,
    block_number       BIGINT        NOT NULL,
    block_timestamp    TIMESTAMPTZ   NOT NULL,
    created_at         TIMESTAMPTZ   NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS positions_wallet_block_idx
    ON positions (wallet, block_number DESC);
CREATE INDEX IF NOT EXISTS positions_protocol_market_idx
    ON positions (protocol, market);
CREATE INDEX IF NOT EXISTS positions_block_idx
    ON positions (block_number DESC);


CREATE TABLE IF NOT EXISTS latest_positions (
    protocol           TEXT          NOT NULL,
    network            TEXT          NOT NULL,
    chain_id           BIGINT        NOT NULL,
    wallet             TEXT          NOT NULL,
    market             TEXT          NOT NULL,
    kind               TEXT          NOT NULL,
    token              TEXT          NOT NULL,
    token_symbol       TEXT          NOT NULL DEFAULT '',
    token_decimals     SMALLINT      NOT NULL DEFAULT 18,
    collateral_token   TEXT          NOT NULL DEFAULT '',
    debt_token         TEXT          NOT NULL DEFAULT '',
    amount             NUMERIC(78,0) NOT NULL,
    price_usd_1e8      NUMERIC(78,0) NOT NULL,
    amount_usd_1e8     NUMERIC(78,0) NOT NULL,
    health_factor_1e18 NUMERIC(78,0) NOT NULL,
    block_number       BIGINT        NOT NULL,
    block_timestamp    TIMESTAMPTZ   NOT NULL,
    updated_at         TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
    PRIMARY KEY (wallet, protocol, market, kind, token)
);

CREATE INDEX IF NOT EXISTS latest_positions_wallet_idx
    ON latest_positions (wallet);

COMMIT;
