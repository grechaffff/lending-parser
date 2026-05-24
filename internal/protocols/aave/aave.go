// Package aave implements protocols.Protocol for Aave v3.
//
// Reading positions on Aave v3 requires three hops:
//  1. Pool.getReservesList()                      — all reserves on the pool
//  2. PoolDataProvider.getUserReserveData(a, u)  — per-asset balances for the user
//  3. Pool.getUserAccountData(u)                  — account-level health factor
//
// Per asset we then resolve symbol/decimals from the underlying ERC-20 and ask
// AaveOracle for a USD price. To keep RPC pressure manageable on a public node
// we cache reserves list and ERC-20 metadata across blocks (immutable once a
// reserve is listed) and only fetch user-data per call.
package aave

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

const Name = "aave-v3"

// Aave is the Protocol adapter. Construct with New, share across goroutines.
type Aave struct {
	chain    chain.Chain
	network  string
	pool     common.Address
	dataProv common.Address
	oracle   *pricing.AaveOracle
	pricing  pricing.Oracle // usually equals oracle, but injectable for tests
	log      *zap.Logger

	poolABI         abi.ABI
	dataProviderABI abi.ABI
	erc20ABI        abi.ABI

	// reserves list rarely changes; refresh every reserveTTL.
	mu             sync.RWMutex
	reserves       []common.Address
	reservesAt     time.Time
	reserveTTL     time.Duration
	tokenMetaCache map[common.Address]tokenMeta
}

type tokenMeta struct {
	symbol   string
	decimals uint8
}

type Options struct {
	Chain            chain.Chain
	Network          string
	Pool             common.Address
	PoolDataProvider common.Address
	Oracle           common.Address
	Logger           *zap.Logger
	// PricingOverride lets tests inject a pre-built Oracle (e.g. a MultiOracle).
	// When nil, we use the AaveOracle directly — the canonical on-chain source.
	PricingOverride pricing.Oracle
	// ReserveTTL controls how often the reserves list is refreshed.
	// Zero means 10 minutes (default).
	ReserveTTL time.Duration
}

func New(opts Options) (*Aave, error) {
	if opts.Chain == nil {
		return nil, fmt.Errorf("chain is required")
	}
	if opts.Logger == nil {
		opts.Logger = zap.NewNop()
	}
	if opts.ReserveTTL == 0 {
		opts.ReserveTTL = 10 * time.Minute
	}

	poolAbi, err := abi.JSON(strings.NewReader(PoolABI))
	if err != nil {
		return nil, fmt.Errorf("parse pool abi: %w", err)
	}
	dpAbi, err := abi.JSON(strings.NewReader(PoolDataProviderABI))
	if err != nil {
		return nil, fmt.Errorf("parse pool data provider abi: %w", err)
	}
	ercAbi, err := abi.JSON(strings.NewReader(ERC20ABI))
	if err != nil {
		return nil, fmt.Errorf("parse erc20 abi: %w", err)
	}

	o, err := pricing.NewAaveOracle(opts.Chain, opts.Oracle)
	if err != nil {
		return nil, fmt.Errorf("build aave oracle: %w", err)
	}
	priceSrc := pricing.Oracle(o)
	if opts.PricingOverride != nil {
		priceSrc = opts.PricingOverride
	}

	return &Aave{
		chain:           opts.Chain,
		network:         opts.Network,
		pool:            opts.Pool,
		dataProv:        opts.PoolDataProvider,
		oracle:          o,
		pricing:         priceSrc,
		log:             opts.Logger.With(zap.String("protocol", Name)),
		poolABI:         poolAbi,
		dataProviderABI: dpAbi,
		erc20ABI:        ercAbi,
		reserveTTL:      opts.ReserveTTL,
		tokenMetaCache:  make(map[common.Address]tokenMeta),
	}, nil
}

func (a *Aave) Name() string { return Name }

