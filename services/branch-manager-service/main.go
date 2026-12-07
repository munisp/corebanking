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
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// sharedHTTPClient is declared in middleware_integration.go (single
// process-wide pooled HTTP client per package).

// Prometheus metrics
var (
	transactionsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "branch_transactions_total",
			Help: "Total number of branch transactions",
		},
		[]string{"branch_id", "type"},
	)

	approvalsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "branch_approvals_total",
			Help: "Total number of approvals",
		},
		[]string{"branch_id", "type", "status"},
	)

	staffCount = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "branch_staff_count",
			Help: "Number of staff at branch",
		},
		[]string{"branch_id", "status"},
	)

	cashPosition = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "branch_cash_position",
			Help: "Current cash position at branch",
		},
		[]string{"branch_id"},
	)

	incidentsGauge = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "branch_incidents",
			Help: "Number of open incidents",
		},
		[]string{"branch_id", "severity"},
	)
)

// BranchServer holds all services
type BranchServer struct {
	branchService      *BranchService
	staffService       *StaffService
	scheduleService    *ScheduleService
	approvalService    *ApprovalService
	performanceService *PerformanceService
	cashService        *CashService
	incidentService    *IncidentService
	middleware         *MiddlewareIntegration
}

// NewBranchServer creates a new server instance
func NewBranchServer() *BranchServer {
	tenantID := os.Getenv("DEFAULT_TENANT_ID")
	if tenantID == "" {
		tenantID = "default"
	}

	return &BranchServer{
		branchService:      NewBranchService(tenantID),
		staffService:       NewStaffService(tenantID),
		scheduleService:    NewScheduleService(tenantID),
		approvalService:    NewApprovalService(tenantID),
		performanceService: NewPerformanceService(tenantID),
		cashService:        NewCashService(tenantID),
		incidentService:    NewIncidentService(tenantID),
		middleware:         NewMiddlewareIntegration(tenantID),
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
	server := NewBranchServer()
	router := mux.NewRouter()

	// Middleware
	router.Use(corsMiddleware)
	router.Use(tenantMiddleware)
	router.Use(loggingMiddleware)
	router.Use(auditMiddleware)

	// Health and metrics
	router.HandleFunc("/health", healthHandler).Methods("GET")
	router.Handle("/metrics", promhttp.Handler()).Methods("GET")

	// API routes
	api := router.PathPrefix("/api/v1").Subrouter()

	// Branch Management
	api.HandleFunc("/branches", server.listBranchesHandler).Methods("GET")
	api.HandleFunc("/branches", server.createBranchHandler).Methods("POST")
	api.HandleFunc("/branches/{branch_id}", server.getBranchHandler).Methods("GET")
	api.HandleFunc("/branches/{branch_id}", server.updateBranchHandler).Methods("PUT")
	api.HandleFunc("/branches/{branch_id}/status", server.updateBranchStatusHandler).Methods("PATCH")

	// Staff Management
	api.HandleFunc("/staff", server.listStaffHandler).Methods("GET")
	api.HandleFunc("/staff", server.createStaffHandler).Methods("POST")
	api.HandleFunc("/staff/{staff_id}", server.getStaffHandler).Methods("GET")
	api.HandleFunc("/staff/{staff_id}", server.updateStaffHandler).Methods("PUT")
	api.HandleFunc("/staff/{staff_id}/status", server.updateStaffStatusHandler).Methods("PATCH")
	api.HandleFunc("/staff/{staff_id}/transfer", server.transferStaffHandler).Methods("POST")

	// Schedule Management
	api.HandleFunc("/schedules", server.listSchedulesHandler).Methods("GET")
	api.HandleFunc("/schedules", server.createScheduleHandler).Methods("POST")
	api.HandleFunc("/schedules/{schedule_id}", server.getScheduleHandler).Methods("GET")
	api.HandleFunc("/schedules/{schedule_id}", server.updateScheduleHandler).Methods("PUT")
	api.HandleFunc("/schedules/{schedule_id}/status", server.updateScheduleStatusHandler).Methods("PATCH")
	api.HandleFunc("/schedules/weekly", server.getWeeklyScheduleHandler).Methods("GET")
	api.HandleFunc("/schedules/generate", server.generateScheduleHandler).Methods("POST")

	// Leave Management
	api.HandleFunc("/leave-requests", server.listLeaveRequestsHandler).Methods("GET")
	api.HandleFunc("/leave-requests", server.createLeaveRequestHandler).Methods("POST")
	api.HandleFunc("/leave-requests/{request_id}", server.getLeaveRequestHandler).Methods("GET")
	api.HandleFunc("/leave-requests/{request_id}/approve", server.approveLeaveRequestHandler).Methods("POST")
	api.HandleFunc("/leave-requests/{request_id}/reject", server.rejectLeaveRequestHandler).Methods("POST")
	api.HandleFunc("/leave-requests/{request_id}/cancel", server.cancelLeaveRequestHandler).Methods("POST")

	// Approval Management
	api.HandleFunc("/approvals", server.listApprovalsHandler).Methods("GET")
	api.HandleFunc("/approvals", server.createApprovalHandler).Methods("POST")
	api.HandleFunc("/approvals/{request_id}", server.getApprovalHandler).Methods("GET")
	api.HandleFunc("/approvals/{request_id}/approve", server.approveRequestHandler).Methods("POST")
	api.HandleFunc("/approvals/{request_id}/reject", server.rejectRequestHandler).Methods("POST")
	api.HandleFunc("/approvals/{request_id}/escalate", server.escalateRequestHandler).Methods("POST")
	api.HandleFunc("/approvals/pending", server.listPendingApprovalsHandler).Methods("GET")
	api.HandleFunc("/approvals/urgent", server.listUrgentApprovalsHandler).Methods("GET")

	// Performance & Targets
	api.HandleFunc("/targets", server.listTargetsHandler).Methods("GET")
	api.HandleFunc("/targets", server.createTargetHandler).Methods("POST")
	api.HandleFunc("/targets/{target_id}", server.getTargetHandler).Methods("GET")
	api.HandleFunc("/targets/{target_id}", server.updateTargetHandler).Methods("PUT")
	api.HandleFunc("/performance", server.getPerformanceHandler).Methods("GET")
	api.HandleFunc("/performance/daily", server.getDailyPerformanceHandler).Methods("GET")
	api.HandleFunc("/performance/monthly", server.getMonthlyPerformanceHandler).Methods("GET")
	api.HandleFunc("/performance/compare", server.comparePerformanceHandler).Methods("GET")

	// Cash Management
	api.HandleFunc("/cash", server.getCashPositionHandler).Methods("GET")
	api.HandleFunc("/cash/daily", server.getDailyCashHandler).Methods("GET")
	api.HandleFunc("/cash/reconcile", server.reconcileCashHandler).Methods("POST")
	api.HandleFunc("/cash/requests", server.listCashRequestsHandler).Methods("GET")
	api.HandleFunc("/cash/requests", server.createCashRequestHandler).Methods("POST")
	api.HandleFunc("/cash/requests/{request_id}", server.getCashRequestHandler).Methods("GET")
	api.HandleFunc("/cash/requests/{request_id}/approve", server.approveCashRequestHandler).Methods("POST")
	api.HandleFunc("/cash/requests/{request_id}/complete", server.completeCashRequestHandler).Methods("POST")

	// Incident Management
	api.HandleFunc("/incidents", server.listIncidentsHandler).Methods("GET")
	api.HandleFunc("/incidents", server.createIncidentHandler).Methods("POST")
	api.HandleFunc("/incidents/{incident_id}", server.getIncidentHandler).Methods("GET")
	api.HandleFunc("/incidents/{incident_id}", server.updateIncidentHandler).Methods("PUT")
	api.HandleFunc("/incidents/{incident_id}/assign", server.assignIncidentHandler).Methods("POST")
	api.HandleFunc("/incidents/{incident_id}/resolve", server.resolveIncidentHandler).Methods("POST")
	api.HandleFunc("/incidents/{incident_id}/close", server.closeIncidentHandler).Methods("POST")

	// Dashboard
	api.HandleFunc("/dashboard", server.getDashboardHandler).Methods("GET")
	api.HandleFunc("/dashboard/summary", server.getDashboardSummaryHandler).Methods("GET")
	api.HandleFunc("/dashboard/queue", server.getQueueStatusHandler).Methods("GET")

	// Reports
	api.HandleFunc("/reports/daily", server.getDailyReportHandler).Methods("GET")
	api.HandleFunc("/reports/weekly", server.getWeeklyReportHandler).Methods("GET")
	api.HandleFunc("/reports/monthly", server.getMonthlyReportHandler).Methods("GET")
	api.HandleFunc("/reports/staff-performance", server.getStaffPerformanceReportHandler).Methods("GET")
	registerMissingRoutes(router)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8125"
	}

	log.Printf("Branch Manager Service starting on port %s", port)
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
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-Branch-ID, x-keycloak-id")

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
	json.NewEncoder(w).Encode(map[string]string{"status": "healthy", "service": "branch-manager-service"})
}

