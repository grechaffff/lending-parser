// Package integration_test exercises the full pipeline with mocks for chain
// and protocol — proving the poller correctly composes them and writes to
// storage. No external network is required.
//
// This is a "unit-level integration" test: every component is the real
// production code except for the EVM transport. Run with:
//
//	go test -race -count=1 ./tests/integration/...
package integration_test

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/lending-parser/lending-parser/internal/models"
	"github.com/lending-parser/lending-parser/internal/poller"
	"github.com/lending-parser/lending-parser/internal/protocols"
	"github.com/lending-parser/lending-parser/internal/storage"
)

// --- minimal mocks ---

type noopChain struct{}

func (n *noopChain) Name() string                                  { return "ethereum" }
func (n *noopChain) ChainID() uint64                               { return 1 }
func (n *noopChain) BlockNumber(_ context.Context) (uint64, error) { return 1, nil }
func (n *noopChain) Close()                                        {}
func (n *noopChain) CallContract(_ context.Context, _ ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	return nil, errors.New("not implemented")
}
func (n *noopChain) HeaderByNumber(_ context.Context, b *big.Int) (*types.Header, error) {
	return &types.Header{Number: new(big.Int).Set(b), Time: uint64(time.Now().Unix())}, nil
}
func (n *noopChain) SubscribeHeads(_ context.Context) (<-chan *types.Header, error) {
	return make(chan *types.Header), nil
}

// fakeProtocol returns deterministic positions for any wallet/block.
type fakeProtocol struct{ name string }

func (f *fakeProtocol) Name() string { return f.name }
func (f *fakeProtocol) FetchPositions(_ context.Context, w common.Address, b uint64) ([]models.Position, error) {
	return []models.Position{
		{
			Protocol:     f.name,
			Network:      "ethereum",
			ChainID:      1,
			Wallet:       w,
			Market:       "0xpool",
			Kind:         models.KindCollateral,
			Token:        common.HexToAddress("0xaa"),
			TokenSymbol:  "TST",
			TokenDecimal: 18,
			Amount:       big.NewInt(1_000_000_000_000_000_000),
			PriceUSD:     big.NewInt(1e8),
			AmountUSD:    big.NewInt(1e8),
			HealthFactor: new(big.Int).Mul(big.NewInt(3), big.NewInt(1e18)),
			BlockNumber:  b,
			Timestamp:    time.Unix(int64(b)*12, 0).UTC(),
		},
	}, nil
}

// --- test ---

func TestPipeline_ProcessOnce_WritesToStorage(t *testing.T) {
	reg := protocols.NewRegistry()
	require.NoError(t, reg.Register(&fakeProtocol{name: "aave-v3"}))
	require.NoError(t, reg.Register(&fakeProtocol{name: "morpho-blue"}))

	mem := storage.NewMemory()

	po, err := poller.New(poller.Options{
		Chain:    &noopChain{},
		Registry: reg,
		Storage:  mem,
		Wallets: []common.Address{
			common.HexToAddress("0x000000000000000000000000000000000000dead"),
			common.HexToAddress("0x000000000000000000000000000000000000beef"),
		},
		MaxParallelRPC: 4,
		Logger:         zaptest.NewLogger(t),
	})
	require.NoError(t, err)

	got := po.ProcessOnce(context.Background(), 100)
	// 2 protocols × 2 wallets × 1 position each = 4 positions on this block.
	require.Len(t, got, 4)

	w := common.HexToAddress("0x000000000000000000000000000000000000dead")
	latest, err := mem.LatestPositions(context.Background(), w)
	require.NoError(t, err)
	// 2 protocols for this wallet → 2 latest entries.
	require.Len(t, latest, 2)
	for _, p := range latest {
		require.Equal(t, uint64(100), p.BlockNumber)
	}

	// A second processed block must replace earlier snapshots per (proto, market, kind, token).
	po.ProcessOnce(context.Background(), 101)
	latest, err = mem.LatestPositions(context.Background(), w)
	require.NoError(t, err)
	require.Len(t, latest, 2)
	for _, p := range latest {
		require.Equal(t, uint64(101), p.BlockNumber)
	}

	// And the storage-wide latest block tracker should reflect 101.
	tip, err := mem.LatestBlock(context.Background())
	require.NoError(t, err)
	require.Equal(t, uint64(101), tip)
}
