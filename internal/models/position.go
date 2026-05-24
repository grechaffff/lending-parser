// Package models contains the core domain types used across the service.
//
// A Position is the canonical record of a wallet's lending exposure inside a
// particular protocol market at a specific block. The same wallet can have
// multiple Positions in the same protocol (one per market/reserve/vault), and
// even multiple Positions in the same market when the market exposes both a
// collateral leg and a debt leg.
package models

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// PositionKind distinguishes the side of a market a wallet is on.
//
// Aave v3 lets a wallet supply (collateral) and borrow (debt) from the same
// reserve at the same time, so we emit one record per non-zero leg.
// Morpho Blue uses isolated markets: a wallet typically has collateral in the
// collateral token and debt in the loan token of the same market.
type PositionKind string

const (
	KindCollateral PositionKind = "collateral"
	KindDebt       PositionKind = "debt"
)

// Position is the unit of work we emit on every block.
//
// All raw on-chain amounts are kept as *big.Int with the token's native
// decimals; conversion to a human-readable USD value is computed from
// PriceUSD * Amount and stored in AmountUSD for convenience.
type Position struct {
	// Static identifiers — what + where.
	Protocol     string         // e.g. "aave-v3" or "morpho-blue"
	Network      string         // e.g. "ethereum"
	ChainID      uint64         // EVM chain id
	Wallet       common.Address // user
	Market       string         // pool / reserve / vault / market id (hex string)
	Kind         PositionKind   // collateral or debt
	Token        common.Address // the asset address of THIS leg
	TokenSymbol  string         // best-effort symbol (may be empty if not resolved)
	TokenDecimal uint8          // ERC-20 decimals (best-effort)

	// What the wallet looks like on the other side of the market.
	// Useful for understanding the position at a glance even when only
	// one record is rendered (e.g. "USDC debt against WETH collateral").
	CollateralToken common.Address
	DebtToken       common.Address

	// Sizing and pricing, snapshotted at BlockNumber.
	// Amount is the position size in token base units (raw on-chain value).
	// PriceUSD is the per-token price scaled to 1e8 (Chainlink/Aave style)
	// so we never lose precision storing it as *big.Int.
	Amount   *big.Int
	PriceUSD *big.Int // price with 8 decimals — i.e. $1.00 = 1e8

	// AmountUSD = Amount * PriceUSD / 10^TokenDecimal — stored with 8 decimals.
	AmountUSD *big.Int

	// HealthFactor is the user-level liquidation health, scaled by 1e18 (WAD).
	// Same number across every Position belonging to the same (protocol,wallet,market)
	// because liquidation is decided per-account in Aave and per-position in Morpho.
	HealthFactor *big.Int

	// When this snapshot was taken.
	BlockNumber uint64
	Timestamp   time.Time
}

// Wallet is a lightweight ref used by storage and APIs.
type Wallet struct {
	Address common.Address
	Label   string // optional human label from config
}