// FetchPositions returns every non-zero collateral and debt leg the wallet has on Aave v3.
//
// Steps:
//  1. Load the reserves list (cached).
//  2. Fan-out: for each reserve, call getUserReserveData in parallel.
//  3. Skip reserves with zero balance + zero debt.
//  4. For surviving reserves, parallelize price fetch + token metadata.
//  5. Get user-level health factor from the Pool.
//  6. Emit one Position per non-zero leg.
//
// Returns an empty slice (not nil) when the wallet has no positions.
func (a *Aave) FetchPositions(ctx context.Context, wallet common.Address, blockNumber uint64) ([]models.Position, error) {
	reserves, err := a.getReserves(ctx, blockNumber)
	if err != nil {
		return nil, fmt.Errorf("get reserves: %w", err)
	}
	if len(reserves) == 0 {
		return []models.Position{}, nil
	}

	// Block timestamp — used in every Position. One call per FetchPositions.
	ts, err := a.blockTimestamp(ctx, blockNumber)
	if err != nil {
		return nil, fmt.Errorf("get block timestamp: %w", err)
	}

	// Step 2: per-reserve user data, in parallel but bounded.
	type rdResult struct {
		reserve common.Address
		data    userReserveData
		err     error
	}
	results := make([]rdResult, len(reserves))
	g, gctx := errgroup.WithContext(ctx)
	// Bound concurrency so we don't melt public RPCs.
	sem := make(chan struct{}, 6)
	for i, r := range reserves {
		i, r := i, r
		g.Go(func() error {
			sem <- struct{}{}
			defer func() { <-sem }()
			d, err := a.getUserReserveData(gctx, r, wallet, blockNumber)
			results[i] = rdResult{reserve: r, data: d, err: err}
			return nil // collect errors per-reserve, don't abort siblings
		})
	}
	_ = g.Wait() // we never return non-nil from goroutines above

	// Filter out empty positions; price only what's needed.
	var needed []common.Address
	type keep struct {
		reserve common.Address
		data    userReserveData
	}
	var keeps []keep
	for _, r := range results {
		if r.err != nil {
			// Individual reserve failures are logged and skipped — partial data
			// is better than aborting the whole wallet.
			a.log.Warn("getUserReserveData failed",
				zap.String("reserve", r.reserve.Hex()),
				zap.String("wallet", wallet.Hex()),
				zap.Error(r.err))
			continue
		}
		if r.data.collateral.Sign() == 0 && r.data.stableDebt.Sign() == 0 && r.data.variableDebt.Sign() == 0 {
			continue
		}
		needed = append(needed, r.reserve)
		keeps = append(keeps, keep{r.reserve, r.data})
	}

	if len(needed) == 0 {
		return []models.Position{}, nil
	}

	// Step 4a: batch prices via the oracle in one call when possible.
	prices, err := a.oracle.BatchGetPrices(ctx, needed, blockNumber)
	if err != nil {
		// Fall back to per-asset pricing via injected Oracle (could be a multi-source).
		a.log.Warn("batch price failed, falling back to per-asset", zap.Error(err))
		prices = make(map[common.Address]*big.Int, len(needed))
		for _, t := range needed {
			p, perr := a.pricing.GetPriceUSD(ctx, t, blockNumber)
			if perr != nil {
				a.log.Warn("price fetch failed", zap.String("token", t.Hex()), zap.Error(perr))
				continue
			}
			prices[t] = p
		}
	}

	// Step 4b: token metadata (symbol/decimals) in parallel, with caching.
	metaG, metaCtx := errgroup.WithContext(ctx)
	for _, t := range needed {
		t := t
		metaG.Go(func() error {
			_, _ = a.getTokenMeta(metaCtx, t)
			return nil
		})
	}
	_ = metaG.Wait()

	// Step 5: health factor (account-level, single call).
	hf, err := a.getHealthFactor(ctx, wallet, blockNumber)
	if err != nil {
		return nil, fmt.Errorf("get health factor: %w", err)
	}

	// Step 6: shape into Position list.
	positions := make([]models.Position, 0, len(keeps)*2)
	for _, k := range keeps {
		meta, _ := a.getTokenMeta(ctx, k.reserve) // cached by now
		price := prices[k.reserve]
		marketID := strings.ToLower(a.pool.Hex())

		if k.data.collateral.Sign() > 0 {
			positions = append(positions, a.buildPosition(
				wallet, k.reserve, models.KindCollateral, k.data.collateral,
				k.reserve, common.Address{}, meta, price, hf, blockNumber, ts, marketID,
			))
		}
		totalDebt := new(big.Int).Add(k.data.stableDebt, k.data.variableDebt)
		if totalDebt.Sign() > 0 {
			positions = append(positions, a.buildPosition(
				wallet, k.reserve, models.KindDebt, totalDebt,
				common.Address{}, k.reserve, meta, price, hf, blockNumber, ts, marketID,
			))
		}
	}
	return positions, nil
}

