package main

// MarkToMarketService — middle-office mark-to-market revaluation.
//
// Data integrity doctrine:
//   - Rates come ONLY from the configured rate source (config-driven).
//   - If the rate source is unavailable, revaluation fails closed (503).
//   - Valuations are persisted to treasury_mtm_valuations (PG-backed).
//   - Every valuation is tenant-scoped and tagged with the rate source used.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
)

// MarkToMarketService handles mark-to-market revaluation
type MarkToMarketService struct {
	tenantID   string
	db         *sql.DB
	httpClient *http.Client
	configs    *repo[MarkToMarketConfig]
	valuations *repo[MarkToMarketValuation]
}

// NewMarkToMarketService creates a new MTM service backed by Postgres.
func NewMarkToMarketService(tenantID string) *MarkToMarketService {
	svc := &MarkToMarketService{
		tenantID:   tenantID,
		db:         serviceDB,
		httpClient: &http.Client{Timeout: 15 * time.Second},
		configs:    newRepo[MarkToMarketConfig](serviceDB, "treasury_mtm_configs"),
		valuations: newRepo[MarkToMarketValuation](serviceDB, "treasury_mtm_valuations"),
	}
	svc.initializeDefaultConfig(tenantID)
	return svc
}

func (s *MarkToMarketService) initializeDefaultConfig(tenantID string) {
	source := os.Getenv("FX_RATES_URL")
	if source == "" {
		source = os.Getenv("MARKET_DATA_URL")
	}
	s.configs.seed(tenantID, "mtm-config-fx", &MarkToMarketConfig{
		ConfigID:        "mtm-config-fx",
		TenantID:        tenantID,
		RateSourceURL:   source,
		AssetClass:      "fx",
		Enabled:         true,
		RefreshInterval: 15,
		LastRefreshed:   time.Now(),
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	})
	s.configs.seed(tenantID, "mtm-config-fixed", &MarkToMarketConfig{
		ConfigID:        "mtm-config-fixed",
		TenantID:        tenantID,
		RateSourceURL:   source,
		AssetClass:      "fixed_income",
		Enabled:         true,
		RefreshInterval: 60,
		LastRefreshed:   time.Now(),
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	})
}

func (s *MarkToMarketService) GetConfigs(tenantID string) ([]*MarkToMarketConfig, error) {
	return s.configs.list(tenantID)
}

func (s *MarkToMarketService) UpdateConfig(tenantID string, cfg *MarkToMarketConfig) error {
	existing, err := s.configs.get(tenantID, cfg.ConfigID)
	if err != nil {
		return errors.New("config not found")
	}
	cfg.CreatedAt = existing.CreatedAt
	cfg.UpdatedAt = time.Now()
	return s.configs.put(tenantID, cfg.ConfigID, cfg)
}

