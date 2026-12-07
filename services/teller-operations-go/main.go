package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"github.com/IBM/sarama"
	pq "github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
	"math/big"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"

	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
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

var serviceName = "teller-operations-go"

func jsonResp(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {

	jsonResp(w, 200, map[string]interface{}{"status": "healthy", "service": "teller-operations-go"})
}

func listHandler(w http.ResponseWriter, r *http.Request) {
	cacheKey := "teller_operations_list"
	if cached, ok := cacheGet(cacheKey); ok {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", "HIT")
		w.WriteHeader(200)
		w.Write([]byte(cached))
		return
	}
	if db == nil {
		jsonResp(w, 200, map[string]interface{}{"items": []interface{}{}, "total": 0, "source": dbSourceTag()})
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 {
		limit = 50
	}
	offset := (page - 1) * limit
	rows, err := db.Query("SELECT id, type, status, data, created_at FROM service_records WHERE service=$1 ORDER BY created_at DESC LIMIT $2 OFFSET $3", "teller-operations-go", limit, offset)
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []interface{}{}
	for rows.Next() {
		var id, typ, status, data, ts string
		if err := rows.Scan(&id, &typ, &status, &data, &ts); err != nil {
			continue
		}
		items = append(items, map[string]interface{}{"id": id, "type": typ, "status": status, "data": data, "createdAt": ts})
	}
	var total int
	db.QueryRow("SELECT COUNT(*) FROM service_records WHERE service=$1", "teller-operations-go").Scan(&total)
	jsonResp(w, 200, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit, "source": "database"})
}

func statsHandler(w http.ResponseWriter, r *http.Request) {
	jsonResp(w, 200, map[string]interface{}{"service": "teller-operations-go", "status": "operational"})
}

func getByIdHandler(w http.ResponseWriter, r *http.Request) {
	idParam := r.URL.Query().Get("id")
	if idParam == "" {
		idParam = strings.TrimPrefix(r.URL.Path, "/v1/teller-operations/")
	}
	cacheKey := "teller_operations_" + idParam
	if cached, ok := cacheGet(cacheKey); ok {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", "HIT")
		w.WriteHeader(200)
		w.Write([]byte(cached))
		return
	}
	jsonResp(w, 200, map[string]interface{}{"service": "teller-operations-go"})
}

func createHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-Id")
	if tenantID == "" {
		tenantID = "platform"
	}
	_, _ = shiftReconcile(0.0, 0.0, 0.0)
	var body map[string]interface{}
	json.NewDecoder(r.Body).Decode(&body)
	id := fmt.Sprintf("%s-%d", "teller_operations_go", time.Now().UnixNano())
	dataBytes, _ := json.Marshal(body)
	dataBytes = []byte(sanitizeInput(string(dataBytes)))
	if db != nil {
		_, err := db.Exec(
			"INSERT INTO service_records (id, service, type, status, data) VALUES ($1, $2, $3, $4, $5)",
			id, "teller_operations_go", "default", "active", string(dataBytes))
		if err != nil {
			jsonResp(w, 500, map[string]interface{}{"error": "db_insert_failed", "detail": err.Error()})
			return
		}
		// Inter-service call: core_banking
		upstreamURL := os.Getenv("CORE_BANKING_URL")
		if upstreamURL == "" {
			upstreamURL = "http://localhost:8100"
		}
		result, err := callService("POST", upstreamURL+"/v1/transactions", body)
		if err != nil {
			log.Printf("teller-operations-go: core_banking call failed: %v", err)
		} else {
			log.Printf("teller-operations-go: core_banking result: %v", result)
		}

		cacheSet(tenantID+":"+"teller_operations_list", "", 1) // invalidate list cache
		jsonResp(w, 201, map[string]interface{}{"created": true, "id": id, "source": "database"})
		return
	}
	// No DB — respond with in-memory acknowledgement
	if dbErr := dbInsert(fmt.Sprintf("teller_operations_go-%d", time.Now().UnixNano()), "teller_operations_go", "default", "active", dataBytes); dbErr != nil {
		log.Printf("[%s] dbInsert failed: %v", serviceName, dbErr)
	}
	jsonResp(w, 201, map[string]interface{}{"created": true, "id": id, "source": "in-memory"})
}

func computeDenominations(amount float64) map[string]int {
	denoms := []float64{1000, 500, 200, 100, 50, 20, 10, 5}
	result := map[string]int{}
	remaining := amount
	for _, d := range denoms {
		count := int(remaining / d)
		if count > 0 {
			result[fmt.Sprintf("%.0f", d)] = count
			remaining -= float64(count) * d
		}
	}
	return result
}

func vaultLimit(tellerGrade string) float64 {
	switch tellerGrade {
	case "senior":
		return 50000000
	case "standard":
		return 10000000
	case "junior":
		return 5000000
	default:
		return 5000000
	}
}

func shiftReconcile(openBal float64, deposits float64, withdrawals float64) (float64, bool) {
	expected := openBal + deposits - withdrawals
	return expected, true
}

func cashDepositHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Amount  float64 `json:"amount"`
		Account string  `json:"account"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	denoms := computeDenominations(req.Amount)
	jsonResp(w, 200, map[string]interface{}{"status": "accepted", "amount": req.Amount, "denominations": denoms, "receipt": fmt.Sprintf("DEP-%d", time.Now().UnixNano())})
}

func cashWithdrawalHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Amount  float64 `json:"amount"`
		Account string  `json:"account"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	denoms := computeDenominations(req.Amount)
	jsonResp(w, 200, map[string]interface{}{"status": "dispensed", "amount": req.Amount, "denominations": denoms, "receipt": fmt.Sprintf("WDR-%d", time.Now().UnixNano())})
}

func vaultBalanceHandler(w http.ResponseWriter, r *http.Request) {
	jsonResp(w, 200, map[string]interface{}{"vault_balance": 500000000, "limit": vaultLimit("senior"), "status": "within_limit"})
}

// --- Production Hardening ---
var (
	_reqCount uint64
	_errCount uint64
	_bootTime = time.Now()
)

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"teller-operations-go"}`)
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"alive":true}`)
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	reqs := atomic.LoadUint64(&_reqCount)
	errs := atomic.LoadUint64(&_errCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"teller-operations-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"teller-operations-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"teller-operations-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

// --- Counting Middleware ---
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

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

// --- Database Layer ---
var db *sql.DB

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Printf("[%s] DATABASE_URL not set — in-memory mode", serviceName)
		return
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[%s] DB open failed: %v — in-memory fallback", serviceName, err)
		db = nil
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Printf("[%s] DB ping failed: %v — in-memory fallback", serviceName, err)
		db = nil
		return
	}
	log.Printf("[%s] Postgres connected (pool: 25/5)", serviceName)
}

// ── MIDDLEWARE: JWT Validation ───────────────────────────────────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

