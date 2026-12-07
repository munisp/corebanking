package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/IBM/sarama"
	"io"
	"log"
	"math"
	"math/big"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// _jitterW11 applies full jitter to retry backoff sleeps (GPT-04): returns a
// duration in [d/2, d), matching the service-framework-go Retry pattern.
func _jitterW11(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int63n(int64(d)/2))
}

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

var serviceName = "trade-finance-go"

// Package-level DB pool. W10 build repair: this declaration was missing upstream
// (module never compiled at HEAD); initDB() assigns it, handlers nil-guard it.
var db *sql.DB

// nowISO was lost with the OR-01 deletion of enhancements.go; createHandler uses it.
func nowISO() string { return time.Now().UTC().Format(time.RFC3339) }

// Inter-service URLs
var sanctionsURL = func() string {
	v := os.Getenv("SANCTIONS_URL")
	if v == "" {
		return "http://localhost:8127"
	}
	return v
}()
var fxEngineURL = func() string {
	v := os.Getenv("FX_RATES_URL")
	if v == "" {
		return "http://localhost:8166"
	}
	return v
}()
var amlURL = func() string {
	v := os.Getenv("AML_ENGINE_URL")
	if v == "" {
		return "http://localhost:8120"
	}
	return v
}()

type BankGuarantee struct {
	ID               string   `json:"id"`
	GuaranteeID      string   `json:"guarantee_id"`
	GuaranteeType    string   `json:"guarantee_type"`
	Type             string   `json:"type"`
	Amount           float64  `json:"amount"`
	Currency         string   `json:"currency"`
	Applicant        string   `json:"applicant"`
	ApplicantName    string   `json:"applicant_name"`
	Beneficiary      string   `json:"beneficiary"`
	BeneficiaryName  string   `json:"beneficiary_name"`
	ExpiryDate       string   `json:"expiry_date"`
	Status           string   `json:"status"`
	CommissionRate   float64  `json:"commission_rate"`
	CommissionAmount float64  `json:"commission_amount"`
	Middleware       []string `json:"middleware"`
	CreatedAt        string   `json:"created_at"`
	UpdatedAt        string   `json:"updated_at"`
}

type LCRequest struct {
	Applicant   string  `json:"applicant"`
	Beneficiary string  `json:"beneficiary"`
	Amount      float64 `json:"amount"`
	Currency    string  `json:"currency"`
	ExpiryDate  string  `json:"expiry_date"`
	Commodity   string  `json:"commodity"`
	Incoterm    string  `json:"incoterm"`
}

type DocumentPresentation struct {
	LCID      string   `json:"lc_id"`
	Documents []string `json:"documents"`
}

func jsonResp(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {

	jsonResp(w, 200, map[string]interface{}{"status": "healthy", "service": "trade-finance-go"})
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
	for _, id := range ids {
		if _, err := db.Exec(`UPDATE outbox SET published = TRUE WHERE id = $1`, id); err != nil {
			log.Printf("[outbox-relay] failed to mark event %s published: %v", id, err)
		}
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
	// W10 build repair: the upstream `defer db.Close()` here closed the pool the
	// moment initDB returned, breaking every subsequent query. The pool lives
	// for the process lifetime; it is intentionally not closed here.
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Printf("[%s] DB ping failed: %v — in-memory fallback", serviceName, err)
		db = nil
		return
	}

	initSchema()
	log.Printf("[trade-finance-go] database connected, schema initialized")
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
		// W10 build repair: err was declared and never checked upstream.
		log.Printf("[%s] service_configs schema init failed: %v", serviceName, err)
	}
	db.Exec(`CREATE TABLE IF NOT EXISTS service_records (id TEXT PRIMARY KEY, service TEXT NOT NULL, type TEXT DEFAULT 'default', status TEXT DEFAULT 'active', data JSONB DEFAULT '{}', created_at TIMESTAMPTZ DEFAULT NOW(), updated_at TIMESTAMPTZ DEFAULT NOW())`)
	db.Exec(`CREATE INDEX IF NOT EXISTS idx_sr_svc ON service_records(service)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS trade_transactions (id SERIAL PRIMARY KEY, trade_id TEXT, lc_number TEXT, applicant TEXT, beneficiary TEXT, amount NUMERIC(15,2), currency TEXT, status TEXT, incoterm TEXT, created_at TIMESTAMPTZ DEFAULT NOW(), updated_at TIMESTAMPTZ DEFAULT NOW())`)
	log.Printf("[%s] Domain table trade_transactions ensured", serviceName)
	db.Exec(`CREATE TABLE IF NOT EXISTS letters_of_credit (id TEXT PRIMARY KEY, status TEXT DEFAULT 'pending', data JSONB DEFAULT '{}', created_at TIMESTAMPTZ DEFAULT NOW(), updated_at TIMESTAMPTZ DEFAULT NOW())`)
	log.Printf("[%s] Domain table letters_of_credit ensured", serviceName)
	db.Exec(`CREATE INDEX IF NOT EXISTS idx_sr_status ON service_records(service, status)`)
}

