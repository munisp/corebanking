// 54Bank Mojaloop Connector Service — Go
// Domain: Cross-Border Payments — Outbound Connector to Mojaloop Switch
// Bridges internal quote/transfer requests to the mojaloop-adapter conventions.
// Doctrine: real quote/transfer connector logic with retries + exponential
// backoff, PG-backed state, fail-closed 503 when adapter URL is missing.

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"crypto"
	"crypto/rsa"
	"crypto/sha256"

	"github.com/IBM/sarama"
	_ "github.com/lib/pq"
)

var db *sql.DB

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ─── Domain Types ───────────────────────────────────────────────────────────

type Quote struct {
	ID            string    `json:"id"`
	QuoteID       string    `json:"quoteId"`
	TransactionID string    `json:"transactionId"`
	PayerFSP      string    `json:"payerFsp"`
	PayeeFSP      string    `json:"payeeFsp"`
	Amount        string    `json:"amount"`
	Currency      string    `json:"currency"`
	Fee           string    `json:"fee,omitempty"`
	Status        string    `json:"status"` // pending, accepted, rejected, expired
	AdapterResponse json.RawMessage `json:"adapterResponse,omitempty"`
	TenantID      string    `json:"tenantId"`
	IdempotencyKey string   `json:"idempotencyKey,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type Transfer struct {
	ID             string    `json:"id"`
	TransferID     string    `json:"transferId"`
	QuoteID        string    `json:"quoteId"`
	PayerFSP       string    `json:"payerFsp"`
	PayeeFSP       string    `json:"payeeFsp"`
	Amount         string    `json:"amount"`
	Currency       string    `json:"currency"`
	Status         string    `json:"status"` // pending, committed, aborted, resolved
	Condition      string    `json:"condition,omitempty"`
	Fulfillment    string    `json:"fulfillment,omitempty"`
	AdapterResponse json.RawMessage `json:"adapterResponse,omitempty"`
	TenantID       string    `json:"tenantId"`
	IdempotencyKey string    `json:"idempotencyKey,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// ─── JWT Middleware ─────────────────────────────────────────────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

func fetchJWKS(realmURL string) {
	resp, err := http.Get(realmURL + "/protocol/openid-connect/certs")
	if err != nil {
		log.Printf("[jwt] JWKS fetch failed: %v", err)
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
		log.Printf("[jwt] JWKS decode failed: %v", err)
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
	log.Printf("[jwt] JWKS refreshed: %d keys", len(jwtCache.keys))
}

func jwtMiddleware(realmURL string, next http.Handler) http.Handler {
	go fetchJWKS(realmURL)
	go func() {
		for range time.Tick(5 * time.Minute) {
			fetchJWKS(realmURL)
		}
	}()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			http.Error(w, `{"error":"invalid token header"}`, http.StatusUnauthorized)
			return
		}
		var header struct{ Kid string `json:"kid"` }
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
				http.Error(w, `{"error":"unknown signing key"}`, http.StatusUnauthorized)
				return
			}
		}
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
		claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]interface{}
		json.Unmarshal(claimsBytes, &claims)
		if exp, ok := claims["exp"].(float64); ok && time.Now().Unix() > int64(exp) {
			http.Error(w, `{"error":"token expired"}`, http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ─── Tenant Middleware ──────────────────────────────────────────────────────

func tenantMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID := r.Header.Get("X-Tenant-ID")
		if tenantID == "" {
			tenantID = "default"
		}
		ctx := context.WithValue(r.Context(), "tenant_id", tenantID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func getTenantID(r *http.Request) string {
	if tid, ok := r.Context().Value("tenant_id").(string); ok && tid != "" {
		return tid
	}
	return "default"
}

// ─── Fail-Closed Helper ─────────────────────────────────────────────────────

func failClosed(w http.ResponseWriter, err error) {
	log.Printf("[fail-closed] %v", err)
	w.WriteHeader(http.StatusServiceUnavailable)
	json.NewEncoder(w).Encode(map[string]string{"error": "service unavailable", "detail": err.Error()})
}

// ─── Adapter Client with Retries ────────────────────────────────────────────

type AdapterClient struct {
	baseURL string
	client  *http.Client
}

func newAdapterClient() *AdapterClient {
	url := envOr("MOJALOOP_ADAPTER_URL", "")
	if url == "" {
		// Try legacy env names
		url = envOr("ADAPTER_URL", "")
	}
	return &AdapterClient{
		baseURL: url,
		client: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 50,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

func (ac *AdapterClient) checkConfigured(w http.ResponseWriter) bool {
	if ac.baseURL == "" {
		log.Printf("[fail-closed] MOJALOOP_ADAPTER_URL is not configured")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "service unavailable", "detail": "mojaloop adapter URL is not configured"})
		return false
	}
	return true
}

func (ac *AdapterClient) postWithRetry(ctx context.Context, path string, body []byte, headers map[string]string) (*http.Response, []byte, error) {
	maxRetries := 3
	baseDelay := 500 * time.Millisecond
	var lastErr error
	for i := 0; i < maxRetries; i++ {
		if i > 0 {
			delay := baseDelay * time.Duration(1<<(i-1))
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, "POST", ac.baseURL+path, bytes.NewReader(body))
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := ac.client.Do(req)
		if err != nil {
			lastErr = err
			log.Printf("[adapter] POST %s attempt %d failed: %v", path, i+1, err)
			continue
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("adapter returned %d: %s", resp.StatusCode, string(respBody))
			log.Printf("[adapter] POST %s attempt %d server error: %d", path, i+1, resp.StatusCode)
			continue
		}
		return resp, respBody, nil
	}
	return nil, nil, fmt.Errorf("adapter POST %s failed after %d retries: %w", path, maxRetries, lastErr)
}

func (ac *AdapterClient) getWithRetry(ctx context.Context, path string, headers map[string]string) (*http.Response, []byte, error) {
	maxRetries := 3
	baseDelay := 500 * time.Millisecond
	var lastErr error
	for i := 0; i < maxRetries; i++ {
		if i > 0 {
			delay := baseDelay * time.Duration(1<<(i-1))
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, "GET", ac.baseURL+path, nil)
		if err != nil {
			lastErr = err
			continue
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := ac.client.Do(req)
		if err != nil {
			lastErr = err
			log.Printf("[adapter] GET %s attempt %d failed: %v", path, i+1, err)
			continue
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("adapter returned %d: %s", resp.StatusCode, string(respBody))
			log.Printf("[adapter] GET %s attempt %d server error: %d", path, i+1, resp.StatusCode)
			continue
		}
		return resp, respBody, nil
	}
	return nil, nil, fmt.Errorf("adapter GET %s failed after %d retries: %w", path, maxRetries, lastErr)
}

var adapterClient = newAdapterClient()

// ─── Database Schema ────────────────────────────────────────────────────────

func initSchema() {
	if db == nil {
		log.Fatal("[db] not connected")
	}
	queries := []string{
		`CREATE TABLE IF NOT EXISTS quotes (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			quote_id VARCHAR(128) NOT NULL UNIQUE,
			transaction_id VARCHAR(128),
			payer_fsp VARCHAR(128) NOT NULL,
			payee_fsp VARCHAR(128) NOT NULL,
			amount VARCHAR(32) NOT NULL,
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			fee VARCHAR(32),
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			adapter_response JSONB,
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			idempotency_key VARCHAR(128),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(idempotency_key, tenant_id)
		)`,
		`CREATE TABLE IF NOT EXISTS transfers (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			transfer_id VARCHAR(128) NOT NULL UNIQUE,
			quote_id VARCHAR(128),
			payer_fsp VARCHAR(128) NOT NULL,
			payee_fsp VARCHAR(128) NOT NULL,
			amount VARCHAR(32) NOT NULL,
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			condition VARCHAR(256),
			fulfillment VARCHAR(256),
			adapter_response JSONB,
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			idempotency_key VARCHAR(128),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(idempotency_key, tenant_id)
		)`,
		`CREATE TABLE IF NOT EXISTS outbox (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			event_type VARCHAR(64) NOT NULL,
			aggregate_id VARCHAR(128) NOT NULL,
			payload JSONB NOT NULL,
			published BOOLEAN DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_quotes_tenant ON quotes(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_quotes_status ON quotes(status)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_tenant ON transfers(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_status ON transfers(status)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_quote ON transfers(quote_id)`,
	}
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			log.Printf("[schema] %v", err)
		}
	}
}

// ─── Outbox Relay (Kafka) ─────────────────────────────────────────────────

var kafkaProducer sarama.SyncProducer
var kafkaOnce sync.Once

func getKafkaProducer(brokers string) (sarama.SyncProducer, error) {
	var err error
	kafkaOnce.Do(func() {
		cfg := sarama.NewConfig()
		cfg.Producer.Return.Successes = true
		cfg.Producer.RequiredAcks = sarama.WaitForLocal
		kafkaProducer, err = sarama.NewSyncProducer(strings.Split(brokers, ","), cfg)
	})
	if err != nil {
		return nil, err
	}
	return kafkaProducer, nil
}

func startOutboxRelay(ctx context.Context, brokers string) {
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				relayOutbox(brokers)
			}
		}
	}()
}

