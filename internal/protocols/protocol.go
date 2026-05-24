// Package protocols defines the contract every lending protocol adapter
// has to satisfy and a tiny registry that the service iterates over.
//
// To plug in a new protocol you only need to:
//  1. Implement Protocol in your own package.
//  2. Construct it in cmd/parser/main.go from config.
//  3. Register it.
package protocols

import (
	"context"
	"fmt"
	"sync"

	"github.com/ethereum/go-ethereum/common"

	"github.com/lending-parser/lending-parser/internal/models"
)

// Protocol abstracts a lending protocol on a single chain.
//
// FetchPositions must be safe to call concurrently for different wallets and
// should be a pure read from the chain state at `blockNumber` (or pending if
// blockNumber == nil; we never call it with nil in production). Implementations
// are expected to fully populate every Position they return, including USD
// pricing and health factor — pricing lookups are the adapter's responsibility
// because each protocol has its own canonical oracle.
type Protocol interface {
	Name() string
	FetchPositions(ctx context.Context, wallet common.Address, blockNumber uint64) ([]models.Position, error)
}

// Registry is a tiny thread-safe map of Protocols, keyed by Name().
//
// We don't use package-level state for the registry on purpose: tests construct
// their own Registry to keep parallel runs isolated.
type Registry struct {
	mu        sync.RWMutex
	protocols map[string]Protocol
}

func NewRegistry() *Registry {
	return &Registry{protocols: make(map[string]Protocol)}
}

func (r *Registry) Register(p Protocol) error {
	if p == nil {
		return fmt.Errorf("nil protocol")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.protocols[p.Name()]; dup {
		return fmt.Errorf("protocol %q already registered", p.Name())
	}
	r.protocols[p.Name()] = p
	return nil
}

func (r *Registry) All() []Protocol {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Protocol, 0, len(r.protocols))
	for _, p := range r.protocols {
		out = append(out, p)
	}
	return out
}

func (r *Registry) Get(name string) (Protocol, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.protocols[name]
	return p, ok
}

func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.protocols)
}
