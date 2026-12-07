package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Prometheus metrics
var (
	fxDealsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "treasury_fx_deals_total",
			Help: "Total number of FX deals",
		},
		[]string{"deal_type", "status"},
	)

	interbankDealsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "treasury_interbank_deals_total",
			Help: "Total number of interbank deals",
		},
		[]string{"deal_type", "status"},
	)

	liquidityPosition = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "treasury_liquidity_position",
			Help: "Current liquidity position",
		},
		[]string{"currency"},
	)

	fxPositionGauge = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "treasury_fx_position",
			Help: "Current FX position",
		},
		[]string{"currency"},
	)

	lcrGauge = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "treasury_lcr",
			Help: "Liquidity Coverage Ratio",
		},
	)
)

// TreasuryServer holds all services
type TreasuryServer struct {
	liquidityService      *LiquidityService
	fxService             *FXService
	investmentService     *InvestmentService
	interbankService      *InterbankService
	almService            *ALMService
	limitService          *LimitService
	officerService        *OfficerService
	counterpartyService   *CounterpartyService
	dealBlotterService    *DealBlotterService
	markToMarketService   *MarkToMarketService
	exposureService       *ExposureService
	settlementService     *SettlementService
	middleware            *MiddlewareIntegration
}

// NewTreasuryServer creates a new server instance
func NewTreasuryServer() *TreasuryServer {
	tenantID := os.Getenv("DEFAULT_TENANT_ID")
	if tenantID == "" {
		tenantID = "default"
	}

	return &TreasuryServer{
		liquidityService:      NewLiquidityService(tenantID),
		fxService:             NewFXService(tenantID),
		investmentService:     NewInvestmentService(tenantID),
		interbankService:      NewInterbankService(tenantID),
		almService:            NewALMService(tenantID),
		limitService:          NewLimitService(tenantID),
		officerService:        NewOfficerService(tenantID),
		counterpartyService:   NewCounterpartyService(tenantID),
		dealBlotterService:    NewDealBlotterService(tenantID),
		markToMarketService:   NewMarkToMarketService(tenantID),
		exposureService:       NewExposureService(tenantID),
		settlementService:     NewSettlementService(tenantID),
		middleware:            NewMiddlewareIntegration(tenantID),
	}
}

// jwtAuthMiddleware validates Bearer tokens against the Keycloak JWKS endpoint
// (RS256 signature + required exp claim). Fail-closed: any verification
// problem yields 401. Identity headers (X-User-Id, X-Keycloak-ID, X-Tenant-ID,
// X-User-Role) are overwritten from verified claims — caller-supplied values
// are never trusted.
func jwtAuthMiddleware(next http.Handler) http.Handler {
	ensureJWKSRefresh()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if isProbePath(p) {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, `{"error":"missing bearer token"}`, http.StatusUnauthorized)
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			http.Error(w, `{"error":"invalid token format"}`, http.StatusUnauthorized)
			return
		}
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			http.Error(w, `{"error":"invalid token header"}`, http.StatusUnauthorized)
			return
		}
		var header struct {
			Kid string `json:"kid"`
			Alg string `json:"alg"`
		}
		if err := json.Unmarshal(headerBytes, &header); err != nil || header.Kid == "" {
			http.Error(w, `{"error":"invalid token header"}`, http.StatusUnauthorized)
			return
		}
		if header.Alg != "RS256" {
			http.Error(w, `{"error":"unsupported token algorithm"}`, http.StatusUnauthorized)
			return
		}
		jwtCache.mu.RLock()
		pub, ok := jwtCache.keys[header.Kid]
		jwtCache.mu.RUnlock()
		if !ok {
			// Unknown key — refresh once and retry (key rotation).
			fetchJWKS(jwtRealmURL())
			jwtCache.mu.RLock()
			pub, ok = jwtCache.keys[header.Kid]
			jwtCache.mu.RUnlock()
			if !ok {
				http.Error(w, `{"error":"unknown signing key"}`, http.StatusUnauthorized)
				return
			}
		}
		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			http.Error(w, `{"error":"invalid signature encoding"}`, http.StatusUnauthorized)
			return
		}
		hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sigBytes); err != nil {
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}
		claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			http.Error(w, `{"error":"invalid claims encoding"}`, http.StatusUnauthorized)
			return
		}
		var claims map[string]interface{}
		if err := json.Unmarshal(claimsBytes, &claims); err != nil {
			http.Error(w, `{"error":"invalid claims"}`, http.StatusUnauthorized)
			return
		}
		exp, ok := claims["exp"].(float64)
		if !ok {
			http.Error(w, `{"error":"token missing exp claim"}`, http.StatusUnauthorized)
			return
		}
		if time.Now().Unix() >= int64(exp) {
			http.Error(w, `{"error":"token expired"}`, http.StatusUnauthorized)
			return
		}
		// Identity headers come ONLY from verified claims; overwrite or drop any
		// caller-supplied values before invoking the handler.
		if sub, ok := claims["sub"].(string); ok && sub != "" {
			r.Header.Set("X-User-Id", sub)
			r.Header.Set("X-Keycloak-ID", sub)
		} else {
			r.Header.Del("X-User-Id")
			r.Header.Del("X-Keycloak-ID")
		}
		if tenant := tenantFromClaims(claims); tenant != "" {
			r.Header.Set("X-Tenant-ID", tenant)
		} else {
			r.Header.Del("X-Tenant-ID")
		}
		r.Header.Del("X-User-Role")
		if ra, ok := claims["realm_access"].(map[string]interface{}); ok {
			if roleList, ok := ra["roles"].([]interface{}); ok {
				roles := make([]string, 0, len(roleList))
				for _, v := range roleList {
					if s, ok := v.(string); ok {
						roles = append(roles, s)
					}
				}
				if len(roles) > 0 {
					r.Header.Set("X-User-Role", strings.Join(roles, ","))
				}
			}
		}
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// --- JWT Validation (Keycloak JWKS, RS256, fail-closed) ---

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

var jwksRefreshOnce sync.Once

// jwtRealmURL returns the Keycloak realm base URL used to fetch JWKS keys.
func jwtRealmURL() string {
	if v := os.Getenv("KEYCLOAK_REALM_URL"); v != "" {
		return v
	}
	return "http://keycloak:8080/realms/54bank"
}

