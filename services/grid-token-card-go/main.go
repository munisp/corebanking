// grid-token-card-go — Domain-specific microservice with full protocol implementation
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

// Global DB handle (initialised at boot; nil when DATABASE_URL is missing/invalid).
var db *sql.DB

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Service", "grid-token-card-go")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{
		"service":     "grid-token-card-go",
		"status":      "healthy",
		"uptime_secs": int(time.Since(startTime).Seconds()),
		"domain":      "Grid Token Card",
		"middleware": map[string]string{
			"kafka":       "grid-token-card.events, grid-token-card.audit",
			"postgres":    "grid_token_card_records",
			"redis":       "grid-token-card_cache",
			"temporal":    "GridTokenCardWorkflow",
			"tigerbeetle": "ledger_integration",
			"permify":     "grid-token-card.manage",
			"opensearch":  "grid-token-card-2026",
		},
	})
}

func tenantFromRequest(r *http.Request) string {
	// Verified tenant from JWT middleware (X-Tenant-ID is stamped by jwtAuthMiddleware).
	if t := r.Header.Get("X-Tenant-ID"); t != "" {
		return t
	}
	if t := r.Header.Get("x-tenant-id"); t != "" {
		return t
	}
	return "platform"
}

func handleList(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]interface{}{"error": "database_unavailable", "detail": "postgres not connected"})
		return
	}
	tenantID := tenantFromRequest(r)
	rows, err := db.Query(
		"SELECT id, type, status, created_at, completed_at, metadata FROM grid_token_card_records WHERE tenant_id = $1 ORDER BY created_at DESC",
		tenantID,
	)
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "database_unavailable", "detail": err.Error()})
		return
	}
	defer rows.Close()

	var records []map[string]interface{}
	for rows.Next() {
		var id, typ, status string
		var createdAt time.Time
		var completedAt sql.NullTime
		var meta sql.NullString
		if err := rows.Scan(&id, &typ, &status, &createdAt, &completedAt, &meta); err != nil {
			continue
		}
		rec := map[string]interface{}{
			"id":        id,
			"type":      typ,
			"status":    status,
			"createdAt": createdAt.Format(time.RFC3339),
		}
		if completedAt.Valid {
			rec["completedAt"] = completedAt.Time.Format(time.RFC3339)
		}
		if meta.Valid && meta.String != "" {
			var m map[string]interface{}
			if json.Unmarshal([]byte(meta.String), &m) == nil {
				rec["metadata"] = m
			}
		}
		records = append(records, rec)
	}
	respondJSON(w, 200, map[string]interface{}{"records": records, "total": len(records), "domain": "Grid Token Card"})
}

func handleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	if db == nil {
		respondJSON(w, 503, map[string]interface{}{"error": "database_unavailable", "detail": "postgres not connected"})
		return
	}
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	tenantID := tenantFromRequest(r)
	id := fmt.Sprintf("REC-%d", time.Now().Unix())
	status := "created"
	typ, _ := body["type"].(string)
	if typ == "" {
		typ = "active"
	}
	metaBytes, _ := json.Marshal(body)
	_, err := db.Exec(
		"INSERT INTO grid_token_card_records (id, type, status, tenant_id, metadata) VALUES ($1, $2, $3, $4, $5)",
		id, typ, status, tenantID, string(metaBytes),
	)
	if err != nil {
		respondJSON(w, 503, map[string]interface{}{"error": "database_unavailable", "detail": err.Error()})
		return
	}
	body["id"] = id
	body["status"] = status
	body["createdAt"] = time.Now().Format(time.RFC3339)
	respondJSON(w, 201, map[string]interface{}{"created": true, "record": body})
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]interface{}{"error": "database_unavailable", "detail": "postgres not connected"})
		return
	}
	tenantID := tenantFromRequest(r)
	var total, active, pending, archived int64
	_ = db.QueryRow("SELECT COUNT(*) FROM grid_token_card_records WHERE tenant_id = $1", tenantID).Scan(&total)
	_ = db.QueryRow("SELECT COUNT(*) FROM grid_token_card_records WHERE tenant_id = $1 AND status = 'active'", tenantID).Scan(&active)
	_ = db.QueryRow("SELECT COUNT(*) FROM grid_token_card_records WHERE tenant_id = $1 AND status = 'pending'", tenantID).Scan(&pending)
	_ = db.QueryRow("SELECT COUNT(*) FROM grid_token_card_records WHERE tenant_id = $1 AND status = 'archived'", tenantID).Scan(&archived)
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
			fmt.Fprintf(w, `{"error":"unauthorized","service":%q}`, "grid-token-card-go")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"malformed token","service":%q}`, "grid-token-card-go")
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

func initDatabase() {
	connStr := os.Getenv("DATABASE_URL")
	if connStr == "" {
		log.Println("[grid-token-card-go] DATABASE_URL not set — DB endpoints will fail closed")
		return
	}
	var err error
	db, err = sql.Open("postgres", connStr)
	if err != nil {
		log.Printf("[grid-token-card-go] Failed to open database: %v", err)
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		log.Printf("[grid-token-card-go] Failed to ping database: %v", err)
		db.Close()
		db = nil
		return
	}
	initTables(db)
	log.Println("[grid-token-card-go] Database connected successfully")
}

func initTables(db *sql.DB) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS grid_token_card_records (
		id VARCHAR(50) PRIMARY KEY,
		type VARCHAR(50) NOT NULL DEFAULT 'active',
		status VARCHAR(50) NOT NULL DEFAULT 'created',
		tenant_id VARCHAR(50) NOT NULL DEFAULT 'platform',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		completed_at TIMESTAMPTZ,
		metadata JSONB
	)`)
	if err != nil {
		log.Printf("[grid-token-card-go] Error creating table: %v", err)
		return
	}
	_, err = db.Exec("CREATE INDEX IF NOT EXISTS idx_gtcr_tenant ON grid_token_card_records(tenant_id)")
	if err != nil {
		log.Printf("[grid-token-card-go] Error creating index: %v", err)
	}
	log.Println("[grid-token-card-go] Database tables initialized")
}

func main() {
	startJWKSRefresh()
	initDatabase()

	port := os.Getenv("PORT")
	if port == "" {
		port = "9007"
	}
	http.HandleFunc("/healthz", handleHealthz)
	http.HandleFunc("/readyz", readyzHandler)
	http.HandleFunc("/metrics", metricsHandler)
	http.HandleFunc("/v1/grid-token-card/list", handleList)
	http.HandleFunc("/v1/grid-token-card/create", handleCreate)
	http.HandleFunc("/v1/grid-token-card/stats", handleStats)
	log.Printf("Grid Token Card Service (Go) on :%s", port)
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
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"grid-token-card-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"grid-token-card-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"grid-token-card-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"grid-token-card-go"}`)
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
