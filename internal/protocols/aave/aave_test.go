package aave

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/lending-parser/lending-parser/internal/models"
	"github.com/lending-parser/lending-parser/internal/pricing"
)

// fakeChain implements chain.Chain by dispatching CallContract by (to, selector)
// to handlers the test sets up. It uses the *real* ABIs so we exercise the
// real packing path — only the wire transport is mocked.
type fakeChain struct {
	handlers map[handlerKey]func(input []byte) ([]byte, error)

	poolAddr   common.Address
	dpAddr     common.Address
	oracleAddr common.Address
}

type handlerKey struct {
	to       common.Address
	selector [4]byte
}

func (f *fakeChain) Name() string                                  { return "ethereum" }
func (f *fakeChain) ChainID() uint64                               { return 1 }
func (f *fakeChain) BlockNumber(_ context.Context) (uint64, error) { return 1234, nil }
func (f *fakeChain) Close()                                        {}
func (f *fakeChain) SubscribeHeads(_ context.Context) (<-chan *types.Header, error) {
	return make(chan *types.Header), nil
}
func (f *fakeChain) HeaderByNumber(_ context.Context, _ *big.Int) (*types.Header, error) {
	return &types.Header{Number: big.NewInt(1234), Time: 1_700_000_000}, nil
}
func (f *fakeChain) CallContract(_ context.Context, msg ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	if msg.To == nil || len(msg.Data) < 4 {
		return nil, errors.New("invalid call")
	}
	var sel [4]byte
	copy(sel[:], msg.Data[:4])
	key := handlerKey{to: *msg.To, selector: sel}
	h, ok := f.handlers[key]
	if !ok {
		return nil, errors.New("unhandled call to " + msg.To.Hex())
	}
	return h(msg.Data[4:])
}

// register wires a handler for a given (contract, abi method) using the real ABI.
// The handler returns the *abi-encoded* output of the method.
func (f *fakeChain) register(to common.Address, parsedABI abi.ABI, method string, handler func([]byte) []interface{}) {
	m, ok := parsedABI.Methods[method]
	if !ok {
		panic("no method " + method)
	}
	var sel [4]byte
	copy(sel[:], m.ID)
	f.handlers[handlerKey{to: to, selector: sel}] = func(input []byte) ([]byte, error) {
		outs := handler(input)
		return m.Outputs.Pack(outs...)
	}
}

func newFakeChain() *fakeChain {
	return &fakeChain{
		handlers:   map[handlerKey]func([]byte) ([]byte, error){},
		poolAddr:   common.HexToAddress("0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"),
		dpAddr:     common.HexToAddress("0x7B4EB56E7CD4b454BA8ff71E4518426369a138a3"),
		oracleAddr: common.HexToAddress("0x54586bE62E3c3580375aE3723C145253060Ca0C2"),
	}
}