// Helper functions
func getTenantID(r *http.Request) string {
	return r.Header.Get("X-Tenant-ID")
}

func getBranchID(r *http.Request) string {
	branchID := r.Header.Get("X-Branch-ID")
	if branchID == "" {
		branchID = mux.Vars(r)["branch_id"]
	}
	return branchID
}

func getUserID(r *http.Request) string {
	userID := r.Header.Get("x-keycloak-id")
	if userID == "" {
		userID = "system"
	}
	return userID
}

func respondJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func respondError(w http.ResponseWriter, status int, message string) {
	respondJSON(w, status, map[string]string{"error": message})
}

// Branch handlers
func (s *BranchServer) listBranchesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	region := r.URL.Query().Get("region")
	status := r.URL.Query().Get("status")

	branches, err := s.branchService.ListBranches(tenantID, region, status)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"branches": branches})
}

func (s *BranchServer) createBranchHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)

	var req CreateBranchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	branch, err := s.branchService.CreateBranch(tenantID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, branch)
}

func (s *BranchServer) getBranchHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	branchID := vars["branch_id"]
	tenantID := getTenantID(r)

	branch, err := s.branchService.GetBranch(tenantID, branchID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Branch not found")
		return
	}

	respondJSON(w, http.StatusOK, branch)
}