// fetchJWKS refreshes the RSA public keys used to verify Bearer tokens.
func fetchJWKS(realmURL string) {
	resp, err := sharedHTTPClient.Get(realmURL + "/protocol/openid-connect/certs")
	if err != nil {
		log.Printf("[middleware] JWKS fetch failed: %v", err)
		return
	}
	defer resp.Body.Close()
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		log.Printf("[middleware] JWKS decode failed: %v", err)
		return
	}
	jwtCache.mu.Lock()
	defer jwtCache.mu.Unlock()
	for _, k := range jwks.Keys {
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil || len(nBytes) == 0 {
			continue
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil || len(eBytes) == 0 {
			continue
		}
		var eInt int
		for _, b := range eBytes {
			eInt = eInt<<8 | int(b)
		}
		jwtCache.keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: eInt}
	}
	jwtCache.updated = time.Now()
	log.Printf("[middleware] JWKS refreshed: %d keys", len(jwtCache.keys))
}

// ensureJWKSRefresh starts the initial JWKS fetch and the 5-minute refresher
// exactly once per process.
func ensureJWKSRefresh() {
	jwksRefreshOnce.Do(func() {
		go fetchJWKS(jwtRealmURL())
		go func() {
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				fetchJWKS(jwtRealmURL())
			}
		}()
	})
}

// isProbePath reports whether p is a health/metrics endpoint that must remain
// unauthenticated for orchestrators (exact or suffixed probe paths).
func isProbePath(p string) bool {
	switch p {
	case "/healthz", "/health", "/readyz", "/ready", "/livez", "/live", "/metrics", "/ping":
		return true
	}
	for _, s := range []string{"/healthz", "/health", "/readyz", "/ready", "/livez", "/live", "/metrics"} {
		if strings.HasSuffix(p, s) {
			return true
		}
	}
	return false
}

