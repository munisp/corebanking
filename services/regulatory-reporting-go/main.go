// regulatory-reporting-go — Domain-specific microservice with full protocol implementation
package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
)

// sharedHTTPClient is a process-wide pooled HTTP client for outbound calls
// (replaces per-call &http.Client{} construction).
var sharedHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 25,
		IdleConnTimeout:     90 * time.Second,
	},
}

var startTime = time.Now()

var db *sql.DB

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Service", "regulatory-reporting-go")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{
		"service":     "regulatory-reporting-go",
		"status":      "healthy",
		"uptime_secs": int(time.Since(startTime).Seconds()),
		"domain":      "Regulatory Reporting",
		"middleware": map[string]string{
			"kafka":       "regulatory-reporting.events, regulatory-reporting.audit",
			"postgres":    "regulatory_reporting_records",
			"redis":       "regulatory-reporting_cache",
			"temporal":    "RegulatoryReportingWorkflow",
			"tigerbeetle": "ledger_integration",
			"permify":     "regulatory-reporting.manage",
			"opensearch":  "regulatory-reporting-2026",
		},
	})
}

func handleList(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_unavailable", "detail": "postgres not connected"})
		return
	}
	rows, err := db.Query("SELECT id, report_type, status, created_at, completed_at, metadata FROM regulatory_reports ORDER BY created_at DESC LIMIT 100")
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}
	defer rows.Close()

	var records []map[string]interface{}
	for rows.Next() {
		var id, reportType, status, createdAt string
		var completedAt sql.NullString
		var metadata sql.NullString
		if err := rows.Scan(&id, &reportType, &status, &createdAt, &completedAt, &metadata); err != nil {
			continue
		}
		rec := map[string]interface{}{
			"id":        id,
			"type":      reportType,
			"status":    status,
			"createdAt": createdAt,
		}
		if completedAt.Valid {
			rec["completedAt"] = completedAt.String
		}
		if metadata.Valid {
			var m map[string]interface{}
			if err := json.Unmarshal([]byte(metadata.String), &m); err == nil {
				rec["metadata"] = m
			}
		}
		records = append(records, rec)
	}
	respondJSON(w, 200, map[string]interface{}{"records": records, "total": len(records), "domain": "Regulatory Reporting"})
}

func handleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	if db == nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_unavailable", "detail": "postgres not connected"})
		return
	}
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid_json"})
		return
	}
	id := fmt.Sprintf("REC-%d", time.Now().UnixNano())
	reportType, _ := body["report_type"].(string)
	if reportType == "" {
		reportType = "compliance_report"
	}
	var metadata sql.NullString
	if m, ok := body["metadata"].(map[string]interface{}); ok {
		mb, _ := json.Marshal(m)
		metadata = sql.NullString{String: string(mb), Valid: true}
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		tenantID = "platform"
	}

	tx, err := db.Begin()
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}
	defer tx.Rollback()

	_, err = tx.Exec(`INSERT INTO regulatory_reports (id, report_type, status, metadata, tenant_id) VALUES ($1, $2, $3, $4, $5)`,
		id, reportType, "operational", metadata, tenantID)
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}

	payload, _ := json.Marshal(map[string]interface{}{"id": id, "report_type": reportType, "tenant_id": tenantID})
	_, err = tx.Exec(`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"regulatory_reports.created", id, string(payload))
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}

	if err := tx.Commit(); err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}

	body["id"] = id
	body["status"] = "operational"
	body["createdAt"] = time.Now().Format(time.RFC3339)
	respondJSON(w, 201, map[string]interface{}{"created": true, "record": body})
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_unavailable", "detail": "postgres not connected"})
		return
	}
	var total, active, pending, archived int64
	err := db.QueryRow(`
		SELECT COUNT(*),
			COUNT(*) FILTER (WHERE status = 'operational'),
			COUNT(*) FILTER (WHERE status = 'under_review'),
			COUNT(*) FILTER (WHERE status = 'archived')
		FROM regulatory_reports
	`).Scan(&total, &active, &pending, &archived)
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}
	respondJSON(w, 200, map[string]interface{}{
		"total": total, "active": active, "pending": pending, "archived": archived,
		"lastUpdated": time.Now().Format(time.RFC3339),
	})
}

// ── MIDDLEWARE: JWT Validation (JWKS / RS256, fail-closed) ──────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func jwtRealmURL() string {
	return getEnv("KEYCLOAK_REALM_URL", "http://keycloak:8080/realms/54bank")
}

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
		nBytes, _ := base64.RawURLEncoding.DecodeString(k.N)
		eBytes, _ := base64.RawURLEncoding.DecodeString(k.E)
		if len(eBytes) == 0 {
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

func startJWKSRefresh() {
	go fetchJWKS(jwtRealmURL())
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			fetchJWKS(jwtRealmURL())
		}
	}()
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

// jwtAuthMiddleware validates Bearer tokens against the Keycloak JWKS endpoint
// (RS256 signature + expiry). Fail-closed: requests without a verifiable token
// get 401. Only health/metrics probes are exempt. Tenant identity is derived
// from the verified claims and stamped onto X-Tenant-ID, overwriting any
// caller-supplied value.
func jwtAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" || p == "/readyz" || p == "/livez" || p == "/metrics" || p == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"unauthorized","service":%q}`, "regulatory-reporting-go")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"malformed token","service":%q}`, "regulatory-reporting-go")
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
		json.Unmarshal(headerBytes, &header)
		if header.Alg != "RS256" {
			http.Error(w, `{"error":"unsupported token algorithm"}`, http.StatusUnauthorized)
			return
		}

		jwtCache.mu.RLock()
		pub, ok := jwtCache.keys[header.Kid]
		jwtCache.mu.RUnlock()
		if !ok {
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

		claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]interface{}
		json.Unmarshal(claimsBytes, &claims)
		exp, ok := claims["exp"].(float64)
		if !ok {
			http.Error(w, `{"error":"token missing exp claim"}`, http.StatusUnauthorized)
			return
		}
		if time.Now().Unix() >= int64(exp) {
			http.Error(w, `{"error":"token expired"}`, http.StatusUnauthorized)
			return
		}
		if sub, ok := claims["sub"].(string); ok {
			r.Header.Set("X-User-Id", sub)
		}
		// Tenant identity comes ONLY from verified claims; overwrite any
		// caller-supplied tenant header before invoking the handler.
		if tenant := tenantFromClaims(claims); tenant != "" {
			r.Header.Set("X-Tenant-ID", tenant)
		} else {
			r.Header.Del("X-Tenant-ID")
		}
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func initDB() {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		log.Printf("[regulatory-reporting-go] DATABASE_URL not set — DB endpoints will fail")
		return
	}
	var err error
	db, err = sql.Open("postgres", dbURL)
	if err != nil {
		log.Printf("[regulatory-reporting-go] DB open failed: %v", err)
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(time.Minute * 5)

	if err := db.Ping(); err != nil {
		log.Printf("[regulatory-reporting-go] DB ping failed: %v", err)
		return
	}

	ddls := []string{
		`CREATE TABLE IF NOT EXISTS regulatory_reports (
			id TEXT PRIMARY KEY,
			report_type TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'operational',
			created_at TIMESTAMPTZ DEFAULT NOW(),
			completed_at TIMESTAMPTZ,
			metadata JSONB,
			tenant_id TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rr_status ON regulatory_reports(status)`,
		`CREATE INDEX IF NOT EXISTS idx_rr_tenant ON regulatory_reports(tenant_id)`,
	}
	for _, ddl := range ddls {
		if _, err := db.Exec(ddl); err != nil {
			log.Printf("[regulatory-reporting-go] schema init failed: %v", err)
			return
		}
	}
	log.Printf("[regulatory-reporting-go] DB initialized")
}

// ── Gap-2: CBN eFASS handlers ────────────────────────────────────────────────

func handleEFASSTypes(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	types := []map[string]interface{}{}
	for rt, rules := range efassFieldCatalog {
		types = append(types, map[string]interface{}{
			"return_type": rt,
			"field_count": len(rules),
		})
	}
	respondJSON(w, 200, map[string]interface{}{"return_types": types, "count": len(types)})
}

func handleEFASSValidate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		ReturnType EFASSReturnType        `json:"return_type"`
		Payload    map[string]interface{} `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid json", "detail": err.Error()})
		return
	}
	if body.ReturnType == "" {
		respondJSON(w, 400, map[string]string{"error": "return_type is required"})
		return
	}
	errs := ValidateEFASSReturn(body.ReturnType, body.Payload)
	valid := len(errs) == 0
	result := map[string]interface{}{
		"valid":   valid,
		"errors":  errs,
		"checked": len(efassFieldCatalog[body.ReturnType]),
	}
	if !valid {
		respondJSON(w, 422, result)
		return
	}
	respondJSON(w, 200, result)
}

func handleEFASSSubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		ReturnType  EFASSReturnType        `json:"return_type"`
		Period      string                 `json:"period"`
		BankCode    string                 `json:"bank_code"`
		Payload     map[string]interface{} `json:"payload"`
		SubmittedBy string                 `json:"submitted_by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid json", "detail": err.Error()})
		return
	}
	if body.ReturnType == "" || body.Period == "" || body.BankCode == "" {
		respondJSON(w, 400, map[string]string{"error": "return_type, period, and bank_code are required"})
		return
	}
	// Validate before submission
	validationErrs := ValidateEFASSReturn(body.ReturnType, body.Payload)
	if len(validationErrs) > 0 {
		respondJSON(w, 422, map[string]interface{}{
			"error":  "validation_failed",
			"errors": validationErrs,
		})
		return
	}

	// Tenant from verified JWT claims (fail-closed)
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 403, map[string]string{"error": "tenant required"})
		return
	}

	sub := EFASSSubmission{
		ReturnType:  body.ReturnType,
		Period:      body.Period,
		BankCode:    body.BankCode,
		Payload:     body.Payload,
		TenantID:    tenantID,
		SubmittedBy: body.SubmittedBy,
		SubmittedAt: time.Now().UTC(),
	}

	gw := getEFASSGateway()
	result, err := gw.Submit(sub)
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "gateway_error", "detail": err.Error()})
		return
	}

	// Persist audit record
	if db != nil {
		auditJSON, _ := json.Marshal(map[string]interface{}{
			"return_type": body.ReturnType,
			"period":      body.Period,
			"bank_code":   body.BankCode,
			"tenant_id":   tenantID,
			"gateway_ref": result.GatewayRef,
			"status":      result.Status,
			"errors":      result.Errors,
		})
		_, _ = db.Exec(`
			INSERT INTO regulatory_reports (id, report_type, status, metadata, tenant_id, created_at)
			VALUES ($1, $2, $3, $4, $5, NOW())
		`, result.GatewayRef, string(body.ReturnType), result.Status, string(auditJSON), tenantID)
	}

	code := 200
	if !result.Success {
		code = 422
	}
	respondJSON(w, code, result)
}

func handleEFASSGatewayHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	gw := getEFASSGateway()
	h, err := gw.Health()
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"reachable": false, "error": err.Error()})
		return
	}
	respondJSON(w, 200, h)
}

func main() {
	startJWKSRefresh()
	initDB()

	port := os.Getenv("PORT")
	if port == "" {
		port = "9072"
	}
	http.HandleFunc("/healthz", handleHealthz)
	http.HandleFunc("/readyz", readyzHandler)
	http.HandleFunc("/metrics", metricsHandler)
	http.HandleFunc("/v1/regulatory-reporting/list", handleList)
	http.HandleFunc("/v1/regulatory-reporting/create", handleCreate)
	http.HandleFunc("/v1/regulatory-reporting/stats", handleStats)
	// Gap-2: CBN eFASS certification endpoints
	http.HandleFunc("/v1/efass/types", handleEFASSTypes)
	http.HandleFunc("/v1/efass/validate", handleEFASSValidate)
	http.HandleFunc("/v1/efass/submit", handleEFASSSubmit)
	http.HandleFunc("/v1/efass/gateway-health", handleEFASSGatewayHealth)
	log.Printf("Regulatory Reporting Service (Go) on :%s", port)
	log.Fatal((&http.Server{Addr: ":" + port, Handler: rateLimitMiddleware(jwtAuthMiddleware(countingMiddleware(http.DefaultServeMux))), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}).ListenAndServe())
}

// --- Request metrics (restored fleet-canonical block) ---
var (
	_reqCount uint64
	_errCount uint64
	_bootTime = time.Now()
)

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

func countingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddUint64(&_reqCount, 1)
		rw := &responseWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(rw, r)
		if rw.status >= 400 {
			atomic.AddUint64(&_errCount, 1)
		}
	})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	reqs := atomic.LoadUint64(&_reqCount)
	errs := atomic.LoadUint64(&_errCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"regulatory-reporting-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"regulatory-reporting-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"regulatory-reporting-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		fmt.Fprintf(w, `{"ready":false,"service":"regulatory-reporting-go","error":"db_not_initialized"}`)
		return
	}
	if err := db.Ping(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		fmt.Fprintf(w, `{"ready":false,"service":"regulatory-reporting-go","error":"db_ping_failed","detail":%q}`, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"regulatory-reporting-go"}`)
}

// --- Rate limiting (restored fleet-canonical token bucket: 100 rps) ---
var _rlTokens int64 = 100
var _rlLastRefill int64

func rlAllow() bool {
	nowr := time.Now().UnixMilli()
	if nowr-atomic.LoadInt64(&_rlLastRefill) >= 1000 {
		atomic.StoreInt64(&_rlTokens, 100)
		atomic.StoreInt64(&_rlLastRefill, nowr)
	}
	if atomic.AddInt64(&_rlTokens, -1) < 0 {
		atomic.AddInt64(&_rlTokens, 1)
		return false
	}
	return true
}

func rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rlAllow() {
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"rate_limit_exceeded"}`, 429)
			return
		}
		next.ServeHTTP(w, r)
	})
}
