// Package morpho implements protocols.Protocol for Morpho Blue.
//
// Morpho Blue is permissionless: anyone can create a market. There's no
// on-chain "list of all markets" getter, so the adapter expects the operator
// to enumerate which market IDs to monitor in config. This is by design: a
// global scan of CreateMarket events would be wasteful when most wallets only
// participate in a handful of markets.
//
// Health-factor formula (per market):
//
//	maxBorrow_loan = collateral * oraclePrice / 1e36 * lltv / 1e18
//	healthFactor   = maxBorrow_loan / currentBorrowAssets, scaled to 1e18
//
// where oraclePrice is the price of 1 unit of collateral in loan-token units,
// scaled by 1e36 (ORACLE_PRICE_SCALE).
//
// USD pricing of the loan token is taken from the AaveOracle by default — we
// reuse the canonical on-chain price source the rest of the service uses, so
// USD values stay consistent across protocols. An operator can inject a
// different pricing.Oracle to swap that out.
package morpho

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/lending-parser/lending-parser/internal/chain"
	"github.com/lending-parser/lending-parser/internal/models"
	"github.com/lending-parser/lending-parser/internal/pricing"
)

const Name = "morpho-blue"

// OraclePriceScale = 1e36 — see morpho-blue/src/libraries/ConstantsLib.sol
var OraclePriceScale = new(big.Int).Exp(big.NewInt(10), big.NewInt(36), nil)

// WAD = 1e18 — Morpho's LLTV is scaled to WAD.
var WAD = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

type MarketID [32]byte

// MarketConfig is the operator-supplied list of markets to monitor.
type MarketConfig struct {
	ID    MarketID
	Label string
}

// ParseMarketID converts "0x..." to MarketID.
func ParseMarketID(hex string) (MarketID, error) {
	var out MarketID
	b := common.FromHex(hex)
	if len(b) != 32 {
		return out, fmt.Errorf("market id must be 32 bytes, got %d (input=%q)", len(b), hex)
	}
	copy(out[:], b)
	return out, nil
}

type Morpho struct {
	chain   chain.Chain
	network string
	morpho  common.Address
	markets []MarketConfig
	pricing pricing.Oracle // for USD pricing of loan tokens
	log     *zap.Logger

	morphoABI       abi.ABI
	marketOracleABI abi.ABI
	erc20ABI        abi.ABI

	mu             sync.RWMutex
	marketParams   map[MarketID]marketParams
	tokenMetaCache map[common.Address]tokenMeta
}

type marketParams struct {
	loanToken       common.Address
	collateralToken common.Address
	oracle          common.Address
	lltv            *big.Int
}

type tokenMeta struct {
	symbol   string
	decimals uint8
}

type Options struct {
	Chain   chain.Chain
	Network string
	Morpho  common.Address
	Markets []MarketConfig
	// Pricing supplies USD prices for the loan-tokens. Required.
	Pricing pricing.Oracle
	Logger  *zap.Logger
}

func New(opts Options) (*Morpho, error) {
	if opts.Chain == nil {
		return nil, fmt.Errorf("chain is required")
	}
	if opts.Pricing == nil {
		return nil, fmt.Errorf("pricing oracle is required")
	}
	if opts.Logger == nil {
		opts.Logger = zap.NewNop()
	}
	mAbi, err := abi.JSON(strings.NewReader(MorphoABI))
	if err != nil {
		return nil, fmt.Errorf("parse morpho abi: %w", err)
	}
	oAbi, err := abi.JSON(strings.NewReader(MorphoOracleABI))
	if err != nil {
		return nil, fmt.Errorf("parse market oracle abi: %w", err)
	}
	eAbi, err := abi.JSON(strings.NewReader(ERC20ABI))
	if err != nil {
		return nil, fmt.Errorf("parse erc20 abi: %w", err)
	}
	return &Morpho{
		chain:           opts.Chain,
		network:         opts.Network,
		morpho:          opts.Morpho,
		markets:         opts.Markets,
		pricing:         opts.Pricing,
		log:             opts.Logger.With(zap.String("protocol", Name)),
		morphoABI:       mAbi,
		marketOracleABI: oAbi,
		erc20ABI:        eAbi,
		marketParams:    make(map[MarketID]marketParams),
		tokenMetaCache:  make(map[common.Address]tokenMeta),
	}, nil
}

