package storage

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lending-parser/lending-parser/internal/models"
)

// Postgres persists positions in two complementary tables:
//   - positions:        immutable append log, every snapshot at every block.
//   - latest_positions: upsert of the most recent snapshot per
//     (wallet, protocol, market, kind, token). Lets the API answer
//     "current positions" without a window function over the log.
//
// Both writes happen in one transaction per block so reads never see a
// half-applied update.
type Postgres struct {
	pool *pgxpool.Pool
}

func NewPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("new pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return &Postgres{pool: pool}, nil
}

func (p *Postgres) SavePositions(ctx context.Context, positions []models.Position) error {
	if len(positions) == 0 {
		return nil
	}
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// COPY into the history log — fastest path for batches of any size.
	rows := make([][]any, 0, len(positions))
	for _, pos := range positions {
		rows = append(rows, []any{
			pos.Protocol, pos.Network, int64(pos.ChainID),
			pos.Wallet.Hex(), pos.Market, string(pos.Kind),
			pos.Token.Hex(), pos.TokenSymbol, int16(pos.TokenDecimal),
			pos.CollateralToken.Hex(), pos.DebtToken.Hex(),
			bigToText(pos.Amount), bigToText(pos.PriceUSD), bigToText(pos.AmountUSD),
			bigToText(pos.HealthFactor),
			int64(pos.BlockNumber), pos.Timestamp,
		})
	}
	_, err = tx.CopyFrom(ctx,
		pgx.Identifier{"positions"},
		[]string{
			"protocol", "network", "chain_id",
			"wallet", "market", "kind",
			"token", "token_symbol", "token_decimals",
			"collateral_token", "debt_token",
			"amount", "price_usd_1e8", "amount_usd_1e8",
			"health_factor_1e18",
			"block_number", "block_timestamp",
		},
		pgx.CopyFromRows(rows),
	)
	if err != nil {
		return fmt.Errorf("copy positions: %w", err)
	}

	for _, pos := range positions {
		_, err = tx.Exec(ctx, `
INSERT INTO latest_positions (
  protocol, network, chain_id, wallet, market, kind,
  token, token_symbol, token_decimals,
  collateral_token, debt_token,
  amount, price_usd_1e8, amount_usd_1e8, health_factor_1e18,
  block_number, block_timestamp
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
ON CONFLICT (wallet, protocol, market, kind, token) DO UPDATE SET
  token_symbol        = EXCLUDED.token_symbol,
  token_decimals      = EXCLUDED.token_decimals,
  collateral_token    = EXCLUDED.collateral_token,
  debt_token          = EXCLUDED.debt_token,
  amount              = EXCLUDED.amount,
  price_usd_1e8       = EXCLUDED.price_usd_1e8,
  amount_usd_1e8      = EXCLUDED.amount_usd_1e8,
  health_factor_1e18  = EXCLUDED.health_factor_1e18,
  block_number        = EXCLUDED.block_number,
  block_timestamp     = EXCLUDED.block_timestamp
WHERE EXCLUDED.block_number >= latest_positions.block_number`,
			pos.Protocol, pos.Network, int64(pos.ChainID), pos.Wallet.Hex(), pos.Market, string(pos.Kind),
			pos.Token.Hex(), pos.TokenSymbol, int16(pos.TokenDecimal),
			pos.CollateralToken.Hex(), pos.DebtToken.Hex(),
			bigToText(pos.Amount), bigToText(pos.PriceUSD), bigToText(pos.AmountUSD),
			bigToText(pos.HealthFactor),
			int64(pos.BlockNumber), pos.Timestamp,
		)
		if err != nil {
			return fmt.Errorf("upsert latest_positions: %w", err)
		}
	}
	return tx.Commit(ctx)
}

func (p *Postgres) LatestPositions(ctx context.Context, wallet common.Address) ([]models.Position, error) {
	rows, err := p.pool.Query(ctx, `
SELECT protocol, network, chain_id, wallet, market, kind,
       token, token_symbol, token_decimals,
       collateral_token, debt_token,
       amount, price_usd_1e8, amount_usd_1e8, health_factor_1e18,
       block_number, block_timestamp
FROM latest_positions
WHERE wallet = $1
ORDER BY protocol, market, kind, token`, wallet.Hex())
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	var out []models.Position
	for rows.Next() {
		var (
			pos       models.Position
			walletHex string
			tokenHex  string
			collHex   string
			debtHex   string
			amount    string
			priceUSD  string
			amountUSD string
			hf        string
			tokenDec  int16
			kind      string
			chainID   int64
			blockNum  int64
		)
		if err := rows.Scan(
			&pos.Protocol, &pos.Network, &chainID, &walletHex, &pos.Market, &kind,
			&tokenHex, &pos.TokenSymbol, &tokenDec,
			&collHex, &debtHex,
			&amount, &priceUSD, &amountUSD, &hf,
			&blockNum, &pos.Timestamp,
		); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		pos.ChainID = uint64(chainID)
		pos.Wallet = common.HexToAddress(walletHex)
		pos.Token = common.HexToAddress(tokenHex)
		pos.CollateralToken = common.HexToAddress(collHex)
		pos.DebtToken = common.HexToAddress(debtHex)
		pos.Kind = models.PositionKind(kind)
		pos.TokenDecimal = uint8(tokenDec)
		pos.BlockNumber = uint64(blockNum)
		pos.Amount = textToBig(amount)
		pos.PriceUSD = textToBig(priceUSD)
		pos.AmountUSD = textToBig(amountUSD)
		pos.HealthFactor = textToBig(hf)
		out = append(out, pos)
	}
	return out, rows.Err()
}

func (p *Postgres) LatestBlock(ctx context.Context) (uint64, error) {
	var n int64
	err := p.pool.QueryRow(ctx, `SELECT COALESCE(MAX(block_number), 0) FROM positions`).Scan(&n)
	if err != nil {
		return 0, err
	}
	return uint64(n), nil
}

func (p *Postgres) Close(ctx context.Context) error {
	p.pool.Close()
	return nil
}

// bigToText converts *big.Int to a string so we can store it in NUMERIC without
// losing precision. nil becomes "0".
func bigToText(b *big.Int) string {
	if b == nil {
		return "0"
	}
	return b.String()
}

func textToBig(s string) *big.Int {
	v := new(big.Int)
	v.SetString(s, 10)
	return v
}
