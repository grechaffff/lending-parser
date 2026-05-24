// Package chain abstracts the EVM RPC dependency.
//
// All protocol adapters take a Chain, not an *ethclient.Client directly, so we
// can swap in a mock for tests and so adding another EVM network is a matter of
// implementing Chain.SubscribeHeads against that network's quirks (e.g. some
// chains lack reliable newHeads and need polling).
package chain

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"go.uber.org/zap"
)

// Caller is the minimal eth_call surface every adapter needs. Keeping it small
// (instead of leaking the full ethclient API) is what makes mocking trivial.
type Caller interface {
	CallContract(ctx context.Context, msg ethereum.CallMsg, blockNumber *big.Int) ([]byte, error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	BlockNumber(ctx context.Context) (uint64, error)
}

// Chain is what the rest of the service consumes.
type Chain interface {
	Caller
	Name() string
	ChainID() uint64
	// SubscribeHeads delivers a *types.Header for every new tip.
	// Implementations should auto-fallback to polling if WS is unavailable
	// so callers don't have to care about the transport.
	SubscribeHeads(ctx context.Context) (<-chan *types.Header, error)
	Close()
}

// Ethereum is the concrete Chain backed by go-ethereum's ethclient.
//
// We hold both an HTTP client (for eth_call — works everywhere, no
// subscription state) and an optional WS client (for newHeads). When WS is
// down or unavailable, SubscribeHeads quietly degrades to HTTP polling.
type Ethereum struct {
	name    string
	chainID uint64
	http    *ethclient.Client
	ws      *ethclient.Client // may be nil
	poll    time.Duration

	rpcClient *rpc.Client // underlying http rpc, for graceful close
	wsRPC     *rpc.Client // underlying ws rpc, for graceful close

	log *zap.Logger
}

type Options struct {
	Name       string
	ChainID    uint64
	RPCURL     string
	WSURL      string
	PollPeriod time.Duration
	Logger     *zap.Logger
}

func NewEthereum(ctx context.Context, opts Options) (*Ethereum, error) {
	if opts.RPCURL == "" {
		return nil, errors.New("RPCURL is required")
	}
	if opts.Logger == nil {
		opts.Logger = zap.NewNop()
	}
	if opts.PollPeriod <= 0 {
		opts.PollPeriod = 12 * time.Second
	}

	rpcClient, err := rpc.DialContext(ctx, opts.RPCURL)
	if err != nil {
		return nil, fmt.Errorf("dial rpc: %w", err)
	}
	httpClient := ethclient.NewClient(rpcClient)

	var (
		wsClient *ethclient.Client
		wsRPC    *rpc.Client
	)
	if opts.WSURL != "" {
		wsRPC, err = rpc.DialContext(ctx, opts.WSURL)
		if err != nil {
			// Don't fail startup — we can still poll.
			opts.Logger.Warn("ws dial failed, falling back to polling",
				zap.String("url", opts.WSURL), zap.Error(err))
		} else {
			wsClient = ethclient.NewClient(wsRPC)
		}
	}

	// Sanity check: the chain id on the wire must match what config promised,
	// otherwise a misconfigured RPC could silently aim us at the wrong network.
	id, err := httpClient.ChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("get chain id: %w", err)
	}
	if id.Uint64() != opts.ChainID {
		return nil, fmt.Errorf("chain id mismatch: rpc says %d, config says %d", id.Uint64(), opts.ChainID)
	}

	return &Ethereum{
		name:      opts.Name,
		chainID:   opts.ChainID,
		http:      httpClient,
		ws:        wsClient,
		poll:      opts.PollPeriod,
		rpcClient: rpcClient,
		wsRPC:     wsRPC,
		log:       opts.Logger,
	}, nil
}

func (e *Ethereum) Name() string    { return e.name }
func (e *Ethereum) ChainID() uint64 { return e.chainID }

func (e *Ethereum) CallContract(ctx context.Context, msg ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return e.http.CallContract(ctx, msg, blockNumber)
}

func (e *Ethereum) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	return e.http.HeaderByNumber(ctx, number)
}

func (e *Ethereum) BlockNumber(ctx context.Context) (uint64, error) {
	return e.http.BlockNumber(ctx)
}

// SubscribeHeads opens an eth_subscribe('newHeads') stream when possible, and
// falls back to a polling loop on HeaderByNumber(latest) otherwise.
//
// In both modes the returned channel is closed only when ctx is canceled,
// callers may rely on "channel still open => keep working".
func (e *Ethereum) SubscribeHeads(ctx context.Context) (<-chan *types.Header, error) {
	out := make(chan *types.Header, 16)

	if e.ws != nil {
		// Try WS first; on subscription error fall back to polling without bothering the caller.
		raw := make(chan *types.Header, 16)
		sub, err := e.ws.SubscribeNewHead(ctx, raw)
		if err != nil {
			e.log.Warn("ws subscribe failed, falling back to polling", zap.Error(err))
			go func() {
				defer close(out)
				e.poller(ctx, out)
			}()
			return out, nil
		}
		go func() {
			defer close(out)
			defer sub.Unsubscribe()
			for {
				select {
				case <-ctx.Done():
					return
				case err := <-sub.Err():
					// Reconnects are out of scope for this exercise; logging and
					// switching to polling is better than dying silently. The
					// outer defer above closes `out` once poller returns —
					// poller itself MUST NOT close, otherwise we'd double-close.
					e.log.Warn("ws subscription error, switching to polling", zap.Error(err))
					e.poller(ctx, out)
					return
				case h, ok := <-raw:
					if !ok {
						return
					}
					select {
					case out <- h:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
		return out, nil
	}

	go func() {
		defer close(out)
		e.poller(ctx, out)
	}()
	return out, nil
}

// poller writes new heads into `out` until ctx is canceled.
// It does NOT close `out` — the caller owns the channel's lifetime so this
// function is safe to invoke from a WS-fallback path that already defers close.
func (e *Ethereum) poller(ctx context.Context, out chan<- *types.Header) {
	ticker := time.NewTicker(e.poll)
	defer ticker.Stop()

	var lastSeen uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h, err := e.http.HeaderByNumber(ctx, nil)
			if err != nil {
				e.log.Warn("poll HeaderByNumber failed", zap.Error(err))
				continue
			}
			if h.Number.Uint64() <= lastSeen {
				continue
			}
			lastSeen = h.Number.Uint64()
			select {
			case out <- h:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (e *Ethereum) Close() {
	if e.rpcClient != nil {
		e.rpcClient.Close()
	}
	if e.wsRPC != nil {
		e.wsRPC.Close()
	}
}

// Helper used by adapters: build an eth_call with `data` against `to`.
func PackCall(to common.Address, data []byte) ethereum.CallMsg {
	return ethereum.CallMsg{To: &to, Data: data}
}
