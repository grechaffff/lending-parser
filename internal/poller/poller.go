// Package poller drives the service forward: for every new block, it fans out
// "fetch positions for this wallet on this protocol" tasks and hands the
// results to storage.
//
// The poller owns no business logic; it only orchestrates Protocol calls. This
// makes it trivially mockable in tests.
package poller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/lending-parser/lending-parser/internal/chain"
	"github.com/lending-parser/lending-parser/internal/models"
	"github.com/lending-parser/lending-parser/internal/protocols"
	"github.com/lending-parser/lending-parser/internal/storage"
)

type Poller struct {
	chain     chain.Chain
	registry  *protocols.Registry
	storage   storage.Storage
	wallets   []common.Address
	log       *zap.Logger
	semaphore *semaphore.Weighted
	hook      func(blockNumber uint64, positions []models.Position) // optional; for tests

	// lastProcessed is the highest block we've completed processing for.
	// Exposed via LastProcessedBlock so the API can report liveness even
	// when no positions are written (e.g. all wallets are empty).
	lastProcessed atomic.Uint64
}

type Options struct {
	Chain          chain.Chain
	Registry       *protocols.Registry
	Storage        storage.Storage
	Wallets        []common.Address
	MaxParallelRPC int
	Logger         *zap.Logger
	// Hook is called once per processed block after storage; tests use it for assertions.
	Hook func(blockNumber uint64, positions []models.Position)
}

func New(opts Options) (*Poller, error) {
	if opts.Chain == nil {
		return nil, errors.New("chain is required")
	}
	if opts.Registry == nil || opts.Registry.Len() == 0 {
		return nil, errors.New("at least one protocol must be registered")
	}
	if opts.Storage == nil {
		return nil, errors.New("storage is required")
	}
	if len(opts.Wallets) == 0 {
		return nil, errors.New("at least one wallet is required")
	}
	if opts.MaxParallelRPC <= 0 {
		opts.MaxParallelRPC = 8
	}
	if opts.Logger == nil {
		opts.Logger = zap.NewNop()
	}
	return &Poller{
		chain:     opts.Chain,
		registry:  opts.Registry,
		storage:   opts.Storage,
		wallets:   opts.Wallets,
		log:       opts.Logger.With(zap.String("component", "poller")),
		semaphore: semaphore.NewWeighted(int64(opts.MaxParallelRPC)),
		hook:      opts.Hook,
	}, nil
}

// Run blocks until ctx is canceled. It returns ctx.Err() in that case so the
// caller can distinguish "clean shutdown" from "fatal error".
func (p *Poller) Run(ctx context.Context) error {
	heads, err := p.chain.SubscribeHeads(ctx)
	if err != nil {
		return fmt.Errorf("subscribe heads: %w", err)
	}

	// Catch up to the current tip immediately so we don't wait up to 12s
	// before producing any output.
	if tip, err := p.chain.BlockNumber(ctx); err == nil {
		p.processBlock(ctx, tip)
	} else {
		p.log.Warn("initial BlockNumber failed", zap.Error(err))
	}

	for {
		select {
		case <-ctx.Done():
			p.log.Info("poller stopping", zap.Error(ctx.Err()))
			return ctx.Err()
		case h, ok := <-heads:
			if !ok {
				p.log.Warn("heads channel closed")
				return errors.New("heads channel closed")
			}
			if h == nil {
				continue
			}
			p.processBlock(ctx, h.Number.Uint64())
		}
	}
}

// ProcessOnce processes a single block. Exposed for tests and for the API
// "refresh now" endpoint.
func (p *Poller) ProcessOnce(ctx context.Context, blockNumber uint64) []models.Position {
	return p.processBlock(ctx, blockNumber)
}

// LastProcessedBlock returns the highest block number for which processBlock
// has run to completion. Zero before the first block, monotonically increasing
// after. Safe to call from any goroutine.
func (p *Poller) LastProcessedBlock() uint64 {
	return p.lastProcessed.Load()
}

func (p *Poller) processBlock(ctx context.Context, blockNumber uint64) []models.Position {
	start := time.Now()
	log := p.log.With(zap.Uint64("block", blockNumber))
	log.Debug("processing block")

	// Tasks: (protocol, wallet). Each task fetches its slice of positions.
	type task struct {
		proto  protocols.Protocol
		wallet common.Address
	}
	protos := p.registry.All()
	tasks := make([]task, 0, len(protos)*len(p.wallets))
	for _, pr := range protos {
		for _, w := range p.wallets {
			tasks = append(tasks, task{proto: pr, wallet: w})
		}
	}

	var (
		mu     sync.Mutex
		bucket []models.Position
	)

	g, gctx := errgroup.WithContext(ctx)
	for _, t := range tasks {
		g.Go(func() error {
			if err := p.semaphore.Acquire(gctx, 1); err != nil {
				return err
			}
			defer p.semaphore.Release(1)

			positions, err := t.proto.FetchPositions(gctx, t.wallet, blockNumber)
			if err != nil {
				// Per-task failures must not poison the entire block.
				log.Warn("fetch positions failed",
					zap.String("protocol", t.proto.Name()),
					zap.String("wallet", t.wallet.Hex()),
					zap.Error(err))
				return nil
			}
			if len(positions) > 0 {
				mu.Lock()
				bucket = append(bucket, positions...)
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()

	if len(bucket) > 0 {
		if err := p.storage.SavePositions(ctx, bucket); err != nil {
			log.Error("save positions failed", zap.Error(err))
		}
	}

	// Advance the liveness counter even when we wrote nothing — the API uses
	// this to distinguish "parser alive, wallets just had no exposure" from
	// "parser is dead". Monotonic guard: out-of-order block deliveries (e.g.
	// re-org catchup) must not pull the counter backwards.
	for {
		cur := p.lastProcessed.Load()
		if blockNumber <= cur || p.lastProcessed.CompareAndSwap(cur, blockNumber) {
			break
		}
	}

	log.Info("block processed",
		zap.Int("positions", len(bucket)),
		zap.Int("wallets", len(p.wallets)),
		zap.Int("protocols", len(protos)),
		zap.Duration("elapsed", time.Since(start)),
	)
	if p.hook != nil {
		p.hook(blockNumber, bucket)
	}
	return bucket
}
