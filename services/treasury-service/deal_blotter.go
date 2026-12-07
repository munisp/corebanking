package main

// DealBlotterService — unified front-office deal blotter across FX, interbank,
// and fixed-income deals. Provides a single chronological view for traders.
//
// Data integrity doctrine:
//   - The blotter is a READ-ONLY aggregation over real deal tables.
//   - No separate blotter table; every query joins/union real deal data.
//   - Tenant-scoped; cross-tenant deal leakage is impossible.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"time"
)

// DealBlotterService provides a unified deal blotter
type DealBlotterService struct {
	tenantID string
	db       *sql.DB
}

// NewDealBlotterService creates a new deal blotter service.
func NewDealBlotterService(tenantID string) *DealBlotterService {
	return &DealBlotterService{
		tenantID: tenantID,
		db:       serviceDB,
	}
}

// GetBlotter returns a unified, chronologically sorted list of all deals for
// the tenant. Filters by assetClass, status, and date range are supported.
func (s *DealBlotterService) GetBlotter(tenantID, assetClass, status, fromDate, toDate string) ([]*DealBlotterEntry, error) {
	var entries []*DealBlotterEntry

	// Aggregate FX deals
	fxDeals, err := s.fxDealsToBlotter(tenantID, status, fromDate, toDate)
	if err != nil {
		return nil, fmt.Errorf("blotter fx: %w", err)
	}
	entries = append(entries, fxDeals...)

	// Aggregate interbank deals
	interbankDeals, err := s.interbankDealsToBlotter(tenantID, status, fromDate, toDate)
	if err != nil {
		return nil, fmt.Errorf("blotter interbank: %w", err)
	}
	entries = append(entries, interbankDeals...)

	// Aggregate fixed-income deals
	investmentDeals, err := s.investmentDealsToBlotter(tenantID, status, fromDate, toDate)
	if err != nil {
		return nil, fmt.Errorf("blotter investments: %w", err)
	}
	entries = append(entries, investmentDeals...)

	// Filter by assetClass if requested
	if assetClass != "" {
		var filtered []*DealBlotterEntry
		for _, e := range entries {
			if e.AssetClass == assetClass {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}

	// Sort by created_at desc (newest first)
	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			if entries[i].CreatedAt.Before(entries[j].CreatedAt) {
				entries[i], entries[j] = entries[j], entries[i]
			}
		}
	}
	return entries, nil
}