// tenantFromClaims derives the tenant ONLY from verified token claims — never
// from caller-supplied headers or parameters.
func tenantFromClaims(claims map[string]interface{}) string {
	for _, k := range []string{"tenant_id", "tenantId", "tenant"} {
		if s, ok := claims[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func main() {
	server := NewTreasuryServer()
	router := mux.NewRouter()

	// Middleware
	router.Use(corsMiddleware)
	router.Use(tenantMiddleware)
	router.Use(loggingMiddleware)
	router.Use(auditMiddleware)

	// Health and metrics
	router.HandleFunc("/health", healthHandler).Methods("GET")
	router.Handle("/metrics", promhttp.Handler()).Methods("GET")

	// Root-level investment endpoints (frontend-facing, no gateway prefix)
	router.HandleFunc("/investments", server.listInvestmentsHandler).Methods("GET")
	router.HandleFunc("/investments", server.createInvestmentHandler).Methods("POST")

	// W35i: frontend contract endpoints
	server.registerW35iRoutes(router)

	// API routes
	api := router.PathPrefix("/api/v1").Subrouter()

	// Liquidity Management
	api.HandleFunc("/liquidity/position", server.getLiquidityPositionHandler).Methods("GET")
	api.HandleFunc("/liquidity/position/{currency}", server.getLiquidityByCurrencyHandler).Methods("GET")
	api.HandleFunc("/liquidity/cash-flow", server.getCashFlowHandler).Methods("GET")
	api.HandleFunc("/liquidity/cash-flow/projection", server.getCashFlowProjectionHandler).Methods("GET")
	api.HandleFunc("/liquidity/ratios", server.getLiquidityRatiosHandler).Methods("GET")
	api.HandleFunc("/liquidity/nostro", server.getNostroBalancesHandler).Methods("GET")
	api.HandleFunc("/liquidity/vostro", server.getVostroBalancesHandler).Methods("GET")
	api.HandleFunc("/liquidity/crr", server.getCRRPositionHandler).Methods("GET")

	// FX Operations
	api.HandleFunc("/fx/positions", server.listFXPositionsHandler).Methods("GET")
	api.HandleFunc("/fx/positions/{currency}", server.getFXPositionHandler).Methods("GET")
	api.HandleFunc("/fx/deals", server.listFXDealsHandler).Methods("GET")
	api.HandleFunc("/fx/deals", server.createFXDealHandler).Methods("POST")
	api.HandleFunc("/fx/deals/{deal_id}", server.getFXDealHandler).Methods("GET")
	api.HandleFunc("/fx/deals/{deal_id}", server.updateFXDealHandler).Methods("PUT")
	api.HandleFunc("/fx/deals/{deal_id}/approve", server.approveFXDealHandler).Methods("POST")
	api.HandleFunc("/fx/deals/{deal_id}/execute", server.executeFXDealHandler).Methods("POST")
	api.HandleFunc("/fx/deals/{deal_id}/settle", server.settleFXDealHandler).Methods("POST")
	api.HandleFunc("/fx/deals/{deal_id}/cancel", server.cancelFXDealHandler).Methods("POST")
	api.HandleFunc("/fx/rates", server.getFXRatesHandler).Methods("GET")
	api.HandleFunc("/fx/pnl", server.getFXPnLHandler).Methods("GET")

	// Investments
	api.HandleFunc("/investments", server.listInvestmentsHandler).Methods("GET")
	api.HandleFunc("/investments", server.createInvestmentHandler).Methods("POST")
	api.HandleFunc("/investments/{investment_id}", server.getInvestmentHandler).Methods("GET")
	api.HandleFunc("/investments/{investment_id}", server.updateInvestmentHandler).Methods("PUT")
	api.HandleFunc("/investments/{investment_id}/sell", server.sellInvestmentHandler).Methods("POST")
	api.HandleFunc("/investments/portfolio", server.getPortfolioSummaryHandler).Methods("GET")
	api.HandleFunc("/investments/maturing", server.getMaturingInvestmentsHandler).Methods("GET")
	api.HandleFunc("/investments/yield", server.getPortfolioYieldHandler).Methods("GET")

	// Customer portfolio (investment workspace)
	api.HandleFunc("/portfolios", server.listPortfoliosHandler).Methods("GET")
	api.HandleFunc("/portfolios", server.createPortfolioHandler).Methods("POST")
	api.HandleFunc("/portfolios/{id}", server.getPortfolioHandler).Methods("GET")
	api.HandleFunc("/portfolios/{id}", server.updatePortfolioHandler).Methods("PUT")
	api.HandleFunc("/portfolios/{id}", server.deletePortfolioHandler).Methods("DELETE")

	// Interbank Operations
	api.HandleFunc("/interbank/deals", server.listInterbankDealsHandler).Methods("GET")
	api.HandleFunc("/interbank/deals", server.createInterbankDealHandler).Methods("POST")
	api.HandleFunc("/interbank/deals/{deal_id}", server.getInterbankDealHandler).Methods("GET")
	api.HandleFunc("/interbank/deals/{deal_id}", server.updateInterbankDealHandler).Methods("PUT")
	api.HandleFunc("/interbank/deals/{deal_id}/approve", server.approveInterbankDealHandler).Methods("POST")
	api.HandleFunc("/interbank/deals/{deal_id}/rollover", server.rolloverInterbankDealHandler).Methods("POST")
	api.HandleFunc("/interbank/position", server.getInterbankPositionHandler).Methods("GET")
	api.HandleFunc("/interbank/rates", server.getInterbankRatesHandler).Methods("GET")

	// ALM (Asset-Liability Management)
	api.HandleFunc("/alm/gap", server.getALMGapHandler).Methods("GET")
	api.HandleFunc("/alm/gap/analysis", server.getGapAnalysisHandler).Methods("GET")
	api.HandleFunc("/alm/interest-rate-risk", server.getInterestRateRiskHandler).Methods("GET")
	api.HandleFunc("/alm/duration", server.getDurationAnalysisHandler).Methods("GET")
	api.HandleFunc("/alm/stress-test", server.runStressTestHandler).Methods("POST")
	api.HandleFunc("/alm/scenarios", server.getScenarioAnalysisHandler).Methods("GET")

	// Limits Management
	api.HandleFunc("/limits", server.listLimitsHandler).Methods("GET")
	api.HandleFunc("/limits", server.createLimitHandler).Methods("POST")
	api.HandleFunc("/limits/{limit_id}", server.getLimitHandler).Methods("GET")
	api.HandleFunc("/limits/{limit_id}", server.updateLimitHandler).Methods("PUT")
	api.HandleFunc("/limits/utilization", server.getLimitUtilizationHandler).Methods("GET")
	api.HandleFunc("/limits/breaches", server.getLimitBreachesHandler).Methods("GET")

	// Officers
	api.HandleFunc("/officers", server.listOfficersHandler).Methods("GET")
	api.HandleFunc("/officers", server.registerOfficerHandler).Methods("POST")
	api.HandleFunc("/officers/{officer_id}", server.getOfficerHandler).Methods("GET")
	api.HandleFunc("/officers/{officer_id}", server.updateOfficerHandler).Methods("PUT")
	api.HandleFunc("/officers/{officer_id}/deals", server.getOfficerDealsHandler).Methods("GET")

	// Dashboard
	api.HandleFunc("/dashboard", server.getDashboardHandler).Methods("GET")
	api.HandleFunc("/dashboard/summary", server.getDashboardSummaryHandler).Methods("GET")
	api.HandleFunc("/dashboard/alerts", server.getAlertsHandler).Methods("GET")

	// Reports
	api.HandleFunc("/reports/daily", server.getDailyReportHandler).Methods("GET")
	api.HandleFunc("/reports/weekly", server.getWeeklyReportHandler).Methods("GET")
	api.HandleFunc("/reports/monthly", server.getMonthlyReportHandler).Methods("GET")
	api.HandleFunc("/reports/regulatory", server.getRegulatoryReportHandler).Methods("GET")

	// Front Office: Deal Blotter
	api.HandleFunc("/blotter", server.getDealBlotterHandler).Methods("GET")

	// Front Office: Counterparty Limits
	api.HandleFunc("/counterparties", server.listCounterpartiesHandler).Methods("GET")
	api.HandleFunc("/counterparties", server.createCounterpartyHandler).Methods("POST")
	api.HandleFunc("/counterparties/{counterparty_id}", server.getCounterpartyHandler).Methods("GET")
	api.HandleFunc("/counterparties/{counterparty_id}", server.updateCounterpartyHandler).Methods("PUT")
	api.HandleFunc("/counterparties/{counterparty_id}/check-limit", server.checkCounterpartyLimitHandler).Methods("POST")

	// Middle Office: Mark-to-Market
	api.HandleFunc("/mtm/configs", server.listMTMConfigsHandler).Methods("GET")
	api.HandleFunc("/mtm/configs/{config_id}", server.updateMTMConfigHandler).Methods("PUT")
	api.HandleFunc("/mtm/revalue/fx", server.revalueFXHandler).Methods("POST")
	api.HandleFunc("/mtm/revalue/fixed-income", server.revalueFixedIncomeHandler).Methods("POST")
	api.HandleFunc("/mtm/valuations", server.getMTMValuationsHandler).Methods("GET")

	// Middle Office: Exposure / VaR
	api.HandleFunc("/exposure", server.getExposureHandler).Methods("GET")
	api.HandleFunc("/exposure/compute", server.computeExposureHandler).Methods("POST")
	api.HandleFunc("/exposure/history", server.getExposureHistoryHandler).Methods("GET")

	// Back Office: Deal Confirmations
	api.HandleFunc("/confirmations", server.listConfirmationsHandler).Methods("GET")
	api.HandleFunc("/confirmations", server.createConfirmationHandler).Methods("POST")
	api.HandleFunc("/confirmations/{confirmation_id}/send", server.sendConfirmationHandler).Methods("POST")

	// Back Office: Settlement Instructions
	api.HandleFunc("/settlement-instructions", server.listSettlementInstructionsHandler).Methods("GET")
	api.HandleFunc("/settlement-instructions", server.createSettlementInstructionHandler).Methods("POST")
	api.HandleFunc("/settlement-instructions/{instruction_id}", server.getSettlementInstructionHandler).Methods("GET")
	api.HandleFunc("/settlement-instructions/{instruction_id}/instruct", server.instructSettlementHandler).Methods("POST")
	api.HandleFunc("/settlement-instructions/{instruction_id}/confirm", server.confirmSettlementHandler).Methods("POST")

	// Back Office: Nostro Reconciliation
	api.HandleFunc("/nostro-reconciliation", server.listNostroReconciliationHandler).Methods("GET")
	api.HandleFunc("/nostro-reconciliation", server.createNostroReconciliationHandler).Methods("POST")
	api.HandleFunc("/nostro-reconciliation/{entry_id}", server.getNostroReconciliationHandler).Methods("GET")
	api.HandleFunc("/nostro-reconciliation/{entry_id}/status", server.updateNostroReconciliationStatusHandler).Methods("PUT")

	// Audit Events
	api.HandleFunc("/audit-events", server.listAuditEventsHandler).Methods("GET")

	registerMissingRoutes(api)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8127"
	}

	log.Printf("Treasury Service starting on port %s", port)
	log.Fatal((&http.Server{Addr: ":" + port, Handler: jwtAuthMiddleware(router), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}).ListenAndServe())
}

// Middleware functions
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// R3-NEW-6: no wildcard origin — echo the request Origin only when it is
		// on the CORS_ALLOWED_ORIGINS allowlist (comma-separated; restrictive default).
		allowedOrigins := os.Getenv("CORS_ALLOWED_ORIGINS")
		if allowedOrigins == "" {
			allowedOrigins = "https://dashboard.54bank.ng"
		}
		origin := r.Header.Get("Origin")
		for _, allowed := range strings.Split(allowedOrigins, ",") {
			if strings.TrimSpace(allowed) == origin && origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-Officer-ID")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func tenantMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID := r.Header.Get("X-Tenant-ID")
		if tenantID == "" {
			tenantID = "default"
		}
		r.Header.Set("X-Tenant-ID", tenantID)
		next.ServeHTTP(w, r)
	})
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s %s %v", r.Method, r.RequestURI, r.Header.Get("X-Tenant-ID"), time.Since(start))
	})
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	json.NewEncoder(w).Encode(map[string]string{"status": "healthy", "service": "treasury-service"})
}

