// sharia-governance-go — Sharia governance layer for Islamic banking.
//
// Port: 8080 (overridden by PORT env var)
//
// Required environment variables:
//   DATABASE_URL — PostgreSQL DSN
//   KEYCLOAK_REALM_URL — JWKS endpoint base URL
//   KAFKA_BROKERS — comma-separated Kafka brokers (optional)
//   KAFKA_TOPIC — Kafka topic for outbox events (default: sharia-governance.events)
//
package main

import (
	"context"
	"crypto"
	crand "crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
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
)

var serviceName = "sharia-governance-go"

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ── Secure RNG ──────────────────────────────────────────────────────────────

func secureUint32() uint32 {
	var b [4]byte
	if _, err := crand.Read(b[:]); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return binary.BigEndian.Uint32(b[:])
}

func secureID(prefix string) string {
	return fmt.Sprintf("%s-%08X", prefix, secureUint32())
}

// ── HTTP client ─────────────────────────────────────────────────────────────

var sharedHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 25,
		IdleConnTimeout:     90 * time.Second,
	},
}

// ── Response helpers ────────────────────────────────────────────────────────

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Service", serviceName)
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func respondError(w http.ResponseWriter, code int, msg string) {
	respondJSON(w, code, map[string]string{"error": msg})
}

// ── Metrics ─────────────────────────────────────────────────────────────────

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
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=%q} %d\n", serviceName, reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=%q} %d\n", serviceName, errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=%q} %.0f\n", serviceName, time.Since(_bootTime).Seconds())
}

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{"healthy": true, "service": serviceName})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	ready := db != nil
	if ready {
		if err := db.Ping(); err != nil {
			ready = false
		}
	}
	code := 200
	if !ready {
		code = 503
	}
	respondJSON(w, code, map[string]interface{}{"ready": ready, "service": serviceName})
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{"alive": true, "service": serviceName})
}

// ── Database ────────────────────────────────────────────────────────────────

var db *sql.DB

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Printf("[%s] DATABASE_URL not set — no DB connection", serviceName)
		return
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[%s] DB open failed: %v", serviceName, err)
		db = nil
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Printf("[%s] DB ping failed: %v", serviceName, err)
		db = nil
		return
	}
	log.Printf("[%s] PostgreSQL connected", serviceName)
	ensureSchema()
}

func requireDB(w http.ResponseWriter) bool {
	if db == nil {
		respondError(w, http.StatusServiceUnavailable, "persistence_unavailable")
		return false
	}
	return true
}

// tenantOf returns the tenant identity from the verified-JWT header.
func tenantOf(r *http.Request) string { return r.Header.Get("X-Tenant-ID") }

// ── JWKS / JWT middleware ───────────────────────────────────────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}
var jwksRefreshOnce sync.Once

func ensureJWKSRefresh(realmURL string) {
	jwksRefreshOnce.Do(func() {
		go fetchJWKS(realmURL)
		go func() {
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				fetchJWKS(realmURL)
			}
		}()
	})
}

func fetchJWKS(realmURL string) {
	if realmURL == "" {
		return
	}
	resp, err := http.Get(realmURL + "/protocol/openid-connect/certs")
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

func expectedIssuer() string {
	if iss := os.Getenv("KEYCLOAK_ISSUER"); iss != "" {
		return iss
	}
	return os.Getenv("KEYCLOAK_REALM_URL")
}

func audienceMatches(aud interface{}, expected string) bool {
	switch v := aud.(type) {
	case string:
		return v == expected
	case []interface{}:
		for _, a := range v {
			if s, ok := a.(string); ok && s == expected {
				return true
			}
		}
	}
	return false
}

func tenantFromClaims(claims map[string]interface{}) string {
	for _, k := range []string{"tenant_id", "tenantId", "tenant"} {
		if s, ok := claims[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func jwtMiddleware(realmURL string, next http.Handler) http.Handler {
	ensureJWKSRefresh(realmURL)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" || p == "/readyz" || p == "/livez" || p == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			respondError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		token := auth[7:]
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			respondError(w, http.StatusUnauthorized, "invalid token format")
			return
		}
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			respondError(w, http.StatusUnauthorized, "invalid token header")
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
			fetchJWKS(realmURL)
			jwtCache.mu.RLock()
			pub, ok = jwtCache.keys[header.Kid]
			jwtCache.mu.RUnlock()
			if !ok {
				respondError(w, http.StatusUnauthorized, "unknown signing key")
				return
			}
		}
		signingInput := parts[0] + "." + parts[1]
		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			respondError(w, http.StatusUnauthorized, "invalid signature encoding")
			return
		}
		hash := sha256.Sum256([]byte(signingInput))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sigBytes); err != nil {
			respondError(w, http.StatusUnauthorized, "invalid signature")
			return
		}
		claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]interface{}
		json.Unmarshal(claimsBytes, &claims)
		exp, ok := claims["exp"].(float64)
		if !ok {
			respondError(w, http.StatusUnauthorized, "token missing exp claim")
			return
		}
		if time.Now().Unix() >= int64(exp) {
			respondError(w, http.StatusUnauthorized, "token expired")
			return
		}
		if iss := expectedIssuer(); iss != "" {
			if claims["iss"] != iss {
				respondError(w, http.StatusUnauthorized, "invalid issuer")
				return
			}
		}
		if aud := os.Getenv("EXPECTED_AUDIENCE"); aud != "" {
			if !audienceMatches(claims["aud"], aud) {
				respondError(w, http.StatusUnauthorized, "invalid audience")
				return
			}
		}
		tenant := tenantFromClaims(claims)
		if tenant == "" {
			respondError(w, http.StatusForbidden, "forbidden: token has no tenant claim")
			return
		}
		r.Header.Set("X-Tenant-ID", tenant)
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func enforceTenantClaim(w http.ResponseWriter, r *http.Request, requestedTenant string) bool {
	if requestedTenant == "" {
		respondError(w, http.StatusForbidden, "forbidden: tenant required")
		return false
	}
	claims, _ := r.Context().Value("jwt_claims").(map[string]interface{})
	if claims == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized: no verified token claims")
		return false
	}
	claimTenant := tenantFromClaims(claims)
	if claimTenant == "" {
		respondError(w, http.StatusForbidden, "forbidden: token has no tenant claim")
		return false
	}
	if claimTenant != requestedTenant {
		respondError(w, http.StatusForbidden, "tenant mismatch: token tenant does not match requested tenant")
		return false
	}
	return true
}

// ── Idempotency keys ─────────────────────────────────────────────────────────

func checkIdempotencyKey(ctx context.Context, key, scope string) (bool, string, error) {
	if db == nil || key == "" {
		return false, "", nil
	}
	var existing string
	err := db.QueryRowContext(ctx, `SELECT response_body FROM idempotency_keys WHERE key = $1 AND scope = $2`, key, scope).Scan(&existing)
	if err == sql.ErrNoRows {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return true, existing, nil
}

func saveIdempotencyKey(ctx context.Context, tx *sql.Tx, key, scope string, body []byte) error {
	if key == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO idempotency_keys (key, scope, response_body, created_at) VALUES ($1, $2, $3, NOW()) ON CONFLICT (key, scope) DO NOTHING`, key, scope, body)
	return err
}

func idempotencyKeyFrom(r *http.Request) string {
	if k := r.Header.Get("Idempotency-Key"); k != "" {
		return k
	}
	return r.Header.Get("x-idempotency-key")
}

// ── Audit log ───────────────────────────────────────────────────────────────

func insertAuditLogTx(ctx context.Context, tx *sql.Tx, tenantID, tableName, recordID, action, actor, details string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO sharia_audit_log (id, tenant_id, table_name, record_id, action, actor, details, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())`, secureID("AUD"), tenantID, tableName, recordID, action, actor, details)
	return err
}

func insertAuditLog(ctx context.Context, tenantID, tableName, recordID, action, actor, details string) error {
	if db == nil {
		return nil
	}
	_, err := db.ExecContext(ctx, `INSERT INTO sharia_audit_log (id, tenant_id, table_name, record_id, action, actor, details, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())`, secureID("AUD"), tenantID, tableName, recordID, action, actor, details)
	return err
}

// ── Kafka / Outbox ──────────────────────────────────────────────────────────

var kafkaProducer sarama.SyncProducer
var kafkaProducerMu sync.Mutex

func getKafkaProducer(brokers string) (sarama.SyncProducer, error) {
	kafkaProducerMu.Lock()
	defer kafkaProducerMu.Unlock()
	if kafkaProducer != nil {
		return kafkaProducer, nil
	}
	if brokers == "" {
		return nil, fmt.Errorf("no kafka brokers configured")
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

func writeOutboxTx(ctx context.Context, tx *sql.Tx, eventType, aggregateID string, payload []byte) error {
	if db == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, eventType, aggregateID, payload)
	return err
}

func relayOutbox(brokers, topic string) {
	if db == nil {
		return
	}
	producer, err := getKafkaProducer(brokers)
	if err != nil {
		log.Printf("[outbox-relay] kafka unavailable: %v", err)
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
			log.Printf("[outbox-relay] publish failed for event %s: %v", id, err)
			continue
		}
		ids = append(ids, id)
	}
	for _, id := range ids {
		if _, err := db.Exec(`UPDATE outbox SET published = TRUE WHERE id = $1`, id); err != nil {
			log.Printf("[outbox-relay] failed to mark event %s published: %v", id, err)
		}
	}
	if len(ids) > 0 {
		log.Printf("[outbox-relay] published %d events to kafka topic=%s", len(ids), topic)
	}
}

func startOutboxRelay(brokers, topic string) {
	if brokers == "" {
		log.Printf("[outbox-relay] KAFKA_BROKERS not set — outbox relay disabled")
		return
	}
	if topic == "" {
		topic = "sharia-governance.events"
	}
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			relayOutbox(brokers, topic)
		}
	}()
}

// ── Schema ──────────────────────────────────────────────────────────────────

