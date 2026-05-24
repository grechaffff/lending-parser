package pricing

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"github.com/lending-parser/lending-parser/internal/chain"
)

// AaveOracle implements Oracle against Aave v3's AaveOracle contract.
//
// AaveOracle returns prices in BASE_CURRENCY units. On mainnet, the base
// currency is USD with 8 decimals (BASE_CURRENCY_UNIT = 1e8). On a few other
// markets it's ETH. We discover the unit at construction and normalize on
// every read.
const aaveOracleABI = `[
  {"inputs":[{"internalType":"address","name":"asset","type":"address"}],"name":"getAssetPrice","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},
  {"inputs":[{"internalType":"address[]","name":"assets","type":"address[]"}],"name":"getAssetsPrices","outputs":[{"internalType":"uint256[]","name":"","type":"uint256[]"}],"stateMutability":"view","type":"function"},
  {"inputs":[],"name":"BASE_CURRENCY_UNIT","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},
  {"inputs":[],"name":"BASE_CURRENCY","outputs":[{"internalType":"address","name":"","type":"address"}],"stateMutability":"view","type":"function"}
]`

type AaveOracle struct {
	chain   chain.Caller
	address common.Address
	abi     abi.ABI

	once        sync.Once
	baseUnit    *big.Int // discovered BASE_CURRENCY_UNIT
	baseUnitErr error
}

func NewAaveOracle(c chain.Caller, address common.Address) (*AaveOracle, error) {
	parsed, err := abi.JSON(strings.NewReader(aaveOracleABI))
	if err != nil {
		return nil, fmt.Errorf("parse aave oracle abi: %w", err)
	}
	return &AaveOracle{chain: c, address: address, abi: parsed}, nil
}

func (o *AaveOracle) baseCurrencyUnit(ctx context.Context) (*big.Int, error) {
	o.once.Do(func() {
		data, err := o.abi.Pack("BASE_CURRENCY_UNIT")
		if err != nil {
			o.baseUnitErr = fmt.Errorf("pack BASE_CURRENCY_UNIT: %w", err)
			return
		}
		out, err := o.chain.CallContract(ctx, chain.PackCall(o.address, data), nil)
		if err != nil {
			o.baseUnitErr = fmt.Errorf("call BASE_CURRENCY_UNIT: %w", err)
			return
		}
		res, err := o.abi.Unpack("BASE_CURRENCY_UNIT", out)
		if err != nil || len(res) == 0 {
			o.baseUnitErr = fmt.Errorf("unpack BASE_CURRENCY_UNIT: %w", err)
			return
		}
		v, ok := res[0].(*big.Int)
		if !ok || v == nil || v.Sign() <= 0 {
			o.baseUnitErr = fmt.Errorf("invalid BASE_CURRENCY_UNIT")
			return
		}
		o.baseUnit = v
	})
	return o.baseUnit, o.baseUnitErr
}

func (o *AaveOracle) GetPriceUSD(ctx context.Context, token common.Address, blockNumber uint64) (*big.Int, error) {
	data, err := o.abi.Pack("getAssetPrice", token)
	if err != nil {
		return nil, fmt.Errorf("pack getAssetPrice: %w", err)
	}
	var blk *big.Int
	if blockNumber > 0 {
		blk = big.NewInt(int64(blockNumber))
	}
	out, err := o.chain.CallContract(ctx, chain.PackCall(o.address, data), blk)
	if err != nil {
		return nil, fmt.Errorf("getAssetPrice(%s) call: %w", token.Hex(), err)
	}
	res, err := o.abi.Unpack("getAssetPrice", out)
	if err != nil || len(res) == 0 {
		return nil, fmt.Errorf("unpack getAssetPrice: %w", err)
	}
	raw, ok := res[0].(*big.Int)
	if !ok || raw == nil {
		return nil, fmt.Errorf("price is not *big.Int")
	}
	if raw.Sign() <= 0 {
		return nil, fmt.Errorf("non-positive price for %s", token.Hex())
	}

	unit, err := o.baseCurrencyUnit(ctx)
	if err != nil {
		return nil, err
	}
	// Convert raw (in BASE_CURRENCY_UNIT) -> 1e8 USD.
	// price1e8 = raw * 1e8 / BASE_CURRENCY_UNIT
	num := new(big.Int).Mul(raw, big.NewInt(1e8))
	return new(big.Int).Quo(num, unit), nil
}

// BatchGetPrices is an optional optimization used by adapters; falls back to per-asset on error.
func (o *AaveOracle) BatchGetPrices(ctx context.Context, tokens []common.Address, blockNumber uint64) (map[common.Address]*big.Int, error) {
	if len(tokens) == 0 {
		return map[common.Address]*big.Int{}, nil
	}
	data, err := o.abi.Pack("getAssetsPrices", tokens)
	if err != nil {
		return nil, fmt.Errorf("pack getAssetsPrices: %w", err)
	}
	var blk *big.Int
	if blockNumber > 0 {
		blk = big.NewInt(int64(blockNumber))
	}
	out, err := o.chain.CallContract(ctx, chain.PackCall(o.address, data), blk)
	if err != nil {
		return nil, fmt.Errorf("getAssetsPrices call: %w", err)
	}
	res, err := o.abi.Unpack("getAssetsPrices", out)
	if err != nil || len(res) == 0 {
		return nil, fmt.Errorf("unpack getAssetsPrices: %w", err)
	}
	raws, ok := res[0].([]*big.Int)
	if !ok {
		return nil, fmt.Errorf("getAssetsPrices result is not []*big.Int")
	}
	if len(raws) != len(tokens) {
		return nil, fmt.Errorf("getAssetsPrices length mismatch: got %d want %d", len(raws), len(tokens))
	}
	unit, err := o.baseCurrencyUnit(ctx)
	if err != nil {
		return nil, err
	}
	priceCache := make(map[common.Address]*big.Int, len(tokens))
	for i, t := range tokens {
		if raws[i] == nil || raws[i].Sign() <= 0 {
			continue
		}
		num := new(big.Int).Mul(raws[i], big.NewInt(1e8))
		priceCache[t] = new(big.Int).Quo(num, unit)
	}
	return priceCache, nil
}