// GCM (JWKS AP-02): shared client — bare http.Get had NO timeout.
var jwksHTTPClient = &http.Client{Timeout: 5 * time.Second}

// Singleflight + 30s cooldown for unknown-kid refreshes: a burst of tokens
// with an unknown kid coalesces into ONE fetch, and attempts are rate-limited.
var (
	jwksSFGroup     singleflight.Group
	jwksCoolMu      sync.Mutex
	jwksLastAttempt time.Time
)

func refreshJWKSUnknownKid(realmURL string) {
	jwksCoolMu.Lock()
	if time.Since(jwksLastAttempt) < 30*time.Second {
		jwksCoolMu.Unlock()
		return
	}
	jwksLastAttempt = time.Now()
	jwksCoolMu.Unlock()
	// Duplicate callers block until the in-flight refresh completes.
	_, _, _ = jwksSFGroup.Do("jwks", func() (interface{}, error) {
		fetchJWKS(realmURL)
		return nil, nil
	})
}

func fetchJWKS(realmURL string) {
	resp, err := jwksHTTPClient.Get(realmURL + "/protocol/openid-connect/certs")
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
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: eInt}
		jwtCache.keys[k.Kid] = pub
	}
	jwtCache.updated = time.Now()
	log.Printf("[middleware] JWKS refreshed: %d keys", len(jwtCache.keys))
}

// expectedIssuer returns the expected JWT issuer: KEYCLOAK_ISSUER when set,
// otherwise KEYCLOAK_REALM_URL. Empty means issuer validation is skipped
// (a startup warning is logged by warnIfAuthUnconfigured).
func expectedIssuer() string {
	if iss := os.Getenv("KEYCLOAK_ISSUER"); iss != "" {
		return iss
	}
	return os.Getenv("KEYCLOAK_REALM_URL")
}

// audienceMatches checks the expected audience against the JWT aud claim,
// which may be a string or an array of strings.
func audienceMatches(aud interface{}, expected string) bool {
	switch v := aud.(type) {
	case string:
		return v == expected
	case []interface{}:
		for _, a := range v {
			if a == expected {
				return true
			}
		}
	}
	return false
}

func init() {
	warnIfAuthUnconfigured()
}

func warnIfAuthUnconfigured() {
	if os.Getenv("KEYCLOAK_ISSUER") == "" && os.Getenv("KEYCLOAK_REALM_URL") == "" {
		log.Printf("WARNING: KEYCLOAK_ISSUER/KEYCLOAK_REALM_URL unset - JWT iss claim will NOT be validated")
	}
	if os.Getenv("EXPECTED_AUDIENCE") == "" {
		log.Printf("WARNING: EXPECTED_AUDIENCE unset - JWT aud claim will NOT be validated")
	}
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

func jwtMiddleware(realmURL string, next http.Handler) http.Handler {
	// Initial JWKS fetch
	go fetchJWKS(realmURL)
	// Refresh every 5 minutes
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			fetchJWKS(realmURL)
		}
	}()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip health endpoints
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/livez" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, `{"error":"missing bearer token"}`, http.StatusUnauthorized)
			return
		}
		token := auth[7:]
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			http.Error(w, `{"error":"invalid token format"}`, http.StatusUnauthorized)
			return
		}
		// Decode header for kid
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			http.Error(w, `{"error":"invalid token header"}`, http.StatusUnauthorized)
			return
		}
		var header struct {
			Kid string `json:"kid"`
		}
		json.Unmarshal(headerBytes, &header)

		jwtCache.mu.RLock()
		pub, ok := jwtCache.keys[header.Kid]
		jwtCache.mu.RUnlock()
		if !ok {
			// Unknown kid — singleflight refresh with 30s cooldown (GCM
			// JWKS AP-02): unknown-kid tokens cannot force a fetch storm.
			refreshJWKSUnknownKid(realmURL)
			jwtCache.mu.RLock()
			pub, ok = jwtCache.keys[header.Kid]
			jwtCache.mu.RUnlock()
			if !ok {
				http.Error(w, `{"error":"unknown signing key"}`, http.StatusUnauthorized)
				return
			}
		}
		// Verify signature (RS256)
		signingInput := parts[0] + "." + parts[1]
		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			http.Error(w, `{"error":"invalid signature encoding"}`, http.StatusUnauthorized)
			return
		}
		hash := sha256.Sum256([]byte(signingInput))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sigBytes); err != nil {
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}
		// Decode claims
		claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]interface{}
		json.Unmarshal(claimsBytes, &claims)
		// Check expiry
		exp, ok := claims["exp"].(float64)
		if !ok {
			http.Error(w, `{"error":"token missing exp claim"}`, http.StatusUnauthorized)
			return
		}
		if time.Now().Unix() >= int64(exp) {
			http.Error(w, `{"error":"token expired"}`, http.StatusUnauthorized)
			return
		}
		// Validate issuer/audience when configured (M-55)
		if iss := expectedIssuer(); iss != "" {
			if claims["iss"] != iss {
				http.Error(w, `{"error":"invalid issuer"}`, http.StatusUnauthorized)
				return
			}
		}
		if aud := os.Getenv("EXPECTED_AUDIENCE"); aud != "" {
			if !audienceMatches(claims["aud"], aud) {
				http.Error(w, `{"error":"invalid audience"}`, http.StatusUnauthorized)
				return
			}
		}
		// Pass claims in context
		// Tenant identity comes ONLY from verified JWT claims (fail-closed):
		// overwrite any caller-supplied tenant header and reject tokens that
		// carry no tenant claim before any query runs.
		tenant := tenantFromClaims(claims)
		if tenant == "" {
			http.Error(w, `{"error":"forbidden: token has no tenant claim"}`, http.StatusForbidden)
			return
		}
		r.Header.Set("X-Tenant-ID", tenant)
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// enforceTenantClaim cross-checks a client-supplied tenant identifier against
// the verified JWT claims (C-15). When the token carries a tenant (or
// tenant_id) claim and it does not match the requested tenant, the request is
// rejected with 403 and false is returned. Fail-closed (wave-7.5): an empty
// requested tenant, missing verified claims, or a token without a tenant claim
// is rejected instead of being allowed.
func enforceTenantClaim(w http.ResponseWriter, r *http.Request, requestedTenant string) bool {
	if requestedTenant == "" {
		http.Error(w, `{"error":"forbidden: tenant required"}`, http.StatusForbidden)
		return false
	}
	claims, _ := r.Context().Value("jwt_claims").(map[string]interface{})
	if claims == nil {
		http.Error(w, `{"error":"unauthorized: no verified token claims"}`, http.StatusUnauthorized)
		return false
	}
	claimTenant, _ := claims["tenant"].(string)
	if claimTenant == "" {
		claimTenant, _ = claims["tenant_id"].(string)
	}
	if claimTenant == "" {
		http.Error(w, `{"error":"forbidden: token has no tenant claim"}`, http.StatusForbidden)
		return false
	}
	if claimTenant != requestedTenant {
		http.Error(w, `{"error":"tenant mismatch: token tenant does not match requested tenant"}`, http.StatusForbidden)
		return false
	}
	return true
}