func relayOutbox(brokers string) {
	if db == nil {
		return
	}
	producer, err := getKafkaProducer(brokers)
	if err != nil {
		log.Printf("[outbox] kafka unavailable: %v", err)
		return
	}
	rows, err := db.Query(`SELECT id, event_type, aggregate_id, payload FROM outbox WHERE published = FALSE ORDER BY created_at LIMIT 100`)
	if err != nil {
		log.Printf("[outbox] query error: %v", err)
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
		msg := &sarama.ProducerMessage{
			Topic: "mojaloop-connector.events",
			Key:   sarama.StringEncoder(aggID),
			Value: sarama.ByteEncoder(payload),
		}
		if _, _, err := producer.SendMessage(msg); err != nil {
			log.Printf("[outbox] produce failed id=%s: %v", id, err)
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		for _, id := range ids {
			db.Exec(`UPDATE outbox SET published = TRUE WHERE id = $1`, id)
		}
		log.Printf("[outbox] relayed %d events", len(ids))
	}
}

// ─── JSON Helper ────────────────────────────────────────────────────────────

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Service", "mojaloop-connector-go")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

// ─── Handlers: Quotes ───────────────────────────────────────────────────────

func createQuote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	if !adapterClient.checkConfigured(w) {
		return
	}
	var body struct {
		QuoteID       string `json:"quoteId"`
		TransactionID string `json:"transactionId"`
		PayerFSP      string `json:"payerFsp"`
		PayeeFSP      string `json:"payeeFsp"`
		Amount        string `json:"amount"`
		Currency      string `json:"currency"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.QuoteID == "" || body.PayerFSP == "" || body.PayeeFSP == "" || body.Amount == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "quoteId, payerFsp, payeeFsp, amount are required"})
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	tenantID := getTenantID(r)

	// Idempotency check
	if body.IdempotencyKey != "" {
		var existingID string
		err := db.QueryRowContext(r.Context(),
			`SELECT id FROM quotes WHERE idempotency_key = $1 AND tenant_id = $2`,
			body.IdempotencyKey, tenantID).Scan(&existingID)
		if err == nil {
			var q Quote
			err := db.QueryRowContext(r.Context(),
				`SELECT id, quote_id, transaction_id, payer_fsp, payee_fsp, amount, currency, fee, status, adapter_response, tenant_id, idempotency_key, created_at, updated_at FROM quotes WHERE id = $1`,
				existingID).Scan(&q.ID, &q.QuoteID, &q.TransactionID, &q.PayerFSP, &q.PayeeFSP, &q.Amount, &q.Currency, &q.Fee, &q.Status, &q.AdapterResponse, &q.TenantID, &q.IdempotencyKey, &q.CreatedAt, &q.UpdatedAt)
			if err == nil {
				respondJSON(w, http.StatusOK, map[string]interface{}{"id": q.ID, "quoteId": q.QuoteID, "status": q.Status, "idempotent": true})
				return
			}
		}
	}

	// Forward to adapter with retries
	adapterBody, _ := json.Marshal(body)
	headers := map[string]string{
		"X-Tenant-ID": tenantID,
		"Content-Type": "application/json",
	}
	resp, respBody, err := adapterClient.postWithRetry(r.Context(), "/v1/quotes", adapterBody, headers)
	if err != nil {
		log.Printf("[quote] adapter error: %v", err)
		// Store as pending anyway; background reconciliation can retry
	}

	var adapterResp json.RawMessage
	if respBody != nil {
		adapterResp = respBody
	}

	status := "pending"
	if resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		status = "accepted"
	}

	var id string
	err = db.QueryRowContext(r.Context(),
		`INSERT INTO quotes (quote_id, transaction_id, payer_fsp, payee_fsp, amount, currency, status, adapter_response, tenant_id, idempotency_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id`,
		body.QuoteID, body.TransactionID, body.PayerFSP, body.PayeeFSP, body.Amount, body.Currency, status, adapterResp, tenantID, body.IdempotencyKey).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}

	payload, _ := json.Marshal(map[string]interface{}{"id": id, "quoteId": body.QuoteID, "status": status})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "quote.created", body.QuoteID, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "quoteId": body.QuoteID, "status": status})
}

func getQuote(w http.ResponseWriter, r *http.Request, id string) {
	var q Quote
	var adapterResp sql.NullString
	err := db.QueryRowContext(r.Context(),
		`SELECT id, quote_id, transaction_id, payer_fsp, payee_fsp, amount, currency, fee, status, adapter_response, tenant_id, idempotency_key, created_at, updated_at FROM quotes WHERE quote_id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&q.ID, &q.QuoteID, &q.TransactionID, &q.PayerFSP, &q.PayeeFSP, &q.Amount, &q.Currency, &q.Fee, &q.Status, &adapterResp, &q.TenantID, &q.IdempotencyKey, &q.CreatedAt, &q.UpdatedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if adapterResp.Valid {
		q.AdapterResponse = json.RawMessage(adapterResp.String)
	}
	respondJSON(w, http.StatusOK, q)
}

func listQuotes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	tenantID := getTenantID(r)
	status := r.URL.Query().Get("status")
	limitStr := r.URL.Query().Get("limit")
	limit := 50
	if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 200 {
		limit = l
	}
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, quote_id, transaction_id, payer_fsp, payee_fsp, amount, currency, fee, status, tenant_id, idempotency_key, created_at, updated_at FROM quotes WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at DESC LIMIT $3`,
		tenantID, status, limit)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []Quote
	for rows.Next() {
		var q Quote
		if err := rows.Scan(&q.ID, &q.QuoteID, &q.TransactionID, &q.PayerFSP, &q.PayeeFSP, &q.Amount, &q.Currency, &q.Fee, &q.Status, &q.TenantID, &q.IdempotencyKey, &q.CreatedAt, &q.UpdatedAt); err != nil {
			continue
		}
		items = append(items, q)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"quotes": items, "count": len(items)})
}

// ─── Handlers: Transfers ────────────────────────────────────────────────────

func createTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	if !adapterClient.checkConfigured(w) {
		return
	}
	var body struct {
		TransferID     string `json:"transferId"`
		QuoteID        string `json:"quoteId"`
		PayerFSP       string `json:"payerFsp"`
		PayeeFSP       string `json:"payeeFsp"`
		Amount         string `json:"amount"`
		Currency       string `json:"currency"`
		Condition      string `json:"condition"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.TransferID == "" || body.PayerFSP == "" || body.PayeeFSP == "" || body.Amount == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "transferId, payerFsp, payeeFsp, amount are required"})
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	tenantID := getTenantID(r)

	// Idempotency check
	if body.IdempotencyKey != "" {
		var existingID string
		err := db.QueryRowContext(r.Context(),
			`SELECT id FROM transfers WHERE idempotency_key = $1 AND tenant_id = $2`,
			body.IdempotencyKey, tenantID).Scan(&existingID)
		if err == nil {
			var t Transfer
			err := db.QueryRowContext(r.Context(),
				`SELECT id, transfer_id, quote_id, payer_fsp, payee_fsp, amount, currency, status, condition, fulfillment, adapter_response, tenant_id, idempotency_key, created_at, updated_at FROM transfers WHERE id = $1`,
				existingID).Scan(&t.ID, &t.TransferID, &t.QuoteID, &t.PayerFSP, &t.PayeeFSP, &t.Amount, &t.Currency, &t.Status, &t.Condition, &t.Fulfillment, &t.AdapterResponse, &t.TenantID, &t.IdempotencyKey, &t.CreatedAt, &t.UpdatedAt)
			if err == nil {
				respondJSON(w, http.StatusOK, map[string]interface{}{"id": t.ID, "transferId": t.TransferID, "status": t.Status, "idempotent": true})
				return
			}
		}
	}

	// Forward to adapter with retries
	adapterBody, _ := json.Marshal(body)
	headers := map[string]string{
		"X-Tenant-ID": tenantID,
		"Content-Type": "application/json",
	}
	resp, respBody, err := adapterClient.postWithRetry(r.Context(), "/v1/mojaloop/transfer", adapterBody, headers)
	if err != nil {
		log.Printf("[transfer] adapter error: %v", err)
	}

	var adapterResp json.RawMessage
	if respBody != nil {
		adapterResp = respBody
	}

	status := "pending"
	if resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		status = "committed"
	} else if resp != nil && resp.StatusCode >= 400 {
		status = "aborted"
	}

	var id string
	err = db.QueryRowContext(r.Context(),
		`INSERT INTO transfers (transfer_id, quote_id, payer_fsp, payee_fsp, amount, currency, status, condition, adapter_response, tenant_id, idempotency_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id`,
		body.TransferID, body.QuoteID, body.PayerFSP, body.PayeeFSP, body.Amount, body.Currency, status, body.Condition, adapterResp, tenantID, body.IdempotencyKey).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}

	payload, _ := json.Marshal(map[string]interface{}{"id": id, "transferId": body.TransferID, "status": status})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "transfer.created", body.TransferID, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "transferId": body.TransferID, "status": status})
}