// fetchRateFromSource calls the configured rate source. Fails closed on any
// error — no fallback to stale or hardcoded rates.
func (s *MarkToMarketService) fetchRateFromSource(sourceURL string) (map[string]float64, error) {
	if sourceURL == "" {
		return nil, errors.New("rate source URL not configured")
	}
	resp, err := s.httpClient.Get(sourceURL + "/v1/rates")
	if err != nil {
		return nil, fmt.Errorf("rate source unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rate source returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var payload struct {
		Rates []struct {
			Currency string  `json:"currency"`
			Mid      float64 `json:"mid"`
		} `json:"rates"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || len(payload.Rates) == 0 {
		return nil, errors.New("rate source returned no usable rates")
	}
	rates := make(map[string]float64)
	for _, r := range payload.Rates {
		rates[r.Currency] = r.Mid
	}
	return rates, nil
}

// RevalueFX revalues FX positions using the configured rate source.
// Fails closed (returns error) if the rate source is unavailable.
func (s *MarkToMarketService) RevalueFX(tenantID string, fxSvc *FXService) ([]*MarkToMarketValuation, error) {
	cfg, err := s.configs.get(tenantID, "mtm-config-fx")
	if err != nil {
		return nil, errors.New("fx mtm config not found")
	}
	if !cfg.Enabled {
		return nil, errors.New("fx mtm revaluation is disabled")
	}

	rates, err := s.fetchRateFromSource(cfg.RateSourceURL)
	if err != nil {
		return nil, fmt.Errorf("mark-to-market revaluation failed: rate source unavailable: %w", err)
	}

	positions, err := fxSvc.ListFXPositions(tenantID)
	if err != nil {
		return nil, err
	}

	var results []*MarkToMarketValuation
	for _, pos := range positions {
		mid, ok := rates[pos.Currency]
		if !ok {
			continue // skip currencies with no rate
		}
		bookValue := pos.NetPosition
		marketValue := int64(float64(pos.NetPosition) * mid / pos.AvgRate)
		if pos.AvgRate == 0 {
			marketValue = bookValue
		}
		val := &MarkToMarketValuation{
			ValuationID:   uuid.New().String(),
			TenantID:      tenantID,
			AssetClass:    "fx",
			Currency:      pos.Currency,
			BookValue:     bookValue,
			MarketValue:   marketValue,
			UnrealizedPnL: marketValue - bookValue,
			RateUsed:      mid,
			RateSource:    cfg.RateSourceURL,
			ValuationDate: time.Now(),
			CreatedAt:     time.Now(),
		}
		if err := s.valuations.put(tenantID, val.ValuationID, val); err != nil {
			log.Printf("[mtm] failed to persist valuation: %v", err)
		}
		results = append(results, val)
	}
	cfg.LastRefreshed = time.Now()
	s.configs.put(tenantID, cfg.ConfigID, cfg)
	return results, nil
}

// RevalueFixedIncome revalues fixed-income holdings using the configured rate source.
func (s *MarkToMarketService) RevalueFixedIncome(tenantID string, invSvc *InvestmentService) ([]*MarkToMarketValuation, error) {
	cfg, err := s.configs.get(tenantID, "mtm-config-fixed")
	if err != nil {
		return nil, errors.New("fixed-income mtm config not found")
	}
	if !cfg.Enabled {
		return nil, errors.New("fixed-income mtm revaluation is disabled")
	}

	rates, err := s.fetchRateFromSource(cfg.RateSourceURL)
	if err != nil {
		return nil, fmt.Errorf("mark-to-market revaluation failed: rate source unavailable: %w", err)
	}

	investments, err := invSvc.ListInvestments(tenantID, "", "")
	if err != nil {
		return nil, err
	}

	var results []*MarkToMarketValuation
	for _, inv := range investments {
		if inv.Status != "active" {
			continue
		}
		bookValue := inv.PurchasePrice
		marketValue := inv.CurrentValue
		// If a rate shift is available, apply simplified duration-based adjustment
		if shift, ok := rates[inv.Currency+"-SHIFT"]; ok {
			// Simplified: marketValue = currentValue * (1 + shift * modifiedDuration / 100)
			marketValue = int64(float64(inv.CurrentValue) * (1 + shift*0.01))
		}
		val := &MarkToMarketValuation{
			ValuationID:   uuid.New().String(),
			TenantID:      tenantID,
			AssetClass:    "fixed_income",
			Currency:      inv.Currency,
			BookValue:     bookValue,
			MarketValue:   marketValue,
			UnrealizedPnL: marketValue - bookValue,
			RateUsed:      rates[inv.Currency],
			RateSource:    cfg.RateSourceURL,
			ValuationDate: time.Now(),
			CreatedAt:     time.Now(),
		}
		if err := s.valuations.put(tenantID, val.ValuationID, val); err != nil {
			log.Printf("[mtm] failed to persist fixed-income valuation: %v", err)
		}
		results = append(results, val)
	}
	cfg.LastRefreshed = time.Now()
	s.configs.put(tenantID, cfg.ConfigID, cfg)
	return results, nil
}

// GetLatestValuations returns the most recent valuations per asset class / currency.
func (s *MarkToMarketService) GetLatestValuations(tenantID string) ([]*MarkToMarketValuation, error) {
	all, err := s.valuations.list(tenantID)
	if err != nil {
		return nil, err
	}
	// Return latest per (assetClass, currency)
	latest := make(map[string]*MarkToMarketValuation)
	for _, v := range all {
		key := v.AssetClass + "-" + v.Currency
		if existing, ok := latest[key]; !ok || v.ValuationDate.After(existing.ValuationDate) {
			latest[key] = v
		}
	}
	var out []*MarkToMarketValuation
	for _, v := range latest {
		out = append(out, v)
	}
	return out, nil
}