// --- JWT Auth Middleware ---
func jwtAuthMiddleware(next http.Handler) http.Handler {
	// Chain-level guard delegates to the canonical RS256/JWKS verifier
	// (jwtMiddleware): every non-probe request gets real Keycloak signature
	// verification with exp/iss/aud enforcement; probe/health paths stay exempt.
	inner := jwtMiddleware(jwtRealmURL(), next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" || p == "/readyz" || p == "/livez" || p == "/metrics" || p == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// --- CORS + Security Headers Middleware ---
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedOrigins := os.Getenv("CORS_ALLOWED_ORIGINS")
		if allowedOrigins == "" {
			allowedOrigins = "https://dashboard.54bank.ng"
		}
		origin := r.Header.Get("Origin")
		for _, allowed := range strings.Split(allowedOrigins, ",") {
			if strings.TrimSpace(allowed) == origin {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Trace-Id")
		w.Header().Set("Access-Control-Max-Age", "86400")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- Inter-Service Communication with Circuit Breaker ---
var _cbFailures atomic.Int64
var _cbOpen atomic.Bool
var _cbLastFailUnix atomic.Int64

func callService(method, url string, body interface{}) (map[string]interface{}, error) {
	if _cbOpen.Load() && time.Since(time.Unix(0, _cbLastFailUnix.Load())) < 30*time.Second {
		return nil, fmt.Errorf("circuit breaker open for %s", url)
	}
	if _cbOpen.Load() {
		_cbOpen.Store(false)
		_cbFailures.Store(0)
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1<<uint(attempt)) * 100 * time.Millisecond)
		}
		var req *http.Request
		if body != nil {
			j, _ := json.Marshal(body)
			req, _ = http.NewRequest(method, url, bytes.NewBuffer(j))
		} else {
			req, _ = http.NewRequest(method, url, nil)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := sharedHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			_cbFailures.Add(1)
			_cbLastFailUnix.Store(time.Now().UnixNano())
			if _cbFailures.Load() >= 5 {
				_cbOpen.Store(true)
			}
			continue
		}
		if resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = fmt.Errorf("%s returned %d", url, resp.StatusCode)
			_cbFailures.Add(1)
			_cbLastFailUnix.Store(time.Now().UnixNano())
			if _cbFailures.Load() >= 5 {
				_cbOpen.Store(true)
			}
			continue
		}
		var result map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		_cbFailures.Store(0)
		_cbOpen.Store(false)
		return result, nil
	}
	return nil, fmt.Errorf("retries exhausted for %s: %w", url, lastErr)
}

// sanitizeLogValue strips CR/LF and other control characters from
// client-supplied values (e.g. trace headers) before they reach log
// statements, preventing log injection/forgery (L-18). Output length is
// bounded to keep log lines small.
func sanitizeLogValue(s string) string {
	const maxLen = 128
	if len(s) > maxLen {
		s = s[:maxLen]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// --- Distributed Tracing ---
func traceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceID := sanitizeLogValue(r.Header.Get("X-Trace-Id"))
		if traceID == "" {
			traceID = sanitizeLogValue(r.Header.Get("traceparent"))
		}
		if traceID == "" {
			traceID = fmt.Sprintf("%x-%x", time.Now().UnixNano(), os.Getpid())
		}
		w.Header().Set("X-Trace-Id", traceID)
		r.Header.Set("X-Trace-Id", traceID)
		log.Printf("[%s] %s %s trace=%s", serviceName, r.Method, r.URL.Path, traceID)
		next.ServeHTTP(w, r)
	})
}

// --- Redis Caching Layer ---
var redisAddr string

// GCM (AP-03): pooled go-redis client — replaces the per-operation TCP dial
// on cache hot paths. Key names and TTLs are unchanged.
var redisRdb *redis.Client

func init() {
	redisAddr = os.Getenv("REDIS_URL")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
	redisRdb = redis.NewClient(&redis.Options{Addr: redisAddr, PoolSize: 20})
}

// GCM (AP-03): pooled go-redis cache ops (3s deadline per op).
func cacheGet(key string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s, err := redisRdb.Get(ctx, key).Result()
	if err != nil {
		return "", false // miss or redis.Nil
	}
	return s, true
}

func cacheSet(key, value string, ttlSeconds int) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := redisRdb.Set(ctx, key, value, time.Duration(ttlSeconds)*time.Second).Err(); err != nil {
		log.Printf("[%s] cacheSet(%s) failed: %v", serviceName, key, err)
	}
}

// --- mTLS Configuration ---
func getTLSConfig() (bool, string, string) {
	if os.Getenv("TLS_ENABLED") != "true" {
		return false, "", ""
	}
	cert := os.Getenv("TLS_CERT_PATH")
	key := os.Getenv("TLS_KEY_PATH")
	if cert == "" {
		cert = "/etc/54bank/certs/service.crt"
	}
	if key == "" {
		key = "/etc/54bank/certs/service.key"
	}
	return true, cert, key
}

func dbSourceTag() string {
	if os.Getenv("DATABASE_URL") != "" {
		return "database"
	}
	return "in-memory"
}

var coreBankingURL = func() string {
	v := os.Getenv("CORE_BANKING_URL")
	if v == "" {
		return "http://localhost:8100"
	}
	return v
}()

var vaultURL = func() string {
	v := os.Getenv("VAULT_URL")
	if v == "" {
		return "http://localhost:8180"
	}
	return v
}()

// --- Rate Limiter (token bucket) ---
type tokenBucket struct {
	mu       sync.Mutex
	tokens   float64
	max      float64
	refill   float64
	lastTime int64
}

var _rl = &tokenBucket{max: 100, refill: 100, tokens: 100, lastTime: time.Now().UnixNano()}

func (tb *tokenBucket) allow() bool {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	now := time.Now().UnixNano()
	elapsed := float64(now-tb.lastTime) / float64(time.Second)
	tb.lastTime = now
	tb.tokens = min64f(tb.max, tb.tokens+elapsed*tb.refill)
	if tb.tokens < 1 {
		return false
	}
	tb.tokens--
	return true
}

func min64f(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !_rl.allow() {
			w.Header().Set("Retry-After", "1")
			jsonResp(w, 429, map[string]interface{}{"error": "rate limit exceeded", "retry_after": 1})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ── MIDDLEWARE: Outbox Relay (Kafka) ────────────────────────────────────────

func startOutboxRelay(ctx context.Context, brokers string, topic string) {
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				relayOutbox(brokers, topic)
			}
		}
	}()
}

