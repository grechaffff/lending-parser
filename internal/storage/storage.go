// Package storage persists positions snapshots.
//
// The interface intentionally only requires append-style writes and simple
// reads — there is no update path. Each (protocol, wallet, market, kind,
// token, block) is treated as immutable history; replacing a row would
// destroy the audit trail.
package storage

import (
	"context"

	"github.com/ethereum/go-ethereum/common"

	"github.com/lending-parser/lending-parser/internal/models"
)

type Storage interface {
	SavePositions(ctx context.Context, positions []models.Position) error
	LatestPositions(ctx context.Context, wallet common.Address) ([]models.Position, error)
	LatestBlock(ctx context.Context) (uint64, error)
	Close(ctx context.Context) error
}