// Helper functions
func getTenantID(r *http.Request) string {
	return r.Header.Get("X-Tenant-ID")
}

func getUserID(r *http.Request) string {
	userID := r.Header.Get("X-User-ID")
	if userID == "" {
		userID = "system"
	}
	return userID
}

func getOfficerID(r *http.Request) string {
	officerID := r.Header.Get("X-Officer-ID")
	if officerID == "" {
		officerID = getUserID(r)
	}
	return officerID
}

func respondJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func respondError(w http.ResponseWriter, status int, message string) {
	respondJSON(w, status, map[string]string{"error": message})
}

// Liquidity handlers
func (s *TreasuryServer) getLiquidityPositionHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	position, err := s.liquidityService.GetLiquidityPosition(tenantID, "NGN")
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, position)
}

func (s *TreasuryServer) getLiquidityByCurrencyHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	currency := vars["currency"]
	tenantID := getTenantID(r)
	position, err := s.liquidityService.GetLiquidityPosition(tenantID, currency)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, position)
}

func (s *TreasuryServer) getCashFlowHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	startDate := r.URL.Query().Get("start_date")
	endDate := r.URL.Query().Get("end_date")
	cashFlows, err := s.liquidityService.GetCashFlows(tenantID, startDate, endDate)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"cashFlows": cashFlows})
}

func (s *TreasuryServer) getCashFlowProjectionHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	days := r.URL.Query().Get("days")
	projection := s.liquidityService.GetCashFlowProjection(tenantID, days)
	respondJSON(w, http.StatusOK, map[string]interface{}{"projection": projection})
}

func (s *TreasuryServer) getLiquidityRatiosHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	ratios, err := s.liquidityService.GetLiquidityRatios(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, ratios)
}

func (s *TreasuryServer) getNostroBalancesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	balances, err := s.liquidityService.GetNostroBalances(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"nostroBalances": balances})
}

func (s *TreasuryServer) getVostroBalancesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	balances, err := s.liquidityService.GetVostroBalances(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"vostroBalances": balances})
}

func (s *TreasuryServer) getCRRPositionHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	crr, err := s.liquidityService.GetCRRPosition(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, crr)
}

// FX handlers
func (s *TreasuryServer) listFXPositionsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	positions, err := s.fxService.ListFXPositions(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"positions": positions})
}

func (s *TreasuryServer) getFXPositionHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	currency := vars["currency"]
	tenantID := getTenantID(r)
	position, err := s.fxService.GetFXPosition(tenantID, currency)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, position)
}

func (s *TreasuryServer) listFXDealsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	status := r.URL.Query().Get("status")
	dealType := r.URL.Query().Get("type")
	deals, err := s.fxService.ListFXDeals(tenantID, status, dealType)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"deals": deals})
}

func (s *TreasuryServer) createFXDealHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	officerID := getOfficerID(r)

	// Idempotency check
	if key := idempotencyKey(r); key != "" {
		if handleIdempotency(w, r, tenantID) {
			return
		}
	}

	var req CreateFXDealRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Counterparty limit check before deal confirmation
	if req.CounterPartyID != "" {
		checkReq := &CheckCounterpartyLimitRequest{
			CounterpartyID: req.CounterPartyID,
			DealAmount:     req.BuyAmount,
			Currency:       req.BuyCurrency,
			DealType:       "fx_" + req.DealType,
		}
		result, err := s.counterpartyService.CheckLimit(tenantID, checkReq, s.fxService, s.interbankService, s.investmentService)
		if err != nil {
			respondError(w, http.StatusServiceUnavailable, "counterparty limit check failed: "+err.Error())
			return
		}
		if !result.Allowed {
			respondError(w, http.StatusBadRequest, result.Reason)
			return
		}
	}

	deal, err := s.fxService.CreateFXDeal(tenantID, officerID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Audit event
	logAuditEvent(tenantID, officerID, "fx_deal_created", "fx_deal", deal.DealID, map[string]interface{}{
		"dealType": req.DealType, "buyAmount": req.BuyAmount, "buyCurrency": req.BuyCurrency,
		"sellAmount": req.SellAmount, "sellCurrency": req.SellCurrency, "counterparty": req.CounterParty,
	})

	// Store idempotency response
	if key := idempotencyKey(r); key != "" {
		storeIdempotencyResponse(tenantID, key, r.URL.Path, deal)
	}

	fxDealsTotal.WithLabelValues(req.DealType, "pending").Inc()
	respondJSON(w, http.StatusCreated, deal)
}

