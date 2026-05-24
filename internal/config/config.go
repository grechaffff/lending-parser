// Package config loads runtime configuration from a YAML file with environment
// overrides. The shape is intentionally explicit (no map[string]any) so any
// typo blows up at startup rather than silently disabling a protocol.
package config

import (
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/viper"
)

type Config struct {
	Log     LogConfig     `mapstructure:"log"`
	Chain   ChainConfig   `mapstructure:"chain"`
	Storage StorageConfig `mapstructure:"storage"`
	API     APIConfig     `mapstructure:"api"`
	Service ServiceConfig `mapstructure:"service"`

	Wallets   []WalletConfig  `mapstructure:"wallets"`
	Protocols ProtocolsConfig `mapstructure:"protocols"`
	Chainlink []ChainlinkFeed `mapstructure:"chainlink_feeds"`
}

type LogConfig struct {
	Level  string `mapstructure:"level"`
	Format string `mapstructure:"format"`
}

type ChainConfig struct {
	Name       string `mapstructure:"name"`
	ChainID    uint64 `mapstructure:"chain_id"`
	RPCURL     string `mapstructure:"rpc_url"`     // http(s) endpoint, used for one-off eth_call
	WSURL      string `mapstructure:"ws_url"`      // ws(s) endpoint, used for newHeads subscription
	PollPeriod string `mapstructure:"poll_period"` // fallback polling period if WSURL is empty, e.g. "12s"
}

type StorageConfig struct {
	// Driver picks the persistence backend. "postgres" requires DSN; "memory"
	// keeps everything in RAM (useful in tests, won't survive restart).
	Driver string `mapstructure:"driver"`
	DSN    string `mapstructure:"dsn"`
}

type APIConfig struct {
	Enabled bool   `mapstructure:"enabled"`
	Listen  string `mapstructure:"listen"`
}

type ServiceConfig struct {
	// MaxParallelRPC caps concurrent in-flight RPC calls across all protocols.
	// Public RPCs throttle aggressively; 8 is a safe default.
	MaxParallelRPC int `mapstructure:"max_parallel_rpc"`
	// Catchup, if true, processes every block; otherwise only the latest.
	// On a 12s chain with many wallets, latest-only is usually fine.
	Catchup bool `mapstructure:"catchup"`
}

type WalletConfig struct {
	Address string `mapstructure:"address"`
	Label   string `mapstructure:"label"`
}

type ProtocolsConfig struct {
	AaveV3     *AaveV3Config     `mapstructure:"aave_v3"`
	MorphoBlue *MorphoBlueConfig `mapstructure:"morpho_blue"`
}

type AaveV3Config struct {
	Enabled          bool   `mapstructure:"enabled"`
	Pool             string `mapstructure:"pool"`
	PoolDataProvider string `mapstructure:"pool_data_provider"`
	Oracle           string `mapstructure:"oracle"`
}

type MorphoBlueConfig struct {
	Enabled bool             `mapstructure:"enabled"`
	Morpho  string           `mapstructure:"morpho"`
	Markets []MorphoMarketID `mapstructure:"markets"`
}

// MorphoMarketID is a 32-byte market identifier rendered as a 0x-hex string in YAML.
type MorphoMarketID struct {
	ID    string `mapstructure:"id"`
	Label string `mapstructure:"label"`
}

type ChainlinkFeed struct {
	Token string `mapstructure:"token"` // ERC-20 address
	Feed  string `mapstructure:"feed"`  // AggregatorV3 address
}

// Load reads config from `path`. Any LENDING_PARSER_* env var with double-underscores
// for nested keys can override a YAML value (e.g. LENDING_PARSER_CHAIN__RPC_URL).
func Load(path string) (*Config, error) {
	v := viper.New()
	v.SetConfigFile(path)
	v.SetEnvPrefix("LENDING_PARSER")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "__"))
	v.AutomaticEnv()

	setDefaults(v)

	if err := v.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}

	var c Config
	if err := v.Unmarshal(&c); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("config invalid: %w", err)
	}
	return &c, nil
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("log.level", "info")
	v.SetDefault("log.format", "json")
	v.SetDefault("chain.name", "ethereum")
	v.SetDefault("chain.chain_id", uint64(1))
	v.SetDefault("chain.poll_period", "12s")
	v.SetDefault("storage.driver", "memory")
	v.SetDefault("api.enabled", false)
	v.SetDefault("api.listen", ":8080")
	v.SetDefault("service.max_parallel_rpc", 8)
}

// Validate runs cheap sanity checks; expensive checks (network, schema)
// are left to startup of the corresponding component.
func (c *Config) Validate() error {
	if c.Chain.RPCURL == "" {
		return fmt.Errorf("chain.rpc_url is required")
	}
	if len(c.Wallets) == 0 {
		return fmt.Errorf("at least one wallet must be configured")
	}
	for i, w := range c.Wallets {
		if !common.IsHexAddress(w.Address) {
			return fmt.Errorf("wallets[%d].address is not a valid hex address: %s", i, w.Address)
		}
	}
	anyProto := false
	if c.Protocols.AaveV3 != nil && c.Protocols.AaveV3.Enabled {
		anyProto = true
		if !common.IsHexAddress(c.Protocols.AaveV3.Pool) {
			return fmt.Errorf("aave_v3.pool invalid: %q", c.Protocols.AaveV3.Pool)
		}
		if !common.IsHexAddress(c.Protocols.AaveV3.PoolDataProvider) {
			return fmt.Errorf("aave_v3.pool_data_provider invalid: %q", c.Protocols.AaveV3.PoolDataProvider)
		}
		if !common.IsHexAddress(c.Protocols.AaveV3.Oracle) {
			return fmt.Errorf("aave_v3.oracle invalid: %q", c.Protocols.AaveV3.Oracle)
		}
	}
	if c.Protocols.MorphoBlue != nil && c.Protocols.MorphoBlue.Enabled {
		anyProto = true
		if !common.IsHexAddress(c.Protocols.MorphoBlue.Morpho) {
			return fmt.Errorf("morpho_blue.morpho invalid: %q", c.Protocols.MorphoBlue.Morpho)
		}
		if len(c.Protocols.MorphoBlue.Markets) == 0 {
			return fmt.Errorf("morpho_blue.markets must list at least one market id")
		}
	}
	if !anyProto {
		return fmt.Errorf("at least one protocol must be enabled")
	}
	if c.Storage.Driver != "memory" && c.Storage.Driver != "postgres" {
		return fmt.Errorf("storage.driver must be 'memory' or 'postgres', got %q", c.Storage.Driver)
	}
	if c.Storage.Driver == "postgres" && c.Storage.DSN == "" {
		return fmt.Errorf("storage.dsn required when driver=postgres")
	}
	return nil
}