func getTransfer(w http.ResponseWriter, r *http.Request, id string) {
	var t Transfer
	var adapterResp sql.NullString
	err := db.QueryRowContext(r.Context(),
		`SELECT id, transfer_id, quote_id, payer_fsp, payee_fsp, amount, currency, status, condition, fulfillment, adapter_response, tenant_id, idempotency_key, created_at, updated_at FROM transfers WHERE transfer_id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&t.ID, &t.TransferID, &t.QuoteID, &t.PayerFSP, &t.PayeeFSP, &t.Amount, &t.Currency, &t.Status, &t.Condition, &t.Fulfillment, &adapterResp, &t.TenantID, &t.IdempotencyKey, &t.CreatedAt, &t.UpdatedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if adapterResp.Valid {
		t.AdapterResponse = json.RawMessage(adapterResp.String)
	}
	respondJSON(w, http.StatusOK, t)
}

func listTransfers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	tenantID := getTenantID(r)
	status := r.URL.Query().Get("status")
	limitStr := r.URL.Query().Get("limit")
	limit := 50
	if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 200 {
		limit = l
	}
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, transfer_id, quote_id, payer_fsp, payee_fsp, amount, currency, status, condition, fulfillment, tenant_id, idempotency_key, created_at, updated_at FROM transfers WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at DESC LIMIT $3`,
		tenantID, status, limit)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []Transfer
	for rows.Next() {
		var t Transfer
		if err := rows.Scan(&t.ID, &t.TransferID, &t.QuoteID, &t.PayerFSP, &t.PayeeFSP, &t.Amount, &t.Currency, &t.Status, &t.Condition, &t.Fulfillment, &t.TenantID, &t.IdempotencyKey, &t.CreatedAt, &t.UpdatedAt); err != nil {
			continue
		}
		items = append(items, t)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"transfers": items, "count": len(items)})
}

