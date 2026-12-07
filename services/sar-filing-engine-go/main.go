// sar-filing-engine-go — Domain-specific microservice with full protocol implementation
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
	w.Header().Set("X-Service", "sar-filing-engine-go")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{
		"service":     "sar-filing-engine-go",
		"status":      "healthy",
		"uptime_secs": int(time.Since(startTime).Seconds()),
		"domain":      "Sar Filing Engine",
		"middleware": map[string]string{
			"kafka":       "sar-filing-engine.events, sar-filing-engine.audit",
			"postgres":    "sar_filing_engine_records",
			"redis":       "sar-filing-engine_cache",
			"temporal":    "SarFilingEngineWorkflow",
			"tigerbeetle": "ledger_integration",
			"permify":     "sar-filing-engine.manage",
			"opensearch":  "sar-filing-engine-2026",
		},
	})
}

func handleList(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_unavailable", "detail": "postgres not connected"})
		return
	}
	rows, err := db.Query("SELECT id, alert_type, risk_score, customer, status, flagged_at, amount, pattern FROM sar_alerts ORDER BY flagged_at DESC LIMIT 100")
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}
	defer rows.Close()

	var records []map[string]interface{}
	for rows.Next() {
		var id, alertType, customer, status, flaggedAt string
		var riskScore int
		var amount sql.NullFloat64
		var pattern sql.NullString
		if err := rows.Scan(&id, &alertType, &riskScore, &customer, &status, &flaggedAt, &amount, &pattern); err != nil {
			continue
		}
		rec := map[string]interface{}{
			"id":        id,
			"type":      alertType,
			"riskScore": riskScore,
			"customer":  customer,
			"status":    status,
			"flaggedAt": flaggedAt,
		}
		if amount.Valid {
			rec["amount"] = amount.Float64
		}
		if pattern.Valid {
			rec["pattern"] = pattern.String
		}
		records = append(records, rec)
	}
	respondJSON(w, 200, map[string]interface{}{"records": records, "total": len(records), "domain": "Sar Filing Engine"})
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
	id := fmt.Sprintf("AML-%d", time.Now().UnixNano())
	alertType, _ := body["alert_type"].(string)
	if alertType == "" {
		alertType = "suspicious_activity"
	}
	customer, _ := body["customer"].(string)
	if customer == "" {
		customer = "unknown"
	}
	var riskScore int
	if rs, ok := body["risk_score"].(float64); ok {
		riskScore = int(rs)
	}
	var amount sql.NullFloat64
	if a, ok := body["amount"].(float64); ok {
		amount = sql.NullFloat64{Float64: a, Valid: true}
	}
	var pattern sql.NullString
	if p, ok := body["pattern"].(string); ok && p != "" {
		pattern = sql.NullString{String: p, Valid: true}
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

	_, err = tx.Exec(`INSERT INTO sar_alerts (id, alert_type, risk_score, customer, status, amount, pattern, tenant_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		id, alertType, riskScore, customer, "under_investigation", amount, pattern, tenantID)
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}

	payload, _ := json.Marshal(map[string]interface{}{"id": id, "alert_type": alertType, "customer": customer, "risk_score": riskScore})
	_, err = tx.Exec(`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"sar_alerts.created", id, string(payload))
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}

	if err := tx.Commit(); err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}

	body["id"] = id
	body["status"] = "under_investigation"
	body["createdAt"] = time.Now().Format(time.RFC3339)
	respondJSON(w, 201, map[string]interface{}{"created": true, "record": body})
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_unavailable", "detail": "postgres not connected"})
		return
	}
	var totalAlerts, pendingReview, escalated, cleared, filingsPending int64
	var avgResolutionHours sql.NullFloat64
	err := db.QueryRow(`
		SELECT COUNT(*),
			COUNT(*) FILTER (WHERE status = 'under_investigation'),
			COUNT(*) FILTER (WHERE status = 'escalated'),
			COUNT(*) FILTER (WHERE status = 'cleared'),
			COUNT(*) FILTER (WHERE status = 'filing_pending'),
			COALESCE(AVG(EXTRACT(EPOCH FROM (resolved_at - flagged_at))/3600), 0)
		FROM sar_alerts
	`).Scan(&totalAlerts, &pendingReview, &escalated, &cleared, &filingsPending, &avgResolutionHours)
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "db_error", "detail": err.Error()})
		return
	}
	avg := 0.0
	if avgResolutionHours.Valid {
		avg = avgResolutionHours.Float64
	}
	respondJSON(w, 200, map[string]interface{}{
		"totalAlerts": totalAlerts, "pendingReview": pendingReview, "escalated": escalated,
		"cleared": cleared, "filingsPending": filingsPending, "avgResolutionHours": avg,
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
			fmt.Fprintf(w, `{"error":"unauthorized","service":%q}`, "sar-filing-engine-go")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"malformed token","service":%q}`, "sar-filing-engine-go")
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
		log.Printf("[sar-filing-engine-go] DATABASE_URL not set — DB endpoints will fail")
		return
	}
	var err error
	db, err = sql.Open("postgres", dbURL)
	if err != nil {
		log.Printf("[sar-filing-engine-go] DB open failed: %v", err)
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(time.Minute * 5)

	if err := db.Ping(); err != nil {
		log.Printf("[sar-filing-engine-go] DB ping failed: %v", err)
		return
	}

	ddls := []string{
		`CREATE TABLE IF NOT EXISTS sar_alerts (
			id TEXT PRIMARY KEY,
			alert_type TEXT NOT NULL,
			risk_score INTEGER NOT NULL DEFAULT 0,
			customer TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'under_investigation',
			flagged_at TIMESTAMPTZ DEFAULT NOW(),
			resolved_at TIMESTAMPTZ,
			amount DOUBLE PRECISION,
			pattern TEXT,
			tenant_id TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sar_status ON sar_alerts(status)`,
		`CREATE INDEX IF NOT EXISTS idx_sar_tenant ON sar_alerts(tenant_id)`,
	}
	for _, ddl := range ddls {
		if _, err := db.Exec(ddl); err != nil {
			log.Printf("[sar-filing-engine-go] schema init failed: %v", err)
			return
		}
	}
	log.Printf("[sar-filing-engine-go] DB initialized")
}

func main() {
	startJWKSRefresh()
	initDB()

	port := os.Getenv("PORT")
	if port == "" {
		port = "9159"
	}
	http.HandleFunc("/healthz", handleHealthz)
	http.HandleFunc("/readyz", readyzHandler)
	http.HandleFunc("/metrics", metricsHandler)
	http.HandleFunc("/v1/sar-filing-engine/list", handleList)
	http.HandleFunc("/v1/sar-filing-engine/create", handleCreate)
	http.HandleFunc("/v1/sar-filing-engine/stats", handleStats)
	log.Printf("Sar Filing Engine Service (Go) on :%s", port)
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
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"sar-filing-engine-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"sar-filing-engine-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"sar-filing-engine-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		fmt.Fprintf(w, `{"ready":false,"service":"sar-filing-engine-go","error":"db_not_initialized"}`)
		return
	}
	if err := db.Ping(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		fmt.Fprintf(w, `{"ready":false,"service":"sar-filing-engine-go","error":"db_ping_failed","detail":%q}`, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"sar-filing-engine-go"}`)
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
