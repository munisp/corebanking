package main

// Wave 35i: frontend contract endpoints — consolidated treasury position,
// liquidity forecast, and deal history (aliases composed from the real
// service layer; no fixtures).

import (
	"net/http"

	"github.com/gorilla/mux"
)

// getConsolidatedPositionHandler serves GET /v1/position: a single aggregate
// view of liquidity, FX, investment and interbank positions for the tenant.
func (s *TreasuryServer) getConsolidatedPositionHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)

	liquidity, err := s.liquidityService.GetLiquidityPosition(tenantID, "NGN")
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	fxPositions, err := s.fxService.ListFXPositions(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	interbankPos, err := s.interbankService.GetInterbankPosition(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	portfolio, err := s.investmentService.GetPortfolioSummary(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	var totalFX int64
	var unrealizedPnL int64
	for _, pos := range fxPositions {
		totalFX += pos.NetPosition
		unrealizedPnL += pos.UnrealizedPnL
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"tenantId":    tenantID,
		"liquidity":   liquidity,
		"fxPositions": fxPositions,
		"totalFXPosition": totalFX,
		"fxUnrealizedPnL": unrealizedPnL,
		"interbank":   interbankPos,
		"investments": portfolio,
	})
}

// getLiquidityForecastHandler serves GET /v1/forecast?days=N.
func (s *TreasuryServer) getLiquidityForecastHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	days := r.URL.Query().Get("days")
	projection := s.liquidityService.GetCashFlowProjection(tenantID, days)
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"tenantId":   tenantID,
		"days":       days,
		"projection": projection,
	})
}

// getDealHistoryHandler serves GET /v1/history: the deal blotter (all asset
// classes) with optional asset_class/status/from_date/to_date filters.
func (s *TreasuryServer) getDealHistoryHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	assetClass := r.URL.Query().Get("asset_class")
	status := r.URL.Query().Get("status")
	fromDate := r.URL.Query().Get("from_date")
	toDate := r.URL.Query().Get("to_date")
	entries, err := s.dealBlotterService.GetBlotter(tenantID, assetClass, status, fromDate, toDate)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"history": entries, "total": len(entries)})
}

// registerW35iRoutes mounts the /v1/* frontend contract endpoints.
func (s *TreasuryServer) registerW35iRoutes(router *mux.Router) {
	router.HandleFunc("/v1/position", s.getConsolidatedPositionHandler).Methods("GET")
	router.HandleFunc("/v1/forecast", s.getLiquidityForecastHandler).Methods("GET")
	router.HandleFunc("/v1/history", s.getDealHistoryHandler).Methods("GET")
}