func (m *Morpho) Name() string { return Name }

// FetchPositions returns up to 2 Positions per configured market for the wallet
// (collateral + debt), filtered to non-zero values.
func (m *Morpho) FetchPositions(ctx context.Context, wallet common.Address, blockNumber uint64) ([]models.Position, error) {
	if len(m.markets) == 0 {
		return []models.Position{}, nil
	}

	ts, err := m.blockTimestamp(ctx, blockNumber)
	if err != nil {
		return nil, fmt.Errorf("block timestamp: %w", err)
	}

	type marketResult struct {
		mc        MarketConfig
		params    marketParams
		position  positionData
		marketTot marketTotals
		oracle    *big.Int
		err       error
	}

	results := make([]marketResult, len(m.markets))
	g, gctx := errgroup.WithContext(ctx)
	sem := make(chan struct{}, 6)
	for i, mc := range m.markets {
		i, mc := i, mc
		g.Go(func() error {
			sem <- struct{}{}
			defer func() { <-sem }()

			params, err := m.getMarketParams(gctx, mc.ID, blockNumber)
			if err != nil {
				results[i] = marketResult{mc: mc, err: fmt.Errorf("market params: %w", err)}
				return nil
			}
			pos, err := m.getPosition(gctx, mc.ID, wallet, blockNumber)
			if err != nil {
				results[i] = marketResult{mc: mc, err: fmt.Errorf("position: %w", err)}
				return nil
			}
			if pos.collateral.Sign() == 0 && pos.borrowShares.Sign() == 0 {
				results[i] = marketResult{mc: mc, params: params, position: pos}
				return nil
			}
			tot, err := m.getMarketTotals(gctx, mc.ID, blockNumber)
			if err != nil {
				results[i] = marketResult{mc: mc, params: params, position: pos, err: fmt.Errorf("market totals: %w", err)}
				return nil
			}
			oracle, err := m.getOraclePrice(gctx, params.oracle, blockNumber)
			if err != nil {
				results[i] = marketResult{mc: mc, params: params, position: pos, marketTot: tot, err: fmt.Errorf("oracle price: %w", err)}
				return nil
			}
			results[i] = marketResult{mc: mc, params: params, position: pos, marketTot: tot, oracle: oracle}
			return nil
		})
	}
	_ = g.Wait()

	out := make([]models.Position, 0, len(results)*2)
	for _, r := range results {
		if r.err != nil {
			m.log.Warn("market fetch failed",
				zap.String("market", marketIDToHex(r.mc.ID)),
				zap.String("wallet", wallet.Hex()),
				zap.Error(r.err))
			continue
		}
		if r.position.collateral.Sign() == 0 && r.position.borrowShares.Sign() == 0 {
			continue
		}

		loanMeta, _ := m.getTokenMeta(ctx, r.params.loanToken)
		collMeta, _ := m.getTokenMeta(ctx, r.params.collateralToken)

		// USD pricing: prefer the loan token (debt is denominated there);
		// collateral is converted via the market oracle.
		loanPriceUSD, perr := m.pricing.GetPriceUSD(ctx, r.params.loanToken, blockNumber)
		if perr != nil {
			m.log.Warn("loan token USD price failed",
				zap.String("token", r.params.loanToken.Hex()),
				zap.Error(perr))
			loanPriceUSD = big.NewInt(0)
		}
		// collateral price in loan-token, then convert to USD:
		//   collateral_per_loan = oracle / 1e36 (in loan-token / collateral-token)
		//   collateralPriceUSD  = oracle * loanPriceUSD / 1e36
		// but careful with token-decimal scaling for the actual amount math —
		// we keep PriceUSD as $ per 1 token (scaled 1e8).
		collPriceUSD := big.NewInt(0)
		if r.oracle != nil && loanPriceUSD.Sign() > 0 {
			// Oracle returns price of `1 unit of collateral` (10^collDec) in
			// `loanToken units (10^loanDec)`, scaled by 1e36. To get USD per 1
			// whole collateral token: multiply by loan USD price (1e8 / 10^loanDec)
			// and undo the 1e36 scale. The 10^loanDec cancels with itself because
			// loanPriceUSD is "per whole loan token", scaling already by 10^loanDec
			// when we convert amounts; here we just produce USD-per-whole-collateral:
			//
			//   collPriceUSD_1e8 = oracle * loanPriceUSD_1e8 / 1e36
			//                    * 10^collDec / 10^loanDec
			//
			// The collDec/loanDec adjustment moves us from "per smallest-unit"
			// to "per whole token", matching loanPriceUSD's convention.
			num := new(big.Int).Mul(r.oracle, loanPriceUSD)
			collPriceUSD = new(big.Int).Quo(num, OraclePriceScale)
			if collMeta.decimals != loanMeta.decimals {
				if collMeta.decimals > loanMeta.decimals {
					mul := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(collMeta.decimals-loanMeta.decimals)), nil)
					collPriceUSD.Mul(collPriceUSD, mul)
				} else {
					div := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(loanMeta.decimals-collMeta.decimals)), nil)
					collPriceUSD.Quo(collPriceUSD, div)
				}
			}
		}

		// Borrow assets owed by user (shares -> assets, rounded up like Morpho does):
		//   borrowAssets = ceilDiv(shares * totalBorrowAssets, totalBorrowShares)
		borrowAssets := big.NewInt(0)
		if r.position.borrowShares.Sign() > 0 && r.marketTot.totalBorrowShares.Sign() > 0 {
			num := new(big.Int).Mul(r.position.borrowShares, r.marketTot.totalBorrowAssets)
			// ceil division
			one := big.NewInt(1)
			borrowAssets = new(big.Int).Add(num, new(big.Int).Sub(r.marketTot.totalBorrowShares, one))
			borrowAssets.Quo(borrowAssets, r.marketTot.totalBorrowShares)
		}

		// Health factor (1e18-scaled).
		hf := computeHealthFactor(r.position.collateral, r.oracle, r.params.lltv, borrowAssets)
		marketID := marketIDToHex(r.mc.ID)

		// Emit collateral leg.
		if r.position.collateral.Sign() > 0 {
			pos := models.Position{
				Protocol:        Name,
				Network:         m.network,
				ChainID:         m.chain.ChainID(),
				Wallet:          wallet,
				Market:          marketID,
				Kind:            models.KindCollateral,
				Token:           r.params.collateralToken,
				TokenSymbol:     collMeta.symbol,
				TokenDecimal:    collMeta.decimals,
				CollateralToken: r.params.collateralToken,
				DebtToken:       r.params.loanToken,
				Amount:          new(big.Int).Set(r.position.collateral),
				PriceUSD:        new(big.Int).Set(collPriceUSD),
				HealthFactor:    new(big.Int).Set(hf),
				BlockNumber:     blockNumber,
				Timestamp:       ts,
			}
			pos.AmountUSD = mulDivPow10(r.position.collateral, collPriceUSD, collMeta.decimals)
			out = append(out, pos)
		}

		// Emit debt leg.
		if borrowAssets.Sign() > 0 {
			pos := models.Position{
				Protocol:        Name,
				Network:         m.network,
				ChainID:         m.chain.ChainID(),
				Wallet:          wallet,
				Market:          marketID,
				Kind:            models.KindDebt,
				Token:           r.params.loanToken,
				TokenSymbol:     loanMeta.symbol,
				TokenDecimal:    loanMeta.decimals,
				CollateralToken: r.params.collateralToken,
				DebtToken:       r.params.loanToken,
				Amount:          new(big.Int).Set(borrowAssets),
				PriceUSD:        new(big.Int).Set(loanPriceUSD),
				HealthFactor:    new(big.Int).Set(hf),
				BlockNumber:     blockNumber,
				Timestamp:       ts,
			}
			pos.AmountUSD = mulDivPow10(borrowAssets, loanPriceUSD, loanMeta.decimals)
			out = append(out, pos)
		}
	}
	return out, nil
}