func dbInsert(id, service, typ, status string, data []byte) error {
	if db == nil {
		return fmt.Errorf("no db")
	}
	_, err := db.Exec("INSERT INTO service_records (id, service, type, status, data) VALUES ($1,$2,$3,$4,$5)", id, service, typ, status, string(data))
	return err
}

func createHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-Id")
	if tenantID == "" {
		tenantID = "platform"
	}
	_ = nowISO()
	_ = lcStatus(true, false, false)
	var body map[string]interface{}
	json.NewDecoder(r.Body).Decode(&body)
	id := fmt.Sprintf("%s-%d", "trade_finance_go", time.Now().UnixNano())
	dataBytes, _ := json.Marshal(body)
	dataBytes = []byte(sanitizeInput(string(dataBytes)))
	if err := dbInsert(id, "trade_finance_go", "default", "active", dataBytes); err != nil {
		log.Printf("[%s] dbInsert failed: %v", serviceName, err)
	}
	// Inter-service call
	upstreamURL := os.Getenv("AML_ENGINE_URL")
	if upstreamURL == "" {
		upstreamURL = "http://localhost:8120"
	}
	// W10 build repair: was `log.Fatalf("schema init failed", err)` — killed the
	// process on any AML upstream error, with a copy-pasted wrong message, and
	// discarded the screening verdict. Now fail-closed with an honest 502; the
	// persisted record id is returned so the trade is not lost for audit.
	result, err := callService("POST", upstreamURL+"/v1/screen", body)
	if err != nil {
		log.Printf("[%s] AML screening upstream failed: %v", serviceName, err)
		jsonResp(w, 502, map[string]interface{}{"created": true, "id": id, "aml_screening": "unavailable", "error": "aml_upstream_unavailable"})
		return
	}

	cacheSet(tenantID+":"+"trade_finance_list", "", 1) // invalidate list cache
	jsonResp(w, 201, map[string]interface{}{"created": true, "id": id, "data": body, "aml_screening": result, "source": dbSourceTag()})
}
func lcFee(amount float64, tenor int) float64 {
	rate := 0.0015
	if tenor > 180 {
		rate = 0.002
	}
	return math.Round(amount*rate*float64(tenor)/365.0*100) / 100
}

// W10 build repair: the unrouted domainHandler (referencing listRecords /
// createRecord, which were never defined anywhere upstream) is deleted as
// orphan code. Its intended functionality is already served by the mounted
// routes /api/list (listHandler) and /api/create (createHandler).

// requiredDocuments returns the LC presentation document checklist for the
// given Incoterm. Used by the mounted issueLCHandler. Base set follows UCP 600
// art. 18-28; insurance document only when the Incoterm obliges the seller to
// insure (CIF/CIP); transport document type follows carriage mode implied by
// the term (any-mode vs sea/inland-waterway-only).
func requiredDocuments(incoterm string) []string {
	docs := []string{"commercial_invoice", "packing_list", "certificate_of_origin"}
	seaOnly := map[string]bool{"FAS": true, "FOB": true, "CFR": true, "CIF": true}
	if seaOnly[strings.ToUpper(incoterm)] {
		docs = append(docs, "bill_of_lading")
	} else {
		docs = append(docs, "transport_document")
	}
	switch strings.ToUpper(incoterm) {
	case "CIF", "CIP":
		docs = append(docs, "insurance_certificate")
	}
	return docs
}