// ─── Health / Readiness / Metrics ───────────────────────────────────────────

func healthHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "healthy",
		"service": "mojaloop-connector-go",
		"version": "1.0.0",
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if err := db.Ping(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "not ready", "error": err.Error()})
		return
	}
	if adapterClient.baseURL == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "not ready", "error": "adapter URL not configured"})
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	var quoteCount, transferCount int
	db.QueryRow(`SELECT COUNT(*) FROM quotes`).Scan(&quoteCount)
	db.QueryRow(`SELECT COUNT(*) FROM transfers`).Scan(&transferCount)
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"service":   "mojaloop-connector-go",
		"quotes":    quoteCount,
		"transfers": transferCount,
	})
}

// ─── Router ─────────────────────────────────────────────────────────────────

func router() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) { respondJSON(w, 200, map[string]string{"status": "alive"}) })
	mux.HandleFunc("/metrics", metricsHandler)

	mux.HandleFunc("/api/v1/quotes", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listQuotes(w, r)
		case http.MethodPost:
			createQuote(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/api/v1/quotes/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/quotes/")
		if strings.Contains(id, "/") {
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if r.Method == http.MethodGet {
			getQuote(w, r, id)
		} else {
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	mux.HandleFunc("/api/v1/transfers", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listTransfers(w, r)
		case http.MethodPost:
			createTransfer(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/api/v1/transfers/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/transfers/")
		if strings.Contains(id, "/") {
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if r.Method == http.MethodGet {
			getTransfer(w, r, id)
		} else {
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	return mux
}

// ─── Logging / CORS ─────────────────────────────────────────────────────────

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
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-User-ID, X-Request-ID")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ─── Main ───────────────────────────────────────────────────────────────────

func main() {
	dbName := "mojaloop_connector_go"
	defaultURL := fmt.Sprintf("postgres://postgres:postgres@localhost:5432/%s", dbName)
	databaseURL := envOr("DATABASE_URL", defaultURL)
	var err error
	db, err = sql.Open("postgres", databaseURL)
	if err != nil {
		log.Fatalf("[db] open failed: %v", err)
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		log.Printf("[db] ping failed (will retry): %v", err)
	}
	initSchema()

	realmURL := envOr("KEYCLOAK_REALM_URL", "http://keycloak:8080/realms/54bank")
	kafkaBrokers := envOr("KAFKA_BROKERS", "localhost:9092")
	port := envOr("PORT", "8586")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startOutboxRelay(ctx, kafkaBrokers)

	handler := jwtMiddleware(realmURL, tenantMiddleware(corsMiddleware(loggingMiddleware(router()))))
	server := &http.Server{
		Addr:         ":" + port,
		Handler:      handler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Printf("[mojaloop-connector-go] listening on :%s (adapter=%s)", port, adapterClient.baseURL)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("[mojaloop-connector-go] shutting down...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	server.Shutdown(shutdownCtx)
	if db != nil {
		db.Close()
	}
	log.Println("[mojaloop-connector-go] stopped")
}