func (s *BranchServer) updateBranchHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	branchID := vars["branch_id"]
	tenantID := getTenantID(r)

	var branch Branch
	if err := json.NewDecoder(r.Body).Decode(&branch); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	branch.BranchID = branchID
	branch.TenantID = tenantID

	if err := s.branchService.UpdateBranch(&branch); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, branch)
}

func (s *BranchServer) updateBranchStatusHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	branchID := vars["branch_id"]
	tenantID := getTenantID(r)

	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := s.branchService.UpdateBranchStatus(tenantID, branchID, req.Status); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

// Staff handlers
func (s *BranchServer) listStaffHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	role := r.URL.Query().Get("role")
	status := r.URL.Query().Get("status")

	staff, err := s.staffService.ListStaff(tenantID, branchID, role, status)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"staff": staff})
}

func (s *BranchServer) createStaffHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)

	var req CreateStaffRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	staff, err := s.staffService.CreateStaff(tenantID, branchID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	staffCount.WithLabelValues(branchID, "active").Inc()
	respondJSON(w, http.StatusCreated, staff)
}

func (s *BranchServer) getStaffHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	staffID := vars["staff_id"]
	tenantID := getTenantID(r)

	staff, err := s.staffService.GetStaff(tenantID, staffID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Staff not found")
		return
	}

	respondJSON(w, http.StatusOK, staff)
}

func (s *BranchServer) updateStaffHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	staffID := vars["staff_id"]
	tenantID := getTenantID(r)

	var staff BranchStaff
	if err := json.NewDecoder(r.Body).Decode(&staff); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	staff.StaffID = staffID
	staff.TenantID = tenantID

	if err := s.staffService.UpdateStaff(&staff); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, staff)
}

func (s *BranchServer) updateStaffStatusHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	staffID := vars["staff_id"]
	tenantID := getTenantID(r)

	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := s.staffService.UpdateStaffStatus(tenantID, staffID, req.Status); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *BranchServer) transferStaffHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	staffID := vars["staff_id"]
	tenantID := getTenantID(r)

	var req struct {
		ToBranchID string `json:"toBranchID"`
		Reason     string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := s.staffService.TransferStaff(tenantID, staffID, req.ToBranchID, req.Reason); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "transferred"})
}

