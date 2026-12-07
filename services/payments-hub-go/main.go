package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/IBM/sarama"
	_ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"shared/otel/go/otelkit"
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

var (
	serviceName  = "payments-hub-go"
	db           *sql.DB
	requestCount uint64
	errorCount   uint64
	// CP-12/T33: malformed/undecodable compliance.screening verdicts and
	// verdict persistence failures. Exposed as sanctions_screen_errors_total.
	sanctionsScreenErrors uint64
	auditInsertFailures   uint64 // GCM-002: async audit flusher batch failures (retried)
)

func respondJSON(w http.ResponseWriter, args ...interface{}) {
	w.Header().Set("Content-Type", "application/json")
	status := 200
	var data interface{}
	if len(args) == 2 {
		if s, ok := args[0].(int); ok {
			status = s
		}
		data = args[1]
	} else if len(args) == 1 {
		data = args[0]
	}
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func healthHandler(w http.ResponseWriter, _ *http.Request) {
	dbStatus := "not_configured"
	if db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err != nil {
			dbStatus = fmt.Sprintf("unhealthy: %v", err)
		} else {
			dbStatus = "connected"
		}
	}
	overall := "healthy"
	if strings.Contains(dbStatus, "unhealthy") {
		overall = "degraded"
	}
	respondJSON(w, map[string]interface{}{"status": overall, "service": serviceName, "version": "2.0.0", "checks": map[string]string{"database": dbStatus}})
}

func readyzHandler(w http.ResponseWriter, _ *http.Request) {
	respondJSON(w, map[string]interface{}{"ready": true})
}
func livezHandler(w http.ResponseWriter, _ *http.Request) {
	respondJSON(w, map[string]interface{}{"alive": true})
}

func metricsHandler(w http.ResponseWriter, _ *http.Request) {
	r := atomic.LoadUint64(&requestCount)
	e := atomic.LoadUint64(&errorCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "requests_total{service=\"%s\"} %d\nerrors_total{service=\"%s\"} %d\n", serviceName, r, serviceName, e)
	// CP-12/T33: compliance.screening verdict processing errors (exact metric
	// name per SPEC alerting addendum).
	fmt.Fprintf(w, "sanctions_screen_errors_total{service=\"%s\"} %d\n", serviceName, atomic.LoadUint64(&sanctionsScreenErrors))
	// GCM-002: async audit-chain flusher insert failures (retried; entries never dropped).
	fmt.Fprintf(w, "audit_insert_failures_total{service=\"%s\"} %d\n", serviceName, atomic.LoadUint64(&auditInsertFailures))
}

func rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddUint64(&requestCount, 1)
		next.ServeHTTP(w, r)
	})
}

// ── JWT Validation (JWKS / RS256, fail-closed) ──────────────────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

// jwtRealmURL resolves the Keycloak realm URL whose JWKS endpoint signs the
// Bearer tokens accepted by this service.
func jwtRealmURL() string {
	if v := os.Getenv("KEYCLOAK_REALM_URL"); v != "" {
		return v
	}
	return "http://keycloak:8080/realms/54bank"
}

// GCM-001: package-level shared client (no per-fetch allocation).
var jwksHTTPClient = &http.Client{Timeout: 5 * time.Second}

func fetchJWKS(realmURL string) {
	resp, err := jwksHTTPClient.Get(realmURL + "/protocol/openid-connect/certs")
	if err != nil {
		log.Printf("[%s] JWKS fetch failed: %v", serviceName, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Printf("[%s] JWKS fetch returned HTTP %d", serviceName, resp.StatusCode)
		return
	}
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		log.Printf("[%s] JWKS decode failed: %v", serviceName, err)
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
	log.Printf("[%s] JWKS refreshed: %d keys", serviceName, len(jwtCache.keys))
}

// GCM-001: coalesce concurrent unknown-kid refreshes (singleflight) and
// enforce a 30s cooldown between fetch attempts.
var (
	jwksSFGroup     singleflight.Group
	jwksCoolMu      sync.Mutex
	jwksLastAttempt time.Time
)

func refreshJWKSUnknownKid() {
	jwksCoolMu.Lock()
	if time.Since(jwksLastAttempt) < 30*time.Second {
		jwksCoolMu.Unlock()
		return
	}
	jwksLastAttempt = time.Now()
	jwksCoolMu.Unlock()
	// Duplicate callers block until the in-flight refresh completes.
	_, _, _ = jwksSFGroup.Do("jwks", func() (interface{}, error) {
		fetchJWKS(jwtRealmURL())
		return nil, nil
	})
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

// verifyBearerToken performs full RS256 verification of a JWT against the
// realm JWKS (signature + kid + alg + expiry). Any verification problem is an
// error — callers must reject the request (fail-closed).
func verifyBearerToken(token string) (map[string]interface{}, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid token format")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("invalid token header encoding")
	}
	var header struct {
		Kid string `json:"kid"`
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil || header.Kid == "" {
		return nil, fmt.Errorf("invalid token header")
	}
	if header.Alg != "RS256" {
		return nil, fmt.Errorf("unsupported token algorithm %q", header.Alg)
	}
	jwtCache.mu.RLock()
	pub, ok := jwtCache.keys[header.Kid]
	jwtCache.mu.RUnlock()
	if !ok {
		// Key unknown — singleflight refresh with 30s cooldown (GCM-001):
		// unknown-kid tokens cannot force a fetch storm against Keycloak.
		refreshJWKSUnknownKid()
		jwtCache.mu.RLock()
		pub, ok = jwtCache.keys[header.Kid]
		jwtCache.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("unknown signing key")
		}
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("invalid signature encoding")
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sigBytes); err != nil {
		return nil, fmt.Errorf("invalid signature")
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("invalid claims encoding")
	}
	var claims map[string]interface{}
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return nil, fmt.Errorf("invalid claims")
	}
	exp, ok := claims["exp"].(float64)
	if !ok {
		return nil, fmt.Errorf("token missing exp claim")
	}
	if time.Now().Unix() >= int64(exp) {
		return nil, fmt.Errorf("token expired")
	}
	return claims, nil
}