func relayOutbox(brokers string, topic string) {
	if db == nil {
		return
	}

	// Events are marked published ONLY after a confirmed Kafka produce.
	producer, err := getKafkaProducer(brokers)
	if err != nil {
		log.Printf("[outbox-relay] kafka unavailable: %v — events remain unpublished for retry", err)
		return
	}

	rows, err := db.Query(`SELECT id, event_type, aggregate_id, payload FROM outbox WHERE published = FALSE ORDER BY created_at LIMIT 100`)
	if err != nil {
		return
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id, eventType, aggID string
		var payload []byte
		if err := rows.Scan(&id, &eventType, &aggID, &payload); err != nil {
			continue
		}
		_, _, err := producer.SendMessage(&sarama.ProducerMessage{
			Topic: topic,
			Key:   sarama.StringEncoder(aggID),
			Value: sarama.ByteEncoder(payload),
		})
		if err != nil {
			log.Printf("[outbox-relay] publish failed for event %s: %v — leaving unpublished for retry", id, err)
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return
	}
	// GCM (AP-01): single batch UPDATE instead of one RTT per event.
	if _, err := db.Exec(`UPDATE outbox SET published = TRUE WHERE id = ANY($1::uuid[])`, pq.Array(ids)); err != nil {
		log.Printf("[outbox-relay] failed to batch-mark %d events published: %v — events remain unpublished and will be retried", len(ids), err)
	}
	if len(ids) > 0 {
		log.Printf("[outbox-relay] published %d events to kafka topic=%s", len(ids), topic)
	}
}

// getKafkaProducer lazily creates a shared sarama SyncProducer.
var kafkaProducer sarama.SyncProducer
var kafkaProducerMu sync.Mutex

func getKafkaProducer(brokers string) (sarama.SyncProducer, error) {
	kafkaProducerMu.Lock()
	defer kafkaProducerMu.Unlock()
	if kafkaProducer != nil {
		return kafkaProducer, nil
	}
	cfg := sarama.NewConfig()
	cfg.Producer.Return.Successes = true
	cfg.Producer.RequiredAcks = sarama.WaitForAll
	cfg.Producer.Retry.Max = 3
	p, err := sarama.NewSyncProducer(strings.Split(brokers, ","), cfg)
	if err != nil {
		return nil, err
	}
	kafkaProducer = p
	return kafkaProducer, nil
}

func initSchema() {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS service_configs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    config_key VARCHAR(128) NOT NULL,
    config_value JSONB NOT NULL,
    environment VARCHAR(20) NOT NULL DEFAULT 'production',
    version INT NOT NULL DEFAULT 1,
    description TEXT,
    is_active BOOLEAN NOT NULL DEFAULT TRUE,
    updated_by UUID,
    tenant_id UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(config_key, environment, tenant_id)
	)`)
	if err != nil {
		log.Fatalf("schema init failed: %v", err)
	}

	// Outbox for event sourcing
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS outbox (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		event_type VARCHAR(64) NOT NULL,
		aggregate_id VARCHAR(128) NOT NULL,
		payload JSONB NOT NULL,
		published BOOLEAN DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	if err != nil {
		log.Printf("outbox table creation (may already exist): %v", err)
	}

	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_service_configs_tenant ON service_configs(tenant_id)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_service_configs_status ON service_configs(status)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_service_configs_created ON service_configs(created_at DESC)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published`)
}

func domainHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		listRecords(w, r)
	case "POST":
		createRecord(w, r)
	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

func domainDetailHandler(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/service_configs/"), "/")
	id := parts[0]
	if id == "" {
		http.Error(w, `{"error":"id required"}`, http.StatusBadRequest)
		return
	}

	switch r.Method {
	case "GET":
		getRecord(w, r, id)
	case "PUT", "PATCH":
		updateRecord(w, r, id)
	case "DELETE":
		deleteRecord(w, r, id)
	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

func listRecords(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit := 50
	offset := 0

	query := `SELECT id, status, created_at FROM service_configs WHERE tenant_id::text = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`
	rows, err := db.QueryContext(r.Context(), query, tenantID, limit, offset)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var records []map[string]interface{}
	for rows.Next() {
		var id, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &status, &createdAt); err != nil {
			continue
		}
		records = append(records, map[string]interface{}{"id": id, "status": status, "created_at": createdAt})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"data": records, "count": len(records)})
}

func createRecord(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	if tenantID == "" {
		http.Error(w, `{"error":"forbidden: tenant required"}`, http.StatusForbidden)
		return
	}
	body["tenant_id"] = tenantID

	payload, _ := json.Marshal(body)

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	var id string
	err = tx.QueryRowContext(r.Context(),
		`INSERT INTO service_configs (tenant_id, status) VALUES ($1, 'active') RETURNING id`,
		tenantID).Scan(&id)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	// Write to outbox in the SAME transaction as the domain write; an
	// outbox error aborts the transaction (fail closed), so the domain
	// row and its event can never diverge.
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"service_configs.created", id, string(payload)); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": "created"})
}

func getRecord(w http.ResponseWriter, r *http.Request, id string) {
	var status string
	var createdAt time.Time
	err := db.QueryRowContext(r.Context(),
		`SELECT status, created_at FROM service_configs WHERE id = $1`, id).Scan(&status, &createdAt)
	if err == sql.ErrNoRows {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": status, "created_at": createdAt})
}

func updateRecord(w http.ResponseWriter, r *http.Request, id string) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	status, _ := body["status"].(string)
	if status == "" {
		status = "updated"
	}

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(r.Context(),
		`UPDATE service_configs SET status = $1, updated_at = NOW() WHERE id = $2`, status, id)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	payload, _ := json.Marshal(body)
	// Write to outbox in the SAME transaction as the domain write; an
	// outbox error aborts the transaction (fail closed), so the domain
	// row and its event can never diverge.
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"service_configs.updated", id, string(payload)); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": status})
}

func deleteRecord(w http.ResponseWriter, r *http.Request, id string) {
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(r.Context(),
		`UPDATE service_configs SET status = 'deleted', updated_at = NOW() WHERE id = $1`, id)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	// Write to outbox in the SAME transaction as the domain write; an
	// outbox error aborts the transaction (fail closed), so the domain
	// row and its event can never diverge.
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"service_configs.deleted", id, `{"id":"`+id+`"}`); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" && r.URL.Path != "/livez" {
			log.Printf("%s %s %v", r.Method, r.URL.Path, time.Since(start))
		}
	})
}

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
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-User-ID, X-Request-ID")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func validateTellerTransaction(amount float64, tellerLimit float64, operationType string) (bool, string) {
	if amount > tellerLimit {
		return false, fmt.Sprintf("Amount exceeds teller limit ₦%.0f", tellerLimit)
	}
	if amount < 0 {
		return false, "Amount must be positive"
	}
	return true, "Approved"
}
func computeCashPosition(vaultBalance, tillBalance, todayCredits, todayDebits float64) map[string]float64 {
	return map[string]float64{
		"vault_balance": vaultBalance, "till_balance": tillBalance,
		"today_credits": todayCredits, "today_debits": todayDebits,
		"net_position": vaultBalance + tillBalance + todayCredits - todayDebits,
	}
}