// Schedule handlers
func (s *BranchServer) listSchedulesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	date := r.URL.Query().Get("date")

	schedules, err := s.scheduleService.ListSchedules(tenantID, branchID, date)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"schedules": schedules})
}

func (s *BranchServer) createScheduleHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	userID := getUserID(r)

	var req CreateScheduleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	schedule, err := s.scheduleService.CreateSchedule(tenantID, branchID, userID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, schedule)
}

func (s *BranchServer) getScheduleHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	scheduleID := vars["schedule_id"]
	tenantID := getTenantID(r)

	schedule, err := s.scheduleService.GetSchedule(tenantID, scheduleID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Schedule not found")
		return
	}

	respondJSON(w, http.StatusOK, schedule)
}

func (s *BranchServer) updateScheduleHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	scheduleID := vars["schedule_id"]
	tenantID := getTenantID(r)

	var schedule StaffSchedule
	if err := json.NewDecoder(r.Body).Decode(&schedule); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	schedule.ScheduleID = scheduleID
	schedule.TenantID = tenantID

	if err := s.scheduleService.UpdateSchedule(&schedule); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, schedule)
}

func (s *BranchServer) updateScheduleStatusHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	scheduleID := vars["schedule_id"]
	tenantID := getTenantID(r)

	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := s.scheduleService.UpdateScheduleStatus(tenantID, scheduleID, req.Status); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *BranchServer) getWeeklyScheduleHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	startDate := r.URL.Query().Get("start_date")

	schedule, err := s.scheduleService.GetWeeklySchedule(tenantID, branchID, startDate)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, schedule)
}

func (s *BranchServer) generateScheduleHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	userID := getUserID(r)

	var req struct {
		StartDate string `json:"startDate"`
		EndDate   string `json:"endDate"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	schedules, err := s.scheduleService.GenerateSchedule(tenantID, branchID, userID, req.StartDate, req.EndDate, s.staffService)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, map[string]interface{}{"schedules": schedules})
}

// Leave request handlers
func (s *BranchServer) listLeaveRequestsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	status := r.URL.Query().Get("status")

	requests, err := s.scheduleService.ListLeaveRequests(tenantID, branchID, status)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"leaveRequests": requests})
}

func (s *BranchServer) createLeaveRequestHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)

	var req CreateLeaveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	leaveReq, err := s.scheduleService.CreateLeaveRequest(tenantID, branchID, &req, s.staffService)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, leaveReq)
}

func (s *BranchServer) getLeaveRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)

	leaveReq, err := s.scheduleService.GetLeaveRequest(tenantID, requestID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Leave request not found")
		return
	}

	respondJSON(w, http.StatusOK, leaveReq)
}

func (s *BranchServer) approveLeaveRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	leaveReq, err := s.scheduleService.ApproveLeaveRequest(tenantID, requestID, userID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, leaveReq)
}

func (s *BranchServer) rejectLeaveRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	var req struct {
		Reason string `json:"reason"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	leaveReq, err := s.scheduleService.RejectLeaveRequest(tenantID, requestID, userID, req.Reason)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, leaveReq)
}

func (s *BranchServer) cancelLeaveRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)

	leaveReq, err := s.scheduleService.CancelLeaveRequest(tenantID, requestID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, leaveReq)
}

// Approval handlers
func (s *BranchServer) listApprovalsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	status := r.URL.Query().Get("status")
	requestType := r.URL.Query().Get("type")

	approvals, err := s.approvalService.ListApprovals(tenantID, branchID, status, requestType)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"approvals": approvals})
}

func (s *BranchServer) createApprovalHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	userID := getUserID(r)

	var req CreateApprovalRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	approval, err := s.approvalService.CreateApproval(tenantID, branchID, userID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	approvalsTotal.WithLabelValues(branchID, req.RequestType, "pending").Inc()
	respondJSON(w, http.StatusCreated, approval)
}

func (s *BranchServer) getApprovalHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)

	approval, err := s.approvalService.GetApproval(tenantID, requestID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Approval request not found")
		return
	}

	respondJSON(w, http.StatusOK, approval)
}