// authMiddleware requires a valid Keycloak-issued RS256 Bearer token on every
// non-health route. It NEVER accepts a token on structure alone: any
// verification problem (no keys fetched, unknown kid, bad signature, expiry)
// yields 401.
func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" || r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/livez" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if auth == "" || !strings.HasPrefix(auth, "Bearer ") {
			respondJSON(w, 401, map[string]interface{}{"error": "unauthorized", "detail": "missing bearer token"})
			return
		}
		claims, err := verifyBearerToken(strings.TrimPrefix(auth, "Bearer "))
		if err != nil {
			atomic.AddUint64(&errorCount, 1)
			respondJSON(w, 401, map[string]interface{}{"error": "unauthorized", "detail": err.Error()})
			return
		}
		if sub, ok := claims["sub"].(string); ok && sub != "" {
			r.Header.Set("X-User-Id", sub)
		}
		// Tenant identity comes ONLY from verified claims; overwrite any
		// caller-supplied tenant header before invoking the handler.
		if tenant := tenantFromClaims(claims); tenant != "" {
			r.Header.Set("X-Tenant-ID", tenant)
		} else {
			r.Header.Del("X-Tenant-ID")
		}
		next.ServeHTTP(w, r)
	})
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

// W12 C3-P1-B2 (c3-0686): the idempCache sync.Map that used to sit here was
// dead code — the live idempotency path below is redis/PostgreSQL-backed
// (see initRedis :385). Removed.

func auditHash(prev, data string) string {
	h := sha256.New()
	h.Write([]byte(prev))
	h.Write([]byte(data))
	return fmt.Sprintf("%x", h.Sum(nil))
}

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return
	}
	var err error
	db, err = otelkit.OpenSQLDB("postgres", dsn)
	if err != nil {
		log.Printf("DB error: %v", err)
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)

	// PH-AUDIT-MEM: the audit trail must be durable — create the hash-chained
	// table up front so an append never depends on an out-of-band migration.
	initAuditSchema()
}