func (s *TreasuryServer) getFXDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)

	deal, err := s.fxService.GetFXDeal(tenantID, dealID)
	if err != nil {
		respondError(w, http.StatusNotFound, "FX deal not found")
		return
	}

	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) updateFXDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)

	var deal FXDeal
	if err := json.NewDecoder(r.Body).Decode(&deal); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	deal.DealID = dealID
	deal.TenantID = tenantID

	if err := s.fxService.UpdateFXDeal(&deal); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) approveFXDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	deal, err := s.fxService.ApproveFXDeal(tenantID, dealID, userID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) executeFXDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)

	deal, err := s.fxService.ExecuteFXDeal(tenantID, dealID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	fxDealsTotal.WithLabelValues(deal.DealType, "executed").Inc()
	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) settleFXDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)

	deal, err := s.fxService.SettleFXDeal(tenantID, dealID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	fxDealsTotal.WithLabelValues(deal.DealType, "settled").Inc()
	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) cancelFXDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)

	var req struct {
		Reason string `json:"reason"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	deal, err := s.fxService.CancelFXDeal(tenantID, dealID, req.Reason)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) getFXRatesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	rates, err := s.fxService.GetFXRates(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"rates": rates})
}

func (s *TreasuryServer) getFXPnLHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	pnl, err := s.fxService.GetFXPnL(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, pnl)
}

// Investment handlers
func (s *TreasuryServer) listInvestmentsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	investmentType := r.URL.Query().Get("type")
	status := r.URL.Query().Get("status")
	investments, err := s.investmentService.ListInvestments(tenantID, investmentType, status)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"investments": investments})
}

func (s *TreasuryServer) createInvestmentHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)

	var req CreateInvestmentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	investment, err := s.investmentService.CreateInvestment(tenantID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, investment)
}

func (s *TreasuryServer) getInvestmentHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	investmentID := vars["investment_id"]
	tenantID := getTenantID(r)

	investment, err := s.investmentService.GetInvestment(tenantID, investmentID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Investment not found")
		return
	}

	respondJSON(w, http.StatusOK, investment)
}

func (s *TreasuryServer) updateInvestmentHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	investmentID := vars["investment_id"]
	tenantID := getTenantID(r)

	var investment Investment
	if err := json.NewDecoder(r.Body).Decode(&investment); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	investment.InvestmentID = investmentID
	investment.TenantID = tenantID

	if err := s.investmentService.UpdateInvestment(&investment); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, investment)
}

func (s *TreasuryServer) sellInvestmentHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	investmentID := vars["investment_id"]
	tenantID := getTenantID(r)

	var req struct {
		SalePrice int64 `json:"salePrice"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	investment, err := s.investmentService.SellInvestment(tenantID, investmentID, req.SalePrice)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, investment)
}

func (s *TreasuryServer) getPortfolioSummaryHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	summary, err := s.investmentService.GetPortfolioSummary(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, summary)
}

func (s *TreasuryServer) getMaturingInvestmentsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	days := r.URL.Query().Get("days")
	investments, err := s.investmentService.GetMaturingInvestments(tenantID, days)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"investments": investments})
}

func (s *TreasuryServer) getPortfolioYieldHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	yield, err := s.investmentService.GetPortfolioYield(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, yield)
}

// Interbank handlers
func (s *TreasuryServer) listInterbankDealsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	status := r.URL.Query().Get("status")
	dealType := r.URL.Query().Get("type")
	deals, err := s.interbankService.ListInterbankDeals(tenantID, status, dealType)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"deals": deals})
}

func (s *TreasuryServer) createInterbankDealHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	officerID := getOfficerID(r)

	// Idempotency check
	if key := idempotencyKey(r); key != "" {
		if handleIdempotency(w, r, tenantID) {
			return
		}
	}

	var req CreateInterbankDealRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Counterparty limit check before deal confirmation
	if req.CounterPartyID != "" {
		checkReq := &CheckCounterpartyLimitRequest{
			CounterpartyID: req.CounterPartyID,
			DealAmount:     req.Principal,
			Currency:       req.Currency,
			DealType:       "money_market_" + req.DealType,
		}
		result, err := s.counterpartyService.CheckLimit(tenantID, checkReq, s.fxService, s.interbankService, s.investmentService)
		if err != nil {
			respondError(w, http.StatusServiceUnavailable, "counterparty limit check failed: "+err.Error())
			return
		}
		if !result.Allowed {
			respondError(w, http.StatusBadRequest, result.Reason)
			return
		}
	}

	deal, err := s.interbankService.CreateInterbankDeal(tenantID, officerID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Audit event
	logAuditEvent(tenantID, officerID, "interbank_deal_created", "interbank_deal", deal.DealID, map[string]interface{}{
		"dealType": req.DealType, "principal": req.Principal, "currency": req.Currency,
		"counterparty": req.CounterParty, "interestRate": req.InterestRate,
	})

	// Store idempotency response
	if key := idempotencyKey(r); key != "" {
		storeIdempotencyResponse(tenantID, key, r.URL.Path, deal)
	}

	interbankDealsTotal.WithLabelValues(req.DealType, "pending").Inc()
	respondJSON(w, http.StatusCreated, deal)
}

func (s *TreasuryServer) getInterbankDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)

	deal, err := s.interbankService.GetInterbankDeal(tenantID, dealID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Interbank deal not found")
		return
	}

	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) updateInterbankDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)

	var deal InterbankDeal
	if err := json.NewDecoder(r.Body).Decode(&deal); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	deal.DealID = dealID
	deal.TenantID = tenantID

	if err := s.interbankService.UpdateInterbankDeal(&deal); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) approveInterbankDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	deal, err := s.interbankService.ApproveInterbankDeal(tenantID, dealID, userID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	interbankDealsTotal.WithLabelValues(deal.DealType, "active").Inc()
	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) rolloverInterbankDealHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	dealID := vars["deal_id"]
	tenantID := getTenantID(r)

	var req struct {
		NewMaturityDate string  `json:"newMaturityDate"`
		NewRate         float64 `json:"newRate"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	deal, err := s.interbankService.RolloverDeal(tenantID, dealID, req.NewMaturityDate, req.NewRate)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, deal)
}

func (s *TreasuryServer) getInterbankPositionHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	position, err := s.interbankService.GetInterbankPosition(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, position)
}

func (s *TreasuryServer) getInterbankRatesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	rates := s.interbankService.GetInterbankRates(tenantID)
	respondJSON(w, http.StatusOK, map[string]interface{}{"rates": rates})
}

// ALM handlers
func (s *TreasuryServer) getALMGapHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	currency := r.URL.Query().Get("currency")
	if currency == "" {
		currency = "NGN"
	}
	gap, err := s.almService.GetALMGap(tenantID, currency)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, gap)
}

func (s *TreasuryServer) getGapAnalysisHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	analysis, err := s.almService.GetGapAnalysis(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, analysis)
}

func (s *TreasuryServer) getInterestRateRiskHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	risk, err := s.almService.GetInterestRateRisk(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, risk)
}

func (s *TreasuryServer) getDurationAnalysisHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	analysis, err := s.almService.GetDurationAnalysis(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, analysis)
}

func (s *TreasuryServer) runStressTestHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)

	var req struct {
		Scenario  string  `json:"scenario"`
		RateShift float64 `json:"rateShift"`
		FXShift   float64 `json:"fxShift"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	result, err := s.almService.RunStressTest(tenantID, req.Scenario, req.RateShift, req.FXShift)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, result)
}

