package storage

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/lending-parser/lending-parser/internal/models"
)

func mkPos(wallet common.Address, block uint64, kind models.PositionKind, token common.Address, amount int64) models.Position {
	return models.Position{
		Protocol:     "aave-v3",
		Network:      "ethereum",
		ChainID:      1,
		Wallet:       wallet,
		Market:       "0xpool",
		Kind:         kind,
		Token:        token,
		TokenSymbol:  "TST",
		TokenDecimal: 18,
		Amount:       big.NewInt(amount),
		PriceUSD:     big.NewInt(1e8),
		AmountUSD:    big.NewInt(amount),
		HealthFactor: new(big.Int).SetUint64(2 * 1e18),
		BlockNumber:  block,
		Timestamp:    time.Unix(int64(block)*12, 0).UTC(),
	}
}

func TestMemory_SaveAndLatest(t *testing.T) {
	m := NewMemory()
	ctx := context.Background()

	w := common.HexToAddress("0x000000000000000000000000000000000000dead")
	other := common.HexToAddress("0x000000000000000000000000000000000000beef")
	tokenA := common.HexToAddress("0x000000000000000000000000000000000000000a")
	tokenB := common.HexToAddress("0x000000000000000000000000000000000000000b")

	// Save in two batches at different blocks; latest should win per (market, kind, token).
	require.NoError(t, m.SavePositions(ctx, []models.Position{
		mkPos(w, 100, models.KindCollateral, tokenA, 1000),
		mkPos(w, 100, models.KindDebt, tokenB, 500),
		mkPos(other, 100, models.KindCollateral, tokenA, 9999),
	}))
	require.NoError(t, m.SavePositions(ctx, []models.Position{
		mkPos(w, 101, models.KindCollateral, tokenA, 1100), // newer snapshot for same (kind, token)
	}))

	got, err := m.LatestPositions(ctx, w)
	require.NoError(t, err)
	require.Len(t, got, 2, "two distinct (kind,token) pairs for wallet w")

	// Find the collateral row and assert it's the newer amount.
	var col models.Position
	for _, p := range got {
		if p.Kind == models.KindCollateral {
			col = p
		}
	}
	require.Equal(t, uint64(101), col.BlockNumber)
	require.Equal(t, int64(1100), col.Amount.Int64())

	latest, err := m.LatestBlock(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(101), latest)

	// Wallet "other" must be isolated and report its own snapshot only.
	otherGot, err := m.LatestPositions(ctx, other)
	require.NoError(t, err)
	require.Len(t, otherGot, 1)
	require.Equal(t, int64(9999), otherGot[0].Amount.Int64())
}

func TestMemory_EmptySave(t *testing.T) {
	m := NewMemory()
	// Empty save must be a no-op (the poller may call us with zero positions
	// when wallets have no exposure on a given block).
	require.NoError(t, m.SavePositions(context.Background(), nil))
	got, err := m.LatestPositions(context.Background(), common.Address{})
	require.NoError(t, err)
	require.Empty(t, got)
}