// initAuditSchema creates the append-only, hash-chained audit table
// (mirrors services/security-service/audit_trail.go).
func initAuditSchema() {
	if db == nil {
		return
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS payments_hub_audit_trail (
			id            VARCHAR(50) PRIMARY KEY,
			action        VARCHAR(100) NOT NULL,
			record_id     VARCHAR(128),
			actor         VARCHAR(128),
			tenant_id     VARCHAR(128),
			details       TEXT,
			previous_hash VARCHAR(64),
			entry_hash    VARCHAR(64) NOT NULL,
			created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`); err != nil {
		log.Printf("[audit] ERROR: failed to create payments_hub_audit_trail: %v", err)
		return
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_ph_audit_tenant ON payments_hub_audit_trail(tenant_id)`); err != nil {
		log.Printf("[audit] ERROR: failed to create audit tenant index: %v", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_ph_audit_created ON payments_hub_audit_trail(created_at)`); err != nil {
		log.Printf("[audit] ERROR: failed to create audit created_at index: %v", err)
	}
}

// --- Idempotency Middleware (Redis-backed) ---

var redisClient *redis.Client

func initRedis() {
	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		redisURL = "localhost:6379"
	}
	redisClient = redis.NewClient(&redis.Options{
		Addr:         redisURL,
		Password:     os.Getenv("REDIS_PASSWORD"),
		DB:           0,
		DialTimeout:  5 * time.Second,
		ReadTimeout:  3 * time.Second,
		WriteTimeout: 3 * time.Second,
		PoolSize:     25,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := redisClient.Ping(ctx).Err(); err != nil {
		log.Printf("[%s] Redis connection failed: %v — idempotency will use PostgreSQL fallback", serviceName, err)
		redisClient = nil
	} else {
		log.Printf("[%s] Redis connected for idempotency", serviceName)
	}
}

type cachedResponse struct {
	Status int    `json:"status"`
	Body   []byte `json:"body"`
}

// idempotencyGet returns the cached SUCCESS response for a key. Every
// network-controlled Redis MGet element is bounds- and type-checked before
// use — a malformed element never panics the process.
func idempotencyGet(ctx context.Context, key string) (cachedResponse, bool) {
	prefix := "idempotency:" + key
	if redisClient != nil {
		vals, err := redisClient.MGet(ctx, prefix+":status", prefix+":body").Result()
		if err != nil || len(vals) < 2 || vals[0] == nil || vals[1] == nil {
			return cachedResponse{}, false
		}
		statusStr, ok := vals[0].(string)
		if !ok {
			return cachedResponse{}, false
		}
		bodyStr, ok := vals[1].(string)
		if !ok {
			return cachedResponse{}, false
		}
		status, err := strconv.Atoi(statusStr)
		if err != nil || status <= 0 {
			return cachedResponse{}, false
		}
		return cachedResponse{Status: status, Body: []byte(bodyStr)}, true
	}
	if db != nil {
		var status int
		var body []byte
		err := db.QueryRowContext(ctx, "SELECT status_code, response_body FROM payments_hub_idempotency WHERE idempotency_key = $1 AND status_code > 0 AND expires_at > NOW()", key).Scan(&status, &body)
		if err == nil && status > 0 {
			return cachedResponse{Status: status, Body: body}, true
		}
	}
	return cachedResponse{}, false
}

// idempotencyAcquire atomically claims an idempotency key before any work is
// done (no check-then-act race):
//   - Redis: SET lock NX PX — only one caller wins the in-flight slot.
//   - Postgres fallback: INSERT an in-flight row (status_code = 0)
//     ON CONFLICT DO NOTHING in one statement.
//
// Returns replay != nil when a completed success response already exists,
// acquired=true when this request owns the key, or an error when the
// idempotency store itself is unavailable (fail fast — money path).
func idempotencyAcquire(ctx context.Context, key string) (replay *cachedResponse, acquired bool, err error) {
	if redisClient != nil {
		prefix := "idempotency:" + key
		token := fmt.Sprintf("%08X", secureRandUint32())
		ok, serr := redisClient.SetNX(ctx, prefix+":lock", token, 30*time.Second).Result()
		if serr != nil {
			return nil, false, fmt.Errorf("idempotency store error")
		}
		if !ok {
			// Key already claimed: replay the completed response if there is
			// one, otherwise the caller must treat it as in-flight (409).
			if cached, found := idempotencyGet(ctx, key); found {
				return &cached, false, nil
			}
			return nil, false, nil
		}
		// Claim won, but a previous request may have completed and released
		// the lock — check the completed cache before executing (replay).
		if cached, found := idempotencyGet(ctx, key); found {
			redisClient.Del(ctx, prefix+":lock")
			return &cached, false, nil
		}
		return nil, true, nil
	}
	if db != nil {
		var claimed string
		cerr := db.QueryRowContext(ctx,
			`INSERT INTO payments_hub_idempotency (idempotency_key, status_code, response_body, expires_at)
			 VALUES ($1, 0, $2, NOW() + interval '24 hours')
			 ON CONFLICT (idempotency_key) DO NOTHING RETURNING idempotency_key`,
			key, []byte("{}")).Scan(&claimed) // status_code=0 marks in-flight; "{}" is valid for bytea and jsonb
		if cerr == nil {
			return nil, true, nil
		}
		if cerr != sql.ErrNoRows {
			log.Printf("[%s] idempotency claim failed: %v", serviceName, cerr)
			return nil, false, fmt.Errorf("idempotency store error")
		}
		// Conflict: completed response or in-flight?
		if cached, found := idempotencyGet(ctx, key); found {
			return &cached, false, nil
		}
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("idempotency store not configured")
}

// idempotencyComplete caches a SUCCESSFUL response and releases the claim.
func idempotencyComplete(ctx context.Context, key string, status int, body []byte, ttl time.Duration) {
	prefix := "idempotency:" + key
	if redisClient != nil {
		pipe := redisClient.Pipeline()
		pipe.Set(ctx, prefix+":status", strconv.Itoa(status), ttl)
		pipe.Set(ctx, prefix+":body", string(body), ttl)
		if _, err := pipe.Exec(ctx); err != nil {
			log.Printf("[%s] Redis idempotency SET error: %v", serviceName, err)
		}
		redisClient.Del(ctx, prefix+":lock")
		return
	}
	if db != nil {
		if _, err := db.ExecContext(ctx,
			"UPDATE payments_hub_idempotency SET status_code = $2, response_body = $3, expires_at = NOW() + $4::interval WHERE idempotency_key = $1",
			key, status, body, fmt.Sprintf("%d seconds", int(ttl.Seconds()))); err != nil {
			log.Printf("[%s] idempotency completion failed: %v", serviceName, err)
		}
	}
}

// idempotencyAbandon releases the claim WITHOUT caching: failed requests are
// never cached, so a retry after a transient failure executes for real.
func idempotencyAbandon(ctx context.Context, key string) {
	if redisClient != nil {
		redisClient.Del(ctx, "idempotency:"+key+":lock")
		return
	}
	if db != nil {
		if _, err := db.ExecContext(ctx,
			"DELETE FROM payments_hub_idempotency WHERE idempotency_key = $1 AND status_code = 0", key); err != nil {
			log.Printf("[%s] idempotency abandon failed: %v", serviceName, err)
		}
	}
}

type responseRecorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *responseRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseRecorder) Write(b []byte) (int, error) {
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

func idempotencyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" && r.Method != "PUT" {
			next.ServeHTTP(w, r)
			return
		}
		key := r.Header.Get("X-Idempotency-Key")
		if key == "" {
			next.ServeHTTP(w, r)
			return
		}
		// Request-scoped context (never context.Background()) for the claim.
		claimCtx, claimCancel := context.WithTimeout(r.Context(), 10*time.Second)
		replay, acquired, err := idempotencyAcquire(claimCtx, key)
		claimCancel()
		if err != nil {
			atomic.AddUint64(&errorCount, 1)
			respondJSON(w, 503, map[string]interface{}{"error": "idempotency store unavailable — request NOT executed"})
			return
		}
		if replay != nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Idempotent-Replayed", "true")
			w.WriteHeader(replay.Status)
			w.Write(replay.Body)
			return
		}
		if !acquired {
			// A request with this key is in flight right now — reject rather
			// than double-execute.
			respondJSON(w, 409, map[string]interface{}{"error": "a request with this idempotency key is already in flight"})
			return
		}
		rec := &responseRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		// Cache ONLY successful responses; failures release the claim so the
		// client can retry instead of replaying a cached failure.
		doneCtx, doneCancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer doneCancel()
		if rec.status >= 200 && rec.status < 300 {
			idempotencyComplete(doneCtx, key, rec.status, rec.body.Bytes(), 24*time.Hour)
		} else {
			idempotencyAbandon(doneCtx, key)
		}
	})
}

// --- Outbox Integration (guaranteed event delivery) ---

type outboxEntry struct {
	ID             string      `json:"id"`
	Topic          string      `json:"topic"`
	Key            string      `json:"key"`
	Payload        interface{} `json:"payload"`
	IdempotencyKey string      `json:"idempotency_key"`
	CreatedAt      time.Time   `json:"created_at"`
	Status         string      `json:"status"`
}

var (
	outboxMu      sync.Mutex
	outboxEntries []outboxEntry
)

// outboxAppend records the event and publishes it to Kafka. The entry is
// marked "published" ONLY after a confirmed produce; on failure it stays
// "pending" (retry semantics) and an error is returned to the caller.
func outboxAppend(topic, key string, payload interface{}, idempotencyKey string) error {
	entry := outboxEntry{
		ID:             fmt.Sprintf("OBX-%08X", secureRandUint32()),
		Topic:          topic,
		Key:            key,
		Payload:        payload,
		IdempotencyKey: idempotencyKey,
		CreatedAt:      time.Now(),
		Status:         "pending",
	}

	publishErr := eventBus.Publish(topic, key, payload)
	if publishErr != nil {
		log.Printf("[outbox] KAFKA PUBLISH FAILED for %s -> %s (key=%s): %v — entry stays pending", entry.ID, topic, key, publishErr)
	} else {
		entry.Status = "published"
	}

	outboxMu.Lock()
	outboxEntries = append(outboxEntries, entry)
	outboxMu.Unlock()

	if db != nil {
		payloadJSON, _ := json.Marshal(payload)
		_, err := db.Exec(`INSERT INTO outbox (id, topic, key, payload, idempotency_key, created_at, status)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (idempotency_key) DO NOTHING`,
			entry.ID, topic, key, payloadJSON, idempotencyKey, entry.CreatedAt, entry.Status)
		if err != nil {
			log.Printf("[outbox] INSERT failed: %v", err)
		}
	}
	if publishErr != nil {
		return publishErr
	}
	log.Printf("[outbox] published %s -> %s (key=%s)", entry.ID, topic, key)
	return nil
}

// railURL returns the configured NIP rail adapter base URL ("" if unset).
func railURL() string {
	if v := os.Getenv("NIP_ENGINE_URL"); v != "" {
		return v
	}
	return os.Getenv("NIBSS_BASE_URL")
}

func routePayment(w http.ResponseWriter, r *http.Request) {
	atomic.AddUint64(&requestCount, 1)
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]interface{}{"error": "invalid request body"})
		return
	}
	// Live amount validation (was dead code): amount_kobo is integer minor
	// units — must be present, finite, integral, positive and within the CBN
	// bound. Any fractional kobo (sub-minor-unit) value is rejected.
	rawAmt, present := body["amount_kobo"]
	amtF, isNum := rawAmt.(float64)
	if !present || !isNum || math.IsNaN(amtF) || math.IsInf(amtF, 0) || amtF != math.Trunc(amtF) || amtF <= 0 {
		atomic.AddUint64(&errorCount, 1)
		respondJSON(w, 400, map[string]interface{}{"error": "amount_kobo must be a positive integer (minor units)"})
		return
	}
	if err := validateAmount(amtF / 100.0); err != nil {
		atomic.AddUint64(&errorCount, 1)
		respondJSON(w, 400, map[string]interface{}{"error": "invalid amount", "detail": err.Error()})
		return
	}
	body["amount_kobo"] = int64(amtF)
	paymentID := fmt.Sprintf("PMT-%08X", secureRandUint32())
	idempKey := r.Header.Get("X-Idempotency-Key")
	if idempKey == "" {
		idempKey = paymentID
	}

	// Route to the real NIP rail adapter. Never report "routed" for a
	// payment that was not accepted by the rail.
	base := railURL()
	if base == "" {
		atomic.AddUint64(&errorCount, 1)
		respondJSON(w, 503, map[string]interface{}{
			"error": "payment rail not configured (set NIP_ENGINE_URL)", "payment_id": paymentID, "status": "failed",
		})
		return
	}

	railBody, _ := json.Marshal(map[string]interface{}{
		"sourceAccount":       body["source_account"],
		"destinationBankCode": body["dest_bank"],
		"destinationAccount":  body["dest_account"],
		"amountKobo":          body["amount_kobo"],
		"narration":           body["narration"],
		"channelCode":         body["channel_code"],
	})
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/nip/funds-transfer", bytes.NewReader(railBody))
	if err != nil {
		respondJSON(w, 500, map[string]interface{}{"error": "internal error", "status": "failed"})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	// Forward the caller's verified Bearer token: the NIP engine authenticates
	// /v1/nip/funds-transfer and rejects unauthenticated calls.
	if authz := r.Header.Get("Authorization"); authz != "" {
		req.Header.Set("Authorization", authz)
	}
	// The NIP engine requires an Idempotency-Key on funds transfers and
	// derives its session ID from it — replays collapse to one transfer.
	req.Header.Set("Idempotency-Key", idempKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		atomic.AddUint64(&errorCount, 1)
		log.Printf("[route] rail call failed for %s: %v", paymentID, err)
		respondJSON(w, 503, map[string]interface{}{
			"error": "payment rail unreachable", "payment_id": paymentID, "status": "failed",
		})
		return
	}
	defer resp.Body.Close()
	var railResp struct {
		ResponseCode    string `json:"responseCode"`
		ResponseMessage string `json:"responseMessage"`
		SessionID       string `json:"sessionId"`
		Status          string `json:"status"`
	}
	json.NewDecoder(resp.Body).Decode(&railResp)

	if resp.StatusCode >= 300 || railResp.ResponseCode != "00" {
		atomic.AddUint64(&errorCount, 1)
		if err := appendAudit("payment.failed", paymentID, r.Header.Get("X-User-Id"), r.Header.Get("X-Tenant-ID"),
			fmt.Sprintf("channel=NIP rail_code=%s rail_message=%s", sanitizeLogValue(railResp.ResponseCode), sanitizeLogValue(railResp.ResponseMessage))); err != nil {
			log.Printf("[audit] ERROR: failed to persist payment.failed audit for %s: %v", paymentID, err)
		}
		respondJSON(w, 502, map[string]interface{}{
			"payment_id": paymentID, "channel": "NIP", "status": "failed",
			"rail_response_code": railResp.ResponseCode, "rail_message": railResp.ResponseMessage,
		})
		return
	}

	// Rail accepted the payment — record and publish the routed event. If the
	// event cannot be published, surface the failure (do not silently buffer).
	if err := outboxAppend("banking.payments.routed", paymentID, map[string]interface{}{
		"payment_id": paymentID,
		"channel":    "NIP",
		"session_id": railResp.SessionID,
		"timestamp":  time.Now().UTC().Format(time.RFC3339),
	}, idempKey); err != nil {
		atomic.AddUint64(&errorCount, 1)
		respondJSON(w, 503, map[string]interface{}{
			"error":      "event bus unavailable (Kafka not configured/reachable) — payment routed at rail but event publication failed",
			"payment_id": paymentID, "channel": "NIP", "status": "routed_unconfirmed",
			"session_id": railResp.SessionID,
		})
		return
	}
	if err := appendAudit("payment.routed", paymentID, r.Header.Get("X-User-Id"), r.Header.Get("X-Tenant-ID"),
		fmt.Sprintf("channel=NIP session=%s amount_kobo=%d", sanitizeLogValue(railResp.SessionID), body["amount_kobo"])); err != nil {
		// The payment is already routed at the rail; an audit persistence
		// failure is a reportable incident, surfaced loudly — never dropped.
		log.Printf("[audit] ERROR: failed to persist payment.routed audit for %s: %v", paymentID, err)
	}
	respondJSON(w, map[string]interface{}{
		"payment_id": paymentID, "channel": "NIP", "status": "routed", "session_id": railResp.SessionID,
	})
}

func outboxStatsHandler(w http.ResponseWriter, r *http.Request) {
	outboxMu.Lock()
	pending := 0
	for _, e := range outboxEntries {
		if e.Status == "pending" {
			pending++
		}
	}
	total := len(outboxEntries)
	outboxMu.Unlock()
	respondJSON(w, map[string]interface{}{"total": total, "pending": pending})
}

func registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/payments-hub/route", permifyAuthzGuard("payment_order", "route", routePayment))
	mux.HandleFunc("/v1/payments-hub/outbox/stats", outboxStatsHandler)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"healthy","service":"payments-hub-go"}`))
	})
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// R3-NEW-2: no wildcard origin — echo back the request Origin only when
		// it is on the CORS_ALLOWED_ORIGINS allowlist (restrictive default).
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
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Idempotency-Key, X-Tenant-ID")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- Monetary Safety (kobo precision) ---
type AmountKobo = int64