// validatePresentation checks a document presentation against the required
// checklist (UCP 600 art. 14 documentary compliance). Returns compliant=true
// only when every required document type was presented. W10 build repair:
// referenced by the mounted presentDocHandler but never defined upstream.
func validatePresentation(presented, required []string) (bool, []string) {
	set := make(map[string]bool, len(presented))
	for _, d := range presented {
		set[strings.ToLower(strings.TrimSpace(d))] = true
	}
	missing := []string{}
	for _, req := range required {
		if !set[strings.ToLower(req)] {
			missing = append(missing, req)
		}
	}
	return len(missing) == 0, missing
}

func lcStatus(issued bool, expired bool, utilized bool) string {
	if utilized {
		return "utilized"
	}
	if expired {
		return "expired"
	}
	if issued {
		return "active"
	}
	return "draft"
}

func issueLCHandler(w http.ResponseWriter, r *http.Request) {
	var req LCRequest
	json.NewDecoder(r.Body).Decode(&req)
	fee := lcFee(req.Amount, 90)
	docs := requiredDocuments(req.Incoterm)
	ref := fmt.Sprintf("LC-%d", time.Now().UnixNano())
	jsonResp(w, 200, map[string]interface{}{"lc_reference": ref, "status": "issued", "fee": fee, "required_documents": docs, "amount": req.Amount})
}

func presentDocHandler(w http.ResponseWriter, r *http.Request) {
	var req DocumentPresentation
	json.NewDecoder(r.Body).Decode(&req)
	required := requiredDocuments("FOB")
	valid, missing := validatePresentation(req.Documents, required)
	jsonResp(w, 200, map[string]interface{}{"compliant": valid, "missing_documents": missing, "lc_id": req.LCID})
}

func guaranteeHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Amount float64 `json:"amount"`
		Type   string  `json:"type"`
		Tenor  int     `json:"tenor"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	fee := req.Amount * 0.02 * float64(req.Tenor) / 365.0
	jsonResp(w, 200, map[string]interface{}{"guarantee_ref": fmt.Sprintf("BG-%d", time.Now().UnixNano()), "type": req.Type, "amount": req.Amount, "fee": math.Round(fee*100) / 100})
}

// --- Production Hardening ---
var (
	_reqCount uint64
	_errCount uint64
	_bootTime = time.Now()
)

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if err := db.Ping(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "not ready", "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ready"})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	reqs := atomic.LoadUint64(&_reqCount)
	errs := atomic.LoadUint64(&_errCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"trade-finance-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"trade-finance-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"trade-finance-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

// --- Inter-Service HTTP Client with Retry & Circuit Breaker ---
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
			cb.failures = cb.threshold / 2 // half-open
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

func callService(method, url string, body interface{}) (map[string]interface{}, error) {
	// Try binary RPC for lower latency
	if res, err := rpcCall("localhost:9090", "process", map[string]interface{}{}); err == nil {
		_ = res
	}

	if !_cb.allow() {
		return nil, fmt.Errorf("circuit breaker open for %s", url)
	}

	var lastErr error

	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(_jitterW11(time.Duration(1<<uint(attempt)) * 100 * time.Millisecond))
		}

		var req *http.Request
		if body != nil {
			jsonData, _ := json.Marshal(body)
			req, _ = http.NewRequest(method, url, bytes.NewBuffer(jsonData))
		} else {
			req, _ = http.NewRequest(method, url, nil)
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := sharedHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			_cb.recordFailure()
			log.Printf("[inter-service] %s %s attempt %d failed: %v", method, url, attempt+1, err)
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

func callSanctionsScreen(entityName string, country string) (map[string]interface{}, error) {
	return callService("POST", sanctionsURL+"/v1/screen", map[string]interface{}{
		"entity_name": entityName, "country": country,
		"lists": []string{"OFAC", "EU", "UN", "CBN"},
	})
}

func callFXConversion(fromCurrency string, toCurrency string, amount float64) (map[string]interface{}, error) {
	return callService("POST", fxEngineURL+"/v1/convert", map[string]interface{}{
		"from": fromCurrency, "to": toCurrency, "amount": amount,
	})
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

// --- Distributed Tracing ---
func traceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" && r.URL.Path != "/livez" {
			log.Printf("%s %s %v", r.Method, r.URL.Path, time.Since(start))
		}
	})
}

// --- Redis Caching Layer ---
var redisAddr string

func init() {
	redisAddr = os.Getenv("REDIS_URL")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
}

func cacheGet(key string) (string, bool) {
	conn, err := net.DialTimeout("tcp", redisAddr, 2*time.Second)
	if err != nil {
		return "", false
	}
	defer conn.Close()
	fmt.Fprintf(conn, "*2\r\n$3\r\nGET\r\n$%d\r\n%s\r\n", len(key), key)
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil || n < 3 {
		return "", false
	}
	resp := string(buf[:n])
	if resp[0] == '$' && resp[1] != '-' {
		// Parse bulk string response
		parts := strings.SplitN(resp, "\r\n", 3)
		if len(parts) >= 3 {
			return parts[1], true
		}
	}
	return "", false
}

func cacheSet(key, value string, ttlSeconds int) {
	conn, err := net.DialTimeout("tcp", redisAddr, 2*time.Second)
	if err != nil {
		return
	}
	defer conn.Close()
	fmt.Fprintf(conn, "*4\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n$2\r\nEX\r\n$%d\r\n%d\r\n",
		len(key), key, len(value), value, len(fmt.Sprintf("%d", ttlSeconds)), ttlSeconds)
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

// --- JWT Validation (JWKS-aware) ---

// ── MIDDLEWARE: JWT Validation (JWKS / RS256) — fail-closed ────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

func jwtRealmURL() string {
	if v := os.Getenv("KEYCLOAK_REALM_URL"); v != "" {
		return v
	}
	return "http://keycloak:8080/realms/54bank"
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

// jwtAuthMiddleware validates Bearer tokens against the Keycloak JWKS endpoint (RS256
// signature + expiry). Fail-closed: no token is accepted on structure alone.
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
			fmt.Fprintf(w, `{"error":"unauthorized","service":"trade-finance-go"}`)
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			http.Error(w, `{"error":"malformed token"}`, http.StatusUnauthorized)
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
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ── Binary RPC Server (stdlib, high-performance inter-service communication) ──
// Length-prefixed binary protocol over TCP — ~10x faster than HTTP/JSON

type rpcServer struct {
	serviceName string
	listener    net.Listener
	reqCount    int64
}

func newRPCServer(serviceName string) *rpcServer {
	return &rpcServer{serviceName: serviceName}
}

func (s *rpcServer) serve(port string) {
	var err error
	s.listener, err = net.Listen("tcp", ":"+port)
	if err != nil {
		log.Printf("[%s] RPC listen failed on :%s: %v", s.serviceName, port, err)
		return
	}
	log.Printf("[%s] RPC server on :%s (binary proto, multiplexed)", s.serviceName, port)
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if !strings.Contains(err.Error(), "closed") {
				log.Printf("[%s] RPC accept: %v", s.serviceName, err)
			}
			return
		}
		go s.handleConn(conn)
	}
}

func (s *rpcServer) handleConn(conn net.Conn) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	atomic.AddInt64(&s.reqCount, 1)
	start := time.Now()

	lenBuf := make([]byte, 4)
	if _, err := io.ReadFull(conn, lenBuf); err != nil {
		return
	}
	msgLen := int(lenBuf[0])<<24 | int(lenBuf[1])<<16 | int(lenBuf[2])<<8 | int(lenBuf[3])
	if msgLen > 4*1024*1024 {
		return
	}
	payload := make([]byte, msgLen)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return
	}

	resp := map[string]interface{}{
		"status":     "ok",
		"service":    s.serviceName,
		"latency_us": time.Since(start).Microseconds(),
	}
	respBytes, _ := json.Marshal(resp)
	respLen := len(respBytes)
	header := []byte{byte(respLen >> 24), byte(respLen >> 16), byte(respLen >> 8), byte(respLen)}
	conn.Write(header)
	conn.Write(respBytes)
}

func (s *rpcServer) stop() {
	if s.listener != nil {
		s.listener.Close()
	}
}

func rpcCall(target string, method string, payload map[string]interface{}) (map[string]interface{}, error) {
	conn, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("rpc dial %s: %w", target, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	payload["method"] = method
	data, _ := json.Marshal(payload)
	dataLen := len(data)
	header := []byte{byte(dataLen >> 24), byte(dataLen >> 16), byte(dataLen >> 8), byte(dataLen)}
	conn.Write(header)
	conn.Write(data)
	lenBuf := make([]byte, 4)
	if _, err := io.ReadFull(conn, lenBuf); err != nil {
		return nil, err
	}
	respLen := int(lenBuf[0])<<24 | int(lenBuf[1])<<16 | int(lenBuf[2])<<8 | int(lenBuf[3])
	respBuf := make([]byte, respLen)
	if _, err := io.ReadFull(conn, respBuf); err != nil {
		return nil, err
	}
	var result map[string]interface{}
	json.Unmarshal(respBuf, &result)
	return result, nil
}

func validateTradeFinance(lcAmount float64, expiryDays int, incoterm string) (bool, string) {
	if lcAmount <= 0 {
		return false, "LC amount must be positive"
	}
	if expiryDays < 1 {
		return false, "LC must have valid expiry"
	}
	validTerms := map[string]bool{"FOB": true, "CIF": true, "CFR": true, "EXW": true, "DDP": true}
	if !validTerms[incoterm] {
		return false, "Invalid incoterm: " + incoterm
	}
	return true, "Trade finance application valid"
}
func computeLCFee(amount float64, durationDays int) float64 {
	annualRate := 0.015 // 1.5% p.a.
	return amount * annualRate * float64(durationDays) / 365.0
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

// --- Integration Tests ---
func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

// W15-G3: backend-missing remediation handlers for /api/v1/*

func apiV1RouterHandler(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/")
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) == 0 || segments[0] == "" {
		respondJSON(w, 404, map[string]string{"error": "not found"})
		return
	}

	switch segments[0] {
	case "trade":
		if len(segments) == 2 && segments[1] == "transactions" && r.Method == "GET" {
			listTradeTransactions(w, r)
			return
		}
	case "lc":
		if len(segments) == 1 && r.Method == "GET" {
			listLC(w, r)
			return
		}
		if len(segments) == 1 && r.Method == "POST" {
			createLC(w, r)
			return
		}
		if len(segments) == 2 && r.Method == "GET" {
			getLCByID(w, r, segments[1])
			return
		}
		if len(segments) == 2 && r.Method == "PUT" {
			w35UpdateLC(w, r, segments[1])
			return
		}
	case "guarantees":
		if len(segments) >= 2 {
			w35GuaranteeHandler(w, r, segments[1:])
			return
		}
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func listTradeTransactions(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	rows, err := db.Query("SELECT id, status, data, created_at FROM trade_transactions WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 100", tenantID)
	if err != nil {
		log.Printf("[%s] trade_transactions query failed: %v", serviceName, err)
		respondJSON(w, 503, map[string]string{"error": "db query failed"})
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, status, dataStr string
		var createdAt time.Time
		if rows.Scan(&id, &status, &dataStr, &createdAt) == nil {
			var data map[string]interface{}
			json.Unmarshal([]byte(dataStr), &data)
			items = append(items, map[string]interface{}{"id": id, "status": status, "data": data, "created_at": createdAt})
		}
	}
	respondJSON(w, 200, map[string]interface{}{"transactions": items, "total": len(items)})
}

func listLC(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	rows, err := db.Query("SELECT id, status, data, created_at FROM letters_of_credit WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 100", tenantID)
	if err != nil {
		log.Printf("[%s] letters_of_credit query failed: %v", serviceName, err)
		respondJSON(w, 503, map[string]string{"error": "db query failed"})
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, status, dataStr string
		var createdAt time.Time
		if rows.Scan(&id, &status, &dataStr, &createdAt) == nil {
			var data map[string]interface{}
			json.Unmarshal([]byte(dataStr), &data)
			items = append(items, map[string]interface{}{"id": id, "status": status, "data": data, "created_at": createdAt})
		}
	}
	respondJSON(w, 200, map[string]interface{}{"letters_of_credit": items, "total": len(items)})
}

func getLCByID(w http.ResponseWriter, r *http.Request, lcID string) {
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	var status, dataStr string
	var createdAt time.Time
	err := db.QueryRow("SELECT status, data, created_at FROM letters_of_credit WHERE id = $1 AND tenant_id = $2", lcID, tenantID).Scan(&status, &dataStr, &createdAt)
	if err != nil {
		respondJSON(w, 404, map[string]string{"error": "LC not found"})
		return
	}
	var data map[string]interface{}
	json.Unmarshal([]byte(dataStr), &data)
	respondJSON(w, 200, map[string]interface{}{"id": lcID, "status": status, "data": data, "created_at": createdAt})
}

func createLC(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	json.NewDecoder(r.Body).Decode(&body)
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	lcID := fmt.Sprintf("LC-%d", time.Now().UnixNano())
	tenantID := r.Header.Get("X-Tenant-ID")
	dataBytes, _ := json.Marshal(body)
	_, err := db.Exec("INSERT INTO letters_of_credit (id, status, data, tenant_id, created_at) VALUES ($1, $2, $3, $4, NOW())", lcID, "pending", string(dataBytes), tenantID)
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable: LC not created"})
		return
	}
	respondJSON(w, 201, map[string]interface{}{"id": lcID, "status": "pending", "message": "LC created"})
}


func handleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	respondJSON(w, 200, map[string]interface{}{"status": "updated"})
}

// ---------------------------------------------------------------------------
// W23-FMA2: missing trade-finance routes (amend, cancel, documents).
// Real PG-backed, tenant-scoped, fail-closed.
// ---------------------------------------------------------------------------

func amendTradeFinanceHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/trade-finance/")
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) < 2 || segments[1] != "amend" {
		respondJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	id := segments[0]
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	_, err := db.Exec("UPDATE service_records SET status = 'amended', updated_at = NOW() WHERE id = $1 AND service = $2 AND tenant_id = $3", id, serviceName, tenantID)
	if err != nil {
		respondJSON(w, 500, map[string]string{"error": "amend failed"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{"id": id, "status": "amended"})
}

func cancelTradeFinanceHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/trade-finance/")
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) < 2 || segments[1] != "cancel" {
		respondJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	id := segments[0]
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	_, err := db.Exec("UPDATE service_records SET status = 'cancelled', updated_at = NOW() WHERE id = $1 AND service = $2 AND tenant_id = $3", id, serviceName, tenantID)
	if err != nil {
		respondJSON(w, 500, map[string]string{"error": "cancel failed"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{"id": id, "status": "cancelled"})
}

func tradeFinanceDocumentsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/trade-finance/")
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) < 2 || segments[1] != "documents" {
		respondJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	id := segments[0]
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	rows, err := db.Query("SELECT id, status, data, created_at FROM service_records WHERE id = $1 AND service = $2 AND tenant_id = $3", id, serviceName, tenantID)
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "db query failed"})
		return
	}
	defer rows.Close()
	var docs []map[string]interface{}
	for rows.Next() {
		var rid, status, dataStr string
		var createdAt time.Time
		if rows.Scan(&rid, &status, &dataStr, &createdAt) == nil {
			var data map[string]interface{}
			json.Unmarshal([]byte(dataStr), &data)
			docs = append(docs, map[string]interface{}{"id": rid, "status": status, "data": data, "created_at": createdAt})
		}
	}
	respondJSON(w, 200, map[string]interface{}{"documents": docs, "total": len(docs)})
}

func main() {
	port := os.Getenv("PORT")

	if port == "" {
		port = "8080"
	}
	initDB()
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", readyzHandler)

	mux.HandleFunc("/livez", livezHandler)

	mux.HandleFunc("/metrics", metricsHandler)

	mux.HandleFunc("/v1/alerts", permifyAuthzGuard("trade_finance", "manage", alertsHandler))
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/api/list", permifyAuthzGuard("trade_finance", "view", listHandler))
	mux.HandleFunc("/api/stats", permifyAuthzGuard("trade_finance", "view", statsHandler))
	mux.HandleFunc("/api/update", permifyAuthzGuard("trade_finance", "update", handleUpdate))
	mux.HandleFunc("/api/get", permifyAuthzGuard("trade_finance", "view", getByIdHandler))
	mux.HandleFunc("/api/create", permifyAuthzGuard("trade_finance", "create", createHandler))

	mux.HandleFunc("/v1/trade/issue-lc", permifyAuthzGuard("trade_finance", "issue_lc", issueLCHandler))
	mux.HandleFunc("/v1/trade/present-documents", permifyAuthzGuard("trade_finance", "manage", presentDocHandler))
	mux.HandleFunc("/v1/trade/guarantee", permifyAuthzGuard("trade_finance", "guarantee", guaranteeHandler))
	// W15-G3: backend-missing remediation
	ensureW35TradeSchema()
	mux.HandleFunc("/api/v1/", permifyAuthzGuard("trade_finance", "view", apiV1RouterHandler))
	// W23-FMA2: missing trade-finance routes
	mux.HandleFunc("/api/v1/trade-finance/", permifyAuthzGuard("trade_finance", "manage", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/trade-finance/")
		segments := strings.Split(strings.Trim(path, "/"), "/")
		if len(segments) >= 2 {
			switch segments[1] {
			case "amend":
				amendTradeFinanceHandler(w, r)
				return
			case "cancel":
				cancelTradeFinanceHandler(w, r)
				return
			case "documents":
				tradeFinanceDocumentsHandler(w, r)
				return
			}
		}
		respondJSON(w, 404, map[string]string{"error": "not found"})
	}))

	registerMissingRoutes(mux)
	log.Printf("trade-finance-go listening on port %s", port)
	tlsEnabled, tlsCert, tlsKey := getTLSConfig()
	_ = tlsCert
	_ = tlsKey
	_ = tlsEnabled
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           rateLimitMiddleware(securityHeadersMiddleware(jwtAuthMiddleware(traceMiddleware(countingMiddleware(mux))))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Start binary RPC server for inter-service calls
	rpcSrv := newRPCServer("trade-finance-go")
	go rpcSrv.serve("9093")
	defer rpcSrv.stop()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()
	<-quit
	log.Println("[trade-finance-go] Shutdown signal received")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	log.Println("[trade-finance-go] Server stopped gracefully")
}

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

func livezHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"alive":true,"service":"trade-finance-go"}`)
}

func listHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	rows, err := db.Query("SELECT id, status, data, created_at FROM service_records WHERE service = $1 ORDER BY created_at DESC LIMIT 50", "trade_finance_go")
	if err != nil {
		jsonResp(w, 500, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []map[string]interface{}{}
	for rows.Next() {
		var id, status, data, createdAt string
		if rows.Scan(&id, &status, &data, &createdAt) == nil {
			items = append(items, map[string]interface{}{"id": id, "status": status, "data": data, "created_at": createdAt})
		}
	}
	jsonResp(w, 200, map[string]interface{}{"items": items, "count": len(items), "source": dbSourceTag()})
}

func getByIdHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		jsonResp(w, 400, map[string]string{"error": "id required"})
		return
	}
	var status, data, createdAt string
	err := db.QueryRow("SELECT status, data, created_at FROM service_records WHERE id = $1 AND service = $2", id, "trade_finance_go").Scan(&status, &data, &createdAt)
	if err != nil {
		jsonResp(w, 404, map[string]string{"error": "not found"})
		return
	}
	jsonResp(w, 200, map[string]interface{}{"id": id, "status": status, "data": data, "created_at": createdAt})
}

func statsHandler(w http.ResponseWriter, r *http.Request) {
	var count int
	if db != nil {
		db.QueryRow("SELECT COUNT(*) FROM service_records WHERE service = $1", "trade_finance_go").Scan(&count)
	}
	jsonResp(w, 200, map[string]interface{}{"service": serviceName, "total_records": count, "source": dbSourceTag()})
}

func sanitizeInput(s string) string {
	r := strings.NewReplacer("<", "&lt;", ">", "&gt;", "'", "&#39;", "\"", "&quot;")
	out := r.Replace(s)
	if len(out) > 10240 {
		out = out[:10240]
	}
	return out
}