func ensureSchema() {
	if db == nil {
		return
	}

	// Idempotency keys
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS idempotency_keys (
		key TEXT NOT NULL,
		scope TEXT NOT NULL DEFAULT '',
		response_body JSONB,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (key, scope)
	)`)

	// Audit log
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS sharia_audit_log (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		table_name TEXT NOT NULL,
		record_id TEXT NOT NULL,
		action TEXT NOT NULL,
		actor TEXT NOT NULL DEFAULT '',
		details TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_sharia_audit_tenant ON sharia_audit_log(tenant_id, created_at DESC)`)

	// Outbox
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS outbox (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		event_type VARCHAR(64) NOT NULL,
		aggregate_id VARCHAR(128) NOT NULL,
		payload JSONB NOT NULL,
		published BOOLEAN DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published`)

	// ── 1. Sharia Supervisory Board ─────────────────────────────────────────
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS scholars (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		name TEXT NOT NULL,
		email TEXT NOT NULL,
		qualification TEXT NOT NULL DEFAULT '',
		institution TEXT NOT NULL DEFAULT '',
		is_active BOOLEAN NOT NULL DEFAULT TRUE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_scholars_tenant ON scholars(tenant_id, is_active)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS fatwas (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		title TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'submitted' CHECK (status IN ('submitted','under_review','ruled','certified','revoked')),
		version INT NOT NULL DEFAULT 1,
		certificate_number TEXT NOT NULL DEFAULT '',
		effective_from TIMESTAMPTZ,
		effective_to TIMESTAMPTZ,
		submitted_by TEXT NOT NULL DEFAULT '',
		ruling_text TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_fatwas_tenant ON fatwas(tenant_id, status)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_fatwas_cert ON fatwas(tenant_id, certificate_number)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS fatwa_scholars (
		fatwa_id TEXT NOT NULL REFERENCES fatwas(id) ON DELETE CASCADE,
		scholar_id TEXT NOT NULL REFERENCES scholars(id) ON DELETE CASCADE,
		role TEXT NOT NULL DEFAULT 'reviewer',
		PRIMARY KEY (fatwa_id, scholar_id)
	)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS fatwa_versions (
		id TEXT PRIMARY KEY,
		fatwa_id TEXT NOT NULL REFERENCES fatwas(id) ON DELETE CASCADE,
		version INT NOT NULL,
		status TEXT NOT NULL,
		ruling_text TEXT NOT NULL DEFAULT '',
		changed_by TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)

	// ── 2. Sharia Audit ─────────────────────────────────────────────────────
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS audit_plans (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		title TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		plan_year INT NOT NULL,
		status TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','approved','in_progress','completed','cancelled')),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_audit_plans_tenant ON audit_plans(tenant_id, plan_year, status)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS audit_findings (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		audit_plan_id TEXT NOT NULL REFERENCES audit_plans(id) ON DELETE CASCADE,
		title TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		severity TEXT NOT NULL DEFAULT 'medium' CHECK (severity IN ('low','medium','high','critical')),
		category TEXT NOT NULL DEFAULT 'general',
		status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open','in_review','resolved','closed')),
		rectification_deadline TIMESTAMPTZ,
		rectified_at TIMESTAMPTZ,
		rectification_evidence TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_audit_findings_tenant ON audit_findings(tenant_id, status, severity)`)

	// ── 3. Non-compliance income ────────────────────────────────────────────
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS noncompliance_rules (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		name TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		rule_type TEXT NOT NULL DEFAULT 'auto',
		auto_segregate BOOLEAN NOT NULL DEFAULT FALSE,
		threshold_amount_kobo BIGINT NOT NULL DEFAULT 0,
		is_active BOOLEAN NOT NULL DEFAULT TRUE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_nc_rules_tenant ON noncompliance_rules(tenant_id, is_active)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS segregation_events (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		rule_id TEXT NOT NULL REFERENCES noncompliance_rules(id),
		transaction_ref TEXT NOT NULL DEFAULT '',
		amount_kobo BIGINT NOT NULL DEFAULT 0,
		currency TEXT NOT NULL DEFAULT 'NGN',
		status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','segregated','distributed')),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_seg_events_tenant ON segregation_events(tenant_id, status)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS charity_beneficiaries (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		name TEXT NOT NULL,
		account_iban TEXT NOT NULL DEFAULT '',
		bank_code TEXT NOT NULL DEFAULT '',
		is_active BOOLEAN NOT NULL DEFAULT TRUE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_charity_ben_tenant ON charity_beneficiaries(tenant_id, is_active)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS charity_distributions (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		segregation_event_id TEXT NOT NULL REFERENCES segregation_events(id),
		beneficiary_id TEXT NOT NULL REFERENCES charity_beneficiaries(id),
		amount_kobo BIGINT NOT NULL DEFAULT 0,
		currency TEXT NOT NULL DEFAULT 'NGN',
		transaction_ref TEXT NOT NULL DEFAULT '',
		 distributed BOOLEAN NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_charity_dist_unique ON charity_distributions(tenant_id, segregation_event_id, beneficiary_id)`)

	// ── 4. Dividend purification ────────────────────────────────────────────
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS dividend_purification_runs (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		fund_id TEXT NOT NULL DEFAULT '',
		period_start DATE NOT NULL,
		period_end DATE NOT NULL,
		total_income_kobo BIGINT NOT NULL DEFAULT 0,
		noncompliant_income_kobo BIGINT NOT NULL DEFAULT 0,
		purification_ratio NUMERIC(10,8) NOT NULL DEFAULT 0,
		units_outstanding BIGINT NOT NULL DEFAULT 0,
		per_unit_purification_kobo BIGINT NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'computed' CHECK (status IN ('computed','applied','reversed')),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_div_purif_tenant ON dividend_purification_runs(tenant_id, fund_id, period_end)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS dividend_purification_deductions (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		run_id TEXT NOT NULL REFERENCES dividend_purification_runs(id),
		investor_account_id TEXT NOT NULL DEFAULT '',
		units_held BIGINT NOT NULL DEFAULT 0,
		deduction_kobo BIGINT NOT NULL DEFAULT 0,
		currency TEXT NOT NULL DEFAULT 'NGN',
		transaction_ref TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','deducted','failed')),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_div_ded_unique ON dividend_purification_deductions(tenant_id, run_id, investor_account_id)`)

	// ── 5. Zakat engine ─────────────────────────────────────────────────────
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS zakat_nisab_config (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		gold_price_per_gram_kobo BIGINT NOT NULL DEFAULT 0,
		silver_price_per_gram_kobo BIGINT NOT NULL DEFAULT 0,
		gold_nisab_grams NUMERIC(10,4) NOT NULL DEFAULT 85.0,
		silver_nisab_grams NUMERIC(10,4) NOT NULL DEFAULT 595.0,
		effective_from TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_zakat_nisab_tenant ON zakat_nisab_config(tenant_id, effective_from DESC)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS zakat_assessments (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		account_id TEXT NOT NULL DEFAULT '',
		assessment_date DATE NOT NULL,
		eligible_assets_kobo BIGINT NOT NULL DEFAULT 0,
		liabilities_kobo BIGINT NOT NULL DEFAULT 0,
		net_assets_kobo BIGINT NOT NULL DEFAULT 0,
		nisab_threshold_kobo BIGINT NOT NULL DEFAULT 0,
		below_nisab BOOLEAN NOT NULL DEFAULT FALSE,
		zakat_payable_kobo BIGINT NOT NULL DEFAULT 0,
		hawl_start DATE NOT NULL,
		hawl_end DATE NOT NULL,
		status TEXT NOT NULL DEFAULT 'computed' CHECK (status IN ('computed','paid','waived')),
		payment_ref TEXT NOT NULL DEFAULT '',
		certificate_number TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_zakat_assess_tenant ON zakat_assessments(tenant_id, account_id, assessment_date)`)
	_, _ = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_zakat_assess_unique ON zakat_assessments(tenant_id, account_id, hawl_end)`)

	// ── 6. IFSB prudential (computed on demand; minimal persistence) ────────
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS ifsb_computation_log (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		computation_type TEXT NOT NULL,
		input_params JSONB NOT NULL DEFAULT '{}',
		result_value NUMERIC(20,8) NOT NULL DEFAULT 0,
		computed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)

	// ── 7. AAOIFI GL postings ───────────────────────────────────────────────
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS aaoifi_postings (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		posting_type TEXT NOT NULL,
		reference TEXT NOT NULL DEFAULT '',
		currency TEXT NOT NULL DEFAULT 'NGN',
		total_debit_kobo BIGINT NOT NULL DEFAULT 0,
		total_credit_kobo BIGINT NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','posted','reversed')),
		posted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_aaoifi_post_tenant ON aaoifi_postings(tenant_id, posting_type, reference)`)

	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS aaoifi_posting_legs (
		id TEXT PRIMARY KEY,
		posting_id TEXT NOT NULL REFERENCES aaoifi_postings(id) ON DELETE CASCADE,
		leg_no INT NOT NULL,
		account_code TEXT NOT NULL,
		debit_kobo BIGINT NOT NULL DEFAULT 0,
		credit_kobo BIGINT NOT NULL DEFAULT 0,
		description TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_aaoifi_legs_posting ON aaoifi_posting_legs(posting_id)`)

	log.Printf("[%s] Schema ensured", serviceName)
}

// ── Domain Types ────────────────────────────────────────────────────────────

// Scholar
type Scholar struct {
	ID            string `json:"id"`
	TenantID      string `json:"tenant_id"`
	Name          string `json:"name"`
	Email         string `json:"email"`
	Qualification string `json:"qualification"`
	Institution   string `json:"institution"`
	IsActive      bool   `json:"is_active"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
}

// Fatwa
type Fatwa struct {
	ID                string     `json:"id"`
	TenantID          string     `json:"tenant_id"`
	Title             string     `json:"title"`
	Description       string     `json:"description"`
	Status            string     `json:"status"`
	Version           int        `json:"version"`
	CertificateNumber string     `json:"certificate_number"`
	EffectiveFrom     *time.Time `json:"effective_from,omitempty"`
	EffectiveTo       *time.Time `json:"effective_to,omitempty"`
	SubmittedBy       string     `json:"submitted_by"`
	RulingText        string     `json:"ruling_text"`
	ScholarIDs        []string   `json:"scholar_ids,omitempty"`
	CreatedAt         string     `json:"created_at"`
	UpdatedAt         string     `json:"updated_at"`
}

// AuditPlan
type AuditPlan struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	PlanYear    int    `json:"plan_year"`
	Status      string `json:"status"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// AuditFinding
type AuditFinding struct {
	ID                    string     `json:"id"`
	TenantID              string     `json:"tenant_id"`
	AuditPlanID           string     `json:"audit_plan_id"`
	Title                 string     `json:"title"`
	Description           string     `json:"description"`
	Severity              string     `json:"severity"`
	Category              string     `json:"category"`
	Status                string     `json:"status"`
	RectificationDeadline *time.Time `json:"rectification_deadline,omitempty"`
	RectifiedAt           *time.Time `json:"rectified_at,omitempty"`
	RectificationEvidence string     `json:"rectification_evidence"`
	CreatedAt             string     `json:"created_at"`
	UpdatedAt             string     `json:"updated_at"`
}

// NonComplianceRule
type NonComplianceRule struct {
	ID                string `json:"id"`
	TenantID          string `json:"tenant_id"`
	Name              string `json:"name"`
	Description       string `json:"description"`
	RuleType          string `json:"rule_type"`
	AutoSegregate     bool   `json:"auto_segregate"`
	ThresholdAmount   int64  `json:"threshold_amount_kobo"`
	IsActive          bool   `json:"is_active"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

// SegregationEvent
type SegregationEvent struct {
	ID              string `json:"id"`
	TenantID        string `json:"tenant_id"`
	RuleID          string `json:"rule_id"`
	TransactionRef  string `json:"transaction_ref"`
	AmountKobo      int64  `json:"amount_kobo"`
	Currency        string `json:"currency"`
	Status          string `json:"status"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

// CharityBeneficiary
type CharityBeneficiary struct {
	ID         string `json:"id"`
	TenantID   string `json:"tenant_id"`
	Name       string `json:"name"`
	AccountIBAN string `json:"account_iban"`
	BankCode   string `json:"bank_code"`
	IsActive   bool   `json:"is_active"`
	CreatedAt  string `json:"created_at"`
}

// CharityDistribution
type CharityDistribution struct {
	ID                 string `json:"id"`
	TenantID           string `json:"tenant_id"`
	SegregationEventID string `json:"segregation_event_id"`
	BeneficiaryID      string `json:"beneficiary_id"`
	AmountKobo         int64  `json:"amount_kobo"`
	Currency           string `json:"currency"`
	TransactionRef     string `json:"transaction_ref"`
	Distributed        bool   `json:"distributed"`
	CreatedAt          string `json:"created_at"`
}

// DividendPurificationRun
type DividendPurificationRun struct {
	ID                     string  `json:"id"`
	TenantID               string  `json:"tenant_id"`
	FundID                 string  `json:"fund_id"`
	PeriodStart            string  `json:"period_start"`
	PeriodEnd              string  `json:"period_end"`
	TotalIncomeKobo        int64   `json:"total_income_kobo"`
	NoncompliantIncomeKobo int64   `json:"noncompliant_income_kobo"`
	PurificationRatio      float64 `json:"purification_ratio"`
	UnitsOutstanding       int64   `json:"units_outstanding"`
	PerUnitPurificationKobo int64  `json:"per_unit_purification_kobo"`
	Status                 string  `json:"status"`
	CreatedAt              string  `json:"created_at"`
	UpdatedAt              string  `json:"updated_at"`
}

// ZakatNisabConfig
type ZakatNisabConfig struct {
	ID                   string    `json:"id"`
	TenantID             string    `json:"tenant_id"`
	GoldPricePerGramKobo int64     `json:"gold_price_per_gram_kobo"`
	SilverPricePerGramKobo int64   `json:"silver_price_per_gram_kobo"`
	GoldNisabGrams       float64   `json:"gold_nisab_grams"`
	SilverNisabGrams     float64   `json:"silver_nisab_grams"`
	EffectiveFrom        time.Time `json:"effective_from"`
	CreatedAt            time.Time `json:"created_at"`
}

// ZakatAssessment
type ZakatAssessment struct {
	ID               string     `json:"id"`
	TenantID         string     `json:"tenant_id"`
	AccountID        string     `json:"account_id"`
	AssessmentDate   string     `json:"assessment_date"`
	EligibleAssetsKobo int64    `json:"eligible_assets_kobo"`
	LiabilitiesKobo  int64      `json:"liabilities_kobo"`
	NetAssetsKobo    int64      `json:"net_assets_kobo"`
	NisabThresholdKobo int64    `json:"nisab_threshold_kobo"`
	BelowNisab       bool       `json:"below_nisab"`
	ZakatPayableKobo int64      `json:"zakat_payable_kobo"`
	HawlStart        string     `json:"hawl_start"`
	HawlEnd          string     `json:"hawl_end"`
	Status           string     `json:"status"`
	PaymentRef       string     `json:"payment_ref"`
	CertificateNumber string    `json:"certificate_number"`
	CreatedAt        string     `json:"created_at"`
	UpdatedAt        string     `json:"updated_at"`
}

// AAOIFIPosting
type AAOIFIPosting struct {
	ID            string         `json:"id"`
	TenantID      string         `json:"tenant_id"`
	PostingType   string         `json:"posting_type"`
	Reference     string         `json:"reference"`
	Currency      string         `json:"currency"`
	TotalDebitKobo  int64        `json:"total_debit_kobo"`
	TotalCreditKobo int64        `json:"total_credit_kobo"`
	Status        string         `json:"status"`
	PostedAt      string         `json:"posted_at"`
	Legs          []PostingLeg   `json:"legs,omitempty"`
	CreatedAt     string         `json:"created_at"`
}

// PostingLeg
type PostingLeg struct {
	ID          string `json:"id"`
	LegNo       int    `json:"leg_no"`
	AccountCode string `json:"account_code"`
	DebitKobo   int64  `json:"debit_kobo"`
	CreditKobo  int64  `json:"credit_kobo"`
	Description string `json:"description"`
}

// IFSBComputationResult
type IFSBComputationResult struct {
	ComputationType string      `json:"computation_type"`
	Result          float64     `json:"result"`
	Inputs          interface{} `json:"inputs"`
	ComputedAt      string      `json:"computed_at"`
}

// ── Pagination helper ───────────────────────────────────────────────────────

func parsePageParams(r *http.Request, defLimit, maxLimit int) (limit, offset int) {
	limit = defLimit
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 {
		limit = l
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	if o, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && o >= 0 {
		offset = o
	}
	return
}

func actorFrom(r *http.Request) string {
	claims, _ := r.Context().Value("jwt_claims").(map[string]interface{})
	if claims == nil {
		return ""
	}
	for _, k := range []string{"sub", "user_id", "username"} {
		if s, ok := claims[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// ═════════════════════════════════════════════════════════════════════════════
// 1. SHARIA SUPERVISORY BOARD
// ═════════════════════════════════════════════════════════════════════════════

// ── Scholars ──

func listScholars(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	rows, err := db.QueryContext(r.Context(), `SELECT id, name, email, qualification, institution, is_active, created_at, updated_at FROM scholars WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []Scholar
	for rows.Next() {
		var s Scholar
		var ca, ua time.Time
		if err := rows.Scan(&s.ID, &s.Name, &s.Email, &s.Qualification, &s.Institution, &s.IsActive, &ca, &ua); err != nil {
			continue
		}
		s.TenantID = tenantID
		s.CreatedAt = ca.Format(time.RFC3339)
		s.UpdatedAt = ua.Format(time.RFC3339)
		items = append(items, s)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

func createScholar(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var s Scholar
	if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if s.Name == "" || s.Email == "" {
		respondError(w, http.StatusBadRequest, "name and email required")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "scholar:create"
	if dup, body, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(body))
		return
	}
	s.ID = secureID("SCH")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO scholars (id, tenant_id, name, email, qualification, institution, is_active, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$8)`,
		s.ID, tenantID, s.Name, s.Email, s.Qualification, s.Institution, s.IsActive, now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "scholars", s.ID, "created", actorFrom(r), fmt.Sprintf("scholar %s created", s.Name))
	payload, _ := json.Marshal(map[string]string{"scholar_id": s.ID})
	_ = writeOutboxTx(r.Context(), tx, "scholars.created", s.ID, payload)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	s.TenantID = tenantID
	s.CreatedAt = now.Format(time.RFC3339)
	s.UpdatedAt = now.Format(time.RFC3339)
	respBody, _ := json.Marshal(s)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, s)
}

func getScholar(w http.ResponseWriter, r *http.Request, id string) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var s Scholar
	var ca, ua time.Time
	err := db.QueryRowContext(r.Context(), `SELECT id, name, email, qualification, institution, is_active, created_at, updated_at FROM scholars WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&s.ID, &s.Name, &s.Email, &s.Qualification, &s.Institution, &s.IsActive, &ca, &ua)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	s.TenantID = tenantID
	s.CreatedAt = ca.Format(time.RFC3339)
	s.UpdatedAt = ua.Format(time.RFC3339)
	respondJSON(w, 200, s)
}

func updateScholar(w http.ResponseWriter, r *http.Request, id string) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	sets := []string{}
	args := []interface{}{}
	argNo := 1
	if v, ok := body["name"].(string); ok {
		sets = append(sets, fmt.Sprintf("name = $%d", argNo))
		args = append(args, v)
		argNo++
	}
	if v, ok := body["email"].(string); ok {
		sets = append(sets, fmt.Sprintf("email = $%d", argNo))
		args = append(args, v)
		argNo++
	}
	if v, ok := body["qualification"].(string); ok {
		sets = append(sets, fmt.Sprintf("qualification = $%d", argNo))
		args = append(args, v)
		argNo++
	}
	if v, ok := body["institution"].(string); ok {
		sets = append(sets, fmt.Sprintf("institution = $%d", argNo))
		args = append(args, v)
		argNo++
	}
	if v, ok := body["is_active"].(bool); ok {
		sets = append(sets, fmt.Sprintf("is_active = $%d", argNo))
		args = append(args, v)
		argNo++
	}
	if len(sets) == 0 {
		respondError(w, http.StatusBadRequest, "no fields to update")
		return
	}
	sets = append(sets, fmt.Sprintf("updated_at = $%d", argNo))
	args = append(args, time.Now())
	argNo++
	args = append(args, id, tenantID)
	query := fmt.Sprintf("UPDATE scholars SET %s WHERE id = $%d AND tenant_id = $%d", strings.Join(sets, ", "), argNo-1, argNo)
	res, err := db.ExecContext(r.Context(), query, args...)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "update_failed")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	_ = insertAuditLog(r.Context(), tenantID, "scholars", id, "updated", actorFrom(r), "")
	respondJSON(w, 200, map[string]string{"id": id, "status": "updated"})
}

// ── Fatwas ──

func listFatwas(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	status := r.URL.Query().Get("status")
	var rows *sql.Rows
	var err error
	if status != "" {
		rows, err = db.QueryContext(r.Context(), `SELECT id, title, description, status, version, certificate_number, effective_from, effective_to, submitted_by, ruling_text, created_at, updated_at FROM fatwas WHERE tenant_id = $1 AND status = $2 ORDER BY created_at DESC LIMIT $3 OFFSET $4`, tenantID, status, limit, offset)
	} else {
		rows, err = db.QueryContext(r.Context(), `SELECT id, title, description, status, version, certificate_number, effective_from, effective_to, submitted_by, ruling_text, created_at, updated_at FROM fatwas WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []Fatwa
	for rows.Next() {
		var f Fatwa
		var ef, et sql.NullTime
		var ca, ua time.Time
		if err := rows.Scan(&f.ID, &f.Title, &f.Description, &f.Status, &f.Version, &f.CertificateNumber, &ef, &et, &f.SubmittedBy, &f.RulingText, &ca, &ua); err != nil {
			continue
		}
		f.TenantID = tenantID
		if ef.Valid {
			f.EffectiveFrom = &ef.Time
		}
		if et.Valid {
			f.EffectiveTo = &et.Time
		}
		f.CreatedAt = ca.Format(time.RFC3339)
		f.UpdatedAt = ua.Format(time.RFC3339)
		items = append(items, f)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

func createFatwa(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var f Fatwa
	if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if f.Title == "" {
		respondError(w, http.StatusBadRequest, "title required")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "fatwa:create"
	if dup, body, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(body))
		return
	}
	f.ID = secureID("FTW")
	now := time.Now()
	f.Status = "submitted"
	f.Version = 1
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO fatwas (id, tenant_id, title, description, status, version, certificate_number, submitted_by, ruling_text, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$10)`,
		f.ID, tenantID, f.Title, f.Description, f.Status, f.Version, "", f.SubmittedBy, "", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	for _, sid := range f.ScholarIDs {
		_, _ = tx.ExecContext(r.Context(), `INSERT INTO fatwa_scholars (fatwa_id, scholar_id, role) VALUES ($1,$2,'reviewer') ON CONFLICT DO NOTHING`, f.ID, sid)
	}
	_, _ = tx.ExecContext(r.Context(), `INSERT INTO fatwa_versions (id, fatwa_id, version, status, ruling_text, changed_by, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		secureID("FTV"), f.ID, f.Version, f.Status, "", actorFrom(r), now)
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "fatwas", f.ID, "created", actorFrom(r), f.Title)
	payload, _ := json.Marshal(map[string]string{"fatwa_id": f.ID, "title": f.Title})
	_ = writeOutboxTx(r.Context(), tx, "fatwas.created", f.ID, payload)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	f.TenantID = tenantID
	f.CreatedAt = now.Format(time.RFC3339)
	f.UpdatedAt = now.Format(time.RFC3339)
	respBody, _ := json.Marshal(f)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, f)
}

func getFatwa(w http.ResponseWriter, r *http.Request, id string) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var f Fatwa
	var ef, et sql.NullTime
	var ca, ua time.Time
	err := db.QueryRowContext(r.Context(), `SELECT id, title, description, status, version, certificate_number, effective_from, effective_to, submitted_by, ruling_text, created_at, updated_at FROM fatwas WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&f.ID, &f.Title, &f.Description, &f.Status, &f.Version, &f.CertificateNumber, &ef, &et, &f.SubmittedBy, &f.RulingText, &ca, &ua)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	f.TenantID = tenantID
	if ef.Valid {
		f.EffectiveFrom = &ef.Time
	}
	if et.Valid {
		f.EffectiveTo = &et.Time
	}
	f.CreatedAt = ca.Format(time.RFC3339)
	f.UpdatedAt = ua.Format(time.RFC3339)
	// Load scholar IDs
	rows, _ := db.QueryContext(r.Context(), `SELECT scholar_id FROM fatwa_scholars WHERE fatwa_id = $1`, id)
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
			var sid string
			if rows.Scan(&sid) == nil {
				f.ScholarIDs = append(f.ScholarIDs, sid)
			}
		}
	}
	respondJSON(w, 200, f)
}

func updateFatwaStatus(w http.ResponseWriter, r *http.Request, id string) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		Status            string     `json:"status"`
		RulingText        string     `json:"ruling_text"`
		CertificateNumber string     `json:"certificate_number"`
		EffectiveFrom     *time.Time `json:"effective_from"`
		EffectiveTo       *time.Time `json:"effective_to"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	validStatuses := map[string]bool{"submitted": true, "under_review": true, "ruled": true, "certified": true, "revoked": true}
	if !validStatuses[body.Status] {
		respondError(w, http.StatusBadRequest, "invalid status")
		return
	}
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	var currentVersion int
	var currentStatus string
	err = tx.QueryRowContext(r.Context(), `SELECT version, status FROM fatwas WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&currentVersion, &currentStatus)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	newVersion := currentVersion
	if body.Status != currentStatus {
		newVersion = currentVersion + 1
	}
	_, err = tx.ExecContext(r.Context(), `UPDATE fatwas SET status = $1, version = $2, ruling_text = $3, certificate_number = $4, effective_from = $5, effective_to = $6, updated_at = NOW() WHERE id = $7 AND tenant_id = $8`,
		body.Status, newVersion, body.RulingText, body.CertificateNumber, body.EffectiveFrom, body.EffectiveTo, id, tenantID)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "update_failed")
		return
	}
	_, _ = tx.ExecContext(r.Context(), `INSERT INTO fatwa_versions (id, fatwa_id, version, status, ruling_text, changed_by, created_at) VALUES ($1,$2,$3,$4,$5,$6,NOW())`,
		secureID("FTV"), id, newVersion, body.Status, body.RulingText, actorFrom(r))
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "fatwas", id, "status_changed", actorFrom(r), fmt.Sprintf("%s -> %s", currentStatus, body.Status))
	payload, _ := json.Marshal(map[string]string{"fatwa_id": id, "new_status": body.Status})
	_ = writeOutboxTx(r.Context(), tx, "fatwas.status_changed", id, payload)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	respondJSON(w, 200, map[string]interface{}{"id": id, "status": body.Status, "version": newVersion})
}

// ═════════════════════════════════════════════════════════════════════════════
// 2. SHARIA AUDIT
// ═════════════════════════════════════════════════════════════════════════════

func listAuditPlans(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	rows, err := db.QueryContext(r.Context(), `SELECT id, title, description, plan_year, status, created_at, updated_at FROM audit_plans WHERE tenant_id = $1 ORDER BY plan_year DESC, created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []AuditPlan
	for rows.Next() {
		var a AuditPlan
		var ca, ua time.Time
		if err := rows.Scan(&a.ID, &a.Title, &a.Description, &a.PlanYear, &a.Status, &ca, &ua); err != nil {
			continue
		}
		a.TenantID = tenantID
		a.CreatedAt = ca.Format(time.RFC3339)
		a.UpdatedAt = ua.Format(time.RFC3339)
		items = append(items, a)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

func createAuditPlan(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var a AuditPlan
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if a.Title == "" || a.PlanYear == 0 {
		respondError(w, http.StatusBadRequest, "title and plan_year required")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "audit_plan:create"
	if dup, body, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(body))
		return
	}
	a.ID = secureID("APN")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO audit_plans (id, tenant_id, title, description, plan_year, status, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$7)`,
		a.ID, tenantID, a.Title, a.Description, a.PlanYear, "draft", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "audit_plans", a.ID, "created", actorFrom(r), a.Title)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	a.TenantID = tenantID
	a.Status = "draft"
	a.CreatedAt = now.Format(time.RFC3339)
	a.UpdatedAt = now.Format(time.RFC3339)
	respBody, _ := json.Marshal(a)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, a)
}

func updateAuditPlanStatus(w http.ResponseWriter, r *http.Request, id string) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	valid := map[string]bool{"draft": true, "approved": true, "in_progress": true, "completed": true, "cancelled": true}
	if !valid[body.Status] {
		respondError(w, http.StatusBadRequest, "invalid status")
		return
	}
	res, err := db.ExecContext(r.Context(), `UPDATE audit_plans SET status = $1, updated_at = NOW() WHERE id = $2 AND tenant_id = $3`, body.Status, id, tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "update_failed")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	_ = insertAuditLog(r.Context(), tenantID, "audit_plans", id, "status_changed", actorFrom(r), body.Status)
	respondJSON(w, 200, map[string]string{"id": id, "status": body.Status})
}

// ── Audit Findings ──

func listAuditFindings(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	planID := r.URL.Query().Get("audit_plan_id")
	limit, offset := parsePageParams(r, 50, 200)
	var rows *sql.Rows
	var err error
	if planID != "" {
		rows, err = db.QueryContext(r.Context(), `SELECT id, audit_plan_id, title, description, severity, category, status, rectification_deadline, rectified_at, rectification_evidence, created_at, updated_at FROM audit_findings WHERE tenant_id = $1 AND audit_plan_id = $2 ORDER BY created_at DESC LIMIT $3 OFFSET $4`, tenantID, planID, limit, offset)
	} else {
		rows, err = db.QueryContext(r.Context(), `SELECT id, audit_plan_id, title, description, severity, category, status, rectification_deadline, rectified_at, rectification_evidence, created_at, updated_at FROM audit_findings WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []AuditFinding
	for rows.Next() {
		var f AuditFinding
		var rd, ra sql.NullTime
		var ca, ua time.Time
		if err := rows.Scan(&f.ID, &f.AuditPlanID, &f.Title, &f.Description, &f.Severity, &f.Category, &f.Status, &rd, &ra, &f.RectificationEvidence, &ca, &ua); err != nil {
			continue
		}
		f.TenantID = tenantID
		if rd.Valid {
			f.RectificationDeadline = &rd.Time
		}
		if ra.Valid {
			f.RectifiedAt = &ra.Time
		}
		f.CreatedAt = ca.Format(time.RFC3339)
		f.UpdatedAt = ua.Format(time.RFC3339)
		items = append(items, f)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

func createAuditFinding(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var f AuditFinding
	if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if f.AuditPlanID == "" || f.Title == "" {
		respondError(w, http.StatusBadRequest, "audit_plan_id and title required")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "audit_finding:create"
	if dup, body, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(body))
		return
	}
	f.ID = secureID("AFD")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO audit_findings (id, tenant_id, audit_plan_id, title, description, severity, category, status, rectification_deadline, rectified_at, rectification_evidence, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULL,$10,$11,$11)`,
		f.ID, tenantID, f.AuditPlanID, f.Title, f.Description, f.Severity, f.Category, "open", f.RectificationDeadline, "", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "audit_findings", f.ID, "created", actorFrom(r), f.Title)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	f.TenantID = tenantID
	f.Status = "open"
	f.CreatedAt = now.Format(time.RFC3339)
	f.UpdatedAt = now.Format(time.RFC3339)
	respBody, _ := json.Marshal(f)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, f)
}

func updateFindingRectification(w http.ResponseWriter, r *http.Request, id string) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		Status                string     `json:"status"`
		RectificationEvidence string     `json:"rectification_evidence"`
		RectifiedAt           *time.Time `json:"rectified_at"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	valid := map[string]bool{"open": true, "in_review": true, "resolved": true, "closed": true}
	if !valid[body.Status] {
		respondError(w, http.StatusBadRequest, "invalid status")
		return
	}
	res, err := db.ExecContext(r.Context(), `UPDATE audit_findings SET status = $1, rectification_evidence = $2, rectified_at = $3, updated_at = NOW() WHERE id = $4 AND tenant_id = $5`,
		body.Status, body.RectificationEvidence, body.RectifiedAt, id, tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "update_failed")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	_ = insertAuditLog(r.Context(), tenantID, "audit_findings", id, "rectification_updated", actorFrom(r), body.Status)
	respondJSON(w, 200, map[string]string{"id": id, "status": body.Status})
}

// ── AAOIFI GSIFI-style Annual Compliance Report ──

func generateComplianceReport(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	yearStr := r.URL.Query().Get("year")
	if yearStr == "" {
		respondError(w, http.StatusBadRequest, "year required")
		return
	}
	year, err := strconv.Atoi(yearStr)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid year")
		return
	}
	// Count findings by severity and status
	rows, err := db.QueryContext(r.Context(), `SELECT severity, status, COUNT(*) FROM audit_findings WHERE tenant_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY severity, status`,
		tenantID, fmt.Sprintf("%d-01-01", year), fmt.Sprintf("%d-01-01", year+1))
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	findingsMatrix := map[string]map[string]int{}
	for rows.Next() {
		var sev, st string
		var cnt int
		if rows.Scan(&sev, &st, &cnt) == nil {
			if findingsMatrix[sev] == nil {
				findingsMatrix[sev] = map[string]int{}
			}
			findingsMatrix[sev][st] = cnt
		}
	}
	// Count fatwas by status
	var fatwaCounts struct {
		Submitted   int `json:"submitted"`
		UnderReview int `json:"under_review"`
		Ruled       int `json:"ruled"`
		Certified   int `json:"certified"`
		Revoked     int `json:"revoked"`
	}
	row := db.QueryRowContext(r.Context(), `SELECT COUNT(*) FILTER (WHERE status='submitted'), COUNT(*) FILTER (WHERE status='under_review'), COUNT(*) FILTER (WHERE status='ruled'), COUNT(*) FILTER (WHERE status='certified'), COUNT(*) FILTER (WHERE status='revoked') FROM fatwas WHERE tenant_id = $1 AND created_at >= $2 AND created_at < $3`,
		tenantID, fmt.Sprintf("%d-01-01", year), fmt.Sprintf("%d-01-01", year+1))
	_ = row.Scan(&fatwaCounts.Submitted, &fatwaCounts.UnderReview, &fatwaCounts.Ruled, &fatwaCounts.Certified, &fatwaCounts.Revoked)
	// Count segregation events
	var segTotal, segDistributed int
	row = db.QueryRowContext(r.Context(), `SELECT COUNT(*), COUNT(*) FILTER (WHERE status='distributed') FROM segregation_events WHERE tenant_id = $1 AND created_at >= $2 AND created_at < $3`,
		tenantID, fmt.Sprintf("%d-01-01", year), fmt.Sprintf("%d-01-01", year+1))
	_ = row.Scan(&segTotal, &segDistributed)
	report := map[string]interface{}{
		"tenant_id":            tenantID,
		"report_year":          year,
		"generated_at":         time.Now().Format(time.RFC3339),
		"findings_by_severity": findingsMatrix,
		"fatwa_summary":        fatwaCounts,
		"segregation_summary": map[string]int{
			"total":      segTotal,
			"distributed": segDistributed,
		},
		"report_type": "AAOIFI_GSIFI_Annual_Compliance",
	}
	respondJSON(w, 200, report)
}

// ═════════════════════════════════════════════════════════════════════════════
// 3. NON-COMPLIANCE INCOME
// ═════════════════════════════════════════════════════════════════════════════

func listNonComplianceRules(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	rows, err := db.QueryContext(r.Context(), `SELECT id, name, description, rule_type, auto_segregate, threshold_amount_kobo, is_active, created_at, updated_at FROM noncompliance_rules WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []NonComplianceRule
	for rows.Next() {
		var n NonComplianceRule
		var ca, ua time.Time
		if err := rows.Scan(&n.ID, &n.Name, &n.Description, &n.RuleType, &n.AutoSegregate, &n.ThresholdAmount, &n.IsActive, &ca, &ua); err != nil {
			continue
		}
		n.TenantID = tenantID
		n.CreatedAt = ca.Format(time.RFC3339)
		n.UpdatedAt = ua.Format(time.RFC3339)
		items = append(items, n)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

func createNonComplianceRule(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var n NonComplianceRule
	if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if n.Name == "" {
		respondError(w, http.StatusBadRequest, "name required")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "nc_rule:create"
	if dup, body, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(body))
		return
	}
	n.ID = secureID("NCR")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO noncompliance_rules (id, tenant_id, name, description, rule_type, auto_segregate, threshold_amount_kobo, is_active, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)`,
		n.ID, tenantID, n.Name, n.Description, n.RuleType, n.AutoSegregate, n.ThresholdAmount, n.IsActive, now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "noncompliance_rules", n.ID, "created", actorFrom(r), n.Name)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	n.TenantID = tenantID
	n.CreatedAt = now.Format(time.RFC3339)
	n.UpdatedAt = now.Format(time.RFC3339)
	respBody, _ := json.Marshal(n)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, n)
}

func detectNonCompliance(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		TransactionRef string `json:"transaction_ref"`
		AmountKobo     int64  `json:"amount_kobo"`
		Currency       string `json:"currency"`
		RuleID         string `json:"rule_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.TransactionRef == "" || body.RuleID == "" {
		respondError(w, http.StatusBadRequest, "transaction_ref and rule_id required")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "nc_detect:" + body.TransactionRef
	if dup, resp, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(resp))
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	// Load rule
	var rule NonComplianceRule
	var ca, ua time.Time
	err := db.QueryRowContext(r.Context(), `SELECT id, name, description, rule_type, auto_segregate, threshold_amount_kobo, is_active, created_at, updated_at FROM noncompliance_rules WHERE id = $1 AND tenant_id = $2`, body.RuleID, tenantID).Scan(&rule.ID, &rule.Name, &rule.Description, &rule.RuleType, &rule.AutoSegregate, &rule.ThresholdAmount, &rule.IsActive, &ca, &ua)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "rule not found")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	if !rule.IsActive {
		respondError(w, http.StatusBadRequest, "rule inactive")
		return
	}
	// Threshold check
	if body.AmountKobo < rule.ThresholdAmount {
		respondJSON(w, 200, map[string]interface{}{"detected": false, "reason": "below_threshold"})
		return
	}
	eventID := secureID("SEG")
	now := time.Now()
	status := "pending"
	if rule.AutoSegregate {
		status = "segregated"
	}
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO segregation_events (id, tenant_id, rule_id, transaction_ref, amount_kobo, currency, status, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$8)`,
		eventID, tenantID, body.RuleID, body.TransactionRef, body.AmountKobo, body.Currency, status, now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"event_id": eventID, "rule_id": body.RuleID, "auto_segregated": rule.AutoSegregate})
	_ = writeOutboxTx(r.Context(), tx, "segregation.detected", eventID, payload)
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "segregation_events", eventID, "detected", actorFrom(r), body.TransactionRef)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	resp := map[string]interface{}{
		"detected":         true,
		"segregation_event_id": eventID,
		"auto_segregated":  rule.AutoSegregate,
		"status":           status,
		"amount_kobo":      body.AmountKobo,
		"currency":         body.Currency,
	}
	respBody, _ := json.Marshal(resp)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, resp)
}

func listSegregationEvents(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	status := r.URL.Query().Get("status")
	var rows *sql.Rows
	var err error
	if status != "" {
		rows, err = db.QueryContext(r.Context(), `SELECT id, rule_id, transaction_ref, amount_kobo, currency, status, created_at, updated_at FROM segregation_events WHERE tenant_id = $1 AND status = $2 ORDER BY created_at DESC LIMIT $3 OFFSET $4`, tenantID, status, limit, offset)
	} else {
		rows, err = db.QueryContext(r.Context(), `SELECT id, rule_id, transaction_ref, amount_kobo, currency, status, created_at, updated_at FROM segregation_events WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []SegregationEvent
	for rows.Next() {
		var e SegregationEvent
		var ca, ua time.Time
		if err := rows.Scan(&e.ID, &e.RuleID, &e.TransactionRef, &e.AmountKobo, &e.Currency, &e.Status, &ca, &ua); err != nil {
			continue
		}
		e.TenantID = tenantID
		e.CreatedAt = ca.Format(time.RFC3339)
		e.UpdatedAt = ua.Format(time.RFC3339)
		items = append(items, e)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

// ── Charity Beneficiaries ──

func listCharityBeneficiaries(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	rows, err := db.QueryContext(r.Context(), `SELECT id, name, account_iban, bank_code, is_active, created_at FROM charity_beneficiaries WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []CharityBeneficiary
	for rows.Next() {
		var b CharityBeneficiary
		var ca time.Time
		if err := rows.Scan(&b.ID, &b.Name, &b.AccountIBAN, &b.BankCode, &b.IsActive, &ca); err != nil {
			continue
		}
		b.TenantID = tenantID
		b.CreatedAt = ca.Format(time.RFC3339)
		items = append(items, b)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

func createCharityBeneficiary(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var b CharityBeneficiary
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if b.Name == "" {
		respondError(w, http.StatusBadRequest, "name required")
		return
	}
	b.ID = secureID("CHB")
	now := time.Now()
	_, err := db.ExecContext(r.Context(), `INSERT INTO charity_beneficiaries (id, tenant_id, name, account_iban, bank_code, is_active, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		b.ID, tenantID, b.Name, b.AccountIBAN, b.BankCode, b.IsActive, now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	b.TenantID = tenantID
	b.CreatedAt = now.Format(time.RFC3339)
	respondJSON(w, http.StatusCreated, b)
}

// ── Charity Distribution ──

func distributeCharity(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		SegregationEventID string `json:"segregation_event_id"`
		BeneficiaryID      string `json:"beneficiary_id"`
		AmountKobo         int64  `json:"amount_kobo"`
		Currency           string `json:"currency"`
		TransactionRef     string `json:"transaction_ref"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.SegregationEventID == "" || body.BeneficiaryID == "" || body.AmountKobo <= 0 {
		respondError(w, http.StatusBadRequest, "segregation_event_id, beneficiary_id and amount_kobo required")
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	idKey := idempotencyKeyFrom(r)
	scope := "charity_dist:" + body.SegregationEventID + ":" + body.BeneficiaryID
	if dup, resp, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(resp))
		return
	}
	// Verify event exists and is segregated
	var eventStatus string
	err := db.QueryRowContext(r.Context(), `SELECT status FROM segregation_events WHERE id = $1 AND tenant_id = $2`, body.SegregationEventID, tenantID).Scan(&eventStatus)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "segregation event not found")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	if eventStatus != "segregated" && eventStatus != "distributed" {
		respondError(w, http.StatusBadRequest, "event not yet segregated")
		return
	}
	distID := secureID("CHD")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO charity_distributions (id, tenant_id, segregation_event_id, beneficiary_id, amount_kobo, currency, transaction_ref, distributed, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (tenant_id, segregation_event_id, beneficiary_id) DO UPDATE SET amount_kobo = EXCLUDED.amount_kobo, transaction_ref = EXCLUDED.transaction_ref, distributed = EXCLUDED.distributed`,
		distID, tenantID, body.SegregationEventID, body.BeneficiaryID, body.AmountKobo, body.Currency, body.TransactionRef, true, now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	// Mark event distributed if fully distributed
	_, _ = tx.ExecContext(r.Context(), `UPDATE segregation_events SET status = 'distributed', updated_at = NOW() WHERE id = $1 AND tenant_id = $2`, body.SegregationEventID, tenantID)
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "charity_distributions", distID, "distributed", actorFrom(r), body.TransactionRef)
	payload, _ := json.Marshal(map[string]interface{}{"distribution_id": distID, "event_id": body.SegregationEventID, "beneficiary_id": body.BeneficiaryID})
	_ = writeOutboxTx(r.Context(), tx, "charity.distributed", distID, payload)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	resp := map[string]interface{}{
		"id":                 distID,
		"segregation_event_id": body.SegregationEventID,
		"beneficiary_id":     body.BeneficiaryID,
		"amount_kobo":        body.AmountKobo,
		"currency":           body.Currency,
		"distributed":        true,
		"transaction_ref":    body.TransactionRef,
	}
	respBody, _ := json.Marshal(resp)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, resp)
}

func listCharityDistributions(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	rows, err := db.QueryContext(r.Context(), `SELECT id, segregation_event_id, beneficiary_id, amount_kobo, currency, transaction_ref, distributed, created_at FROM charity_distributions WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []CharityDistribution
	for rows.Next() {
		var d CharityDistribution
		var ca time.Time
		if err := rows.Scan(&d.ID, &d.SegregationEventID, &d.BeneficiaryID, &d.AmountKobo, &d.Currency, &d.TransactionRef, &d.Distributed, &ca); err != nil {
			continue
		}
		d.TenantID = tenantID
		d.CreatedAt = ca.Format(time.RFC3339)
		items = append(items, d)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

// ═════════════════════════════════════════════════════════════════════════════
// 4. DIVIDEND PURIFICATION
// ═════════════════════════════════════════════════════════════════════════════

func computeDividendPurification(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		FundID                 string `json:"fund_id"`
		PeriodStart            string `json:"period_start"`
		PeriodEnd              string `json:"period_end"`
		TotalIncomeKobo        int64  `json:"total_income_kobo"`
		NoncompliantIncomeKobo int64  `json:"noncompliant_income_kobo"`
		UnitsOutstanding       int64  `json:"units_outstanding"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.FundID == "" || body.PeriodStart == "" || body.PeriodEnd == "" || body.TotalIncomeKobo <= 0 || body.UnitsOutstanding <= 0 {
		respondError(w, http.StatusBadRequest, "fund_id, period_start, period_end, total_income_kobo, units_outstanding required")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "div_purif:" + body.FundID + ":" + body.PeriodEnd
	if dup, resp, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(resp))
		return
	}
	ratio := 0.0
	if body.TotalIncomeKobo > 0 {
		ratio = float64(body.NoncompliantIncomeKobo) / float64(body.TotalIncomeKobo)
	}
	perUnit := int64(0)
	if body.UnitsOutstanding > 0 {
		perUnit = int64(float64(body.NoncompliantIncomeKobo) / float64(body.UnitsOutstanding))
	}
	runID := secureID("DPR")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO dividend_purification_runs (id, tenant_id, fund_id, period_start, period_end, total_income_kobo, noncompliant_income_kobo, purification_ratio, units_outstanding, per_unit_purification_kobo, status, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$12)`,
		runID, tenantID, body.FundID, body.PeriodStart, body.PeriodEnd, body.TotalIncomeKobo, body.NoncompliantIncomeKobo, ratio, body.UnitsOutstanding, perUnit, "computed", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "dividend_purification_runs", runID, "computed", actorFrom(r), body.FundID)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	resp := map[string]interface{}{
		"id":                       runID,
		"fund_id":                  body.FundID,
		"period_start":             body.PeriodStart,
		"period_end":               body.PeriodEnd,
		"total_income_kobo":        body.TotalIncomeKobo,
		"noncompliant_income_kobo": body.NoncompliantIncomeKobo,
		"purification_ratio":       ratio,
		"units_outstanding":        body.UnitsOutstanding,
		"per_unit_purification_kobo": perUnit,
		"status":                   "computed",
	}
	respBody, _ := json.Marshal(resp)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, resp)
}

func listDividendPurificationRuns(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	rows, err := db.QueryContext(r.Context(), `SELECT id, fund_id, period_start, period_end, total_income_kobo, noncompliant_income_kobo, purification_ratio, units_outstanding, per_unit_purification_kobo, status, created_at, updated_at FROM dividend_purification_runs WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []DividendPurificationRun
	for rows.Next() {
		var d DividendPurificationRun
		var ca, ua time.Time
		var ratio float64
		if err := rows.Scan(&d.ID, &d.FundID, &d.PeriodStart, &d.PeriodEnd, &d.TotalIncomeKobo, &d.NoncompliantIncomeKobo, &ratio, &d.UnitsOutstanding, &d.PerUnitPurificationKobo, &d.Status, &ca, &ua); err != nil {
			continue
		}
		d.TenantID = tenantID
		d.PurificationRatio = ratio
		d.CreatedAt = ca.Format(time.RFC3339)
		d.UpdatedAt = ua.Format(time.RFC3339)
		items = append(items, d)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

func applyDividendPurification(w http.ResponseWriter, r *http.Request, runID string) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		InvestorAccountID string `json:"investor_account_id"`
		UnitsHeld         int64  `json:"units_held"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.InvestorAccountID == "" || body.UnitsHeld <= 0 {
		respondError(w, http.StatusBadRequest, "investor_account_id and units_held required")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "div_purif_apply:" + runID + ":" + body.InvestorAccountID
	if dup, resp, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(resp))
		return
	}
	var run DividendPurificationRun
	err := db.QueryRowContext(r.Context(), `SELECT per_unit_purification_kobo, status FROM dividend_purification_runs WHERE id = $1 AND tenant_id = $2`, runID, tenantID).Scan(&run.PerUnitPurificationKobo, &run.Status)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	if run.Status != "computed" {
		respondError(w, http.StatusBadRequest, "run not in computed state")
		return
	}
	deduction := body.UnitsHeld * run.PerUnitPurificationKobo
	if deduction <= 0 {
		respondJSON(w, 200, map[string]interface{}{"id": runID, "investor_account_id": body.InvestorAccountID, "deduction_kobo": 0, "status": "no_deduction"})
		return
	}
	dedID := secureID("DPD")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO dividend_purification_deductions (id, tenant_id, run_id, investor_account_id, units_held, deduction_kobo, currency, transaction_ref, status, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT (tenant_id, run_id, investor_account_id) DO UPDATE SET deduction_kobo = EXCLUDED.deduction_kobo, units_held = EXCLUDED.units_held, status = EXCLUDED.status`,
		dedID, tenantID, runID, body.InvestorAccountID, body.UnitsHeld, deduction, "NGN", "", "deducted", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	_, _ = tx.ExecContext(r.Context(), `UPDATE dividend_purification_runs SET status = 'applied', updated_at = NOW() WHERE id = $1`, runID)
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "dividend_purification_deductions", dedID, "applied", actorFrom(r), body.InvestorAccountID)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	resp := map[string]interface{}{
		"id":                  dedID,
		"run_id":              runID,
		"investor_account_id": body.InvestorAccountID,
		"units_held":          body.UnitsHeld,
		"deduction_kobo":      deduction,
		"status":              "deducted",
	}
	respBody, _ := json.Marshal(resp)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, resp)
}

// ═════════════════════════════════════════════════════════════════════════════
// 5. ZAKAT ENGINE
// ═════════════════════════════════════════════════════════════════════════════

func upsertZakatNisabConfig(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var c ZakatNisabConfig
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	c.ID = secureID("ZNC")
	c.TenantID = tenantID
	now := time.Now()
	_, err := db.ExecContext(r.Context(), `INSERT INTO zakat_nisab_config (id, tenant_id, gold_price_per_gram_kobo, silver_price_per_gram_kobo, gold_nisab_grams, silver_nisab_grams, effective_from, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		c.ID, tenantID, c.GoldPricePerGramKobo, c.SilverPricePerGramKobo, c.GoldNisabGrams, c.SilverNisabGrams, now, now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	c.EffectiveFrom = now
	c.CreatedAt = now
	respondJSON(w, http.StatusCreated, c)
}

func getCurrentNisabConfig(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var c ZakatNisabConfig
	err := db.QueryRowContext(r.Context(), `SELECT id, gold_price_per_gram_kobo, silver_price_per_gram_kobo, gold_nisab_grams, silver_nisab_grams, effective_from, created_at FROM zakat_nisab_config WHERE tenant_id = $1 ORDER BY effective_from DESC LIMIT 1`, tenantID).Scan(&c.ID, &c.GoldPricePerGramKobo, &c.SilverPricePerGramKobo, &c.GoldNisabGrams, &c.SilverNisabGrams, &c.EffectiveFrom, &c.CreatedAt)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "no nisab config")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	c.TenantID = tenantID
	respondJSON(w, 200, c)
}

func computeZakat(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		AccountID        string `json:"account_id"`
		EligibleAssetsKobo int64 `json:"eligible_assets_kobo"`
		LiabilitiesKobo  int64  `json:"liabilities_kobo"`
		HawlStart        string `json:"hawl_start"`
		HawlEnd          string `json:"hawl_end"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.AccountID == "" || body.HawlStart == "" || body.HawlEnd == "" {
		respondError(w, http.StatusBadRequest, "account_id, hawl_start, hawl_end required")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "zakat:" + body.AccountID + ":" + body.HawlEnd
	if dup, resp, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(resp))
		return
	}
	// Get current nisab config
	var c ZakatNisabConfig
	err := db.QueryRowContext(r.Context(), `SELECT gold_price_per_gram_kobo, silver_price_per_gram_kobo, gold_nisab_grams, silver_nisab_grams FROM zakat_nisab_config WHERE tenant_id = $1 ORDER BY effective_from DESC LIMIT 1`, tenantID).Scan(&c.GoldPricePerGramKobo, &c.SilverPricePerGramKobo, &c.GoldNisabGrams, &c.SilverNisabGrams)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "no nisab config set")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	// Use lower of gold/silver nisab (conservative)
	goldNisabKobo := int64(float64(c.GoldPricePerGramKobo) * c.GoldNisabGrams)
	silverNisabKobo := int64(float64(c.SilverPricePerGramKobo) * c.SilverNisabGrams)
	nisabThreshold := goldNisabKobo
	if silverNisabKobo < nisabThreshold {
		nisabThreshold = silverNisabKobo
	}
	netAssets := body.EligibleAssetsKobo - body.LiabilitiesKobo
	if netAssets < 0 {
		netAssets = 0
	}
	belowNisab := netAssets < nisabThreshold
	zakatPayable := int64(0)
	if !belowNisab {
		zakatPayable = int64(float64(netAssets) * 0.025)
	}
	assessID := secureID("ZKA")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO zakat_assessments (id, tenant_id, account_id, assessment_date, eligible_assets_kobo, liabilities_kobo, net_assets_kobo, nisab_threshold_kobo, below_nisab, zakat_payable_kobo, hawl_start, hawl_end, status, payment_ref, certificate_number, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$16) ON CONFLICT (tenant_id, account_id, hawl_end) DO UPDATE SET eligible_assets_kobo = EXCLUDED.eligible_assets_kobo, liabilities_kobo = EXCLUDED.liabilities_kobo, net_assets_kobo = EXCLUDED.net_assets_kobo, nisab_threshold_kobo = EXCLUDED.nisab_threshold_kobo, below_nisab = EXCLUDED.below_nisab, zakat_payable_kobo = EXCLUDED.zakat_payable_kobo, updated_at = EXCLUDED.updated_at`,
		assessID, tenantID, body.AccountID, now, body.EligibleAssetsKobo, body.LiabilitiesKobo, netAssets, nisabThreshold, belowNisab, zakatPayable, body.HawlStart, body.HawlEnd, "computed", "", "", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "zakat_assessments", assessID, "computed", actorFrom(r), body.AccountID)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	resp := map[string]interface{}{
		"id":                 assessID,
		"account_id":         body.AccountID,
		"assessment_date":    now.Format("2006-01-02"),
		"eligible_assets_kobo": body.EligibleAssetsKobo,
		"liabilities_kobo":   body.LiabilitiesKobo,
		"net_assets_kobo":    netAssets,
		"nisab_threshold_kobo": nisabThreshold,
		"below_nisab":        belowNisab,
		"zakat_payable_kobo": zakatPayable,
		"hawl_start":         body.HawlStart,
		"hawl_end":           body.HawlEnd,
		"status":             "computed",
	}
	respBody, _ := json.Marshal(resp)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, resp)
}

func listZakatAssessments(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	rows, err := db.QueryContext(r.Context(), `SELECT id, account_id, assessment_date, eligible_assets_kobo, liabilities_kobo, net_assets_kobo, nisab_threshold_kobo, below_nisab, zakat_payable_kobo, hawl_start, hawl_end, status, payment_ref, certificate_number, created_at, updated_at FROM zakat_assessments WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []ZakatAssessment
	for rows.Next() {
		var z ZakatAssessment
		var ad time.Time
		var ca, ua time.Time
		if err := rows.Scan(&z.ID, &z.AccountID, &ad, &z.EligibleAssetsKobo, &z.LiabilitiesKobo, &z.NetAssetsKobo, &z.NisabThresholdKobo, &z.BelowNisab, &z.ZakatPayableKobo, &z.HawlStart, &z.HawlEnd, &z.Status, &z.PaymentRef, &z.CertificateNumber, &ca, &ua); err != nil {
			continue
		}
		z.TenantID = tenantID
		z.AssessmentDate = ad.Format("2006-01-02")
		z.CreatedAt = ca.Format(time.RFC3339)
		z.UpdatedAt = ua.Format(time.RFC3339)
		items = append(items, z)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

func payZakat(w http.ResponseWriter, r *http.Request, assessmentID string) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		PaymentRef string `json:"payment_ref"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "zakat_pay:" + assessmentID
	if dup, resp, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(resp))
		return
	}
	var currentStatus string
	err := db.QueryRowContext(r.Context(), `SELECT status FROM zakat_assessments WHERE id = $1 AND tenant_id = $2`, assessmentID, tenantID).Scan(&currentStatus)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "assessment not found")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	if currentStatus == "paid" {
		respondJSON(w, 200, map[string]string{"id": assessmentID, "status": "already_paid"})
		return
	}
	if currentStatus != "computed" {
		respondError(w, http.StatusBadRequest, "assessment not in computed state")
		return
	}
	certNum := secureID("ZKC")
	res, err := db.ExecContext(r.Context(), `UPDATE zakat_assessments SET status = 'paid', payment_ref = $1, certificate_number = $2, updated_at = NOW() WHERE id = $3 AND tenant_id = $4`,
		body.PaymentRef, certNum, assessmentID, tenantID)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "update_failed")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	_ = insertAuditLog(r.Context(), tenantID, "zakat_assessments", assessmentID, "paid", actorFrom(r), body.PaymentRef)
	resp := map[string]interface{}{
		"id":                assessmentID,
		"status":            "paid",
		"payment_ref":       body.PaymentRef,
		"certificate_number": certNum,
	}
	respBody, _ := json.Marshal(resp)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, 200, resp)
}

// ═════════════════════════════════════════════════════════════════════════════
// 6. IFSB PRUDENTIAL ENDPOINTS
// ═════════════════════════════════════════════════════════════════════════════

// Displaced Commercial Risk (DCR) = PSIA_smoothing_assets / Total_PSIA_funds
func computeDCR(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		PSIASmoothingAssetsKobo int64 `json:"psia_smoothing_assets_kobo"`
		TotalPSIAFundsKobo      int64 `json:"total_psia_funds_kobo"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.TotalPSIAFundsKobo <= 0 {
		respondError(w, http.StatusBadRequest, "total_psia_funds_kobo must be > 0")
		return
	}
	dcr := float64(body.PSIASmoothingAssetsKobo) / float64(body.TotalPSIAFundsKobo)
	now := time.Now()
	_, _ = db.ExecContext(r.Context(), `INSERT INTO ifsb_computation_log (id, tenant_id, computation_type, input_params, result_value, computed_at) VALUES ($1,$2,$3,$4,$5,$6)`,
		secureID("IFS"), tenantID, "displaced_commercial_risk", fmt.Sprintf(`{"psia_smoothing":%d,"total_psia":%d}`, body.PSIASmoothingAssetsKobo, body.TotalPSIAFundsKobo), dcr, now)
	respondJSON(w, 200, IFSBComputationResult{
		ComputationType: "displaced_commercial_risk",
		Result:          dcr,
		Inputs:          body,
		ComputedAt:      now.Format(time.RFC3339),
	})
}

// Rate-of-Return Risk = StdDev(monthly_returns) / Avg(monthly_returns)
func computeRateOfReturnRisk(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		MonthlyReturns []float64 `json:"monthly_returns"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(body.MonthlyReturns) < 2 {
		respondError(w, http.StatusBadRequest, "at least 2 monthly returns required")
		return
	}
	sum := 0.0
	for _, v := range body.MonthlyReturns {
		sum += v
	}
	mean := sum / float64(len(body.MonthlyReturns))
	if mean == 0 {
		respondError(w, http.StatusBadRequest, "mean return is zero")
		return
	}
	variance := 0.0
	for _, v := range body.MonthlyReturns {
		d := v - mean
		variance += d * d
	}
	variance /= float64(len(body.MonthlyReturns) - 1)
	stddev := 0.0
	if variance > 0 {
		stddev = variance
		for i := 0; i < 10; i++ {
			stddev = 0.5 * (stddev + variance/stddev)
		}
	}
	rorRisk := stddev / mean
	now := time.Now()
	payload, _ := json.Marshal(body.MonthlyReturns)
	_, _ = db.ExecContext(r.Context(), `INSERT INTO ifsb_computation_log (id, tenant_id, computation_type, input_params, result_value, computed_at) VALUES ($1,$2,$3,$4,$5,$6)`,
		secureID("IFS"), tenantID, "rate_of_return_risk", payload, rorRisk, now)
	respondJSON(w, 200, IFSBComputationResult{
		ComputationType: "rate_of_return_risk",
		Result:          rorRisk,
		Inputs:          body,
		ComputedAt:      now.Format(time.RFC3339),
	})
}

// Alpha Ratio = (Actual_return - Benchmark_return) / Tracking_error
func computeAlphaRatio(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		ActualReturn    float64 `json:"actual_return"`
		BenchmarkReturn float64 `json:"benchmark_return"`
		TrackingError   float64 `json:"tracking_error"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.TrackingError == 0 {
		respondError(w, http.StatusBadRequest, "tracking_error must be non-zero")
		return
	}
	alpha := (body.ActualReturn - body.BenchmarkReturn) / body.TrackingError
	now := time.Now()
	payload, _ := json.Marshal(body)
	_, _ = db.ExecContext(r.Context(), `INSERT INTO ifsb_computation_log (id, tenant_id, computation_type, input_params, result_value, computed_at) VALUES ($1,$2,$3,$4,$5,$6)`,
		secureID("IFS"), tenantID, "alpha_ratio", payload, alpha, now)
	respondJSON(w, 200, IFSBComputationResult{
		ComputationType: "alpha_ratio",
		Result:          alpha,
		Inputs:          body,
		ComputedAt:      now.Format(time.RFC3339),
	})
}

// ═════════════════════════════════════════════════════════════════════════════
// 7. AAOIFI GL POSTINGS
// ═════════════════════════════════════════════════════════════════════════════

func createAAOIFIPosting(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		PostingType string       `json:"posting_type"`
		Reference   string       `json:"reference"`
		Currency    string       `json:"currency"`
		Legs        []PostingLeg `json:"legs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.PostingType == "" || len(body.Legs) < 2 {
		respondError(w, http.StatusBadRequest, "posting_type and at least 2 legs required")
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	// Validate balanced
	var totalDebit, totalCredit int64
	for _, leg := range body.Legs {
		totalDebit += leg.DebitKobo
		totalCredit += leg.CreditKobo
	}
	if totalDebit != totalCredit {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("unbalanced posting: debit=%d credit=%d", totalDebit, totalCredit))
		return
	}
	idKey := idempotencyKeyFrom(r)
	scope := "aaoifi_posting:" + body.Reference
	if dup, resp, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(resp))
		return
	}
	postID := secureID("AAP")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO aaoifi_postings (id, tenant_id, posting_type, reference, currency, total_debit_kobo, total_credit_kobo, status, posted_at, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)`,
		postID, tenantID, body.PostingType, body.Reference, body.Currency, totalDebit, totalCredit, "posted", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	for i, leg := range body.Legs {
		legID := secureID("APL")
		_, err = tx.ExecContext(r.Context(), `INSERT INTO aaoifi_posting_legs (id, posting_id, leg_no, account_code, debit_kobo, credit_kobo, description, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			legID, postID, i+1, leg.AccountCode, leg.DebitKobo, leg.CreditKobo, leg.Description, now)
		if err != nil {
			respondError(w, http.StatusInternalServerError, "leg_insert_failed")
			return
		}
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "aaoifi_postings", postID, "posted", actorFrom(r), body.PostingType)
	payload, _ := json.Marshal(map[string]string{"posting_id": postID, "posting_type": body.PostingType})
	_ = writeOutboxTx(r.Context(), tx, "aaoifi.posted", postID, payload)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	resp := map[string]interface{}{
		"id":               postID,
		"posting_type":     body.PostingType,
		"reference":        body.Reference,
		"currency":         body.Currency,
		"total_debit_kobo":  totalDebit,
		"total_credit_kobo": totalCredit,
		"status":           "posted",
		"legs_count":       len(body.Legs),
	}
	respBody, _ := json.Marshal(resp)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, resp)
}