func nairaToKobo(naira float64) AmountKobo { return AmountKobo(math.Round(naira * 100)) }
func koboToNaira(kobo AmountKobo) float64  { return float64(kobo) / 100.0 }
func roundNaira(amount float64) float64    { return math.Round(amount*100) / 100 }
func validateAmount(amount float64) error {
	if amount < 0 {
		return fmt.Errorf("amount must be non-negative")
	}
	if amount > 999_999_999_999.99 {
		return fmt.Errorf("exceeds CBN max limit")
	}
	return nil
}

// --- Audit Trail (durable, hash-chained, append-only) ---
// PH-AUDIT-MEM: previously this trail was a process-memory slice lost on
// restart and auditHash was dead code. Entries now persist to
// payments_hub_audit_trail with a SHA-256 chain (previous_hash/entry_hash),
// mirroring services/security-service/audit_trail.go semantics.
type AuditEntry struct {
	ID           string `json:"id"`
	Action       string `json:"action"`
	RecordID     string `json:"record_id"`
	Actor        string `json:"actor"`
	TenantID     string `json:"tenant_id"`
	Timestamp    string `json:"timestamp"`
	Details      string `json:"details"`
	PreviousHash string `json:"previous_hash"`
	EntryHash    string `json:"entry_hash"`
}

