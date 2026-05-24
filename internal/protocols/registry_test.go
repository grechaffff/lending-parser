package protocols

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/lending-parser/lending-parser/internal/models"
)

// stubProtocol is a minimal Protocol used only for registry tests.
type stubProtocol struct{ name string }

func (s *stubProtocol) Name() string { return s.name }
func (s *stubProtocol) FetchPositions(_ context.Context, _ common.Address, _ uint64) ([]models.Position, error) {
	return nil, nil
}

func TestRegistry_RegisterAndGet(t *testing.T) {
	r := NewRegistry()
	require.Equal(t, 0, r.Len())

	require.NoError(t, r.Register(&stubProtocol{name: "aave-v3"}))
	require.NoError(t, r.Register(&stubProtocol{name: "morpho-blue"}))
	require.Equal(t, 2, r.Len())

	p, ok := r.Get("aave-v3")
	require.True(t, ok)
	require.Equal(t, "aave-v3", p.Name())

	all := r.All()
	require.Len(t, all, 2)
}

func TestRegistry_Duplicate(t *testing.T) {
	r := NewRegistry()
	require.NoError(t, r.Register(&stubProtocol{name: "x"}))
	// Re-registering must fail loudly — silent overwrite would hide config bugs.
	require.Error(t, r.Register(&stubProtocol{name: "x"}))
}

func TestRegistry_Nil(t *testing.T) {
	r := NewRegistry()
	require.Error(t, r.Register(nil))
}

func TestRegistry_GetMissing(t *testing.T) {
	r := NewRegistry()
	_, ok := r.Get("nope")
	require.False(t, ok)
}