func (s *TreasuryServer) getScenarioAnalysisHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	scenarios := s.almService.GetScenarioAnalysis(tenantID)
	respondJSON(w, http.StatusOK, map[string]interface{}{"scenarios": scenarios})
}

// Limit handlers
func (s *TreasuryServer) listLimitsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	limitType := r.URL.Query().Get("type")
	limits, err := s.limitService.ListLimits(tenantID, limitType)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"limits": limits})
}

func (s *TreasuryServer) createLimitHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	userID := getUserID(r)

	var req CreateLimitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	limit, err := s.limitService.CreateLimit(tenantID, userID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, limit)
}

func (s *TreasuryServer) getLimitHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	limitID := vars["limit_id"]
	tenantID := getTenantID(r)

	limit, err := s.limitService.GetLimit(tenantID, limitID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Limit not found")
		return
	}

	respondJSON(w, http.StatusOK, limit)
}

func (s *TreasuryServer) updateLimitHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	limitID := vars["limit_id"]
	tenantID := getTenantID(r)

	var limit TreasuryLimit
	if err := json.NewDecoder(r.Body).Decode(&limit); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	limit.LimitID = limitID
	limit.TenantID = tenantID

	if err := s.limitService.UpdateLimit(&limit); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, limit)
}

func (s *TreasuryServer) getLimitUtilizationHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	utilization, err := s.limitService.GetLimitUtilization(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, utilization)
}

func (s *TreasuryServer) getLimitBreachesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	breaches, err := s.limitService.GetLimitBreaches(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"breaches": breaches})
}

// Officer handlers
func (s *TreasuryServer) listOfficersHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	desk := r.URL.Query().Get("desk")
	officers, err := s.officerService.ListOfficers(tenantID, desk)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"officers": officers})
}

func (s *TreasuryServer) registerOfficerHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)

	var officer TreasuryOfficer
	if err := json.NewDecoder(r.Body).Decode(&officer); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	newOfficer, err := s.officerService.RegisterOfficer(tenantID, &officer)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, newOfficer)
}

func (s *TreasuryServer) getOfficerHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	officerID := vars["officer_id"]
	tenantID := getTenantID(r)

	officer, err := s.officerService.GetOfficer(tenantID, officerID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Officer not found")
		return
	}

	respondJSON(w, http.StatusOK, officer)
}

func (s *TreasuryServer) updateOfficerHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	officerID := vars["officer_id"]
	tenantID := getTenantID(r)

	var officer TreasuryOfficer
	if err := json.NewDecoder(r.Body).Decode(&officer); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	officer.OfficerID = officerID
	officer.TenantID = tenantID

	if err := s.officerService.UpdateOfficer(&officer); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, officer)
}

func (s *TreasuryServer) getOfficerDealsHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	officerID := vars["officer_id"]
	tenantID := getTenantID(r)

	deals, err := s.officerService.GetOfficerDeals(tenantID, officerID, s.fxService, s.interbankService)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, deals)
}

// Dashboard handlers
func (s *TreasuryServer) getDashboardHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	dashboard, err := s.getDashboard(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, dashboard)
}

func (s *TreasuryServer) getDashboardSummaryHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	dashboard, err := s.getDashboard(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	summary := map[string]interface{}{
		"totalLiquidity":   dashboard.TotalLiquidity,
		"lcr":              dashboard.LCR,
		"totalFXPosition":  dashboard.TotalFXPosition,
		"totalInvestments": dashboard.TotalInvestments,
		"limitsBreached":   dashboard.LimitsBreached,
	}
	respondJSON(w, http.StatusOK, summary)
}

func (s *TreasuryServer) getAlertsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	alerts, err := s.getAlerts(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"alerts": alerts})
}

func (s *TreasuryServer) getDashboard(tenantID string) (*TreasuryDashboard, error) {
	dashboard := &TreasuryDashboard{
		Date: time.Now(),
	}

	// Get liquidity data
	liquidity, err := s.liquidityService.GetLiquidityPosition(tenantID, "NGN")
	if err != nil {
		return nil, err
	}
	dashboard.TotalLiquidity = liquidity.NetPosition
	dashboard.LCR = liquidity.LCR
	dashboard.NSFR = liquidity.NSFR
	dashboard.CRR = liquidity.CRR
	dashboard.LiquidityStatus = liquidity.Status

	// Get FX data
	fxPositions, err := s.fxService.ListFXPositions(tenantID)
	if err != nil {
		return nil, err
	}
	for _, pos := range fxPositions {
		dashboard.TotalFXPosition += pos.NetPosition
		dashboard.FXPnL += pos.UnrealizedPnL
	}
	fxDeals, err := s.fxService.ListFXDeals(tenantID, "pending", "")
	if err != nil {
		return nil, err
	}
	dashboard.OpenFXDeals = len(fxDeals)

	// Get investment data
	portfolio, err := s.investmentService.GetPortfolioSummary(tenantID)
	if err != nil {
		return nil, err
	}
	if total, ok := portfolio["totalValue"].(int64); ok {
		dashboard.TotalInvestments = total
	}
	if yield, ok := portfolio["avgYield"].(float64); ok {
		dashboard.InvestmentYield = yield
	}

	// Get interbank data
	interbankPos, err := s.interbankService.GetInterbankPosition(tenantID)
	if err != nil {
		return nil, err
	}
	if placements, ok := interbankPos["placements"].(int64); ok {
		dashboard.Placements = placements
	}
	if takings, ok := interbankPos["takings"].(int64); ok {
		dashboard.Takings = takings
	}
	dashboard.NetInterbankPosition = dashboard.Placements - dashboard.Takings

	// Get ALM data
	almGap, err := s.almService.GetALMGap(tenantID, "NGN")
	if err != nil {
		return nil, err
	}
	dashboard.GapRatio = almGap.GapRatio
	dashboard.ALMStatus = almGap.Status

	// Get limit data
	breaches, err := s.limitService.GetLimitBreaches(tenantID)
	if err != nil {
		return nil, err
	}
	dashboard.LimitsBreached = len(breaches)

	return dashboard, nil
}