func listAAOIFIPostings(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit, offset := parsePageParams(r, 50, 200)
	postingType := r.URL.Query().Get("posting_type")
	var rows *sql.Rows
	var err error
	if postingType != "" {
		rows, err = db.QueryContext(r.Context(), `SELECT id, posting_type, reference, currency, total_debit_kobo, total_credit_kobo, status, posted_at, created_at FROM aaoifi_postings WHERE tenant_id = $1 AND posting_type = $2 ORDER BY created_at DESC LIMIT $3 OFFSET $4`, tenantID, postingType, limit, offset)
	} else {
		rows, err = db.QueryContext(r.Context(), `SELECT id, posting_type, reference, currency, total_debit_kobo, total_credit_kobo, status, posted_at, created_at FROM aaoifi_postings WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	defer rows.Close()
	var items []AAOIFIPosting
	for rows.Next() {
		var p AAOIFIPosting
		var pa, ca time.Time
		if err := rows.Scan(&p.ID, &p.PostingType, &p.Reference, &p.Currency, &p.TotalDebitKobo, &p.TotalCreditKobo, &p.Status, &pa, &ca); err != nil {
			continue
		}
		p.TenantID = tenantID
		p.PostedAt = pa.Format(time.RFC3339)
		p.CreatedAt = ca.Format(time.RFC3339)
		items = append(items, p)
	}
	respondJSON(w, 200, map[string]interface{}{"items": items, "count": len(items)})
}

func getAAOIFIPosting(w http.ResponseWriter, r *http.Request, id string) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var p AAOIFIPosting
	var pa, ca time.Time
	err := db.QueryRowContext(r.Context(), `SELECT id, posting_type, reference, currency, total_debit_kobo, total_credit_kobo, status, posted_at, created_at FROM aaoifi_postings WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&p.ID, &p.PostingType, &p.Reference, &p.Currency, &p.TotalDebitKobo, &p.TotalCreditKobo, &p.Status, &pa, &ca)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "query_failed")
		return
	}
	p.TenantID = tenantID
	p.PostedAt = pa.Format(time.RFC3339)
	p.CreatedAt = ca.Format(time.RFC3339)
	// Load legs
	lrows, _ := db.QueryContext(r.Context(), `SELECT id, leg_no, account_code, debit_kobo, credit_kobo, description FROM aaoifi_posting_legs WHERE posting_id = $1 ORDER BY leg_no`, id)
	if lrows != nil {
		defer lrows.Close()
		for lrows.Next() {
			var leg PostingLeg
			if lrows.Scan(&leg.ID, &leg.LegNo, &leg.AccountCode, &leg.DebitKobo, &leg.CreditKobo, &leg.Description) == nil {
				p.Legs = append(p.Legs, leg)
			}
		}
	}
	respondJSON(w, 200, p)
}