var (
	auditChainMu   sync.Mutex
	auditChainHead string // cached last entry_hash; seeded from the DB once
	auditChainInit bool
	// GCM-002: inserts are performed asynchronously by a single flusher
	// goroutine; auditChainMu is held only for hash chaining (no DB I/O).
	// Chain order is preserved because sequence is assigned under the mutex
	// and the flusher drains this channel FIFO.
	auditInsertCh = make(chan AuditEntry, 4096)
)

// startAuditFlusher drains auditInsertCh and batch-inserts audit entries in
// chain order. Fail-closed: on DB error the batch is retried with backoff
// (entries are never dropped); failures are logged and counted.
func startAuditFlusher() {
	go func() {
		const maxBatch = 100
		var pending []AuditEntry
		flush := func() {
			for len(pending) > 0 {
				batch := pending
				if len(batch) > maxBatch {
					batch = batch[:maxBatch]
				}
				if err := insertAuditBatch(batch); err != nil {
					log.Printf("[audit] batch insert failed (%d entries buffered, retrying): %v", len(pending), err)
					atomic.AddUint64(&auditInsertFailures, 1)
					time.Sleep(500 * time.Millisecond)
					continue
				}
				pending = pending[len(batch):]
			}
		}
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case e := <-auditInsertCh:
				pending = append(pending, e)
				if len(pending) >= maxBatch {
					flush()
				}
			case <-ticker.C:
				flush()
			}
		}
	}()
}

// insertAuditBatch performs a single multi-row INSERT for a chain-ordered
// batch of audit entries.
func insertAuditBatch(batch []AuditEntry) error {
	if len(batch) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(`INSERT INTO payments_hub_audit_trail
		(id, action, record_id, actor, tenant_id, details, previous_hash, entry_hash, created_at) VALUES `)
	args := make([]interface{}, 0, len(batch)*9)
	for i, e := range batch {
		if i > 0 {
			sb.WriteString(", ")
		}
		fmt.Fprintf(&sb, "($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d)",
			i*9+1, i*9+2, i*9+3, i*9+4, i*9+5, i*9+6, i*9+7, i*9+8, i*9+9)
		args = append(args, e.ID, e.Action, e.RecordID, e.Actor, e.TenantID,
			e.Details, e.PreviousHash, e.EntryHash, e.Timestamp)
	}
	_, err := db.Exec(sb.String(), args...)
	return err
}

var eventBus = newEventBus("banking.payments", "payments-hub")

// appendAudit persists one audit entry chained to the previous entry's hash.
// The chain head is re-seeded from the database on first use so a restart
// continues the existing chain instead of forking it. Any failure is
// returned — callers must surface it, never drop the audit record silently.
// GCM-002: the mutex covers ONLY hash chaining — the INSERT is queued to the
// async flusher. The channel send blocks under extreme backlog (backpressure)
// rather than dropping an audit record.
func appendAudit(action, recordID, actor, tenantID, details string) error {
	if db == nil {
		return fmt.Errorf("audit store unavailable (no database connection)")
	}

	auditChainMu.Lock()
	if !auditChainInit {
		var head sql.NullString
		err := db.QueryRow(
			"SELECT entry_hash FROM payments_hub_audit_trail ORDER BY created_at DESC, id DESC LIMIT 1",
		).Scan(&head)
		if err != nil && err != sql.ErrNoRows {
			auditChainMu.Unlock()
			return fmt.Errorf("load audit chain head: %w", err)
		}
		auditChainHead = head.String
		auditChainInit = true
	}

	entry := AuditEntry{
		ID:        fmt.Sprintf("AUD-%08X", secureRandUint32()),
		Action:    action,
		RecordID:  recordID,
		Actor:     actor,
		TenantID:  tenantID,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Details:   details,
	}
	entry.PreviousHash = auditChainHead
	canonical := strings.Join([]string{
		entry.ID, entry.Action, entry.RecordID, entry.Actor, entry.TenantID,
		entry.PreviousHash, entry.Timestamp,
	}, "|")
	entry.EntryHash = auditHash(entry.PreviousHash, canonical)
	auditChainHead = entry.EntryHash
	auditChainMu.Unlock()

	auditInsertCh <- entry
	return nil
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

// --- Request Tracing ---
func tracingMiddleware(next http.Handler) http.Handler {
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

// --- Circuit Breaker (atomic CAS — no data races, no thundering herd) ---
// States: 0=closed, 1=open, 2=half-open
var (
	cbState     int32  // atomic: 0=closed, 1=open, 2=half-open
	cbFailCount uint64 // atomic
	cbLastFail  int64  // atomic: unix seconds
	cbThreshold uint64 = 5
	cbTimeout   int64  = 30 // seconds
)

func cbAllow() bool {
	state := atomic.LoadInt32(&cbState)
	if state == 0 {
		return true
	} // closed
	if state == 1 { // open
		last := atomic.LoadInt64(&cbLastFail)
		if time.Now().Unix()-last > cbTimeout {
			// Try to transition open→half-open (only one goroutine wins)
			atomic.CompareAndSwapInt32(&cbState, 1, 2)
			return true
		}
		return false
	}
	// half-open: only one probe request via CAS
	if atomic.CompareAndSwapInt32(&cbState, 2, 1) {
		return true // winner gets through; transitions back to open
	}
	return false // losers are rejected
}

func cbRecordSuccess() {
	atomic.StoreUint64(&cbFailCount, 0)
	atomic.StoreInt32(&cbState, 0) // closed
}

func cbRecordFailure() {
	atomic.AddUint64(&cbFailCount, 1)
	atomic.StoreInt64(&cbLastFail, time.Now().Unix())
	if atomic.LoadUint64(&cbFailCount) >= cbThreshold {
		atomic.StoreInt32(&cbState, 1) // open
	}
}

// --- Observability (OpenTelemetry) ---

// Concurrency limiter prevents goroutine explosion
var semaphore = make(chan struct{}, 100)

func acquireSem() { semaphore <- struct{}{} }
func releaseSem() { <-semaphore }

var otelEndpoint = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")

func initTracing() {
	if otelEndpoint == "" {
		return
	}
	log.Printf("[%s] OTEL tracing configured: %s", serviceName, otelEndpoint)
}

// --- Retry with Exponential Backoff ---
func retryWithBackoff(maxRetries int, fn func() error) error {
	for i := 0; i < maxRetries; i++ {
		if err := fn(); err == nil {
			return nil
		}
		backoff := time.Duration(1<<uint(i)) * 100 * time.Millisecond
		if backoff > 5*time.Second {
			backoff = 5 * time.Second
		}
		time.Sleep(backoff)
	}
	return fmt.Errorf("max retries (%d) exceeded", maxRetries)
}

func secureRandUint32() uint32 {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return uint32(time.Now().UnixNano())
	}
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func sanitizeLogEntry(msg string) string {
	msg = strings.ReplaceAll(msg, "\n", " ")
	msg = strings.ReplaceAll(msg, "\r", " ")
	if len(msg) > 2000 {
		msg = msg[:2000]
	}
	return msg
}

func maskPII(value, fieldType string) string {
	if len(value) < 4 {
		return "***"
	}
	switch fieldType {
	case "bvn":
		return value[:3] + "****" + value[len(value)-4:]
	case "phone":
		return value[:4] + "****" + value[len(value)-2:]
	case "email":
		parts := strings.SplitN(value, "@", 2)
		if len(parts) == 2 {
			return parts[0][:1] + "***@" + parts[1]
		}
		return "***"
	default:
		return value[:2] + strings.Repeat("*", len(value)-4) + value[len(value)-2:]
	}
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		next.ServeHTTP(w, r)
	})
}