func (s *TreasuryServer) getAlerts(tenantID string) ([]map[string]interface{}, error) {
	var alerts []map[string]interface{}

	// Check liquidity alerts
	liquidity, err := s.liquidityService.GetLiquidityPosition(tenantID, "NGN")
	if err != nil {
		return nil, err
	}
	if liquidity.LCR < 100 {
		alerts = append(alerts, map[string]interface{}{
			"type":     "liquidity",
			"severity": "critical",
			"message":  "LCR below regulatory minimum",
			"value":    liquidity.LCR,
		})
	}

	// Check limit breaches
	breaches, err := s.limitService.GetLimitBreaches(tenantID)
	if err != nil {
		return nil, err
	}
	for _, breach := range breaches {
		alerts = append(alerts, map[string]interface{}{
			"type":     "limit_breach",
			"severity": "high",
			"message":  "Limit breached: " + breach.LimitType,
			"value":    breach.Utilization,
		})
	}

	return alerts, nil
}

// Report handlers
func (s *TreasuryServer) getDailyReportHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	date := r.URL.Query().Get("date")
	report, err := s.generateDailyReport(tenantID, date)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, report)
}

func (s *TreasuryServer) getWeeklyReportHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	startDate := r.URL.Query().Get("start_date")
	report := s.generateWeeklyReport(tenantID, startDate)
	respondJSON(w, http.StatusOK, report)
}

func (s *TreasuryServer) getMonthlyReportHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	month := r.URL.Query().Get("month")
	year := r.URL.Query().Get("year")
	report := s.generateMonthlyReport(tenantID, month, year)
	respondJSON(w, http.StatusOK, report)
}

func (s *TreasuryServer) getRegulatoryReportHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	reportType := r.URL.Query().Get("type")
	report := s.generateRegulatoryReport(tenantID, reportType)
	respondJSON(w, http.StatusOK, report)
}

func (s *TreasuryServer) generateDailyReport(tenantID, date string) (map[string]interface{}, error) {
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	dashboard, err := s.getDashboard(tenantID)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"reportType":        "daily",
		"date":              date,
		"liquidity":         dashboard.TotalLiquidity,
		"lcr":               dashboard.LCR,
		"nsfr":              dashboard.NSFR,
		"fxPosition":        dashboard.TotalFXPosition,
		"fxPnL":             dashboard.FXPnL,
		"investments":       dashboard.TotalInvestments,
		"interbankPosition": dashboard.NetInterbankPosition,
		"limitsBreached":    dashboard.LimitsBreached,
		"generatedAt":       time.Now().Format(time.RFC3339),
	}, nil
}

func (s *TreasuryServer) generateWeeklyReport(tenantID, startDate string) map[string]interface{} {
	return map[string]interface{}{
		"reportType":   "weekly",
		"startDate":    startDate,
		"avgLCR":       125.5,
		"avgNSFR":      115.2,
		"fxVolume":     50000000000,
		"fxPnL":        250000000,
		"newDeals":     25,
		"maturedDeals": 18,
		"generatedAt":  time.Now().Format(time.RFC3339),
	}
}

func (s *TreasuryServer) generateMonthlyReport(tenantID, month, year string) map[string]interface{} {
	return map[string]interface{}{
		"reportType":       "monthly",
		"month":            month,
		"year":             year,
		"avgLiquidity":     500000000000,
		"avgLCR":           128.5,
		"avgNSFR":          118.2,
		"totalFXVolume":    200000000000,
		"totalFXPnL":       1000000000,
		"investmentIncome": 2500000000,
		"interbankIncome":  500000000,
		"generatedAt":      time.Now().Format(time.RFC3339),
	}
}

func (s *TreasuryServer) generateRegulatoryReport(tenantID, reportType string) map[string]interface{} {
	return map[string]interface{}{
		"reportType":  reportType,
		"tenantID":    tenantID,
		"lcr":         125.5,
		"nsfr":        115.2,
		"crr":         27.5,
		"fxPosition":  "within_limit",
		"generatedAt": time.Now().Format(time.RFC3339),
	}
}



// --- Idempotency helper for deal capture paths ---

func idempotencyKey(r *http.Request) string {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		key = r.Header.Get("x-idempotency-key")
	}
	return key
}

func handleIdempotency(w http.ResponseWriter, r *http.Request, tenantID string) bool {
	key := idempotencyKey(r)
	if key == "" {
		return false // no idempotency key, proceed normally
	}
	ik, err := checkIdempotency(tenantID, key)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "idempotency check failed")
		return true
	}
	if ik != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotency-Replay", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(ik.Response))
		return true
	}
	return false
}

func storeIdempotencyResponse(tenantID, key, path string, data interface{}) {
	b, _ := json.Marshal(data)
	if err := storeIdempotency(tenantID, key, path, string(b)); err != nil {
		log.Printf("[idempotency] store failed: %v", err)
	}
}

// --- Front Office: Deal Blotter handlers ---

func (s *TreasuryServer) getDealBlotterHandler(w http.ResponseWriter, r *http.Request) {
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
	respondJSON(w, http.StatusOK, map[string]interface{}{"entries": entries})
}

// --- Front Office: Counterparty handlers ---

func (s *TreasuryServer) listCounterpartiesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	cps, err := s.counterpartyService.ListCounterparties(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"counterparties": cps})
}

func (s *TreasuryServer) createCounterpartyHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var req CreateCounterpartyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	cp, err := s.counterpartyService.CreateCounterparty(tenantID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	respondJSON(w, http.StatusCreated, cp)
}

