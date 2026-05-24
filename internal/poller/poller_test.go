package poller

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/lending-parser/lending-parser/internal/models"
	"github.com/lending-parser/lending-parser/internal/protocols"
	"github.com/lending-parser/lending-parser/internal/storage"
)

// --- mock chain implementing chain.Chain ---

type mockChain struct {
	heads chan *types.Header
	tip   atomic.Uint64
}

func newMockChain() *mockChain {
	c := &mockChain{heads: make(chan *types.Header, 8)}
	c.tip.Store(1000)
	return c
}

func (m *mockChain) Name() string                                  { return "mock" }
func (m *mockChain) ChainID() uint64                               { return 1 }
func (m *mockChain) BlockNumber(_ context.Context) (uint64, error) { return m.tip.Load(), nil }
func (m *mockChain) Close()                                        {}
func (m *mockChain) CallContract(_ context.Context, _ ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	return nil, errors.New("unused in poller tests")
}
func (m *mockChain) HeaderByNumber(_ context.Context, n *big.Int) (*types.Header, error) {
	h := &types.Header{Number: new(big.Int).Set(n), Time: uint64(time.Now().Unix())}
	return h, nil
}
func (m *mockChain) SubscribeHeads(_ context.Context) (<-chan *types.Header, error) {
	return m.heads, nil
}

// --- mock Protocol that records every (wallet, block) it was asked about ---

type mockProto struct {
	name  string
	mu    sync.Mutex
	calls []call
	fail  bool // when true, return an error to test resilience
	delay time.Duration
}
type call struct {
	wallet common.Address
	block  uint64
}

func (m *mockProto) Name() string { return m.name }
func (m *mockProto) FetchPositions(_ context.Context, w common.Address, b uint64) ([]models.Position, error) {
	if m.delay > 0 {
		time.Sleep(m.delay)
	}
	m.mu.Lock()
	m.calls = append(m.calls, call{w, b})
	m.mu.Unlock()
	if m.fail {
		return nil, errors.New("boom")
	}
	return []models.Position{
		{
			Protocol:     m.name,
			Wallet:       w,
			Market:       "m1",
			Kind:         models.KindCollateral,
			Token:        common.HexToAddress("0xaa"),
			Amount:       big.NewInt(1),
			PriceUSD:     big.NewInt(1e8),
			AmountUSD:    big.NewInt(1),
			HealthFactor: big.NewInt(0),
			BlockNumber:  b,
			Timestamp:    time.Now().UTC(),
		},
	}, nil
}

func (m *mockProto) countCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func TestPoller_FanOut(t *testing.T) {
	// 2 protocols x 3 wallets = 6 fetch calls per block.
	p1 := &mockProto{name: "aave-v3"}
	p2 := &mockProto{name: "morpho-blue"}
	reg := protocols.NewRegistry()
	require.NoError(t, reg.Register(p1))
	require.NoError(t, reg.Register(p2))

	mem := storage.NewMemory()
	wallets := []common.Address{
		common.HexToAddress("0x0001"),
		common.HexToAddress("0x0002"),
		common.HexToAddress("0x0003"),
	}

	po, err := New(Options{
		Chain:          newMockChain(),
		Registry:       reg,
		Storage:        mem,
		Wallets:        wallets,
		MaxParallelRPC: 4,
		Logger:         zaptest.NewLogger(t),
	})
	require.NoError(t, err)

	po.ProcessOnce(context.Background(), 1234)

	require.Equal(t, 3, p1.countCalls())
	require.Equal(t, 3, p2.countCalls())

	// And every call should be tagged with the same block.
	for _, c := range p1.calls {
		require.Equal(t, uint64(1234), c.block)
	}

	// Storage should have 6 rows (one per (protocol, wallet)).
	require.Equal(t, 6, mem.Count())
}

func TestPoller_FailingProtocolDoesNotPoisonBlock(t *testing.T) {
	// Crucial behaviour: one protocol failing must NOT prevent the other from
	// writing its data. The poller logs the error and continues.
	good := &mockProto{name: "aave-v3"}
	bad := &mockProto{name: "morpho-blue", fail: true}
	reg := protocols.NewRegistry()
	require.NoError(t, reg.Register(good))
	require.NoError(t, reg.Register(bad))

	mem := storage.NewMemory()
	po, err := New(Options{
		Chain:    newMockChain(),
		Registry: reg,
		Storage:  mem,
		Wallets:  []common.Address{common.HexToAddress("0xdead")},
		Logger:   zaptest.NewLogger(t),
	})
	require.NoError(t, err)

	got := po.ProcessOnce(context.Background(), 42)
	require.Len(t, got, 1, "only the good protocol should contribute")
	require.Equal(t, "aave-v3", got[0].Protocol)
	require.Equal(t, 1, mem.Count())
}

func TestPoller_HookCalled(t *testing.T) {
	reg := protocols.NewRegistry()
	require.NoError(t, reg.Register(&mockProto{name: "aave-v3"}))

	var hookBlock uint64
	po, err := New(Options{
		Chain:    newMockChain(),
		Registry: reg,
		Storage:  storage.NewMemory(),
		Wallets:  []common.Address{common.HexToAddress("0xdead")},
		Logger:   zaptest.NewLogger(t),
		Hook: func(block uint64, _ []models.Position) {
			hookBlock = block
		},
	})
	require.NoError(t, err)
	po.ProcessOnce(context.Background(), 555)
	require.Equal(t, uint64(555), hookBlock)
}

func TestNew_Validation(t *testing.T) {
	// Each constructor pre-condition violation should surface as a clear error.
	_, err := New(Options{})
	require.Error(t, err)

	reg := protocols.NewRegistry()
	require.NoError(t, reg.Register(&mockProto{name: "x"}))

	_, err = New(Options{Chain: newMockChain(), Registry: reg})
	require.Error(t, err) // no storage

	_, err = New(Options{Chain: newMockChain(), Registry: reg, Storage: storage.NewMemory()})
	require.Error(t, err) // no wallets

	_, err = New(Options{
		Chain:    newMockChain(),
		Registry: reg,
		Storage:  storage.NewMemory(),
		Wallets:  []common.Address{common.HexToAddress("0x1")},
	})
	require.NoError(t, err) // happy path
}
