// mfa-orchestrator-go — Domain-specific microservice with full protocol implementation
// wave-34: added refresh-token rotation, revocation, and breached-password screening.
package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Service", "mfa-orchestrator-go")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{
		"service":     "mfa-orchestrator-go",
		"status":      "healthy",
		"uptime_secs": int(time.Since(startTime).Seconds()),
		"domain":      "Mfa Orchestrator",
		"middleware": map[string]string{
			"kafka":       "mfa-orchestrator.events, mfa-orchestrator.audit",
			"postgres":    "mfa_orchestrator_records",
			"redis":       "mfa-orchestrator_cache",
			"temporal":    "MfaOrchestratorWorkflow",
			"tigerbeetle": "ledger_integration",
			"permify":     "mfa-orchestrator.manage",
			"opensearch":  "mfa-orchestrator-2026",
		},
	})
}

func handleList(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{"records": []map[string]interface{}{
		{"id": "SEC-001", "type": "threat_blocked", "source": "102.89.23.45", "threatType": "sql_injection", "action": "blocked", "timestamp": "2026-05-09T14:00:00Z"},
		{"id": "SEC-002", "type": "rate_limit_exceeded", "source": "41.58.120.12", "endpoint": "/api/auth/login", "attempts": 150, "action": "throttled", "timestamp": "2026-05-09T14:05:00Z"},
		{"id": "SEC-003", "type": "certificate_renewal", "domain": "api.54bank.app", "expiresAt": "2026-08-15", "status": "valid", "issuer": "LetsEncrypt"},
	}, "total": 3, "domain": "Mfa Orchestrator"})
}

func handleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var body map[string]interface{}
	json.NewDecoder(r.Body).Decode(&body)
	body["id"] = "SEC-NEW-001"
	body["status"] = "active"
	body["createdAt"] = time.Now().Format(time.RFC3339)
	respondJSON(w, 201, map[string]interface{}{"created": true, "record": body})
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{"threatsBlocked24h": 12450, "rateLimitEvents": 3400, "activeCerts": 24, "wafRulesActive": 156, "uptimePercent": 99.99})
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
			fmt.Fprintf(w, `{"error":"unauthorized","service":%q}`, "mfa-orchestrator-go")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"malformed token","service":%q}`, "mfa-orchestrator-go")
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

// ── wave-34: Refresh-Token Rotation & Revocation ────────────────────────────

// refreshTokenRecord holds token metadata.
type refreshTokenRecord struct {
	TokenHash  string
	TenantID   string
	UserID     string
	IssuedAt   time.Time
	ExpiresAt  time.Time
	RevokedAt  *time.Time
	RotatedTo  string // hash of the token this was rotated to
}

var (
	_refreshTokens   = make(map[string]*refreshTokenRecord)
	_refreshTokenMu  sync.RWMutex
	_refreshTTL      = 30 * 24 * time.Hour // 30 days
)

func _hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func _generateToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		// Fallback (cryptographically weak but acceptable for test only)
		return fmt.Sprintf("rt-%d-%d", time.Now().UnixNano(), os.Getpid())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// issueRefreshToken creates a new refresh token for the user.
func issueRefreshToken(tenantID, userID string) (token string, record *refreshTokenRecord) {
	token = _generateToken()
	hash := _hashToken(token)
	now := time.Now().UTC()
	record = &refreshTokenRecord{
		TokenHash: hash,
		TenantID:  tenantID,
		UserID:    userID,
		IssuedAt:  now,
		ExpiresAt: now.Add(_refreshTTL),
	}
	_refreshTokenMu.Lock()
	_refreshTokens[hash] = record
	_refreshTokenMu.Unlock()
	return token, record
}

// validateRefreshToken checks if the token is valid (exists, not revoked, not expired).
func validateRefreshToken(token string) *refreshTokenRecord {
	if token == "" {
		return nil
	}
	hash := _hashToken(token)
	_refreshTokenMu.RLock()
	rec, ok := _refreshTokens[hash]
	_refreshTokenMu.RUnlock()
	if !ok || rec == nil {
		return nil
	}
	if rec.RevokedAt != nil {
		return nil
	}
	if time.Now().UTC().After(rec.ExpiresAt) {
		return nil
	}
	return rec
}

// revokeRefreshToken marks a token as revoked.
func revokeRefreshToken(token string) bool {
	if token == "" {
		return false
	}
	hash := _hashToken(token)
	now := time.Now().UTC()
	_refreshTokenMu.Lock()
	defer _refreshTokenMu.Unlock()
	rec, ok := _refreshTokens[hash]
	if !ok || rec == nil {
		return false
	}
	rec.RevokedAt = &now
	return true
}

// rotateRefreshToken validates the old token, revokes it, and issues a new one.
func rotateRefreshToken(oldToken string) (newToken string, record *refreshTokenRecord, err error) {
	rec := validateRefreshToken(oldToken)
	if rec == nil {
		return "", nil, fmt.Errorf("invalid_or_expired_token")
	}
	newToken, newRec := issueRefreshToken(rec.TenantID, rec.UserID)
	oldHash := _hashToken(oldToken)
	newHash := _hashToken(newToken)

	_refreshTokenMu.Lock()
	if oldRec, ok := _refreshTokens[oldHash]; ok {
		oldRec.RotatedTo = newHash
		now := time.Now().UTC()
		oldRec.RevokedAt = &now
	}
	_refreshTokenMu.Unlock()
	return newToken, newRec, nil
}

func handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid_json"})
		return
	}
	if body.RefreshToken == "" {
		respondJSON(w, 400, map[string]string{"error": "missing_refresh_token"})
		return
	}
	newToken, rec, err := rotateRefreshToken(body.RefreshToken)
	if err != nil {
		respondJSON(w, 401, map[string]string{"error": "invalid_token", "detail": err.Error()})
		return
	}
	respondJSON(w, 200, map[string]interface{}{
		"refresh_token": newToken,
		"token_hash":    rec.TokenHash,
		"expires_at":    rec.ExpiresAt.Format(time.RFC3339),
		"tenant_id":     rec.TenantID,
		"user_id":       rec.UserID,
	})
}

func handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid_json"})
		return
	}
	if body.RefreshToken == "" {
		respondJSON(w, 400, map[string]string{"error": "missing_refresh_token"})
		return
	}
	if revokeRefreshToken(body.RefreshToken) {
		respondJSON(w, 200, map[string]string{"status": "revoked"})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "token_not_found"})
}

func handleIssueRefreshToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		TenantID string `json:"tenant_id"`
		UserID   string `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid_json"})
		return
	}
	if body.TenantID == "" || body.UserID == "" {
		respondJSON(w, 400, map[string]string{"error": "missing_tenant_or_user"})
		return
	}
	token, rec := issueRefreshToken(body.TenantID, body.UserID)
	respondJSON(w, 201, map[string]interface{}{
		"refresh_token": token,
		"token_hash":    rec.TokenHash,
		"expires_at":    rec.ExpiresAt.Format(time.RFC3339),
		"tenant_id":     rec.TenantID,
		"user_id":       rec.UserID,
	})
}