func (s *DealBlotterService) fxDealsToBlotter(tenantID, status, fromDate, toDate string) ([]*DealBlotterEntry, error) {
	query := `SELECT deal_id, deal_number, deal_type, buy_currency, buy_amount, rate, status, counter_party, counter_party_id, dealer_id, payload, created_at 
		FROM fx_deals WHERE tenant_id = $1`
	args := []interface{}{tenantID}
	argIdx := 1
	if status != "" {
		argIdx++
		query += fmt.Sprintf(" AND status = $%d", argIdx)
		args = append(args, status)
	}
	if fromDate != "" {
		argIdx++
		query += fmt.Sprintf(" AND created_at >= $%d", argIdx)
		args = append(args, fromDate)
	}
	if toDate != "" {
		argIdx++
		query += fmt.Sprintf(" AND created_at <= $%d", argIdx)
		args = append(args, toDate)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []*DealBlotterEntry
	for rows.Next() {
		var dealID, dealNum, dealType, buyCcy, statusStr, cpName, cpID, dealerID string
		var buyAmt int64
		var rate float64
		var payload []byte
		var createdAt time.Time
		if err := rows.Scan(&dealID, &dealNum, &dealType, &buyCcy, &buyAmt, &rate, &statusStr, &cpName, &cpID, &dealerID, &payload, &createdAt); err != nil {
			return nil, err
		}
		assetClass := "fx"
		entries = append(entries, &DealBlotterEntry{
			DealID:         dealID,
			DealNumber:     dealNum,
			DealType:       "fx_" + dealType,
			AssetClass:     assetClass,
			TenantID:       tenantID,
			CounterParty:   cpName,
			CounterPartyID: cpID,
			Currency:       buyCcy,
			Amount:         buyAmt,
			Rate:           rate,
			Status:         statusStr,
			DealerID:       dealerID,
			CreatedAt:      createdAt,
			UpdatedAt:      createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *DealBlotterService) interbankDealsToBlotter(tenantID, status, fromDate, toDate string) ([]*DealBlotterEntry, error) {
	query := `SELECT doc, created_at FROM interbank_deals WHERE tenant_id = $1`
	args := []interface{}{tenantID}
	argIdx := 1
	if status != "" {
		argIdx++
		query += fmt.Sprintf(" AND doc->>'status' = $%d", argIdx)
		args = append(args, status)
	}
	if fromDate != "" {
		argIdx++
		query += fmt.Sprintf(" AND created_at >= $%d", argIdx)
		args = append(args, fromDate)
	}
	if toDate != "" {
		argIdx++
		query += fmt.Sprintf(" AND created_at <= $%d", argIdx)
		args = append(args, toDate)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		log.Printf("[deal-blotter] interbank_deals query failed (table may not exist): %v", err)
		return nil, nil
	}
	defer rows.Close()

	var entries []*DealBlotterEntry
	for rows.Next() {
		var doc []byte
		var createdAt time.Time
		if err := rows.Scan(&doc, &createdAt); err != nil {
			return nil, err
		}
		var d InterbankDeal
		if err := json.Unmarshal(doc, &d); err != nil {
			log.Printf("[deal-blotter] failed to decode interbank deal: %v", err)
			continue
		}
		entries = append(entries, &DealBlotterEntry{
			DealID:         d.DealID,
			DealNumber:     d.DealNumber,
			DealType:       "money_market_" + d.DealType,
			AssetClass:     "money_market",
			TenantID:       tenantID,
			CounterParty:   d.CounterParty,
			CounterPartyID: d.CounterPartyID,
			Currency:       d.Currency,
			Amount:         d.Principal,
			Rate:           d.InterestRate,
			Status:         d.Status,
			DealerID:       d.DealerID,
			CreatedAt:      createdAt,
			UpdatedAt:      createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *DealBlotterService) investmentDealsToBlotter(tenantID, status, fromDate, toDate string) ([]*DealBlotterEntry, error) {
	query := `SELECT doc FROM treasury_investments WHERE tenant_id = $1`
	args := []interface{}{tenantID}
	argIdx := 1
	if status != "" {
		argIdx++
		query += fmt.Sprintf(" AND doc->>'status' = $%d", argIdx)
		args = append(args, status)
	}
	if fromDate != "" {
		argIdx++
		query += fmt.Sprintf(" AND created_at >= $%d", argIdx)
		args = append(args, fromDate)
	}
	if toDate != "" {
		argIdx++
		query += fmt.Sprintf(" AND created_at <= $%d", argIdx)
		args = append(args, toDate)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []*DealBlotterEntry
	for rows.Next() {
		var doc []byte
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		var inv Investment
		if err := json.Unmarshal(doc, &inv); err != nil {
			log.Printf("[deal-blotter] failed to decode investment: %v", err)
			continue
		}
		entries = append(entries, &DealBlotterEntry{
			DealID:         inv.InvestmentID,
			DealNumber:     inv.InvestmentID,
			DealType:       inv.InvestmentType,
			AssetClass:     "fixed_income",
			TenantID:       tenantID,
			CounterParty:   inv.Issuer,
			CounterPartyID: inv.IssuerID,
			Currency:       inv.Currency,
			Amount:         inv.FaceValue,
			Rate:           inv.YieldRate,
			Status:         inv.Status,
			DealerID:       "",
			CreatedAt:      inv.CreatedAt,
			UpdatedAt:      inv.UpdatedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}
