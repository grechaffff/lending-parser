package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const validYAML = `
log: { level: info, format: json }
chain:
  name: ethereum
  chain_id: 1
  rpc_url: "https://example.org"
  poll_period: 12s
storage:
  driver: memory
api: { enabled: false, listen: ":8080" }
service: { max_parallel_rpc: 8 }
wallets:
  - { address: "0x47ac0Fb4F2D84898e4D9E7b4DaB3C24507a6D503", label: w1 }
protocols:
  aave_v3:
    enabled: true
    pool: "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"
    pool_data_provider: "0x7B4EB56E7CD4b454BA8ff71E4518426369a138a3"
    oracle: "0x54586bE62E3c3580375aE3723C145253060Ca0C2"
`

// writeTmp writes content to a temporary YAML file and returns its path.
// Using t.TempDir() keeps the test hermetic — the file is deleted on test exit.
func writeTmp(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(p, []byte(content), 0600))
	return p
}

func TestLoad_Valid(t *testing.T) {
	cfg, err := Load(writeTmp(t, validYAML))
	require.NoError(t, err)
	require.Equal(t, "ethereum", cfg.Chain.Name)
	require.Equal(t, uint64(1), cfg.Chain.ChainID)
	require.Len(t, cfg.Wallets, 1)
	require.True(t, cfg.Protocols.AaveV3.Enabled)
}

func TestValidate_RequiresWallet(t *testing.T) {
	// Removing wallets makes Validate fail with a clear message.
	body := `
chain: { name: e, chain_id: 1, rpc_url: "http://x" }
storage: { driver: memory }
protocols:
  aave_v3:
    enabled: true
    pool: "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"
    pool_data_provider: "0x7B4EB56E7CD4b454BA8ff71E4518426369a138a3"
    oracle: "0x54586bE62E3c3580375aE3723C145253060Ca0C2"
`
	_, err := Load(writeTmp(t, body))
	require.Error(t, err)
	require.Contains(t, err.Error(), "wallet")
}

func TestValidate_RequiresAnyProtocol(t *testing.T) {
	body := `
chain: { name: e, chain_id: 1, rpc_url: "http://x" }
storage: { driver: memory }
wallets:
  - { address: "0x47ac0Fb4F2D84898e4D9E7b4DaB3C24507a6D503" }
`
	_, err := Load(writeTmp(t, body))
	require.Error(t, err)
	require.Contains(t, err.Error(), "protocol")
}

func TestValidate_BadAddress(t *testing.T) {
	body := `
chain: { name: e, chain_id: 1, rpc_url: "http://x" }
storage: { driver: memory }
wallets:
  - { address: "notanaddress" }
protocols:
  aave_v3:
    enabled: true
    pool: "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"
    pool_data_provider: "0x7B4EB56E7CD4b454BA8ff71E4518426369a138a3"
    oracle: "0x54586bE62E3c3580375aE3723C145253060Ca0C2"
`
	_, err := Load(writeTmp(t, body))
	require.Error(t, err)
	require.Contains(t, err.Error(), "address")
}

func TestValidate_PostgresRequiresDSN(t *testing.T) {
	body := `
chain: { name: e, chain_id: 1, rpc_url: "http://x" }
storage: { driver: postgres }
wallets:
  - { address: "0x47ac0Fb4F2D84898e4D9E7b4DaB3C24507a6D503" }
protocols:
  aave_v3:
    enabled: true
    pool: "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"
    pool_data_provider: "0x7B4EB56E7CD4b454BA8ff71E4518426369a138a3"
    oracle: "0x54586bE62E3c3580375aE3723C145253060Ca0C2"
`
	_, err := Load(writeTmp(t, body))
	require.Error(t, err)
	require.Contains(t, err.Error(), "dsn")
}

func TestEnvOverride(t *testing.T) {
	// LENDING_PARSER_CHAIN__RPC_URL must override the value from YAML.
	t.Setenv("LENDING_PARSER_CHAIN__RPC_URL", "https://override.example.org")
	cfg, err := Load(writeTmp(t, validYAML))
	require.NoError(t, err)
	require.Equal(t, "https://override.example.org", cfg.Chain.RPCURL)
}