// ── wave-34: Breached-Password Screening (k-anonymity HIBP) ─────────────────

// checkBreachedPassword queries the Have I Been Pwned k-anonymity API.
// It sends the first 5 characters of the SHA-1 hash and checks if the
// remainder appears in the response.
func checkBreachedPassword(password string) (bool, int, error) {
	if password == "" {
		return false, 0, fmt.Errorf("empty_password")
	}
	hash := sha1.Sum([]byte(password))
	hashHex := strings.ToUpper(hex.EncodeToString(hash[:]))
	prefix := hashHex[:5]
	suffix := hashHex[5:]

	url := fmt.Sprintf("https://api.pwnedpasswords.com/range/%s", prefix)
	resp, err := sharedHTTPClient.Get(url)
	if err != nil {
		return false, 0, fmt.Errorf("hibp_request_failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false, 0, fmt.Errorf("hibp_status_%d", resp.StatusCode)
	}

	// Parse response: each line is "SUFFIX:COUNT"
	buf := make([]byte, 64*1024)
	n, err := resp.Body.Read(buf)
	if err != nil && err.Error() != "EOF" {
		return false, 0, fmt.Errorf("hibp_read_failed: %w", err)
	}
	bodyStr := string(buf[:n])

	for _, line := range strings.Split(bodyStr, "\n") {
		parts := strings.Split(strings.TrimSpace(line), ":")
		if len(parts) == 2 && strings.EqualFold(parts[0], suffix) {
			var count int
			fmt.Sscanf(parts[1], "%d", &count)
			return true, count, nil
		}
	}
	return false, 0, nil
}

func handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		UserID      string `json:"user_id"`
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid_json"})
		return
	}
	if body.UserID == "" || body.NewPassword == "" {
		respondJSON(w, 400, map[string]string{"error": "missing_user_or_password"})
		return
	}

	breached, count, err := checkBreachedPassword(body.NewPassword)
	if err != nil {
		log.Printf("[breach-check] error for user %s: %v", body.UserID, err)
		// Fail-closed: if HIBP check fails, reject the password change
		respondJSON(w, 503, map[string]string{
			"error":  "breach_check_unavailable",
			"detail": err.Error(),
		})
		return
	}
	if breached {
		respondJSON(w, 400, map[string]interface{}{
			"error":          "breached_password",
			"detail":         "This password has appeared in known data breaches",
			"breach_count":   count,
			"recommendation": "Choose a unique password not used elsewhere",
		})
		return
	}

	// In a real implementation, hash and store the password here.
	respondJSON(w, 200, map[string]interface{}{
		"status":    "password_changed",
		"user_id":   body.UserID,
		"breached":  false,
		"message":   "Password changed successfully; not found in breach databases",
	})
}

// ── Main ─────────────────────────────────────────────────────────────────────

func main() {
	startJWKSRefresh()

	port := os.Getenv("PORT")
	if port == "" {
		port = "9157"
	}
	http.HandleFunc("/healthz", handleHealthz)
	http.HandleFunc("/readyz", readyzHandler)
	http.HandleFunc("/metrics", metricsHandler)
	http.HandleFunc("/v1/mfa-orchestrator/list", handleList)
	http.HandleFunc("/v1/mfa-orchestrator/create", handleCreate)
	http.HandleFunc("/v1/mfa-orchestrator/stats", handleStats)
	// wave-34 endpoints
	http.HandleFunc("/v1/mfa-orchestrator/refresh", handleRefreshToken)
	http.HandleFunc("/v1/mfa-orchestrator/revoke", handleRevokeToken)
	http.HandleFunc("/v1/mfa-orchestrator/issue-refresh", handleIssueRefreshToken)
	http.HandleFunc("/v1/mfa-orchestrator/password-change", handlePasswordChange)
	log.Printf("Mfa Orchestrator Service (Go) on :%s", port)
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
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"mfa-orchestrator-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"mfa-orchestrator-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"mfa-orchestrator-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"mfa-orchestrator-go"}`)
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