// computeHealthFactor returns a WAD-scaled health factor (1.0 -> 1e18).
// When debt is zero we return math.MaxUint256 in a big.Int — same convention as Aave.
func computeHealthFactor(collateral, oraclePrice, lltv, borrowAssets *big.Int) *big.Int {
	if borrowAssets == nil || borrowAssets.Sign() == 0 {
		// "infinite" — clamp to a large sentinel matching Aave's convention.
		return new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	}
	if collateral == nil || oraclePrice == nil || lltv == nil || collateral.Sign() == 0 {
		return big.NewInt(0)
	}
	// maxBorrow_loan = collateral * oraclePrice / 1e36 * lltv / 1e18
	num := new(big.Int).Mul(collateral, oraclePrice)
	num.Quo(num, OraclePriceScale)
	num.Mul(num, lltv)
	maxBorrow := new(big.Int).Quo(num, WAD)
	// hf = maxBorrow * 1e18 / borrow
	hfNum := new(big.Int).Mul(maxBorrow, WAD)
	return new(big.Int).Quo(hfNum, borrowAssets)
}

// mulDivPow10 = amount * price / 10^decimals, returning a 1e8-scaled USD value.
func mulDivPow10(amount, price *big.Int, decimals uint8) *big.Int {
	if amount == nil || price == nil || amount.Sign() == 0 || price.Sign() == 0 {
		return big.NewInt(0)
	}
	denom := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	num := new(big.Int).Mul(amount, price)
	return new(big.Int).Quo(num, denom)
}