// --- Circuit Breaker + Retry (Production) ---
type circuitBreaker struct {
	failures    int
	lastFailure time.Time
	threshold   int
	resetAfter  time.Duration
	mu          sync.Mutex
}

func (cb *circuitBreaker) allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.failures >= cb.threshold {
		if time.Since(cb.lastFailure) > cb.resetAfter {
			cb.failures = cb.threshold / 2
			return true
		}
		return false
	}
	return true
}

func (cb *circuitBreaker) recordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.failures > 0 {
		cb.failures--
	}
}

func (cb *circuitBreaker) recordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures++
	cb.lastFailure = time.Now()
}

var _cb = &circuitBreaker{threshold: 5, resetAfter: 30 * time.Second}

func callServiceWithRetry(method, url string, body interface{}) (map[string]interface{}, error) {
	if !_cb.allow() {
		return nil, fmt.Errorf("circuit breaker open for %s", url)
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1<<uint(attempt)) * 200 * time.Millisecond)
		}
		var req *http.Request
		if body != nil {
			jsonData, _ := json.Marshal(body)
			req, _ = http.NewRequest(method, url, bytes.NewBuffer(jsonData))
		} else {
			req, _ = http.NewRequest(method, url, nil)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Source-Service", serviceName)
		resp, err := sharedHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			_cb.recordFailure()
			log.Printf("[%s] %s %s attempt %d failed: %v", serviceName, method, url, attempt+1, err)
			continue
		}
		if resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream %s returned %d", url, resp.StatusCode)
			_cb.recordFailure()
			continue
		}
		var result map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		_cb.recordSuccess()
		return result, nil
	}
	return nil, fmt.Errorf("all retries exhausted for %s: %w", url, lastErr)
}

// --- Alerting ---
type alertManager struct {
	rules []alertRule
	mu    sync.RWMutex
}

type alertRule struct {
	Name      string
	Metric    string
	Threshold float64
	Severity  string
}

var _alertMgr = &alertManager{
	rules: []alertRule{
		{"high_error_rate", "error_rate", 0.05, "critical"},
		{"high_latency", "p99_latency_ms", 5000, "warning"},
		{"db_connection_failures", "db_failures", 3, "critical"},
	},
}

func (am *alertManager) check() []map[string]interface{} {
	var fired []map[string]interface{}
	errRate := float64(atomic.LoadUint64(&_errCount)) / float64(max64(atomic.LoadUint64(&_reqCount), 1))
	if errRate > 0.05 {
		fired = append(fired, map[string]interface{}{"rule": "high_error_rate", "value": errRate, "severity": "critical"})
	}
	return fired
}

func max64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

func alertsHandler(w http.ResponseWriter, r *http.Request) {
	jsonResp(w, 200, map[string]interface{}{"alerts": _alertMgr.check(), "rules": len(_alertMgr.rules)})
}

// --- Graceful Degradation ---
type degradationState struct {
	dbAvailable    bool
	cacheAvailable bool
	upstreamOK     map[string]bool
	mu             sync.RWMutex
}

var _degrade = &degradationState{
	dbAvailable:    true,
	cacheAvailable: true,
	upstreamOK:     make(map[string]bool),
}

func (d *degradationState) setDB(ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dbAvailable = ok
}

func (d *degradationState) isDBAvailable() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.dbAvailable
}

func (d *degradationState) setUpstream(name string, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.upstreamOK[name] = ok
}

func degradationStatusHandler(w http.ResponseWriter, r *http.Request) {
	_degrade.mu.RLock()
	defer _degrade.mu.RUnlock()
	jsonResp(w, 200, map[string]interface{}{
		"service":         serviceName,
		"db_available":    _degrade.dbAvailable,
		"cache_available": _degrade.cacheAvailable,
		"upstreams":       _degrade.upstreamOK,
		"mode": func() string {
			if _degrade.dbAvailable {
				return "normal"
			}
			return "degraded"
		}(),
	})
}

// ── Teller console API (P0-H): till sessions, cash-desk transactions, teller directory ──
// Real persistence via the shared service_records table (data JSONB), mirroring
// listHandler/createHandler above. Records are discriminated by the `type` column:
//   "session"          — teller till sessions
//   "cash_transaction" — deposits/withdrawals recorded against a session
//   "teller"           — teller directory entries

func srString(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		switch t := v.(type) {
		case string:
			return t
		case float64:
			return strconv.FormatFloat(t, 'f', -1, 64)
		}
	}
	return ""
}

func srFloat(m map[string]interface{}, key string) float64 {
	if v, ok := m[key].(float64); ok {
		return v
	}
	return 0
}

func sessionToJSON(id, status string, data map[string]interface{}, createdAt string) map[string]interface{} {
	cashBalance := srFloat(data, "cashBalance")
	if _, ok := data["cashBalance"]; !ok {
		cashBalance = srFloat(data, "openingCash")
	}
	openedAt := srString(data, "openedAt")
	if openedAt == "" {
		openedAt = createdAt
	}
	return map[string]interface{}{
		"sessionId":   id,
		"tellerId":    srString(data, "tellerId"),
		"branchId":    srString(data, "branchId"),
		"windowId":    srString(data, "windowId"),
		"status":      status,
		"cashBalance": cashBalance,
		"currency":    srString(data, "currency"),
		"openedAt":    openedAt,
	}
}

func txnToJSON(id, status string, data map[string]interface{}, createdAt string) map[string]interface{} {
	processedAt := srString(data, "processedAt")
	if processedAt == "" {
		processedAt = createdAt
	}
	return map[string]interface{}{
		"transactionId": id,
		"type":          srString(data, "type"),
		"accountId":     srString(data, "accountId"),
		"amount":        srFloat(data, "amount"),
		"currency":      srString(data, "currency"),
		"narration":     srString(data, "narration"),
		"status":        status,
		"processedAt":   processedAt,
	}
}

func tellerToJSON(id, recStatus string, data map[string]interface{}, createdAt, updatedAt string) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range data {
		out[k] = v
	}
	out["id"] = id
	out["teller_id"] = id
	if srString(out, "status") == "" {
		out["status"] = recStatus
	}
	out["created_at"] = createdAt
	out["updated_at"] = updatedAt
	return out
}

// sessionsHandler dispatches GET (list) and POST (open) on /v1/sessions.
func sessionsHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		listSessionsHandler(w, r)
	case http.MethodPost:
		openSessionHandler(w, r)
	default:
		jsonResp(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method_not_allowed"})
	}
}

func listSessionsHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		jsonResp(w, 200, map[string]interface{}{"items": []interface{}{}, "total": 0, "source": dbSourceTag()})
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 {
		limit = 50
	}
	offset := (page - 1) * limit
	status := r.URL.Query().Get("status")
	branchId := r.URL.Query().Get("branchId")
	rows, err := db.Query(
		`SELECT id, status, data, created_at FROM service_records
		 WHERE service=$1 AND type='session'
		   AND ($2 = '' OR status = $2)
		   AND ($3 = '' OR data->>'branchId' = $3)
		 ORDER BY created_at DESC LIMIT $4 OFFSET $5`,
		serviceName, status, branchId, limit, offset)
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []interface{}{}
	for rows.Next() {
		var id, st, raw, ts string
		if err := rows.Scan(&id, &st, &raw, &ts); err != nil {
			continue
		}
		data := map[string]interface{}{}
		_ = json.Unmarshal([]byte(raw), &data)
		items = append(items, sessionToJSON(id, st, data, ts))
	}
	var total int
	db.QueryRow(
		`SELECT COUNT(*) FROM service_records
		 WHERE service=$1 AND type='session'
		   AND ($2 = '' OR status = $2)
		   AND ($3 = '' OR data->>'branchId' = $3)`,
		serviceName, status, branchId).Scan(&total)
	jsonResp(w, 200, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit, "source": "database"})
}

func openSessionHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TellerId    string  `json:"tellerId"`
		BranchId    string  `json:"branchId"`
		WindowId    string  `json:"windowId"`
		OpeningCash float64 `json:"openingCash"`
		Currency    string  `json:"currency"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.BranchId == "" || req.WindowId == "" {
		jsonResp(w, 400, map[string]interface{}{"error": "branchId and windowId are required"})
		return
	}
	if req.OpeningCash < 0 {
		jsonResp(w, 400, map[string]interface{}{"error": "openingCash must be non-negative"})
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}
	if req.Currency == "" {
		req.Currency = "NGN"
	}
	id := fmt.Sprintf("SES-%d", time.Now().UnixNano())
	now := time.Now().UTC().Format(time.RFC3339)
	data := map[string]interface{}{
		"sessionId":   id,
		"tellerId":    sanitizeInput(req.TellerId),
		"branchId":    sanitizeInput(req.BranchId),
		"windowId":    sanitizeInput(req.WindowId),
		"openingCash": req.OpeningCash,
		"cashBalance": req.OpeningCash,
		"currency":    sanitizeInput(req.Currency),
		"openedAt":    now,
	}
	dataBytes, _ := json.Marshal(data)
	if _, err := db.Exec(
		"INSERT INTO service_records (id, service, type, status, data) VALUES ($1, $2, $3, $4, $5)",
		id, serviceName, "session", "open", string(dataBytes)); err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": "db_insert_failed", "detail": err.Error()})
		return
	}
	cacheSet("teller_operations_list", "", 1) // invalidate list cache
	jsonResp(w, 201, sessionToJSON(id, "open", data, now))
}

// sessionSubHandler routes /v1/sessions/{id}/close and /v1/sessions/{id}/transactions.
func sessionSubHandler(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/sessions/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" {
		jsonResp(w, 404, map[string]interface{}{"error": "not_found"})
		return
	}
	switch parts[1] {
	case "close":
		if r.Method != http.MethodPost {
			jsonResp(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method_not_allowed"})
			return
		}
		closeSessionHandler(w, r, parts[0])
	case "transactions":
		if r.Method != http.MethodGet {
			jsonResp(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method_not_allowed"})
			return
		}
		sessionTransactionsHandler(w, r, parts[0])
	default:
		jsonResp(w, 404, map[string]interface{}{"error": "not_found"})
	}
}

func closeSessionHandler(w http.ResponseWriter, r *http.Request, sessionId string) {
	var req struct {
		ClosingCash float64 `json:"closingCash"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if db == nil {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}
	var st, raw, ts string
	err := db.QueryRow(
		"SELECT status, data, created_at FROM service_records WHERE service=$1 AND type='session' AND id=$2",
		serviceName, sessionId).Scan(&st, &raw, &ts)
	if err == sql.ErrNoRows {
		jsonResp(w, 404, map[string]interface{}{"error": "session_not_found"})
		return
	}
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": err.Error()})
		return
	}
	if st != "open" {
		jsonResp(w, 409, map[string]interface{}{"error": "session_not_open", "status": st})
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	patch, _ := json.Marshal(map[string]interface{}{
		"closingCash": req.ClosingCash,
		"cashBalance": req.ClosingCash,
		"closedAt":    now,
	})
	if _, err := db.Exec(
		"UPDATE service_records SET status='closed', updated_at=NOW(), data = data || $3::jsonb WHERE service=$1 AND type='session' AND id=$2",
		serviceName, sessionId, string(patch)); err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": "db_update_failed", "detail": err.Error()})
		return
	}
	data := map[string]interface{}{}
	_ = json.Unmarshal([]byte(raw), &data)
	data["closingCash"] = req.ClosingCash
	data["cashBalance"] = req.ClosingCash
	data["closedAt"] = now
	cacheSet("teller_operations_list", "", 1)
	jsonResp(w, 200, sessionToJSON(sessionId, "closed", data, ts))
}

func sessionTransactionsHandler(w http.ResponseWriter, r *http.Request, sessionId string) {
	if db == nil {
		jsonResp(w, 200, map[string]interface{}{"items": []interface{}{}, "total": 0, "source": dbSourceTag()})
		return
	}
	rows, err := db.Query(
		`SELECT id, status, data, created_at FROM service_records
		 WHERE service=$1 AND type='cash_transaction' AND data->>'sessionId'=$2
		 ORDER BY created_at DESC LIMIT 500`,
		serviceName, sessionId)
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []interface{}{}
	for rows.Next() {
		var id, st, raw, ts string
		if err := rows.Scan(&id, &st, &raw, &ts); err != nil {
			continue
		}
		data := map[string]interface{}{}
		_ = json.Unmarshal([]byte(raw), &data)
		items = append(items, txnToJSON(id, st, data, ts))
	}
	jsonResp(w, 200, map[string]interface{}{"items": items, "total": len(items), "source": "database"})
}