func (s *BranchServer) approveRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	var req ApproveRequestPayload
	json.NewDecoder(r.Body).Decode(&req)
	req.RequestID = requestID

	approval, err := s.approvalService.ApproveRequest(tenantID, userID, &req)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	approvalsTotal.WithLabelValues(approval.BranchID, approval.RequestType, "approved").Inc()
	respondJSON(w, http.StatusOK, approval)
}

func (s *BranchServer) rejectRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	var req RejectRequestPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	req.RequestID = requestID

	approval, err := s.approvalService.RejectRequest(tenantID, userID, &req)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	approvalsTotal.WithLabelValues(approval.BranchID, approval.RequestType, "rejected").Inc()
	respondJSON(w, http.StatusOK, approval)
}

func (s *BranchServer) escalateRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	var req struct {
		EscalateTo string `json:"escalateTo"`
		Reason     string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	approval, err := s.approvalService.EscalateRequest(tenantID, requestID, userID, req.EscalateTo, req.Reason)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, approval)
}

func (s *BranchServer) listPendingApprovalsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)

	approvals, err := s.approvalService.ListApprovals(tenantID, branchID, "pending", "")
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"approvals": approvals})
}

func (s *BranchServer) listUrgentApprovalsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)

	approvals, err := s.approvalService.ListUrgentApprovals(tenantID, branchID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"approvals": approvals})
}

// Performance handlers
func (s *BranchServer) listTargetsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	period := r.URL.Query().Get("period")

	targets, err := s.performanceService.ListTargets(tenantID, branchID, period)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"targets": targets})
}

func (s *BranchServer) createTargetHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)

	var req CreateTargetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	target, err := s.performanceService.CreateTarget(tenantID, branchID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, target)
}

func (s *BranchServer) getTargetHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	targetID := vars["target_id"]
	tenantID := getTenantID(r)

	target, err := s.performanceService.GetTarget(tenantID, targetID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Target not found")
		return
	}

	respondJSON(w, http.StatusOK, target)
}

func (s *BranchServer) updateTargetHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	targetID := vars["target_id"]
	tenantID := getTenantID(r)

	var target BranchTarget
	if err := json.NewDecoder(r.Body).Decode(&target); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	target.TargetID = targetID
	target.TenantID = tenantID

	if err := s.performanceService.UpdateTarget(&target); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, target)
}

func (s *BranchServer) getPerformanceHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	period := r.URL.Query().Get("period")

	performance, err := s.performanceService.GetPerformance(tenantID, branchID, period)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, performance)
}

func (s *BranchServer) getDailyPerformanceHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	date := r.URL.Query().Get("date")

	performance, err := s.performanceService.GetDailyPerformance(tenantID, branchID, date)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, performance)
}

func (s *BranchServer) getMonthlyPerformanceHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	month := r.URL.Query().Get("month")
	year := r.URL.Query().Get("year")

	performance, err := s.performanceService.GetMonthlyPerformance(tenantID, branchID, month, year)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, performance)
}

func (s *BranchServer) comparePerformanceHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	compareTo := r.URL.Query().Get("compare_to")
	period := r.URL.Query().Get("period")

	comparison, err := s.performanceService.ComparePerformance(tenantID, branchID, compareTo, period)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, comparison)
}

// Cash management handlers
func (s *BranchServer) getCashPositionHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)

	position, err := s.cashService.GetCashPosition(tenantID, branchID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	cashPosition.WithLabelValues(branchID).Set(float64(position.ClosingBalance))
	respondJSON(w, http.StatusOK, position)
}

func (s *BranchServer) getDailyCashHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	date := r.URL.Query().Get("date")

	cash, err := s.cashService.GetDailyCash(tenantID, branchID, date)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, cash)
}