// TestAave_FetchPositions wires a full happy-path: reserves list, per-user data,
// prices, health factor, ERC20 metadata. Asserts the resulting Position legs.
func TestAave_FetchPositions(t *testing.T) {
	fc := newFakeChain()

	// Parse the real ABIs we ship — same ones the adapter uses.
	poolABI, err := abi.JSON(strings.NewReader(PoolABI))
	require.NoError(t, err)
	dpABI, err := abi.JSON(strings.NewReader(PoolDataProviderABI))
	require.NoError(t, err)
	ercABI, err := abi.JSON(strings.NewReader(ERC20ABI))
	require.NoError(t, err)

	aaveOracleABI, err := abi.JSON(strings.NewReader(`[
		{"inputs":[{"internalType":"address","name":"asset","type":"address"}],"name":"getAssetPrice","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},
		{"inputs":[{"internalType":"address[]","name":"assets","type":"address[]"}],"name":"getAssetsPrices","outputs":[{"internalType":"uint256[]","name":"","type":"uint256[]"}],"stateMutability":"view","type":"function"},
		{"inputs":[],"name":"BASE_CURRENCY_UNIT","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},
		{"inputs":[],"name":"BASE_CURRENCY","outputs":[{"internalType":"address","name":"","type":"address"}],"stateMutability":"view","type":"function"}
	]`))
	require.NoError(t, err)

	// --- Setup deterministic fixtures ---
	usdc := common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48")
	weth := common.HexToAddress("0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2")
	wallet := common.HexToAddress("0x0000000000000000000000000000000000001234")
	reserves := []common.Address{usdc, weth}

	// Pool.getReservesList()
	fc.register(fc.poolAddr, poolABI, "getReservesList", func(_ []byte) []interface{} {
		return []interface{}{reserves}
	})

	// Pool.getUserAccountData(user) — index 5 is healthFactor (1e18 WAD).
	fc.register(fc.poolAddr, poolABI, "getUserAccountData", func(_ []byte) []interface{} {
		two := new(big.Int).Mul(big.NewInt(2), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
		zero := big.NewInt(0)
		return []interface{}{zero, zero, zero, zero, zero, two}
	})

	// PoolDataProvider.getUserReserveData — return USDC debt 500_000000 (500 USDC, 6 dec)
	// and WETH collateral 1e18 (1 WETH, 18 dec).
	fc.register(fc.dpAddr, dpABI, "getUserReserveData", func(input []byte) []interface{} {
		args, err := dpABI.Methods["getUserReserveData"].Inputs.Unpack(input)
		if err != nil {
			panic(err)
		}
		asset := args[0].(common.Address)
		zero := big.NewInt(0)
		// stableRateLastUpdated is uint40 — go-ethereum represents non-power-of-two
		// uint sizes as *big.Int, so we pass big.NewInt(0), not uint64(0).
		switch asset {
		case usdc:
			// no collateral, 500 USDC variableDebt
			return []interface{}{
				zero, zero, big.NewInt(500_000000),
				zero, zero, zero, zero, big.NewInt(0), false,
			}
		case weth:
			// 1 WETH collateral, no debt
			return []interface{}{
				new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil), zero, zero,
				zero, zero, zero, zero, big.NewInt(0), true,
			}
		}
		panic("unexpected asset " + asset.Hex())
	})

	// AaveOracle.BASE_CURRENCY_UNIT = 1e8 (mainnet USD).
	fc.register(fc.oracleAddr, aaveOracleABI, "BASE_CURRENCY_UNIT", func(_ []byte) []interface{} {
		return []interface{}{big.NewInt(1e8)}
	})

	// AaveOracle.getAssetsPrices([USDC, WETH]) = [$1.00, $2500.00] in 1e8.
	fc.register(fc.oracleAddr, aaveOracleABI, "getAssetsPrices", func(_ []byte) []interface{} {
		usdcPrice := big.NewInt(1_0000_0000)    // $1.00
		wethPrice := big.NewInt(2500_0000_0000) // $2500.00
		return []interface{}{[]*big.Int{usdcPrice, wethPrice}}
	})

	// ERC20.decimals & symbol — USDC=6, WETH=18.
	fc.register(usdc, ercABI, "decimals", func(_ []byte) []interface{} { return []interface{}{uint8(6)} })
	fc.register(usdc, ercABI, "symbol", func(_ []byte) []interface{} { return []interface{}{"USDC"} })
	fc.register(weth, ercABI, "decimals", func(_ []byte) []interface{} { return []interface{}{uint8(18)} })
	fc.register(weth, ercABI, "symbol", func(_ []byte) []interface{} { return []interface{}{"WETH"} })

	// --- Construct adapter and exercise it ---
	a, err := New(Options{
		Chain:            fc,
		Network:          "ethereum",
		Pool:             fc.poolAddr,
		PoolDataProvider: fc.dpAddr,
		Oracle:           fc.oracleAddr,
		Logger:           zaptest.NewLogger(t),
		ReserveTTL:       time.Hour,
	})
	require.NoError(t, err)

	positions, err := a.FetchPositions(context.Background(), wallet, 1234)
	require.NoError(t, err)

	// Expected: 2 positions — one collateral leg (WETH) and one debt leg (USDC).
	require.Len(t, positions, 2)

	byKind := map[models.PositionKind]models.Position{}
	for _, p := range positions {
		byKind[p.Kind] = p
	}

	col := byKind[models.KindCollateral]
	require.Equal(t, weth, col.Token)
	require.Equal(t, "WETH", col.TokenSymbol)
	require.Equal(t, uint8(18), col.TokenDecimal)
	// AmountUSD = 1e18 * 2500e8 / 1e18 = 2500e8
	require.Equal(t, "250000000000", col.AmountUSD.String())
	// Health factor = 2e18 propagated to every leg of the same account.
	require.Equal(t, "2000000000000000000", col.HealthFactor.String())

	debt := byKind[models.KindDebt]
	require.Equal(t, usdc, debt.Token)
	require.Equal(t, "USDC", debt.TokenSymbol)
	require.Equal(t, uint8(6), debt.TokenDecimal)
	// AmountUSD = 500e6 * 1e8 / 1e6 = 500e8
	require.Equal(t, "50000000000", debt.AmountUSD.String())
	require.Equal(t, "aave-v3", debt.Protocol)
}

func TestAave_FetchPositions_EmptyWallet(t *testing.T) {
	// Wallet with zero balances on every reserve must return an empty slice
	// and *not* call the oracle (we can't construct a fixture for it here, so
	// asserting "no error + no positions" implicitly enforces that).
	fc := newFakeChain()
	poolABI, _ := abi.JSON(strings.NewReader(PoolABI))
	dpABI, _ := abi.JSON(strings.NewReader(PoolDataProviderABI))

	usdc := common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48")
	fc.register(fc.poolAddr, poolABI, "getReservesList", func(_ []byte) []interface{} {
		return []interface{}{[]common.Address{usdc}}
	})
	fc.register(fc.dpAddr, dpABI, "getUserReserveData", func(_ []byte) []interface{} {
		z := big.NewInt(0)
		return []interface{}{z, z, z, z, z, z, z, big.NewInt(0), false}
	})
	// header() and chainid() are satisfied by the fakeChain methods directly.

	a, err := New(Options{
		Chain:            fc,
		Network:          "ethereum",
		Pool:             fc.poolAddr,
		PoolDataProvider: fc.dpAddr,
		Oracle:           fc.oracleAddr,
		Logger:           zaptest.NewLogger(t),
		ReserveTTL:       time.Hour,
	})
	require.NoError(t, err)
	got, err := a.FetchPositions(context.Background(), common.HexToAddress("0xdead"), 1234)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestComputeAmountUSD(t *testing.T) {
	// Verify the pricing math directly: 1.5 WETH @ $2000 = $3000 in 1e8.
	weth := new(big.Int).Mul(big.NewInt(15), new(big.Int).Exp(big.NewInt(10), big.NewInt(17), nil)) // 1.5e18
	price := big.NewInt(2000_0000_0000)                                                             // $2000 in 1e8
	got := computeAmountUSD(weth, price, 18)
	require.Equal(t, "300000000000", got.String())
}

func TestComputeAmountUSD_NilSafe(t *testing.T) {
	// Adapters call this even when pricing fails — must not panic.
	require.Equal(t, int64(0), computeAmountUSD(nil, big.NewInt(1), 18).Int64())
	require.Equal(t, int64(0), computeAmountUSD(big.NewInt(1), nil, 18).Int64())
}

// Compile-time check: AaveOracle satisfies pricing.Oracle.
var _ pricing.Oracle = (*pricing.AaveOracle)(nil)