// --- on-chain calls ---

type positionData struct {
	supplyShares *big.Int
	borrowShares *big.Int
	collateral   *big.Int
}

type marketTotals struct {
	totalSupplyAssets *big.Int
	totalSupplyShares *big.Int
	totalBorrowAssets *big.Int
	totalBorrowShares *big.Int
}

func (m *Morpho) getMarketParams(ctx context.Context, id MarketID, blockNumber uint64) (marketParams, error) {
	m.mu.RLock()
	if mp, ok := m.marketParams[id]; ok {
		m.mu.RUnlock()
		return mp, nil
	}
	m.mu.RUnlock()

	data, err := m.morphoABI.Pack("idToMarketParams", [32]byte(id))
	if err != nil {
		return marketParams{}, fmt.Errorf("pack: %w", err)
	}
	out, err := m.chain.CallContract(ctx, chain.PackCall(m.morpho, data), bigBlock(blockNumber))
	if err != nil {
		return marketParams{}, fmt.Errorf("call: %w", err)
	}
	res, err := m.morphoABI.Unpack("idToMarketParams", out)
	if err != nil || len(res) < 5 {
		return marketParams{}, fmt.Errorf("unpack: %w", err)
	}
	mp := marketParams{
		loanToken:       res[0].(common.Address),
		collateralToken: res[1].(common.Address),
		oracle:          res[2].(common.Address),
		lltv:            res[4].(*big.Int),
	}
	if mp.loanToken == (common.Address{}) && mp.collateralToken == (common.Address{}) {
		return marketParams{}, fmt.Errorf("market %s does not exist or is empty", marketIDToHex(id))
	}
	m.mu.Lock()
	m.marketParams[id] = mp
	m.mu.Unlock()
	return mp, nil
}

