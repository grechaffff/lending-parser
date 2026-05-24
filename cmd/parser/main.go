// Command parser is the service entry point.
//
// Run with:
//
//	parser -config /etc/lending-parser/config.yaml
//
// It wires config -> chain -> protocols -> storage -> poller, then blocks until SIGINT/SIGTERM.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/lending-parser/lending-parser/internal/api"
	"github.com/lending-parser/lending-parser/internal/chain"
	"github.com/lending-parser/lending-parser/internal/config"
	"github.com/lending-parser/lending-parser/internal/logger"
	"github.com/lending-parser/lending-parser/internal/poller"
	"github.com/lending-parser/lending-parser/internal/pricing"
	"github.com/lending-parser/lending-parser/internal/protocols"
	"github.com/lending-parser/lending-parser/internal/protocols/aave"
	"github.com/lending-parser/lending-parser/internal/protocols/morpho"
	"github.com/lending-parser/lending-parser/internal/storage"
)

func main() {
	var cfgPath string
	flag.StringVar(&cfgPath, "config", "config.yaml", "path to config file")
	flag.Parse()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(2)
	}

	log, err := logger.New(cfg.Log.Level, cfg.Log.Format)
	if err != nil {
		fmt.Fprintf(os.Stderr, "logger: %v\n", err)
		os.Exit(2)
	}
	defer func() { _ = log.Sync() }()

	if err := run(cfg, log); err != nil {
		log.Fatal("fatal", zap.Error(err))
	}
}

func run(cfg *config.Config, log *zap.Logger) error {
	// Cancel on SIGINT/SIGTERM so we can shut down storage and the http server cleanly.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pollPeriod, err := time.ParseDuration(cfg.Chain.PollPeriod)
	if err != nil {
		return fmt.Errorf("parse poll_period: %w", err)
	}
	eth, err := chain.NewEthereum(ctx, chain.Options{
		Name:       cfg.Chain.Name,
		ChainID:    cfg.Chain.ChainID,
		RPCURL:     cfg.Chain.RPCURL,
		WSURL:      cfg.Chain.WSURL,
		PollPeriod: pollPeriod,
		Logger:     log,
	})
	if err != nil {
		return fmt.Errorf("init chain: %w", err)
	}
	defer eth.Close()
	log.Info("chain connected",
		zap.String("network", cfg.Chain.Name),
		zap.Uint64("chain_id", cfg.Chain.ChainID),
	)

	// Build storage.
	var st storage.Storage
	switch cfg.Storage.Driver {
	case "memory":
		st = storage.NewMemory()
		log.Info("storage: memory (volatile)")
	case "postgres":
		pg, err := storage.NewPostgres(ctx, cfg.Storage.DSN)
		if err != nil {
			return fmt.Errorf("init postgres: %w", err)
		}
		st = pg
		log.Info("storage: postgres")
	}
	defer func() { _ = st.Close(context.Background()) }()

	// Build the registry. The order in which we plug protocols in here is the
	// only place a new protocol gets opt-in; everything else just sees Protocol.
	reg := protocols.NewRegistry()

	// Build oracles upfront so each protocol can share the canonical price source.
	chainlinkFeeds := make(map[common.Address]common.Address, len(cfg.Chainlink))
	for _, f := range cfg.Chainlink {
		chainlinkFeeds[common.HexToAddress(f.Token)] = common.HexToAddress(f.Feed)
	}
	cl, err := pricing.NewChainlink(eth, chainlinkFeeds)
	if err != nil {
		return fmt.Errorf("init chainlink: %w", err)
	}

	// Aave v3.
	var aaveOracle *pricing.AaveOracle
	if av := cfg.Protocols.AaveV3; av != nil && av.Enabled {
		ao, err := pricing.NewAaveOracle(eth, common.HexToAddress(av.Oracle))
		if err != nil {
			return fmt.Errorf("init aave oracle: %w", err)
		}
		aaveOracle = ao
		a, err := aave.New(aave.Options{
			Chain:            eth,
			Network:          cfg.Chain.Name,
			Pool:             common.HexToAddress(av.Pool),
			PoolDataProvider: common.HexToAddress(av.PoolDataProvider),
			Oracle:           common.HexToAddress(av.Oracle),
			Logger:           log,
		})
		if err != nil {
			return fmt.Errorf("init aave: %w", err)
		}
		if err := reg.Register(a); err != nil {
			return fmt.Errorf("register aave: %w", err)
		}
		log.Info("protocol enabled", zap.String("name", a.Name()))
	}

	// Morpho Blue.
	if mb := cfg.Protocols.MorphoBlue; mb != nil && mb.Enabled {
		markets := make([]morpho.MarketConfig, 0, len(mb.Markets))
		for _, m := range mb.Markets {
			id, err := morpho.ParseMarketID(m.ID)
			if err != nil {
				return fmt.Errorf("parse morpho market id %q: %w", m.ID, err)
			}
			markets = append(markets, morpho.MarketConfig{ID: id, Label: m.Label})
		}
		// Morpho uses AaveOracle for loan-token USD pricing if it's available
		// (so all USD figures across the service are consistent); else Chainlink.
		var priceSrc pricing.Oracle = cl
		if aaveOracle != nil {
			priceSrc = pricing.NewMultiOracle(aaveOracle, cl)
		}
		mo, err := morpho.New(morpho.Options{
			Chain:   eth,
			Network: cfg.Chain.Name,
			Morpho:  common.HexToAddress(mb.Morpho),
			Markets: markets,
			Pricing: priceSrc,
			Logger:  log,
		})
		if err != nil {
			return fmt.Errorf("init morpho: %w", err)
		}
		if err := reg.Register(mo); err != nil {
			return fmt.Errorf("register morpho: %w", err)
		}
		log.Info("protocol enabled",
			zap.String("name", mo.Name()),
			zap.Int("markets", len(markets)),
		)
	}

	if reg.Len() == 0 {
		return fmt.Errorf("no protocols enabled — check config")
	}

	wallets := make([]common.Address, 0, len(cfg.Wallets))
	for _, w := range cfg.Wallets {
		wallets = append(wallets, common.HexToAddress(w.Address))
	}
	log.Info("loaded wallets",
		zap.Int("count", len(wallets)),
		zap.String("first", strings.ToLower(wallets[0].Hex())),
	)

	p, err := poller.New(poller.Options{
		Chain:          eth,
		Registry:       reg,
		Storage:        st,
		Wallets:        wallets,
		MaxParallelRPC: cfg.Service.MaxParallelRPC,
		Logger:         log,
	})
	if err != nil {
		return fmt.Errorf("init poller: %w", err)
	}

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		err := p.Run(gctx)
		if err != nil && err != context.Canceled {
			return fmt.Errorf("poller: %w", err)
		}
		return nil
	})

	if cfg.API.Enabled {
		apiServer := api.New(cfg.API.Listen, st, p, log)
		g.Go(func() error { return apiServer.Start(gctx) })
	}

	return g.Wait()
}