func (a *Aave) buildPosition(
	wallet, token common.Address, kind models.PositionKind, amount *big.Int,
	collateral, debt common.Address, meta tokenMeta, price *big.Int, hf *big.Int,
	block uint64, ts time.Time, market string,
) models.Position {
	pos := models.Position{
		Protocol:        Name,
		Network:         a.network,
		ChainID:         a.chain.ChainID(),
		Wallet:          wallet,
		Market:          market,
		Kind:            kind,
		Token:           token,
		TokenSymbol:     meta.symbol,
		TokenDecimal:    meta.decimals,
		CollateralToken: collateral,
		DebtToken:       debt,
		Amount:          new(big.Int).Set(amount),
		PriceUSD:        bigOrZero(price),
		HealthFactor:    bigOrZero(hf),
		BlockNumber:     block,
		Timestamp:       ts,
	}
	pos.AmountUSD = computeAmountUSD(amount, price, meta.decimals)
	return pos
}

// computeAmountUSD = amount * price / 10^decimals, all in 1e8 USD.
// Returns nil-safe zero if any input is missing.
func computeAmountUSD(amount, price *big.Int, decimals uint8) *big.Int {
	if amount == nil || price == nil {
		return big.NewInt(0)
	}
	denom := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	num := new(big.Int).Mul(amount, price)
	return new(big.Int).Quo(num, denom)
}

func bigOrZero(v *big.Int) *big.Int {
	if v == nil {
		return big.NewInt(0)
	}
	return new(big.Int).Set(v)
}

// --- on-chain calls ---

type userReserveData struct {
	collateral   *big.Int
	stableDebt   *big.Int
	variableDebt *big.Int
}

func (a *Aave) getReserves(ctx context.Context, blockNumber uint64) ([]common.Address, error) {
	a.mu.RLock()
	if time.Since(a.reservesAt) < a.reserveTTL && len(a.reserves) > 0 {
		out := append([]common.Address(nil), a.reserves...)
		a.mu.RUnlock()
		return out, nil
	}
	a.mu.RUnlock()

	data, err := a.poolABI.Pack("getReservesList")
	if err != nil {
		return nil, fmt.Errorf("pack getReservesList: %w", err)
	}
	out, err := a.chain.CallContract(ctx, chain.PackCall(a.pool, data), bigBlock(blockNumber))
	if err != nil {
		return nil, fmt.Errorf("call getReservesList: %w", err)
	}
	res, err := a.poolABI.Unpack("getReservesList", out)
	if err != nil || len(res) == 0 {
		return nil, fmt.Errorf("unpack getReservesList: %w", err)
	}
	list, ok := res[0].([]common.Address)
	if !ok {
		return nil, fmt.Errorf("getReservesList returned unexpected type")
	}

	a.mu.Lock()
	a.reserves = append([]common.Address(nil), list...)
	a.reservesAt = time.Now()
	a.mu.Unlock()
	return list, nil
}