func (s *BranchServer) reconcileCashHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	userID := getUserID(r)

	var req struct {
		Date  string `json:"date"`
		Notes string `json:"notes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	cash, err := s.cashService.ReconcileCash(tenantID, branchID, userID, req.Date, req.Notes)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, cash)
}

func (s *BranchServer) listCashRequestsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	status := r.URL.Query().Get("status")

	requests, err := s.cashService.ListCashRequests(tenantID, branchID, status)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"cashRequests": requests})
}

func (s *BranchServer) createCashRequestHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	userID := getUserID(r)

	var req CreateCashRequestPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	cashReq, err := s.cashService.CreateCashRequest(tenantID, branchID, userID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, cashReq)
}

func (s *BranchServer) getCashRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)

	cashReq, err := s.cashService.GetCashRequest(tenantID, requestID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Cash request not found")
		return
	}

	respondJSON(w, http.StatusOK, cashReq)
}

func (s *BranchServer) approveCashRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	cashReq, err := s.cashService.ApproveCashRequest(tenantID, requestID, userID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, cashReq)
}

func (s *BranchServer) completeCashRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	requestID := vars["request_id"]
	tenantID := getTenantID(r)

	var req struct {
		Notes string `json:"notes"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	cashReq, err := s.cashService.CompleteCashRequest(tenantID, requestID, req.Notes)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, cashReq)
}

// Incident handlers
func (s *BranchServer) listIncidentsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	status := r.URL.Query().Get("status")
	severity := r.URL.Query().Get("severity")

	incidents, err := s.incidentService.ListIncidents(tenantID, branchID, status, severity)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"incidents": incidents})
}

func (s *BranchServer) createIncidentHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	userID := getUserID(r)

	var req CreateIncidentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	incident, err := s.incidentService.CreateIncident(tenantID, branchID, userID, &req)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	incidentsGauge.WithLabelValues(branchID, req.Severity).Inc()
	respondJSON(w, http.StatusCreated, incident)
}

func (s *BranchServer) getIncidentHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	incidentID := vars["incident_id"]
	tenantID := getTenantID(r)

	incident, err := s.incidentService.GetIncident(tenantID, incidentID)
	if err != nil {
		respondError(w, http.StatusNotFound, "Incident not found")
		return
	}

	respondJSON(w, http.StatusOK, incident)
}

func (s *BranchServer) updateIncidentHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	incidentID := vars["incident_id"]
	tenantID := getTenantID(r)

	var incident BranchIncident
	if err := json.NewDecoder(r.Body).Decode(&incident); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	incident.IncidentID = incidentID
	incident.TenantID = tenantID

	if err := s.incidentService.UpdateIncident(&incident); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, incident)
}

func (s *BranchServer) assignIncidentHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	incidentID := vars["incident_id"]
	tenantID := getTenantID(r)

	var req struct {
		AssignTo string `json:"assignTo"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	incident, err := s.incidentService.AssignIncident(tenantID, incidentID, req.AssignTo)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, incident)
}

func (s *BranchServer) resolveIncidentHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	incidentID := vars["incident_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	var req struct {
		Resolution string `json:"resolution"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	incident, err := s.incidentService.ResolveIncident(tenantID, incidentID, userID, req.Resolution)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	incidentsGauge.WithLabelValues(incident.BranchID, incident.Severity).Dec()
	respondJSON(w, http.StatusOK, incident)
}

func (s *BranchServer) closeIncidentHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	incidentID := vars["incident_id"]
	tenantID := getTenantID(r)
	userID := getUserID(r)

	incident, err := s.incidentService.CloseIncident(tenantID, incidentID, userID)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, incident)
}

// Dashboard handlers
func (s *BranchServer) getDashboardHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)

	dashboard, err := s.getDashboard(tenantID, branchID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, dashboard)
}

func (s *BranchServer) getDashboardSummaryHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)

	summary, err := s.getDashboardSummary(tenantID, branchID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, summary)
}

func (s *BranchServer) getQueueStatusHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)

	queue := s.performanceService.GetQueueStatus(tenantID, branchID)
	respondJSON(w, http.StatusOK, queue)
}

