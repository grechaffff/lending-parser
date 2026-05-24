package storage

import (
	"context"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"

	"github.com/lending-parser/lending-parser/internal/models"
)

// Memory is an in-process Storage useful for tests and demo runs without a DB.
//
// It stores every snapshot (no dedup) so LatestPositions can compute "latest
// for each (market,kind,token)" by scanning the wallet's slice. For real
// deployments use Postgres.
type Memory struct {
	mu     sync.RWMutex
	rows   []models.Position
	latest uint64
}

func NewMemory() *Memory {
	return &Memory{}
}

func (m *Memory) SavePositions(ctx context.Context, positions []models.Position) error {
	if len(positions) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows = append(m.rows, positions...)
	for _, p := range positions {
		if p.BlockNumber > m.latest {
			m.latest = p.BlockNumber
		}
	}
	return nil
}

func (m *Memory) LatestPositions(ctx context.Context, wallet common.Address) ([]models.Position, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	// Find the latest record for each (protocol, market, kind, token).
	type key struct {
		proto, market string
		kind          models.PositionKind
		token         common.Address
	}
	latest := make(map[key]models.Position)
	for _, p := range m.rows {
		if p.Wallet != wallet {
			continue
		}
		k := key{p.Protocol, p.Market, p.Kind, p.Token}
		if cur, ok := latest[k]; !ok || p.BlockNumber > cur.BlockNumber {
			latest[k] = p
		}
	}
	out := make([]models.Position, 0, len(latest))
	for _, p := range latest {
		out = append(out, p)
	}
	// Sort for deterministic output — useful in tests.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Protocol != out[j].Protocol {
			return out[i].Protocol < out[j].Protocol
		}
		if out[i].Market != out[j].Market {
			return out[i].Market < out[j].Market
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Token.Hex() < out[j].Token.Hex()
	})
	return out, nil
}

func (m *Memory) LatestBlock(ctx context.Context) (uint64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.latest, nil
}

func (m *Memory) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.rows)
}

func (m *Memory) Close(ctx context.Context) error { return nil }
