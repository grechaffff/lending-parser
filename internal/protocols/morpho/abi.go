package morpho

// Morpho Blue ABI subset.
//
// Morpho Blue is a singleton contract that hosts isolated markets identified
// by a bytes32 id. The interesting reads are:
//   - position(id, user)           — supplyShares, borrowShares, collateral
//   - market(id)                   — totals incl. lastUpdate & fee (for accrual math)
//   - idToMarketParams(id)         — (loanToken, collateralToken, oracle, irm, lltv)
//
// Each market has its own oracle exposing a single `price()` view that returns
// the price of 1 unit of collateral expressed in loan token, scaled by 1e36
// (the "ORACLE_PRICE_SCALE" constant from morpho-blue).

const MorphoABI = `[
  {"inputs":[{"internalType":"bytes32","name":"id","type":"bytes32"},{"internalType":"address","name":"user","type":"address"}],"name":"position","outputs":[
     {"internalType":"uint256","name":"supplyShares","type":"uint256"},
     {"internalType":"uint128","name":"borrowShares","type":"uint128"},
     {"internalType":"uint128","name":"collateral","type":"uint128"}
  ],"stateMutability":"view","type":"function"},
  {"inputs":[{"internalType":"bytes32","name":"id","type":"bytes32"}],"name":"market","outputs":[
     {"internalType":"uint128","name":"totalSupplyAssets","type":"uint128"},
     {"internalType":"uint128","name":"totalSupplyShares","type":"uint128"},
     {"internalType":"uint128","name":"totalBorrowAssets","type":"uint128"},
     {"internalType":"uint128","name":"totalBorrowShares","type":"uint128"},
     {"internalType":"uint128","name":"lastUpdate","type":"uint128"},
     {"internalType":"uint128","name":"fee","type":"uint128"}
  ],"stateMutability":"view","type":"function"},
  {"inputs":[{"internalType":"bytes32","name":"id","type":"bytes32"}],"name":"idToMarketParams","outputs":[
     {"internalType":"address","name":"loanToken","type":"address"},
     {"internalType":"address","name":"collateralToken","type":"address"},
     {"internalType":"address","name":"oracle","type":"address"},
     {"internalType":"address","name":"irm","type":"address"},
     {"internalType":"uint256","name":"lltv","type":"uint256"}
  ],"stateMutability":"view","type":"function"}
]`

// MorphoOracleABI — one function, price scaled by 1e36 (ORACLE_PRICE_SCALE).
const MorphoOracleABI = `[
  {"inputs":[],"name":"price","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"}
]`

const ERC20ABI = `[
  {"inputs":[],"name":"decimals","outputs":[{"internalType":"uint8","name":"","type":"uint8"}],"stateMutability":"view","type":"function"},
  {"inputs":[],"name":"symbol","outputs":[{"internalType":"string","name":"","type":"string"}],"stateMutability":"view","type":"function"}
]`