// Convenience posting templates
func postCommodityMurabaha(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		Reference     string `json:"reference"`
		Currency      string `json:"currency"`
		PurchaseKobo  int64  `json:"purchase_kobo"`
		SaleKobo      int64  `json:"sale_kobo"`
		DeferredKobo  int64  `json:"deferred_income_kobo"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.Reference == "" || body.PurchaseKobo <= 0 || body.SaleKobo <= 0 {
		respondError(w, http.StatusBadRequest, "reference, purchase_kobo, sale_kobo required")
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	if body.DeferredKobo == 0 {
		body.DeferredKobo = body.SaleKobo - body.PurchaseKobo
	}
	// Validate: Purchase + Deferred = Sale
	if body.PurchaseKobo+body.DeferredKobo != body.SaleKobo {
		respondError(w, http.StatusBadRequest, "purchase + deferred_income must equal sale")
		return
	}
	legs := []PostingLeg{
		{AccountCode: "INVENTORY", DebitKobo: body.PurchaseKobo, CreditKobo: 0, Description: "Purchase commodity"},
		{AccountCode: "CASH", DebitKobo: 0, CreditKobo: body.PurchaseKobo, Description: "Pay for commodity"},
		{AccountCode: "RECEIVABLE", DebitKobo: body.SaleKobo, CreditKobo: 0, Description: "Sell on deferred terms"},
		{AccountCode: "INVENTORY", DebitKobo: 0, CreditKobo: body.PurchaseKobo, Description: "Remove inventory at cost"},
		{AccountCode: "DEFERRED_INCOME", DebitKobo: 0, CreditKobo: body.DeferredKobo, Description: "Recognize deferred profit"},
	}
	// Simulate POST to createAAOIFIPosting by building a new request
	postBody := map[string]interface{}{
		"posting_type": "commodity_murabaha",
		"reference":    body.Reference,
		"currency":     body.Currency,
		"legs":         legs,
	}
	postJSON, _ := json.Marshal(postBody)
	// Forward to internal handler
	newR, _ := http.NewRequestWithContext(r.Context(), "POST", "/api/v1/aaoifi/postings", strings.NewReader(string(postJSON)))
	newR.Header.Set("Content-Type", "application/json")
	newR.Header.Set("X-Tenant-ID", tenantID)
	newR.Header.Set("Authorization", r.Header.Get("Authorization"))
	newR = newR.WithContext(r.Context())
	// We can't easily recurse; instead inline the logic
	idKey := idempotencyKeyFrom(r)
	scope := "aaoifi_posting:" + body.Reference
	if dup, resp, _ := checkIdempotencyKey(r.Context(), idKey, scope); dup {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotent", "true")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(resp))
		return
	}
	postID := secureID("AAP")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO aaoifi_postings (id, tenant_id, posting_type, reference, currency, total_debit_kobo, total_credit_kobo, status, posted_at, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)`,
		postID, tenantID, "commodity_murabaha", body.Reference, body.Currency, body.SaleKobo+body.PurchaseKobo, body.SaleKobo+body.PurchaseKobo, "posted", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	for i, leg := range legs {
		legID := secureID("APL")
		_, err = tx.ExecContext(r.Context(), `INSERT INTO aaoifi_posting_legs (id, posting_id, leg_no, account_code, debit_kobo, credit_kobo, description, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			legID, postID, i+1, leg.AccountCode, leg.DebitKobo, leg.CreditKobo, leg.Description, now)
		if err != nil {
			respondError(w, http.StatusInternalServerError, "leg_insert_failed")
			return
		}
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "aaoifi_postings", postID, "posted", actorFrom(r), "commodity_murabaha")
	payload, _ := json.Marshal(map[string]string{"posting_id": postID, "posting_type": "commodity_murabaha"})
	_ = writeOutboxTx(r.Context(), tx, "aaoifi.posted", postID, payload)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	resp := map[string]interface{}{
		"id":               postID,
		"posting_type":     "commodity_murabaha",
		"reference":        body.Reference,
		"currency":         body.Currency,
		"total_debit_kobo":  body.SaleKobo + body.PurchaseKobo,
		"total_credit_kobo": body.SaleKobo + body.PurchaseKobo,
		"status":           "posted",
		"legs_count":       len(legs),
	}
	respBody, _ := json.Marshal(resp)
	if idKey != "" {
		tx2, _ := db.BeginTx(r.Context(), nil)
		_ = saveIdempotencyKey(r.Context(), tx2, idKey, scope, respBody)
		_ = tx2.Commit()
	}
	respondJSON(w, http.StatusCreated, resp)
}

func postIjaraRental(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		Reference       string `json:"reference"`
		Currency        string `json:"currency"`
		AssetCostKobo   int64  `json:"asset_cost_kobo"`
		TermMonths      int    `json:"term_months"`
		MonthlyRentalKobo int64 `json:"monthly_rental_kobo"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.Reference == "" || body.AssetCostKobo <= 0 || body.TermMonths <= 0 || body.MonthlyRentalKobo <= 0 {
		respondError(w, http.StatusBadRequest, "reference, asset_cost_kobo, term_months, monthly_rental_kobo required")
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	legs := []PostingLeg{
		{AccountCode: "IJARA_ASSET", DebitKobo: body.AssetCostKobo, CreditKobo: 0, Description: "Acquire asset for ijara"},
		{AccountCode: "CASH", DebitKobo: 0, CreditKobo: body.AssetCostKobo, Description: "Pay for asset"},
	}
	postID := secureID("AAP")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO aaoifi_postings (id, tenant_id, posting_type, reference, currency, total_debit_kobo, total_credit_kobo, status, posted_at, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)`,
		postID, tenantID, "ijara_straight_line", body.Reference, body.Currency, body.AssetCostKobo, body.AssetCostKobo, "posted", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	for i, leg := range legs {
		legID := secureID("APL")
		_, err = tx.ExecContext(r.Context(), `INSERT INTO aaoifi_posting_legs (id, posting_id, leg_no, account_code, debit_kobo, credit_kobo, description, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			legID, postID, i+1, leg.AccountCode, leg.DebitKobo, leg.CreditKobo, leg.Description, now)
		if err != nil {
			respondError(w, http.StatusInternalServerError, "leg_insert_failed")
			return
		}
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "aaoifi_postings", postID, "posted", actorFrom(r), "ijara_straight_line")
	payload, _ := json.Marshal(map[string]interface{}{"posting_id": postID, "posting_type": "ijara_straight_line", "monthly_rental_kobo": body.MonthlyRentalKobo, "term_months": body.TermMonths})
	_ = writeOutboxTx(r.Context(), tx, "aaoifi.posted", postID, payload)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	resp := map[string]interface{}{
		"id":               postID,
		"posting_type":     "ijara_straight_line",
		"reference":        body.Reference,
		"currency":         body.Currency,
		"total_debit_kobo":  body.AssetCostKobo,
		"total_credit_kobo": body.AssetCostKobo,
		"monthly_rental_kobo": body.MonthlyRentalKobo,
		"term_months":      body.TermMonths,
		"status":           "posted",
		"legs_count":       len(legs),
	}
	respondJSON(w, http.StatusCreated, resp)
}

func postMudarabaProfit(w http.ResponseWriter, r *http.Request) {
	if !requireDB(w) {
		return
	}
	tenantID := tenantOf(r)
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	var body struct {
		Reference        string  `json:"reference"`
		Currency         string  `json:"currency"`
		TotalProfitKobo  int64   `json:"total_profit_kobo"`
		RabAlMalShare    float64 `json:"rab_al_mal_share"`
		MudaribShare     float64 `json:"mudarib_share"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.Reference == "" || body.TotalProfitKobo <= 0 || body.RabAlMalShare+body.MudaribShare != 1.0 {
		respondError(w, http.StatusBadRequest, "reference, total_profit_kobo required and shares must sum to 1.0")
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	rabAlMalAmount := int64(float64(body.TotalProfitKobo) * body.RabAlMalShare)
	mudaribAmount := body.TotalProfitKobo - rabAlMalAmount
	legs := []PostingLeg{
		{AccountCode: "PROFIT_ALLOCATION", DebitKobo: body.TotalProfitKobo, CreditKobo: 0, Description: "Total profit to allocate"},
		{AccountCode: "RAB_AL_MAL", DebitKobo: 0, CreditKobo: rabAlMalAmount, Description: "Rab-al-Mal share"},
		{AccountCode: "MUDARIB", DebitKobo: 0, CreditKobo: mudaribAmount, Description: "Mudarib share"},
	}
	postID := secureID("AAP")
	now := time.Now()
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "tx_begin_failed")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO aaoifi_postings (id, tenant_id, posting_type, reference, currency, total_debit_kobo, total_credit_kobo, status, posted_at, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)`,
		postID, tenantID, "mudaraba_profit_allocation", body.Reference, body.Currency, body.TotalProfitKobo, body.TotalProfitKobo, "posted", now)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "insert_failed")
		return
	}
	for i, leg := range legs {
		legID := secureID("APL")
		_, err = tx.ExecContext(r.Context(), `INSERT INTO aaoifi_posting_legs (id, posting_id, leg_no, account_code, debit_kobo, credit_kobo, description, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			legID, postID, i+1, leg.AccountCode, leg.DebitKobo, leg.CreditKobo, leg.Description, now)
		if err != nil {
			respondError(w, http.StatusInternalServerError, "leg_insert_failed")
			return
		}
	}
	_ = insertAuditLogTx(r.Context(), tx, tenantID, "aaoifi_postings", postID, "posted", actorFrom(r), "mudaraba_profit_allocation")
	payload, _ := json.Marshal(map[string]interface{}{"posting_id": postID, "posting_type": "mudaraba_profit_allocation", "rab_al_mal_kobo": rabAlMalAmount, "mudarib_kobo": mudaribAmount})
	_ = writeOutboxTx(r.Context(), tx, "aaoifi.posted", postID, payload)
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "commit_failed")
		return
	}
	resp := map[string]interface{}{
		"id":               postID,
		"posting_type":     "mudaraba_profit_allocation",
		"reference":        body.Reference,
		"currency":         body.Currency,
		"total_debit_kobo":  body.TotalProfitKobo,
		"total_credit_kobo": body.TotalProfitKobo,
		"rab_al_mal_kobo":  rabAlMalAmount,
		"mudarib_kobo":     mudaribAmount,
		"status":           "posted",
		"legs_count":       len(legs),
	}
	respondJSON(w, http.StatusCreated, resp)
}

// ═════════════════════════════════════════════════════════════════════════════
// ROUTER & MAIN
// ═════════════════════════════════════════════════════════════════════════════

func withTenant(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenantID := tenantOf(r)
		if tenantID == "" {
			respondError(w, http.StatusForbidden, "forbidden: tenant required")
			return
		}
		next(w, r)
	}
}

func main() {
	initDB()
	if db != nil {
		defer db.Close()
	}

	realmURL := os.Getenv("KEYCLOAK_REALM_URL")
	if realmURL == "" {
		realmURL = os.Getenv("KEYCLOAK_ISSUER")
	}

	brokers := os.Getenv("KAFKA_BROKERS")
	topic := getEnv("KAFKA_TOPIC", "sharia-governance.events")
	startOutboxRelay(brokers, topic)

	mux := http.NewServeMux()

	// Health probes
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", livezHandler)
	mux.HandleFunc("/metrics", metricsHandler)

	// ── 1. Sharia Supervisory Board ──
	mux.HandleFunc("/api/v1/scholars", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listScholars(w, r)
		case http.MethodPost:
			createScholar(w, r)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/scholars/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/scholars/")
		if id == "" {
			respondError(w, http.StatusBadRequest, "id required")
			return
		}
		switch r.Method {
		case http.MethodGet:
			getScholar(w, r, id)
		case http.MethodPut, http.MethodPatch:
			updateScholar(w, r, id)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})

	mux.HandleFunc("/api/v1/fatwas", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listFatwas(w, r)
		case http.MethodPost:
			createFatwa(w, r)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/fatwas/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/fatwas/"), "/")
		id := parts[0]
		if id == "" {
			respondError(w, http.StatusBadRequest, "id required")
			return
		}
		if len(parts) >= 2 && parts[1] == "status" {
			if r.Method == http.MethodPatch || r.Method == http.MethodPut {
				updateFatwaStatus(w, r, id)
				return
			}
		}
		switch r.Method {
		case http.MethodGet:
			getFatwa(w, r, id)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})

	// ── 2. Sharia Audit ──
	mux.HandleFunc("/api/v1/audit-plans", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listAuditPlans(w, r)
		case http.MethodPost:
			createAuditPlan(w, r)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/audit-plans/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/audit-plans/"), "/")
		id := parts[0]
		if id == "" {
			respondError(w, http.StatusBadRequest, "id required")
			return
		}
		if len(parts) >= 2 && parts[1] == "status" {
			if r.Method == http.MethodPatch || r.Method == http.MethodPut {
				updateAuditPlanStatus(w, r, id)
				return
			}
		}
		respondError(w, http.StatusMethodNotAllowed, "method not allowed")
	})

	mux.HandleFunc("/api/v1/audit-findings", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listAuditFindings(w, r)
		case http.MethodPost:
			createAuditFinding(w, r)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/audit-findings/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/audit-findings/"), "/")
		id := parts[0]
		if id == "" {
			respondError(w, http.StatusBadRequest, "id required")
			return
		}
		if len(parts) >= 2 && parts[1] == "rectification" {
			if r.Method == http.MethodPatch || r.Method == http.MethodPut {
				updateFindingRectification(w, r, id)
				return
			}
		}
		respondError(w, http.StatusMethodNotAllowed, "method not allowed")
	})

	mux.HandleFunc("/api/v1/compliance-reports/annual", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			generateComplianceReport(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})

	// ── 3. Non-compliance income ──
	mux.HandleFunc("/api/v1/noncompliance-rules", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listNonComplianceRules(w, r)
		case http.MethodPost:
			createNonComplianceRule(w, r)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/noncompliance/detect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			detectNonCompliance(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/segregation-events", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			listSegregationEvents(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/charity-beneficiaries", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listCharityBeneficiaries(w, r)
		case http.MethodPost:
			createCharityBeneficiary(w, r)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/charity/distribute", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			distributeCharity(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/charity/distributions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			listCharityDistributions(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})

	// ── 4. Dividend purification ──
	mux.HandleFunc("/api/v1/dividend-purification/compute", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			computeDividendPurification(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/dividend-purification/runs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			listDividendPurificationRuns(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/dividend-purification/runs/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/dividend-purification/runs/"), "/")
		id := parts[0]
		if id == "" {
			respondError(w, http.StatusBadRequest, "id required")
			return
		}
		if len(parts) >= 2 && parts[1] == "apply" {
			if r.Method == http.MethodPost {
				applyDividendPurification(w, r, id)
				return
			}
		}
		respondError(w, http.StatusMethodNotAllowed, "method not allowed")
	})

	// ── 5. Zakat engine ──
	mux.HandleFunc("/api/v1/zakat/nisab-config", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			getCurrentNisabConfig(w, r)
		case http.MethodPost:
			upsertZakatNisabConfig(w, r)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/zakat/compute", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			computeZakat(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/zakat/assessments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			listZakatAssessments(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/zakat/assessments/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/zakat/assessments/")
		if id == "" {
			respondError(w, http.StatusBadRequest, "id required")
			return
		}
		parts := strings.Split(id, "/")
		if len(parts) >= 2 && parts[1] == "pay" {
			if r.Method == http.MethodPost {
				payZakat(w, r, parts[0])
				return
			}
		}
		respondError(w, http.StatusMethodNotAllowed, "method not allowed")
	})

	// ── 6. IFSB prudential ──
	mux.HandleFunc("/api/v1/ifsb/displaced-commercial-risk", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			computeDCR(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/ifsb/rate-of-return-risk", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			computeRateOfReturnRisk(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/ifsb/alpha-ratio", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			computeAlphaRatio(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})

	// ── 7. AAOIFI GL postings ──
	mux.HandleFunc("/api/v1/aaoifi/postings", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listAAOIFIPostings(w, r)
		case http.MethodPost:
			createAAOIFIPosting(w, r)
		default:
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/aaoifi/postings/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/aaoifi/postings/")
		if id == "" {
			respondError(w, http.StatusBadRequest, "id required")
			return
		}
		if r.Method == http.MethodGet {
			getAAOIFIPosting(w, r, id)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/aaoifi/postings/commodity-murabaha", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCommodityMurabaha(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/aaoifi/postings/ijara-rental", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postIjaraRental(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})
	mux.HandleFunc("/api/v1/aaoifi/postings/mudaraba-profit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postMudarabaProfit(w, r)
		} else {
			respondError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	})

	handler := countingMiddleware(jwtMiddleware(realmURL, mux))

	port := getEnv("PORT", "8080")
	addr := ":" + port

	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		log.Printf("[%s] listening on %s", serviceName, addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[%s] server error: %v", serviceName, err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("[%s] shutdown error: %v", serviceName, err)
	}
	log.Printf("[%s] stopped", serviceName)
}
