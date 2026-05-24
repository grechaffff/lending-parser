package morpho

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseMarketID(t *testing.T) {
	hex := "0xc54d7acf14de29e0e5527cabd7a576506870346a78a11a6762e2cca66322ec41"
	id, err := ParseMarketID(hex)
	require.NoError(t, err)
	// First byte 0xc5 should land in id[0].
	require.Equal(t, byte(0xc5), id[0])
	require.Equal(t, byte(0x41), id[31])
}

func TestParseMarketID_BadLength(t *testing.T) {
	_, err := ParseMarketID("0xdeadbeef")
	require.Error(t, err)
	require.Contains(t, err.Error(), "32 bytes")
}

func TestComputeHealthFactor_ZeroDebtSentinel(t *testing.T) {
	// Morpho uses Aave's convention: when the wallet has no debt, HF is "infinite".
	// We return MaxUint256 so consumers know to treat the position as safe.
	hf := computeHealthFactor(big.NewInt(1e18), OraclePriceScale, WAD, big.NewInt(0))
	max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	require.Equal(t, max.Cmp(hf), 0)
}

func TestComputeHealthFactor_ZeroCollateral(t *testing.T) {
	// Debt with no collateral -> immediately liquidatable -> HF = 0.
	hf := computeHealthFactor(big.NewInt(0), OraclePriceScale, WAD, big.NewInt(1e18))
	require.Equal(t, int64(0), hf.Int64())
}

func TestComputeHealthFactor_Math(t *testing.T) {
	// Concrete worked example:
	//   collateral      = 2e18  (2 tokens)
	//   oraclePrice     = 1e36  (1:1 in loan-units, scaled by 1e36 per Morpho spec)
	//   lltv            = 0.8e18 (80%)
	//   borrowAssets    = 1e18  (1 loan token owed)
	//
	//   maxBorrow = 2e18 * 1e36 / 1e36 * 0.8e18 / 1e18 = 1.6e18
	//   hf        = 1.6e18 * 1e18 / 1e18 = 1.6e18
	collateral := new(big.Int).Mul(big.NewInt(2), WAD)                             // 2e18
	oracle := new(big.Int).Set(OraclePriceScale)                                   // 1e36
	lltv := new(big.Int).Mul(big.NewInt(8), new(big.Int).Quo(WAD, big.NewInt(10))) // 0.8e18
	borrow := new(big.Int).Set(WAD)                                                // 1e18

	hf := computeHealthFactor(collateral, oracle, lltv, borrow)
	expected := new(big.Int).Mul(big.NewInt(16), new(big.Int).Quo(WAD, big.NewInt(10))) // 1.6e18
	require.Equal(t, expected.String(), hf.String())
}

func TestMulDivPow10(t *testing.T) {
	// 500 USDC (6 dec) * $1.00 (1e8) / 1e6 = $500 (1e8 = 500_0000_0000)
	amount := big.NewInt(500_000000)
	price := big.NewInt(1_0000_0000)
	got := mulDivPow10(amount, price, 6)
	require.Equal(t, "50000000000", got.String())
}

func TestMulDivPow10_NilSafe(t *testing.T) {
	require.Equal(t, int64(0), mulDivPow10(nil, big.NewInt(1), 18).Int64())
	require.Equal(t, int64(0), mulDivPow10(big.NewInt(1), nil, 18).Int64())
	require.Equal(t, int64(0), mulDivPow10(big.NewInt(0), big.NewInt(1), 18).Int64())
}