// cashDeskHandler records a deposit/withdrawal against an open session and
// adjusts the session cash balance atomically-ish (same DB, two statements).
func cashDeskHandler(txnType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			jsonResp(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method_not_allowed"})
			return
		}
		var req struct {
			SessionId string  `json:"sessionId"`
			TellerId  string  `json:"tellerId"`
			AccountId string  `json:"accountId"`
			Amount    float64 `json:"amount"`
			Currency  string  `json:"currency"`
			Narration string  `json:"narration"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.SessionId == "" || req.AccountId == "" {
			jsonResp(w, 400, map[string]interface{}{"error": "sessionId and accountId are required"})
			return
		}
		if req.Amount <= 0 {
			jsonResp(w, 400, map[string]interface{}{"error": "amount must be positive"})
			return
		}
		if db == nil {
			jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
			return
		}
		if req.Currency == "" {
			req.Currency = "NGN"
		}
		// Attribute the transaction to the session's teller when not supplied.
		tellerId := sanitizeInput(req.TellerId)
		if tellerId == "" {
			_ = db.QueryRow(
				"SELECT data->>'tellerId' FROM service_records WHERE service=$1 AND type='session' AND id=$2",
				serviceName, req.SessionId).Scan(&tellerId)
		}
		id := fmt.Sprintf("TXN-%d", time.Now().UnixNano())
		now := time.Now().UTC().Format(time.RFC3339)
		data := map[string]interface{}{
			"sessionId":   sanitizeInput(req.SessionId),
			"tellerId":    tellerId,
			"type":        txnType,
			"accountId":   sanitizeInput(req.AccountId),
			"amount":      req.Amount,
			"currency":    sanitizeInput(req.Currency),
			"narration":   sanitizeInput(req.Narration),
			"processedAt": now,
		}
		dataBytes, _ := json.Marshal(data)
		if _, err := db.Exec(
			"INSERT INTO service_records (id, service, type, status, data) VALUES ($1, $2, $3, $4, $5)",
			id, serviceName, "cash_transaction", "completed", string(dataBytes)); err != nil {
			jsonResp(w, 500, map[string]interface{}{"error": "db_insert_failed", "detail": err.Error()})
			return
		}
		delta := req.Amount
		if txnType == "withdrawal" {
			delta = -req.Amount
		}
		if _, err := db.Exec(
			`UPDATE service_records
			 SET data = jsonb_set(data, '{cashBalance}', to_jsonb(COALESCE((data->>'cashBalance')::float8, 0) + $2)),
			     updated_at = NOW()
			 WHERE service=$1 AND type='session' AND id=$3`,
			serviceName, delta, req.SessionId); err != nil {
			log.Printf("[%s] cash balance update failed for session %s: %v", serviceName, sanitizeLogValue(req.SessionId), err)
		}
		cacheSet("teller_operations_list", "", 1)
		jsonResp(w, 201, txnToJSON(id, "completed", data, now))
	}
}

// tellersHandler dispatches GET (list) and POST (register) on /v1/tellers.
func tellersHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		listTellersHandler(w, r)
	case http.MethodPost:
		registerTellerHandler(w, r)
	default:
		jsonResp(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method_not_allowed"})
	}
}

func listTellersHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		jsonResp(w, 200, map[string]interface{}{"tellers": []interface{}{}, "total": 0, "source": dbSourceTag()})
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 {
		limit = 10
	}
	offset := (page - 1) * limit
	status := r.URL.Query().Get("status")
	rows, err := db.Query(
		`SELECT id, status, data, created_at, updated_at FROM service_records
		 WHERE service=$1 AND type='teller' AND ($2 = '' OR status = $2)
		 ORDER BY created_at DESC LIMIT $3 OFFSET $4`,
		serviceName, status, limit, offset)
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []interface{}{}
	for rows.Next() {
		var id, st, raw, created, updated string
		if err := rows.Scan(&id, &st, &raw, &created, &updated); err != nil {
			continue
		}
		data := map[string]interface{}{}
		_ = json.Unmarshal([]byte(raw), &data)
		items = append(items, tellerToJSON(id, st, data, created, updated))
	}
	var total int
	db.QueryRow(
		"SELECT COUNT(*) FROM service_records WHERE service=$1 AND type='teller' AND ($2 = '' OR status = $2)",
		serviceName, status).Scan(&total)
	jsonResp(w, 200, map[string]interface{}{"tellers": items, "total": total, "page": page, "limit": limit, "source": "database"})
}

func registerTellerHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserId                 string  `json:"user_id"`
		EmployeeNumber         string  `json:"employee_number"`
		FirstName              string  `json:"first_name"`
		LastName               string  `json:"last_name"`
		Email                  string  `json:"email"`
		Phone                  string  `json:"phone"`
		DailyTransactionLimit  float64 `json:"daily_transaction_limit"`
		SingleTransactionLimit float64 `json:"single_transaction_limit"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.UserId == "" || req.EmployeeNumber == "" {
		jsonResp(w, 400, map[string]interface{}{"error": "user_id and employee_number are required"})
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}
	id := fmt.Sprintf("TLR-%d", time.Now().UnixNano())
	now := time.Now().UTC().Format(time.RFC3339)
	data := map[string]interface{}{
		"user_id":                  sanitizeInput(req.UserId),
		"employee_number":          sanitizeInput(req.EmployeeNumber),
		"first_name":               sanitizeInput(req.FirstName),
		"last_name":                sanitizeInput(req.LastName),
		"email":                    sanitizeInput(req.Email),
		"phone":                    sanitizeInput(req.Phone),
		"daily_transaction_limit":  req.DailyTransactionLimit,
		"single_transaction_limit": req.SingleTransactionLimit,
		"status":                   "active",
	}
	dataBytes, _ := json.Marshal(data)
	if _, err := db.Exec(
		"INSERT INTO service_records (id, service, type, status, data) VALUES ($1, $2, $3, $4, $5)",
		id, serviceName, "teller", "active", string(dataBytes)); err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": "db_insert_failed", "detail": err.Error()})
		return
	}
	jsonResp(w, 201, tellerToJSON(id, "active", data, now, now))
}

