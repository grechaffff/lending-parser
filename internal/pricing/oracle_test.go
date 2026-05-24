package pricing

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestRescaleTo8(t *testing.T) {
	// Three cases cover every branch of the rescale helper:
	//  - feed already at 8 decimals (Chainlink USD feeds): no change.
	//  - feed at 18 decimals (e.g. wstETH/ETH used as a stand-in): shrink by 1e10.
	//  - feed at 6 decimals (rare): grow by 1e2.
	cases := []struct {
		name string
		raw  *big.Int
		dec  uint8
		want *big.Int
	}{
		{"same", big.NewInt(123_000_000), 8, big.NewInt(123_000_000)},                          // $1.23
		{"shrink_18_to_8", mustBig("2000000000000000000000"), 18, big.NewInt(200_000_000_000)}, // 2000 * 1e18 -> $2000 in 1e8
		{"grow_6_to_8", big.NewInt(1_000_000), 6, big.NewInt(100_000_000)},                     // $1.00 from 6dec -> $1.00 1e8
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := rescaleTo8(c.raw, c.dec)
			require.Zero(t, got.Cmp(c.want), "got %s want %s", got, c.want)
		})
	}
}

// mockOracle is an Oracle that returns predetermined results — used to drive
// MultiOracle fallback semantics without touching the RPC layer.
type mockOracle struct {
	price *big.Int
	err   error
}

func (m mockOracle) GetPriceUSD(_ context.Context, _ common.Address, _ uint64) (*big.Int, error) {
	return m.price, m.err
}

func TestMultiOracle_FirstWins(t *testing.T) {
	m := NewMultiOracle(
		mockOracle{price: big.NewInt(100_000_000)}, // $1.00
		mockOracle{price: big.NewInt(200_000_000)}, // never reached
	)
	p, err := m.GetPriceUSD(context.Background(), common.Address{}, 0)
	require.NoError(t, err)
	require.Equal(t, "100000000", p.String())
}

func TestMultiOracle_FallbackOnError(t *testing.T) {
	m := NewMultiOracle(
		mockOracle{err: errors.New("aave does not know this asset")},
		mockOracle{price: big.NewInt(123_456_789)}, // chainlink wins
	)
	p, err := m.GetPriceUSD(context.Background(), common.Address{}, 0)
	require.NoError(t, err)
	require.Equal(t, "123456789", p.String())
}

func TestMultiOracle_FallbackOnZero(t *testing.T) {
	// Some oracles return zero instead of an error for unknown assets.
	// We treat zero as "no price" and continue down the chain.
	m := NewMultiOracle(
		mockOracle{price: big.NewInt(0)},
		mockOracle{price: big.NewInt(42)},
	)
	p, err := m.GetPriceUSD(context.Background(), common.Address{}, 0)
	require.NoError(t, err)
	require.Equal(t, int64(42), p.Int64())
}

func TestMultiOracle_AllFail(t *testing.T) {
	m := NewMultiOracle(
		mockOracle{err: errors.New("a")},
		mockOracle{err: errors.New("b")},
	)
	_, err := m.GetPriceUSD(context.Background(), common.Address{}, 0)
	require.Error(t, err)
}

func mustBig(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic("bad bigint: " + s)
	}
	return v
}