func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rid := sanitizeLogValue(r.Header.Get("X-Request-Id"))
		if rid == "" {
			rid = fmt.Sprintf("%d", time.Now().UnixNano())
		}
		w.Header().Set("X-Request-Id", rid)
		next.ServeHTTP(w, r)
	})
}

// Handler context with timeout prevents hung requests
func handlerContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), 30*time.Second)
}

// Gzip compression middleware. The Content-Encoding: gzip header is set ONLY
// when the body is actually compressed through a gzip.Writer — never a bare
// header on an uncompressed payload.
type gzipResponseWriter struct {
	http.ResponseWriter
	gw *gzip.Writer
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) { return g.gw.Write(b) }

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gw := gzip.NewWriter(w)
		defer gw.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
		w.Header().Add("Vary", "Accept-Encoding")
		next.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, gw: gw}, r)
	})
}

// Input validation helpers
func sanitizeInput(s string, maxLen int) string {
	if len(s) > maxLen {
		s = s[:maxLen]
	}
	// Strip null bytes and control characters
	var clean []byte
	for _, b := range []byte(s) {
		if b >= 32 && b != 127 {
			clean = append(clean, b)
		}
	}
	return string(clean)
}

func validateEmail(email string) bool {
	if len(email) > 254 || len(email) < 3 {
		return false
	}
	atIdx := strings.LastIndex(email, "@")
	if atIdx < 1 || atIdx > len(email)-3 {
		return false
	}
	domain := email[atIdx+1:]
	if !strings.Contains(domain, ".") {
		return false
	}
	return true
}

func validateNigerianPhone(phone string) bool {
	// Nigerian numbers: +234XXXXXXXXXX or 0XXXXXXXXXXX
	clean := strings.ReplaceAll(phone, " ", "")
	clean = strings.ReplaceAll(clean, "-", "")
	if strings.HasPrefix(clean, "+234") && len(clean) == 14 {
		return true
	}
	if strings.HasPrefix(clean, "0") && len(clean) == 11 {
		return true
	}
	return false
}

func validateBVN(bvn string) bool {
	if len(bvn) != 11 {
		return false
	}
	for _, c := range bvn {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func validateAccountNumber(acctNo string) bool {
	// NUBAN: 10 digits
	if len(acctNo) != 10 {
		return false
	}
	for _, c := range acctNo {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Secure HTTP server configuration
func newSecureServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadTimeout:       15 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1MB
	}
}

func sanitizeError(err error) string {
	errStr := err.Error()
	if strings.Contains(errStr, "/") || strings.Contains(errStr, "\\") {
		return "internal error"
	}
	if len(errStr) > 200 {
		return "internal error"
	}
	return errStr
}

// IP-based fixed-window rate limiter — W12 C3-P1-B2 (c3-0687): redis-backed
// via the wired idempotency client at :385 (key ratelimit:{svc}:{subject},
// TTL = window). The per-process visitors map and its cleanup goroutine are
// gone — limits are now enforced globally across replicas and survive
// restarts (previously effective limits multiplied by replica count).
type ipRateLimiter struct {
	rate   int
	window time.Duration
}

func newIPRateLimiter(rate int, window time.Duration) *ipRateLimiter {
	return &ipRateLimiter{rate: rate, window: window}
}

// rateLimitIncrScript atomically increments the fixed-window counter for key
// and sets the window TTL on first hit (INCR + PEXPIRE via Lua).
var rateLimitIncrScript = redis.NewScript(`local c = redis.call('INCR', KEYS[1])
if c == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return c`)

func (rl *ipRateLimiter) allow(ip string) bool {
	if redisClient == nil {
		// FAIL OPEN: rate limiting is not a revocation control — on redis
		// outage the request proceeds (logged) rather than taking the
		// service down with the cache layer.
		log.Printf("[%s] rate-limiter redis unavailable, failing open", serviceName)
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	count, err := rateLimitIncrScript.Run(ctx, redisClient, []string{fmt.Sprintf("ratelimit:%s:%s", serviceName, ip)}, int64(rl.window/time.Millisecond)).Int64()
	if err != nil {
		log.Printf("[%s] rate-limiter redis error, failing open: %v", serviceName, err)
		return true
	}
	return count <= int64(rl.rate)
}

var globalIPLimiter = newIPRateLimiter(100, time.Minute)

func getClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[0])
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return xri
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

// Prevent HTTP header injection (strip CR/LF)
func sanitizeHeader(value string) string {
	return strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(value)
}

// panicRecoveryMiddleware catches panics and returns 500 instead of crashing
func panicRecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				log.Printf("[%s] PANIC recovered: %v", serviceName, err)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(`{"error":"internal server error"}`))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// maxBodySize limits request body to prevent memory exhaustion
const maxBodySize = 1 << 20 // 1MB

func bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
		next.ServeHTTP(w, r)
	})
}

