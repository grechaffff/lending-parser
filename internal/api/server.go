// Package api exposes a tiny read-only HTTP surface over storage.
//
// The endpoints are deliberately minimal — the assignment focuses on the
// indexer side. The API is here so an operator can sanity-check that
// positions are landing in storage without poking at the database.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"

	"github.com/lending-parser/lending-parser/internal/models"
	"github.com/lending-parser/lending-parser/internal/storage"
)

// BlockProvider reports the highest block the poller has finished processing.
// We accept it as an interface (rather than the concrete *poller.Poller) so
// the api package stays free of an import cycle and so tests can pass a fake.
type BlockProvider interface {
	LastProcessedBlock() uint64
}

type Server struct {
	listen   string
	storage  storage.Storage
	provider BlockProvider // may be nil — falls back to storage only
	log      *zap.Logger
	server   *http.Server
}

func New(listen string, st storage.Storage, bp BlockProvider, log *zap.Logger) *Server {
	if log == nil {
		log = zap.NewNop()
	}
	s := &Server{listen: listen, storage: st, provider: bp, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/positions/", s.handlePositions)
	mux.HandleFunc("/status", s.handleStatus)
	s.server = &http.Server{
		Addr:              listen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

func (s *Server) Start(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		s.log.Info("api listening", zap.String("addr", s.listen))
		if err := s.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.server.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	stored, err := s.storage.LatestBlock(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var processed uint64
	if s.provider != nil {
		processed = s.provider.LastProcessedBlock()
	}
	// `latest_block` kept for backwards compat — returns max of the two so a
	// dashboard polling that field still sees liveness when all wallets are empty.
	latest := max(stored, processed)
	writeJSON(w, http.StatusOK, map[string]any{
		"latest_block":           latest,
		"latest_block_processed": processed,
		"latest_block_stored":    stored,
	})
}

// handlePositions handles GET /positions/{address}
func (s *Server) handlePositions(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/positions/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "wallet address required", http.StatusBadRequest)
		return
	}
	addr := parts[0]
	if !common.IsHexAddress(addr) {
		http.Error(w, "invalid wallet address", http.StatusBadRequest)
		return
	}
	positions, err := s.storage.LatestPositions(r.Context(), common.HexToAddress(addr))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]positionDTO, len(positions))
	for i, p := range positions {
		out[i] = toDTO(p)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"wallet":    addr,
		"count":     len(out),
		"positions": out,
	})
}

// positionDTO renders a Position with big numbers as strings (lossless) and
// keeps human-friendly fields handy.
type positionDTO struct {
	Protocol        string `json:"protocol"`
	Network         string `json:"network"`
	ChainID         uint64 `json:"chain_id"`
	Wallet          string `json:"wallet"`
	Market          string `json:"market"`
	Kind            string `json:"kind"`
	Token           string `json:"token"`
	TokenSymbol     string `json:"token_symbol"`
	TokenDecimals   uint8  `json:"token_decimals"`
	CollateralToken string `json:"collateral_token"`
	DebtToken       string `json:"debt_token"`
	Amount          string `json:"amount"`
	PriceUSD8       string `json:"price_usd_1e8"`
	AmountUSD8      string `json:"amount_usd_1e8"`
	HealthFactor18  string `json:"health_factor_1e18"`
	BlockNumber     uint64 `json:"block_number"`
	Timestamp       string `json:"timestamp"`
}

func toDTO(p models.Position) positionDTO {
	return positionDTO{
		Protocol:        p.Protocol,
		Network:         p.Network,
		ChainID:         p.ChainID,
		Wallet:          p.Wallet.Hex(),
		Market:          p.Market,
		Kind:            string(p.Kind),
		Token:           p.Token.Hex(),
		TokenSymbol:     p.TokenSymbol,
		TokenDecimals:   p.TokenDecimal,
		CollateralToken: p.CollateralToken.Hex(),
		DebtToken:       p.DebtToken.Hex(),
		Amount:          bigStr(p.Amount),
		PriceUSD8:       bigStr(p.PriceUSD),
		AmountUSD8:      bigStr(p.AmountUSD),
		HealthFactor18:  bigStr(p.HealthFactor),
		BlockNumber:     p.BlockNumber,
		Timestamp:       p.Timestamp.UTC().Format(time.RFC3339),
	}
}

func bigStr(b *big.Int) string {
	if b == nil {
		return "0"
	}
	return b.String()
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
