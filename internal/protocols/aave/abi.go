package aave

// Minimal ABI subsets for the Aave v3 contracts we touch.
//
// We keep them as raw JSON because we already pull go-ethereum's abi package
// for ethclient; generating bindings with abigen would add a build step
// without any meaningful benefit at this scale (we hit ~5 functions total).

// PoolABI exposes only the user-data getter we need.
const PoolABI = `[
  {"inputs":[{"internalType":"address","name":"user","type":"address"}],"name":"getUserAccountData","outputs":[
     {"internalType":"uint256","name":"totalCollateralBase","type":"uint256"},
     {"internalType":"uint256","name":"totalDebtBase","type":"uint256"},
     {"internalType":"uint256","name":"availableBorrowsBase","type":"uint256"},
     {"internalType":"uint256","name":"currentLiquidationThreshold","type":"uint256"},
     {"internalType":"uint256","name":"ltv","type":"uint256"},
     {"internalType":"uint256","name":"healthFactor","type":"uint256"}
  ],"stateMutability":"view","type":"function"},
  {"inputs":[],"name":"getReservesList","outputs":[{"internalType":"address[]","name":"","type":"address[]"}],"stateMutability":"view","type":"function"}
]`

// PoolDataProviderABI returns per-asset user balances and the basic reserve metadata
// we need for token symbol/decimals.
const PoolDataProviderABI = `[
  {"inputs":[
     {"internalType":"address","name":"asset","type":"address"},
     {"internalType":"address","name":"user","type":"address"}
   ],"name":"getUserReserveData","outputs":[
     {"internalType":"uint256","name":"currentATokenBalance","type":"uint256"},
     {"internalType":"uint256","name":"currentStableDebt","type":"uint256"},
     {"internalType":"uint256","name":"currentVariableDebt","type":"uint256"},
     {"internalType":"uint256","name":"principalStableDebt","type":"uint256"},
     {"internalType":"uint256","name":"scaledVariableDebt","type":"uint256"},
     {"internalType":"uint256","name":"stableBorrowRate","type":"uint256"},
     {"internalType":"uint256","name":"liquidityRate","type":"uint256"},
     {"internalType":"uint40","name":"stableRateLastUpdated","type":"uint40"},
     {"internalType":"bool","name":"usageAsCollateralEnabled","type":"bool"}
   ],"stateMutability":"view","type":"function"},
  {"inputs":[{"internalType":"address","name":"asset","type":"address"}],"name":"getReserveTokensAddresses","outputs":[
     {"internalType":"address","name":"aTokenAddress","type":"address"},
     {"internalType":"address","name":"stableDebtTokenAddress","type":"address"},
     {"internalType":"address","name":"variableDebtTokenAddress","type":"address"}
  ],"stateMutability":"view","type":"function"}
]`

// ERC20ABI — just decimals() and symbol() for asset metadata.
const ERC20ABI = `[
  {"inputs":[],"name":"decimals","outputs":[{"internalType":"uint8","name":"","type":"uint8"}],"stateMutability":"view","type":"function"},
  {"inputs":[],"name":"symbol","outputs":[{"internalType":"string","name":"","type":"string"}],"stateMutability":"view","type":"function"}
]`