func (a *Aave) getUserReserveData(ctx context.Context, asset, user common.Address, blockNumber uint64) (userReserveData, error) {
	data, err := a.dataProviderABI.Pack("getUserReserveData", asset, user)
	if err != nil {
		return userReserveData{}, fmt.Errorf("pack: %w", err)
	}
	out, err := a.chain.CallContract(ctx, chain.PackCall(a.dataProv, data), bigBlock(blockNumber))
	if err != nil {
		return userReserveData{}, fmt.Errorf("call: %w", err)
	}
	res, err := a.dataProviderABI.Unpack("getUserReserveData", out)
	if err != nil {
		return userReserveData{}, fmt.Errorf("unpack: %w", err)
	}
	if len(res) < 3 {
		return userReserveData{}, fmt.Errorf("unexpected response length %d", len(res))
	}
	col, _ := res[0].(*big.Int)
	sd, _ := res[1].(*big.Int)
	vd, _ := res[2].(*big.Int)
	if col == nil || sd == nil || vd == nil {
		return userReserveData{}, fmt.Errorf("nil amounts in user reserve data")
	}
	return userReserveData{collateral: col, stableDebt: sd, variableDebt: vd}, nil
}

func (a *Aave) getHealthFactor(ctx context.Context, user common.Address, blockNumber uint64) (*big.Int, error) {
	data, err := a.poolABI.Pack("getUserAccountData", user)
	if err != nil {
		return nil, fmt.Errorf("pack getUserAccountData: %w", err)
	}
	out, err := a.chain.CallContract(ctx, chain.PackCall(a.pool, data), bigBlock(blockNumber))
	if err != nil {
		return nil, fmt.Errorf("call getUserAccountData: %w", err)
	}
	res, err := a.poolABI.Unpack("getUserAccountData", out)
	if err != nil || len(res) < 6 {
		return nil, fmt.Errorf("unpack getUserAccountData: %w", err)
	}
	hf, ok := res[5].(*big.Int)
	if !ok || hf == nil {
		return nil, fmt.Errorf("healthFactor not *big.Int")
	}
	return hf, nil
}

func (a *Aave) getTokenMeta(ctx context.Context, token common.Address) (tokenMeta, error) {
	a.mu.RLock()
	if m, ok := a.tokenMetaCache[token]; ok {
		a.mu.RUnlock()
		return m, nil
	}
	a.mu.RUnlock()

	var (
		sym string
		dec uint8
	)
	// decimals — required for amount math; failure aborts.
	{
		data, err := a.erc20ABI.Pack("decimals")
		if err != nil {
			return tokenMeta{}, fmt.Errorf("pack decimals: %w", err)
		}
		out, err := a.chain.CallContract(ctx, chain.PackCall(token, data), nil)
		if err != nil {
			return tokenMeta{}, fmt.Errorf("call decimals: %w", err)
		}
		res, err := a.erc20ABI.Unpack("decimals", out)
		if err == nil && len(res) > 0 {
			dec, _ = res[0].(uint8)
		}
	}
	// symbol — best-effort. Some tokens return bytes32 instead of string; we just
	// log and continue.
	{
		data, err := a.erc20ABI.Pack("symbol")
		if err == nil {
			out, callErr := a.chain.CallContract(ctx, chain.PackCall(token, data), nil)
			if callErr == nil {
				res, decErr := a.erc20ABI.Unpack("symbol", out)
				if decErr == nil && len(res) > 0 {
					sym, _ = res[0].(string)
				}
			}
		}
	}

	m := tokenMeta{symbol: sym, decimals: dec}
	a.mu.Lock()
	a.tokenMetaCache[token] = m
	a.mu.Unlock()
	return m, nil
}

func (a *Aave) blockTimestamp(ctx context.Context, blockNumber uint64) (time.Time, error) {
	h, err := a.chain.HeaderByNumber(ctx, bigBlock(blockNumber))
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