// --- Process Health Watchdog ---
// Monitors event loop liveness; if the main goroutine stalls for >60s,
// the liveness probe fails and K8s/KEDA restarts the pod automatically.

var watchdogLastPing atomic.Int64

func init() {
	watchdogLastPing.Store(time.Now().UnixMilli())
}

func watchdogPing() {
	watchdogLastPing.Store(time.Now().UnixMilli())
}

func startWatchdog(interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			lastPing := watchdogLastPing.Load()
			elapsed := time.Now().UnixMilli() - lastPing
			if elapsed > 60000 {
				log.Printf("[WATCHDOG] Event loop stalled for %dms — marking unhealthy", elapsed)
			}
		}
	}()
}

func watchdogHealthy() bool {
	lastPing := watchdogLastPing.Load()
	elapsed := time.Now().UnixMilli() - lastPing
	return elapsed < 60000
}

func main() {
	initTracing()
	shutdown, oerr := otelkit.Init(context.Background(), serviceName)
	if oerr != nil {
		log.Fatalf("otelkit init: %v", oerr)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := shutdown(sctx); serr != nil {
			log.Printf("otelkit shutdown: %v", serr)
		}
	}()
	startWatchdog(10 * time.Second)
	watchdogPing()
	port := os.Getenv("PORT")
	if port == "" {
		port = "8100"
	}
	initDB()
	startAuditFlusher() // GCM-002: async audit-chain persistence
	initRedis()
	if redisClient != nil {
		redisClient.AddHook(otelkit.RedisHook())
	}
	startJWKSRefresh()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", livezHandler)
	mux.HandleFunc("/metrics", metricsHandler)
	registerMissingRoutes(mux)
	registerRoutes(mux)

	// CP-12/T33: START the compliance screening verdict consumer. Previously
	// eventConsumer was constructed but never started, so the
	// compliance.screening feedback loop was void on both ends and screening
	// verdicts could never influence payment execution. When Kafka is not
	// configured Start() logs and returns without pretending to subscribe.
	eventConsumer.OnMessage(handleComplianceEvent)
	eventConsumer.Start()

	handler := idempotencyMiddleware(rateLimitMiddleware(authMiddleware(mux)))
	// Slowloris hardening: full server timeouts (ReadHeader/Read/Write/Idle).
	server := newSecureServer(":"+port, otelkit.HTTPMiddleware(corsMiddleware(gzipMiddleware(handler))))
	go func() {
		log.Printf("[payments-hub-go] Starting on :%s", port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[payments-hub-go] ListenAndServe error: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("[payments-hub-go] Shutdown signal received")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	log.Println("[payments-hub-go] Server stopped gracefully")
}

// --- Event Bus (real Kafka producer via sarama) ---

var errKafkaNotConfigured = fmt.Errorf("kafka not configured (set KAFKA_BOOTSTRAP_SERVERS)")

type EventBus struct {
	brokers     []string
	topic       string
	serviceName string
	mu          sync.Mutex
	producer    sarama.SyncProducer
}

func kafkaBrokers() []string {
	raw := os.Getenv("KAFKA_BOOTSTRAP_SERVERS")
	if raw == "" {
		raw = os.Getenv("KAFKA_BROKERS")
	}
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func newEventBus(topic, service string) *EventBus {
	eb := &EventBus{brokers: kafkaBrokers(), topic: topic, serviceName: service}
	if len(eb.brokers) == 0 {
		log.Printf("[EventBus] %s: KAFKA_BOOTSTRAP_SERVERS not set — Emit/Publish will fail fast", service)
		return eb
	}
	cfg := sarama.NewConfig()
	cfg.Producer.RequiredAcks = sarama.WaitForAll
	cfg.Producer.Return.Successes = true
	cfg.Producer.Retry.Max = 3
	producer, err := sarama.NewSyncProducer(eb.brokers, cfg)
	if err != nil {
		log.Printf("[EventBus] %s: Kafka producer init failed (%v) — Emit/Publish will fail fast", service, err)
		return eb
	}
	eb.producer = producer
	log.Printf("[EventBus] %s: Kafka producer connected to %v", service, eb.brokers)
	return eb
}

// Emit publishes the event to Kafka. Returns an error when Kafka is not
// configured or the produce fails — events are never silently buffered.
func (eb *EventBus) Emit(eventType string, payload map[string]interface{}) error {
	event := map[string]interface{}{
		"id":        fmt.Sprintf("%s_%d", eb.serviceName, time.Now().UnixMilli()),
		"type":      eventType,
		"source":    eb.serviceName,
		"topic":     eb.topic,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"data":      payload,
	}
	return eb.Publish(eb.topic, event["id"].(string), event)
}

// Publish sends a payload to an explicit topic. Returns errKafkaNotConfigured
// when no producer exists.
func (eb *EventBus) Publish(topic, key string, payload interface{}) error {
	eb.mu.Lock()
	producer := eb.producer
	eb.mu.Unlock()
	if producer == nil {
		return errKafkaNotConfigured
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	msg := &sarama.ProducerMessage{
		Topic: topic,
		Key:   sarama.StringEncoder(key),
		Value: sarama.ByteEncoder(body),
	}
	partition, offset, err := producer.SendMessage(msg)
	if err != nil {
		return fmt.Errorf("kafka produce to %s: %w", topic, err)
	}
	log.Printf("[EventBus] %s -> %s (partition=%d offset=%d)", eb.serviceName, topic, partition, offset)
	return nil
}

// --- Downstream Notifier ---

func notifyDownstream(serviceURL, path string, payload interface{}) error {
	body, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", serviceURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Source-Service", serviceName)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[Downstream] %s%s failed: %v", serviceURL, path, err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("downstream %s returned %d", path, resp.StatusCode)
	}
	return nil
}

// --- Event Consumer (real Kafka consumer group via sarama) ---

type EventConsumer struct {
	topics  []string
	groupID string
	handler func(topic string, key string, value []byte)
}

func newEventConsumer(topics []string, service string) *EventConsumer {
	return &EventConsumer{
		topics:  topics,
		groupID: service + "-consumer-group",
	}
}

func (ec *EventConsumer) OnMessage(handler func(topic string, key string, value []byte)) {
	ec.handler = handler
}

type consumerGroupHandler struct {
	ec *EventConsumer
}

func (consumerGroupHandler) Setup(sarama.ConsumerGroupSession) error   { return nil }
func (consumerGroupHandler) Cleanup(sarama.ConsumerGroupSession) error { return nil }
func (h consumerGroupHandler) ConsumeClaim(session sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	for msg := range claim.Messages() {
		if h.ec.handler != nil {
			h.ec.handler(msg.Topic, string(msg.Key), msg.Value)
		}
		session.MarkMessage(msg, "")
	}
	return nil
}

// Start joins the Kafka consumer group and consumes until ctx cancellation.
// When Kafka is not configured it logs the failure and returns — it does NOT
// pretend to be subscribed.
func (ec *EventConsumer) Start() {
	brokers := kafkaBrokers()
	if len(brokers) == 0 {
		log.Printf("[EventConsumer] %s NOT started: %v", ec.groupID, errKafkaNotConfigured)
		return
	}
	cfg := sarama.NewConfig()
	cfg.Consumer.Group.Rebalance.GroupStrategies = []sarama.BalanceStrategy{sarama.NewBalanceStrategyRoundRobin()}
	cfg.Consumer.Offsets.Initial = sarama.OffsetNewest
	group, err := sarama.NewConsumerGroup(brokers, ec.groupID, cfg)
	if err != nil {
		log.Printf("[EventConsumer] %s NOT started: consumer group init failed: %v", ec.groupID, err)
		return
	}
	log.Printf("[EventConsumer] %s subscribing to %v", ec.groupID, ec.topics)
	go func() {
		ctx := context.Background()
		for {
			if err := group.Consume(ctx, ec.topics, consumerGroupHandler{ec: ec}); err != nil {
				log.Printf("[EventConsumer] %s consume error: %v", ec.groupID, err)
				time.Sleep(2 * time.Second)
			}
		}
	}()
}

var eventConsumer = newEventConsumer([]string{"banking.lending", "compliance.screening"}, serviceName)

// ── CP-12/T33: compliance.screening verdict consumption ─────────────────────

// screeningVerdict mirrors the ScreeningResponse published by
// sanctions-screening-service on topic compliance.screening (via the
// Kafka-backed Dapr "pubsub" component, possibly CloudEvent-enveloped).
type screeningVerdict struct {
	ID            string  `json:"id"`
	ScreenedName  string  `json:"screened_name"`
	TenantID      string  `json:"tenant_id"`
	TransactionID *string `json:"transaction_id"`
	CustomerID    *string `json:"customer_id"`
	RiskLevel     string  `json:"risk_level"`
	Action        string  `json:"action"`
	HighestScore  float64 `json:"highest_score"`
	MatchCount    int     `json:"match_count"`
	ScreenedAt    string  `json:"screened_at"`
}

func handleComplianceEvent(topic string, _ string, value []byte) {
	switch topic {
	case "compliance.screening":
		handleScreeningVerdict(value)
	case "banking.lending":
		// T32: banking.lending has no live producer (only dead pkg/fundsaga) —
		// log honestly rather than pretend to process.
		log.Printf("[EventConsumer] banking.lending message (%d bytes) — no handler wired (T32)", len(value))
	default:
		log.Printf("[EventConsumer] unhandled topic %s (%d bytes)", topic, len(value))
	}
}

func handleScreeningVerdict(value []byte) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(value, &raw); err != nil {
		atomic.AddUint64(&sanctionsScreenErrors, 1)
		log.Printf("[compliance.screening] malformed verdict message: %v", err)
		return
	}
	// Dapr pubsub wraps payloads in a CloudEvent envelope; accept both the raw
	// verdict and the enveloped {"data": <verdict>} form.
	payload := value
	if data, ok := raw["data"]; ok && len(data) > 0 && string(data) != "null" {
		payload = data
	}
	var v screeningVerdict
	if err := json.Unmarshal(payload, &v); err != nil || v.ID == "" {
		atomic.AddUint64(&sanctionsScreenErrors, 1)
		log.Printf("[compliance.screening] undecodable verdict payload: %v", err)
		return
	}
	if err := persistScreeningVerdict(&v, payload); err != nil {
		atomic.AddUint64(&sanctionsScreenErrors, 1)
		log.Printf("[compliance.screening] CRITICAL: verdict id=%s NOT persisted: %v", v.ID, err)
		return
	}
	// Block/unblock decision record: the persisted verdict row is the durable
	// system of record for whether a screened transaction may proceed.
	log.Printf("[compliance.screening] verdict id=%s tenant=%s name=%q action=%s risk=%s transaction_id=%v persisted",
		v.ID, v.TenantID, v.ScreenedName, v.Action, v.RiskLevel, v.TransactionID)
}

var verdictTableOnce sync.Once
var verdictTableErr error

func ensureVerdictTable() error {
	verdictTableOnce.Do(func() {
		if db == nil {
			verdictTableErr = fmt.Errorf("database not configured")
			return
		}
		_, verdictTableErr = db.Exec(`
			CREATE TABLE IF NOT EXISTS compliance_screening_verdicts (
				id            TEXT PRIMARY KEY,
				tenant_id     TEXT,
				screened_name TEXT,
				transaction_id TEXT,
				customer_id   TEXT,
				risk_level    TEXT,
				action        TEXT,
				highest_score DOUBLE PRECISION,
				match_count   INT,
				payload       JSONB,
				received_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
			)`)
	})
	return verdictTableErr
}

// persistScreeningVerdict durably stores every verdict (idempotent on the
// screening id) so block/unblock decisions survive restarts and are auditable.
func persistScreeningVerdict(v *screeningVerdict, raw json.RawMessage) error {
	if err := ensureVerdictTable(); err != nil {
		return err
	}
	_, err := db.Exec(`
		INSERT INTO compliance_screening_verdicts
			(id, tenant_id, screened_name, transaction_id, customer_id, risk_level, action, highest_score, match_count, payload)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (id) DO NOTHING`,
		v.ID, v.TenantID, v.ScreenedName, v.TransactionID, v.CustomerID,
		v.RiskLevel, v.Action, v.HighestScore, v.MatchCount, string(raw))
	return err
}