// tellerSubHandler routes /v1/tellers/{id}, /{id}/status and /{id}/stats.
func tellerSubHandler(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/tellers/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) == 1 && parts[0] != "" {
		if r.Method != http.MethodGet {
			jsonResp(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method_not_allowed"})
			return
		}
		getTellerHandler(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[0] != "" {
		switch parts[1] {
		case "status":
			if r.Method != http.MethodPatch {
				jsonResp(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method_not_allowed"})
				return
			}
			updateTellerStatusHandler(w, r, parts[0])
		case "stats":
			if r.Method != http.MethodGet {
				jsonResp(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method_not_allowed"})
				return
			}
			tellerStatsHandler(w, r, parts[0])
		default:
			jsonResp(w, 404, map[string]interface{}{"error": "not_found"})
		}
		return
	}
	jsonResp(w, 404, map[string]interface{}{"error": "not_found"})
}

func getTellerHandler(w http.ResponseWriter, r *http.Request, tellerId string) {
	if db == nil {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}
	var st, raw, created, updated string
	err := db.QueryRow(
		"SELECT status, data, created_at, updated_at FROM service_records WHERE service=$1 AND type='teller' AND id=$2",
		serviceName, tellerId).Scan(&st, &raw, &created, &updated)
	if err == sql.ErrNoRows {
		jsonResp(w, 404, map[string]interface{}{"error": "teller_not_found"})
		return
	}
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": err.Error()})
		return
	}
	data := map[string]interface{}{}
	_ = json.Unmarshal([]byte(raw), &data)
	jsonResp(w, 200, tellerToJSON(tellerId, st, data, created, updated))
}

func updateTellerStatusHandler(w http.ResponseWriter, r *http.Request, tellerId string) {
	var req struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	switch req.Status {
	case "active", "inactive", "suspended", "on_break":
	default:
		jsonResp(w, 400, map[string]interface{}{"error": "status must be one of active|inactive|suspended|on_break"})
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}
	patch, _ := json.Marshal(map[string]interface{}{
		"status":        req.Status,
		"status_reason": sanitizeInput(req.Reason),
	})
	res, err := db.Exec(
		"UPDATE service_records SET status=$3, updated_at=NOW(), data = data || $4::jsonb WHERE service=$1 AND type='teller' AND id=$2",
		serviceName, tellerId, req.Status, string(patch))
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": "db_update_failed", "detail": err.Error()})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		jsonResp(w, 404, map[string]interface{}{"error": "teller_not_found"})
		return
	}
	getTellerHandler(w, r, tellerId)
}

func tellerStatsHandler(w http.ResponseWriter, r *http.Request, tellerId string) {
	if db == nil {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}
	var (
		totalTxns, totalVolume                                        float64
		depositsCount, depositsVolume                                 float64
		withdrawalsCount, withdrawalsVolume                           float64
		todayTxns, todayVolume                                        float64
	)
	err := db.QueryRow(
		`SELECT
		   COUNT(*),
		   COALESCE(SUM((data->>'amount')::float8), 0),
		   COALESCE(SUM(CASE WHEN data->>'type' = 'deposit' THEN 1 ELSE 0 END), 0),
		   COALESCE(SUM(CASE WHEN data->>'type' = 'deposit' THEN (data->>'amount')::float8 ELSE 0 END), 0),
		   COALESCE(SUM(CASE WHEN data->>'type' = 'withdrawal' THEN 1 ELSE 0 END), 0),
		   COALESCE(SUM(CASE WHEN data->>'type' = 'withdrawal' THEN (data->>'amount')::float8 ELSE 0 END), 0),
		   COALESCE(SUM(CASE WHEN created_at::date = CURRENT_DATE THEN 1 ELSE 0 END), 0),
		   COALESCE(SUM(CASE WHEN created_at::date = CURRENT_DATE THEN (data->>'amount')::float8 ELSE 0 END), 0)
		 FROM service_records
		 WHERE service=$1 AND type='cash_transaction' AND data->>'tellerId' = $2`,
		serviceName, tellerId).Scan(
		&totalTxns, &totalVolume,
		&depositsCount, &depositsVolume,
		&withdrawalsCount, &withdrawalsVolume,
		&todayTxns, &todayVolume)
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": err.Error()})
		return
	}
	jsonResp(w, 200, map[string]interface{}{
		"teller_id":                 tellerId,
		"total_transactions":        int64(totalTxns),
		"total_volume":              totalVolume,
		"deposits_count":            int64(depositsCount),
		"deposits_volume":           depositsVolume,
		"withdrawals_count":         int64(withdrawalsCount),
		"withdrawals_volume":        withdrawalsVolume,
		"average_transaction_time":  0,
		"today_transactions":        int64(todayTxns),
		"today_volume":              todayVolume,
		"last_updated":              time.Now().UTC().Format(time.RFC3339),
		"source":                    "database",
	})
}

// --- Integration Tests ---
func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	initDB()
	ensureW35BranchSchema()
	ensureW35TransfersSchema()
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", readyzHandler)

	mux.HandleFunc("/livez", livezHandler)

	mux.HandleFunc("/metrics", metricsHandler)

	mux.Handle("/v1/alerts", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(alertsHandler)))
	mux.Handle("/v1/degradation", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(degradationStatusHandler)))
	mux.HandleFunc("/healthz", healthHandler)
	registerMissingRoutes(mux)
	mux.Handle("/api/list", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(listHandler)))
	mux.Handle("/api/stats", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(statsHandler)))
	mux.Handle("/api/get", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(getByIdHandler)))
	mux.Handle("/api/create", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(createHandler)))

	mux.Handle("/v1/teller/deposit", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(cashDepositHandler)))
	mux.Handle("/v1/teller/withdrawal", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(cashWithdrawalHandler)))
	mux.Handle("/v1/teller/vault-balance", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(w35VaultBalanceHandler)))

	// Teller console (tenant_admin): sessions, cash desk, teller directory.
	mux.Handle("/v1/sessions", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(sessionsHandler)))
	mux.Handle("/v1/sessions/", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(sessionSubHandler)))
	mux.Handle("/v1/cash/deposit", jwtMiddleware(jwtRealmURL(), cashDeskHandler("deposit")))
	mux.Handle("/v1/cash/withdrawal", jwtMiddleware(jwtRealmURL(), cashDeskHandler("withdrawal")))
	mux.Handle("/v1/tellers", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(tellersHandler)))
	mux.Handle("/v1/tellers/", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(tellerSubHandler)))
	mux.Handle("/v1/tills", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(tillsHandler)))
	mux.Handle("/v1/tills/", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(tillSubHandler)))
	mux.Handle("/v1/vaults", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(vaultsHandler)))
	mux.Handle("/v1/vaults/", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(vaultSubHandler)))
	mux.Handle("/v1/transfers", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(w35TransfersHandler)))

	log.Printf("teller-operations-go listening on port %s", port)
	tlsEnabled, tlsCert, tlsKey := getTLSConfig()
	_ = tlsCert
	_ = tlsKey
	_ = tlsEnabled
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           rateLimitMiddleware(securityHeadersMiddleware(traceMiddleware(jwtAuthMiddleware(countingMiddleware(mux))))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()
	<-quit
	log.Println("[teller-operations-go] Shutdown signal received")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	log.Println("[teller-operations-go] Server stopped gracefully")
}

// jwtRealmURL resolves the Keycloak realm URL for jwtMiddleware (added by
// scripts/fix-go-wire-jwt.py).
func jwtRealmURL() string {
	if v := os.Getenv("KEYCLOAK_REALM_URL"); v != "" {
		return v
	}
	return "http://keycloak:8080/realms/54bank"
}

func sanitizeInput(s string) string {
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "'", "&#39;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	s = strings.ReplaceAll(s, "\\", "")
	if len(s) > 10000 {
		s = s[:10000]
	}
	return s
}

func dbInsert(id, service, typ, status string, data []byte) error {
	if db == nil {
		return fmt.Errorf("no db")
	}
	_, err := db.Exec("INSERT INTO service_records (id, service, type, status, data) VALUES ($1,$2,$3,$4,$5)", id, service, typ, status, string(data))
	return err
}