func (s *BranchServer) getDashboard(tenantID, branchID string) (*BranchDashboard, error) {
	branch, _ := s.branchService.GetBranch(tenantID, branchID)

	dashboard := &BranchDashboard{
		BranchID: branchID,
	}

	if branch != nil {
		dashboard.BranchName = branch.BranchName
	}

	// Staff summary
	staff, err := s.staffService.ListStaff(tenantID, branchID, "", "")
	if err != nil {
		return nil, err
	}
	dashboard.TotalStaff = len(staff)
	for _, st := range staff {
		if st.Status == "active" {
			dashboard.PresentToday++
		} else if st.Status == "on_leave" {
			dashboard.OnLeave++
		}
	}

	// Pending approvals
	approvals, err := s.approvalService.ListApprovals(tenantID, branchID, "pending", "")
	if err != nil {
		return nil, err
	}
	dashboard.PendingApprovals = len(approvals)
	for _, a := range approvals {
		if a.Priority == "urgent" {
			dashboard.UrgentApprovals++
		}
	}

	// Leave requests
	leaveRequests, err := s.scheduleService.ListLeaveRequests(tenantID, branchID, "pending")
	if err != nil {
		return nil, err
	}
	dashboard.PendingLeaveRequests = len(leaveRequests)

	// Cash position
	cashPos, err := s.cashService.GetCashPosition(tenantID, branchID)
	if err != nil {
		return nil, err
	}
	if cashPos != nil {
		dashboard.CurrentCashPosition = cashPos.ClosingBalance
		dashboard.CashLimit = cashPos.CashLimit
		if cashPos.CashLimit > 0 {
			dashboard.CashUtilization = float64(cashPos.ClosingBalance) / float64(cashPos.CashLimit) * 100
		}
	}

	// Incidents
	incidents, err := s.incidentService.ListIncidents(tenantID, branchID, "open", "")
	if err != nil {
		return nil, err
	}
	dashboard.OpenIncidents = len(incidents)
	for _, inc := range incidents {
		if inc.Severity == "critical" {
			dashboard.CriticalIncidents++
		}
	}

	// Performance
	performance, err := s.performanceService.GetDailyPerformance(tenantID, branchID, "")
	if err != nil {
		return nil, err
	}
	if performance != nil {
		dashboard.TodayTransactions = performance.TotalTransactions
		dashboard.TodayDeposits = performance.TotalDepositAmount
		dashboard.TodayWithdrawals = performance.TotalWithdrawalAmount
		dashboard.TodayNewAccounts = performance.NewAccountsOpened
		dashboard.TodayCustomersServed = performance.CustomersServed
		dashboard.CustomerSatisfaction = performance.CustomerSatisfaction
	}

	// Queue status
	queue := s.performanceService.GetQueueStatus(tenantID, branchID)
	if queueLen, ok := queue["currentQueueLength"].(int); ok {
		dashboard.CurrentQueueLength = queueLen
	}
	if avgWait, ok := queue["avgWaitTime"].(float64); ok {
		dashboard.AvgWaitTime = avgWait
	}

	return dashboard, nil

}

func (s *BranchServer) getDashboardSummary(tenantID, branchID string) (map[string]interface{}, error) {
	dashboard, err := s.getDashboard(tenantID, branchID)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"branchID":          dashboard.BranchID,
		"branchName":        dashboard.BranchName,
		"todayTransactions": dashboard.TodayTransactions,
		"pendingApprovals":  dashboard.PendingApprovals,
		"openIncidents":     dashboard.OpenIncidents,
		"staffPresent":      dashboard.PresentToday,
	}, nil
}

// Report handlers
func (s *BranchServer) getDailyReportHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	date := r.URL.Query().Get("date")

	report, err := s.performanceService.GetDailyReport(tenantID, branchID, date)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, report)
}

func (s *BranchServer) getWeeklyReportHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	startDate := r.URL.Query().Get("start_date")

	report := s.performanceService.GetWeeklyReport(tenantID, branchID, startDate)
	respondJSON(w, http.StatusOK, report)
}

func (s *BranchServer) getMonthlyReportHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	month := r.URL.Query().Get("month")
	year := r.URL.Query().Get("year")

	report := s.performanceService.GetMonthlyReport(tenantID, branchID, month, year)
	respondJSON(w, http.StatusOK, report)
}

func (s *BranchServer) getStaffPerformanceReportHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	branchID := getBranchID(r)
	period := r.URL.Query().Get("period")

	report, err := s.performanceService.GetStaffPerformanceReport(tenantID, branchID, period, s.staffService)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	respondJSON(w, http.StatusOK, report)
}