func (m *Morpho) getPosition(ctx context.Context, id MarketID, user common.Address, blockNumber uint64) (positionData, error) {
	data, err := m.morphoABI.Pack("position", [32]byte(id), user)
	if err != nil {
		return positionData{}, fmt.Errorf("pack: %w", err)
	}
	out, err := m.chain.CallContract(ctx, chain.PackCall(m.morpho, data), bigBlock(blockNumber))
	if err != nil {
		return positionData{}, fmt.Errorf("call: %w", err)
	}
	res, err := m.morphoABI.Unpack("position", out)
	if err != nil || len(res) < 3 {
		return positionData{}, fmt.Errorf("unpack: %w", err)
	}
	// supplyShares is uint256; borrowShares & collateral are uint128 — both decode as *big.Int.
	return positionData{
		supplyShares: res[0].(*big.Int),
		borrowShares: res[1].(*big.Int),
		collateral:   res[2].(*big.Int),
	}, nil
}

func (m *Morpho) getMarketTotals(ctx context.Context, id MarketID, blockNumber uint64) (marketTotals, error) {
	data, err := m.morphoABI.Pack("market", [32]byte(id))
	if err != nil {
		return marketTotals{}, fmt.Errorf("pack: %w", err)
	}
	out, err := m.chain.CallContract(ctx, chain.PackCall(m.morpho, data), bigBlock(blockNumber))
	if err != nil {
		return marketTotals{}, fmt.Errorf("call: %w", err)
	}
	res, err := m.morphoABI.Unpack("market", out)
	if err != nil || len(res) < 4 {
		return marketTotals{}, fmt.Errorf("unpack: %w", err)
	}
	return marketTotals{
		totalSupplyAssets: res[0].(*big.Int),
		totalSupplyShares: res[1].(*big.Int),
		totalBorrowAssets: res[2].(*big.Int),
		totalBorrowShares: res[3].(*big.Int),
	}, nil
}

func (m *Morpho) getOraclePrice(ctx context.Context, oracle common.Address, blockNumber uint64) (*big.Int, error) {
	data, err := m.marketOracleABI.Pack("price")
	if err != nil {
		return nil, fmt.Errorf("pack price: %w", err)
	}
	out, err := m.chain.CallContract(ctx, chain.PackCall(oracle, data), bigBlock(blockNumber))
	if err != nil {
		return nil, fmt.Errorf("call price: %w", err)
	}
	res, err := m.marketOracleABI.Unpack("price", out)
	if err != nil || len(res) == 0 {
		return nil, fmt.Errorf("unpack price: %w", err)
	}
	p, ok := res[0].(*big.Int)
	if !ok || p == nil {
		return nil, fmt.Errorf("price not *big.Int")
	}
	return p, nil
}

func (m *Morpho) getTokenMeta(ctx context.Context, token common.Address) (tokenMeta, error) {
	m.mu.RLock()
	if t, ok := m.tokenMetaCache[token]; ok {
		m.mu.RUnlock()
		return t, nil
	}
	m.mu.RUnlock()

	var meta tokenMeta
	if data, err := m.erc20ABI.Pack("decimals"); err == nil {
		if out, err := m.chain.CallContract(ctx, chain.PackCall(token, data), nil); err == nil {
			if res, err := m.erc20ABI.Unpack("decimals", out); err == nil && len(res) > 0 {
				meta.decimals, _ = res[0].(uint8)
			}
		}
	}
	if data, err := m.erc20ABI.Pack("symbol"); err == nil {
		if out, err := m.chain.CallContract(ctx, chain.PackCall(token, data), nil); err == nil {
			if res, err := m.erc20ABI.Unpack("symbol", out); err == nil && len(res) > 0 {
				meta.symbol, _ = res[0].(string)
			}
		}
	}
	m.mu.Lock()
	m.tokenMetaCache[token] = meta
	m.mu.Unlock()
	return meta, nil
}

func (m *Morpho) blockTimestamp(ctx context.Context, blockNumber uint64) (time.Time, error) {
	h, err := m.chain.HeaderByNumber(ctx, bigBlock(blockNumber))
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(int64(h.Time), 0).UTC(), nil
}

func bigBlock(n uint64) *big.Int {
	if n == 0 {
		return nil
	}
	return new(big.Int).SetUint64(n)
}

func marketIDToHex(id MarketID) string {
	return "0x" + common.Bytes2Hex(id[:])
}