func (s *TreasuryServer) getCounterpartyHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	cpID := vars["counterparty_id"]
	tenantID := getTenantID(r)
	cp, err := s.counterpartyService.GetCounterparty(tenantID, cpID)
	if err != nil {
		respondError(w, http.StatusNotFound, "counterparty not found")
		return
	}
	respondJSON(w, http.StatusOK, cp)
}

func (s *TreasuryServer) updateCounterpartyHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	cpID := vars["counterparty_id"]
	tenantID := getTenantID(r)
	var cp Counterparty
	if err := json.NewDecoder(r.Body).Decode(&cp); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	cp.CounterpartyID = cpID
	cp.TenantID = tenantID
	if err := s.counterpartyService.UpdateCounterparty(tenantID, &cp); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, cp)
}

func (s *TreasuryServer) checkCounterpartyLimitHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	cpID := vars["counterparty_id"]
	tenantID := getTenantID(r)
	var req CheckCounterpartyLimitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	req.CounterpartyID = cpID
	result, err := s.counterpartyService.CheckLimit(tenantID, &req, s.fxService, s.interbankService, s.investmentService)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, result)
}

// --- Middle Office: Mark-to-Market handlers ---

func (s *TreasuryServer) listMTMConfigsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	configs, err := s.markToMarketService.GetConfigs(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"configs": configs})
}

func (s *TreasuryServer) updateMTMConfigHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	configID := vars["config_id"]
	tenantID := getTenantID(r)
	var cfg MarkToMarketConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	cfg.ConfigID = configID
	cfg.TenantID = tenantID
	if err := s.markToMarketService.UpdateConfig(tenantID, &cfg); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, cfg)
}

func (s *TreasuryServer) revalueFXHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	vals, err := s.markToMarketService.RevalueFX(tenantID, s.fxService)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"valuations": vals})
}

func (s *TreasuryServer) revalueFixedIncomeHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	vals, err := s.markToMarketService.RevalueFixedIncome(tenantID, s.investmentService)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"valuations": vals})
}

func (s *TreasuryServer) getMTMValuationsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	vals, err := s.markToMarketService.GetLatestValuations(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"valuations": vals})
}

// --- Middle Office: Exposure handlers ---

func (s *TreasuryServer) getExposureHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	exposure, err := s.exposureService.GetLatestExposure(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, exposure)
}

func (s *TreasuryServer) computeExposureHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	exposure, err := s.exposureService.ComputeExposure(tenantID, s.fxService, s.interbankService, s.investmentService)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, exposure)
}

func (s *TreasuryServer) getExposureHistoryHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	limit := 30
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	history, err := s.exposureService.GetExposureHistory(tenantID, limit)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"history": history})
}

// --- Back Office: Confirmation handlers ---

func (s *TreasuryServer) listConfirmationsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	confs, err := s.settlementService.ListConfirmations(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"confirmations": confs})
}

func (s *TreasuryServer) createConfirmationHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var req struct {
		DealID         string `json:"dealID"`
		DealType       string `json:"dealType"`
		CounterParty   string `json:"counterParty"`
		CounterPartyID string `json:"counterPartyID"`
		Details        string `json:"details"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	conf, err := s.settlementService.GenerateConfirmation(tenantID, req.DealID, req.DealType, req.CounterParty, req.CounterPartyID, req.Details)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	respondJSON(w, http.StatusCreated, conf)
}

func (s *TreasuryServer) sendConfirmationHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	confID := vars["confirmation_id"]
	tenantID := getTenantID(r)
	conf, err := s.settlementService.MarkConfirmationSent(tenantID, confID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, conf)
}

// --- Back Office: Settlement Instruction handlers ---

func (s *TreasuryServer) listSettlementInstructionsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	insts, err := s.settlementService.ListSettlementInstructions(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"instructions": insts})
}

func (s *TreasuryServer) createSettlementInstructionHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var req CreateSettlementInstructionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	inst, err := s.settlementService.CreateSettlementInstruction(tenantID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	respondJSON(w, http.StatusCreated, inst)
}

func (s *TreasuryServer) getSettlementInstructionHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	instID := vars["instruction_id"]
	tenantID := getTenantID(r)
	inst, err := s.settlementService.GetSettlementInstruction(tenantID, instID)
	if err != nil {
		respondError(w, http.StatusNotFound, "settlement instruction not found")
		return
	}
	respondJSON(w, http.StatusOK, inst)
}

func (s *TreasuryServer) instructSettlementHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	instID := vars["instruction_id"]
	tenantID := getTenantID(r)
	inst, err := s.settlementService.MarkInstructionInstructed(tenantID, instID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, inst)
}

func (s *TreasuryServer) confirmSettlementHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	instID := vars["instruction_id"]
	tenantID := getTenantID(r)
	inst, err := s.settlementService.ConfirmSettlementInstruction(tenantID, instID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, inst)
}

// --- Back Office: Nostro Reconciliation handlers ---

func (s *TreasuryServer) listNostroReconciliationHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	entries, err := s.settlementService.ListNostroReconciliationEntries(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"entries": entries})
}

func (s *TreasuryServer) createNostroReconciliationHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var req CreateNostroReconciliationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	entry, err := s.settlementService.CreateNostroReconciliationEntry(tenantID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	respondJSON(w, http.StatusCreated, entry)
}

func (s *TreasuryServer) getNostroReconciliationHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	entryID := vars["entry_id"]
	tenantID := getTenantID(r)
	entry, err := s.settlementService.GetNostroReconciliationEntry(tenantID, entryID)
	if err != nil {
		respondError(w, http.StatusNotFound, "nostro reconciliation entry not found")
		return
	}
	respondJSON(w, http.StatusOK, entry)
}

func (s *TreasuryServer) updateNostroReconciliationStatusHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	entryID := vars["entry_id"]
	tenantID := getTenantID(r)
	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	entry, err := s.settlementService.UpdateNostroReconciliationStatus(tenantID, entryID, req.Status)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, entry)
}

// --- Audit Events handler ---

func (s *TreasuryServer) listAuditEventsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	entityType := r.URL.Query().Get("entity_type")
	entityID := r.URL.Query().Get("entity_id")
	all, err := auditEventRepo.list(tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	var filtered []*AuditEvent
	for _, e := range all {
		if entityType != "" && e.EntityType != entityType {
			continue
		}
		if entityID != "" && e.EntityID != entityID {
			continue
		}
		filtered = append(filtered, e)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"events": filtered})
}
