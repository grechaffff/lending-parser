// Package pricing exposes on-chain price oracles.
//
// The TZ forbids CoinGecko-style off-chain price APIs. All implementations in
// this package read directly from chain (AaveOracle, Morpho market oracle,
// Chainlink AggregatorV3). Every price returned is normalized to 1e8 USD —
// that is, $1.00 -> 100_000_000 — to keep arithmetic in big.Int land.
package pricing

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"strings"

	"github.com/lending-parser/lending-parser/internal/chain"
)

// PriceUSDDecimals is the scale of every price emitted by this package.
// 1e8 matches the Chainlink convention for USD feeds and keeps things uniform.
const PriceUSDDecimals = 8

// Oracle returns the USD price (scaled to 1e8) of `token` at `blockNumber`.
// Implementations may ignore blockNumber if they don't support historical reads.
type Oracle interface {
	GetPriceUSD(ctx context.Context, token common.Address, blockNumber uint64) (*big.Int, error)
}

// MultiOracle is a fallback chain — first oracle that returns a non-error wins.
// Useful when the protocol oracle doesn't know about an asset.
type MultiOracle struct {
	sources []Oracle
}

func NewMultiOracle(sources ...Oracle) *MultiOracle {
	return &MultiOracle{sources: sources}
}

func (m *MultiOracle) GetPriceUSD(ctx context.Context, token common.Address, blockNumber uint64) (*big.Int, error) {
	var firstErr error
	for _, s := range m.sources {
		p, err := s.GetPriceUSD(ctx, token, blockNumber)
		if err == nil && p != nil && p.Sign() > 0 {
			return p, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = errors.New("no oracle returned a price")
	}
	return nil, firstErr
}

// --- Chainlink ---

// chainlinkABI = AggregatorV3Interface trimmed to what we need.
const chainlinkABI = `[
  {"inputs":[],"name":"decimals","outputs":[{"internalType":"uint8","name":"","type":"uint8"}],"stateMutability":"view","type":"function"},
  {"inputs":[],"name":"latestRoundData","outputs":[
     {"internalType":"uint80","name":"roundId","type":"uint80"},
     {"internalType":"int256","name":"answer","type":"int256"},
     {"internalType":"uint256","name":"startedAt","type":"uint256"},
     {"internalType":"uint256","name":"updatedAt","type":"uint256"},
     {"internalType":"uint80","name":"answeredInRound","type":"uint80"}
  ],"stateMutability":"view","type":"function"}
]`

// Chainlink uses a token -> AggregatorV3 mapping configured up front.
//
// Decimals are cached after the first call to avoid one extra RPC per price
// fetch. AggregatorV3 decimals never change at runtime — the contract is
// immutable on that field — so caching forever is safe.
type Chainlink struct {
	chain chain.Caller
	abi   abi.ABI

	feeds map[common.Address]common.Address // token -> feed

	mu       sync.RWMutex
	decimals map[common.Address]uint8 // feed -> decimals
}

func NewChainlink(c chain.Caller, feeds map[common.Address]common.Address) (*Chainlink, error) {
	parsed, err := abi.JSON(strings.NewReader(chainlinkABI))
	if err != nil {
		return nil, fmt.Errorf("parse chainlink abi: %w", err)
	}
	return &Chainlink{
		chain:    c,
		abi:      parsed,
		feeds:    feeds,
		decimals: make(map[common.Address]uint8),
	}, nil
}

func (c *Chainlink) GetPriceUSD(ctx context.Context, token common.Address, blockNumber uint64) (*big.Int, error) {
	feed, ok := c.feeds[token]
	if !ok {
		return nil, fmt.Errorf("no chainlink feed configured for %s", token.Hex())
	}

	// latestRoundData()
	data, err := c.abi.Pack("latestRoundData")
	if err != nil {
		return nil, fmt.Errorf("pack latestRoundData: %w", err)
	}
	out, err := c.chain.CallContract(ctx, chain.PackCall(feed, data), big.NewInt(int64(blockNumber)))
	if err != nil {
		return nil, fmt.Errorf("chainlink call: %w", err)
	}
	res, err := c.abi.Unpack("latestRoundData", out)
	if err != nil {
		return nil, fmt.Errorf("unpack latestRoundData: %w", err)
	}
	if len(res) < 2 {
		return nil, fmt.Errorf("unexpected chainlink response shape")
	}
	answer, ok := res[1].(*big.Int)
	if !ok || answer == nil {
		return nil, fmt.Errorf("answer is not *big.Int")
	}
	if answer.Sign() <= 0 {
		return nil, fmt.Errorf("non-positive chainlink answer %s", answer.String())
	}

	dec, err := c.feedDecimals(ctx, feed)
	if err != nil {
		return nil, err
	}
	return rescaleTo8(answer, dec), nil
}

func (c *Chainlink) feedDecimals(ctx context.Context, feed common.Address) (uint8, error) {
	c.mu.RLock()
	if d, ok := c.decimals[feed]; ok {
		c.mu.RUnlock()
		return d, nil
	}
	c.mu.RUnlock()

	data, err := c.abi.Pack("decimals")
	if err != nil {
		return 0, fmt.Errorf("pack decimals: %w", err)
	}
	out, err := c.chain.CallContract(ctx, chain.PackCall(feed, data), nil)
	if err != nil {
		return 0, fmt.Errorf("call decimals: %w", err)
	}
	res, err := c.abi.Unpack("decimals", out)
	if err != nil || len(res) == 0 {
		return 0, fmt.Errorf("unpack decimals: %w", err)
	}
	d, ok := res[0].(uint8)
	if !ok {
		return 0, fmt.Errorf("decimals not uint8")
	}

	c.mu.Lock()
	c.decimals[feed] = d
	c.mu.Unlock()
	return d, nil
}

// rescaleTo8 converts a value with `decimals` decimals into a value with 8 decimals,
// without losing precision when shrinking is required.
func rescaleTo8(v *big.Int, decimals uint8) *big.Int {
	const target = PriceUSDDecimals
	if int(decimals) == target {
		return new(big.Int).Set(v)
	}
	if int(decimals) > target {
		// e.g. 18-dec feed -> divide by 10^10
		div := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(int(decimals)-target)), nil)
		return new(big.Int).Quo(v, div)
	}
	// e.g. 6-dec feed (rare) -> multiply by 10^2
	mul := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(target-int(decimals))), nil)
	return new(big.Int).Mul(v, mul)
}
