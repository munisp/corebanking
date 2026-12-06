// 54Bank Mojaloop PISP Service — Go
// Domain: Cross-Border Payments — Third-Party Payment Initiation
// Provides: payment request flows, consent management, transfer initiation
// Doctrine: PG-backed state machines, idempotency on mutating paths,
// fail-closed 503 on DB errors, x-tenant-id scoping.

package main

import (
	"context"
	"database/sql"
	"encoding/base64"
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

// PaymentRequest — initiated by the PISP on behalf of the user
type PaymentRequest struct {
	ID             string    `json:"id"`
	RequestID      string    `json:"requestId"`
	PayerID        string    `json:"payerId"`
	PayeeID        string    `json:"payeeId"`
	Amount         string    `json:"amount"`
	Currency       string    `json:"currency"`
	Scenario       string    `json:"scenario"`
	Status         string    `json:"status"` // initiated, pending, authorized, rejected, expired
	AuthToken      string    `json:"authToken,omitempty"`
	TenantID       string    `json:"tenantId"`
	IdempotencyKey string    `json:"idempotencyKey,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// Consent — user authorization for the PISP to act on their behalf
type Consent struct {
	ID             string    `json:"id"`
	ConsentID      string    `json:"consentId"`
	RequestID      string    `json:"requestId"`
	UserID         string    `json:"userId"`
	Scopes         string    `json:"scopes"` // comma-separated e.g. "accounts.read,transfers.write"
	Status         string    `json:"status"` // pending, authorized, revoked, expired
	AuthToken      string    `json:"authToken,omitempty"`
	TenantID       string    `json:"tenantId"`
	IdempotencyKey string    `json:"idempotencyKey,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// PISPTransfer — transfer initiated after consent is authorized
type PISPTransfer struct {
	ID             string    `json:"id"`
	TransferID     string    `json:"transferId"`
	ConsentID      string    `json:"consentId"`
	RequestID      string    `json:"requestId"`
	PayerFSP       string    `json:"payerFsp"`
	PayeeFSP       string    `json:"payeeFsp"`
	Amount         string    `json:"amount"`
	Currency       string    `json:"currency"`
	Status         string    `json:"status"` // pending, committed, aborted, resolved
	Condition      string    `json:"condition,omitempty"`
	Fulfillment    string    `json:"fulfillment,omitempty"`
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

// ─── Database Schema ────────────────────────────────────────────────────────

func initSchema() {
	if db == nil {
		log.Fatal("[db] not connected")
	}
	queries := []string{
		`CREATE TABLE IF NOT EXISTS pisp_requests (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			request_id VARCHAR(128) NOT NULL UNIQUE,
			payer_id VARCHAR(128) NOT NULL,
			payee_id VARCHAR(128) NOT NULL,
			amount VARCHAR(32) NOT NULL,
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			scenario VARCHAR(64),
			status VARCHAR(16) NOT NULL DEFAULT 'initiated',
			auth_token VARCHAR(256),
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			idempotency_key VARCHAR(128),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(idempotency_key, tenant_id)
		)`,
		`CREATE TABLE IF NOT EXISTS pisp_consents (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			consent_id VARCHAR(128) NOT NULL UNIQUE,
			request_id VARCHAR(128) NOT NULL,
			user_id VARCHAR(128) NOT NULL,
			scopes VARCHAR(256) NOT NULL DEFAULT 'accounts.read,transfers.write',
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			auth_token VARCHAR(256),
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			idempotency_key VARCHAR(128),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(idempotency_key, tenant_id)
		)`,
		`CREATE TABLE IF NOT EXISTS pisp_transfers (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			transfer_id VARCHAR(128) NOT NULL UNIQUE,
			consent_id VARCHAR(128) NOT NULL,
			request_id VARCHAR(128),
			payer_fsp VARCHAR(128) NOT NULL,
			payee_fsp VARCHAR(128) NOT NULL,
			amount VARCHAR(32) NOT NULL,
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			condition VARCHAR(256),
			fulfillment VARCHAR(256),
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
		`CREATE INDEX IF NOT EXISTS idx_pisp_requests_tenant ON pisp_requests(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_pisp_requests_status ON pisp_requests(status)`,
		`CREATE INDEX IF NOT EXISTS idx_pisp_consents_tenant ON pisp_consents(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_pisp_consents_status ON pisp_consents(status)`,
		`CREATE INDEX IF NOT EXISTS idx_pisp_transfers_tenant ON pisp_transfers(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_pisp_transfers_status ON pisp_transfers(status)`,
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
			Topic: "mojaloop-pisp.events",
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
	w.Header().Set("X-Service", "mojaloop-pisp-go")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

// ─── State Machine Validators ───────────────────────────────────────────────

func validPaymentRequestTransition(from, to string) bool {
	allowed := map[string][]string{
		"initiated": {"pending", "authorized", "rejected", "expired"},
		"pending":   {"authorized", "rejected", "expired"},
		"authorized": {"expired"},
		"rejected":  {},
		"expired":   {},
	}
	for _, a := range allowed[from] {
		if a == to {
			return true
		}
	}
	return false
}

func validConsentTransition(from, to string) bool {
	allowed := map[string][]string{
		"pending":   {"authorized", "revoked", "expired"},
		"authorized": {"revoked", "expired"},
		"revoked":   {},
		"expired":   {},
	}
	for _, a := range allowed[from] {
		if a == to {
			return true
		}
	}
	return false
}

func validTransferTransition(from, to string) bool {
	allowed := map[string][]string{
		"pending":   {"committed", "aborted", "resolved"},
		"committed": {"resolved"},
		"aborted":   {},
		"resolved":  {},
	}
	for _, a := range allowed[from] {
		if a == to {
			return true
		}
	}
	return false
}

// ─── Handlers: Payment Requests ─────────────────────────────────────────────

func createPaymentRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		RequestID      string `json:"requestId"`
		PayerID        string `json:"payerId"`
		PayeeID        string `json:"payeeId"`
		Amount         string `json:"amount"`
		Currency       string `json:"currency"`
		Scenario       string `json:"scenario"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.RequestID == "" || body.PayerID == "" || body.PayeeID == "" || body.Amount == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "requestId, payerId, payeeId, amount are required"})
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
			`SELECT id FROM pisp_requests WHERE idempotency_key = $1 AND tenant_id = $2`,
			body.IdempotencyKey, tenantID).Scan(&existingID)
		if err == nil {
			var pr PaymentRequest
			err := db.QueryRowContext(r.Context(),
				`SELECT id, request_id, payer_id, payee_id, amount, currency, scenario, status, auth_token, tenant_id, idempotency_key, created_at, updated_at FROM pisp_requests WHERE id = $1`,
				existingID).Scan(&pr.ID, &pr.RequestID, &pr.PayerID, &pr.PayeeID, &pr.Amount, &pr.Currency, &pr.Scenario, &pr.Status, &pr.AuthToken, &pr.TenantID, &pr.IdempotencyKey, &pr.CreatedAt, &pr.UpdatedAt)
			if err == nil {
				respondJSON(w, http.StatusOK, map[string]interface{}{"id": pr.ID, "requestId": pr.RequestID, "status": pr.Status, "idempotent": true})
				return
			}
		}
	}

	var id string
	err := db.QueryRowContext(r.Context(),
		`INSERT INTO pisp_requests (request_id, payer_id, payee_id, amount, currency, scenario, status, tenant_id, idempotency_key) VALUES ($1, $2, $3, $4, $5, $6, 'initiated', $7, $8) RETURNING id`,
		body.RequestID, body.PayerID, body.PayeeID, body.Amount, body.Currency, body.Scenario, tenantID, body.IdempotencyKey).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "requestId": body.RequestID, "status": "initiated"})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "pisp_request.created", body.RequestID, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "requestId": body.RequestID, "status": "initiated"})
}

func getPaymentRequest(w http.ResponseWriter, r *http.Request, id string) {
	var pr PaymentRequest
	err := db.QueryRowContext(r.Context(),
		`SELECT id, request_id, payer_id, payee_id, amount, currency, scenario, status, auth_token, tenant_id, idempotency_key, created_at, updated_at FROM pisp_requests WHERE request_id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&pr.ID, &pr.RequestID, &pr.PayerID, &pr.PayeeID, &pr.Amount, &pr.Currency, &pr.Scenario, &pr.Status, &pr.AuthToken, &pr.TenantID, &pr.IdempotencyKey, &pr.CreatedAt, &pr.UpdatedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	respondJSON(w, http.StatusOK, pr)
}

func listPaymentRequests(w http.ResponseWriter, r *http.Request) {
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
		`SELECT id, request_id, payer_id, payee_id, amount, currency, scenario, status, auth_token, tenant_id, idempotency_key, created_at, updated_at FROM pisp_requests WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at DESC LIMIT $3`,
		tenantID, status, limit)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []PaymentRequest
	for rows.Next() {
		var pr PaymentRequest
		if err := rows.Scan(&pr.ID, &pr.RequestID, &pr.PayerID, &pr.PayeeID, &pr.Amount, &pr.Currency, &pr.Scenario, &pr.Status, &pr.AuthToken, &pr.TenantID, &pr.IdempotencyKey, &pr.CreatedAt, &pr.UpdatedAt); err != nil {
			continue
		}
		items = append(items, pr)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"paymentRequests": items, "count": len(items)})
}

func updatePaymentRequestStatus(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT/PATCH required"})
		return
	}
	var body struct {
		Status    string `json:"status"`
		AuthToken string `json:"authToken"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.Status == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "status is required"})
		return
	}
	tenantID := getTenantID(r)

	// Get current status
	var currentStatus string
	err := db.QueryRowContext(r.Context(),
		`SELECT status FROM pisp_requests WHERE request_id = $1 AND tenant_id = $2`,
		id, tenantID).Scan(&currentStatus)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if !validPaymentRequestTransition(currentStatus, body.Status) {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid state transition from %s to %s", currentStatus, body.Status)})
		return
	}

	res, err := db.ExecContext(r.Context(),
		`UPDATE pisp_requests SET status = $1, auth_token = $2, updated_at = NOW() WHERE request_id = $3 AND tenant_id = $4`,
		body.Status, body.AuthToken, id, tenantID)
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"requestId": id, "status": body.Status})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "pisp_request.updated", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"requestId": id, "status": body.Status})
}

// ─── Handlers: Consents ─────────────────────────────────────────────────────

func createConsent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		ConsentID      string `json:"consentId"`
		RequestID      string `json:"requestId"`
		UserID         string `json:"userId"`
		Scopes         string `json:"scopes"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.ConsentID == "" || body.RequestID == "" || body.UserID == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "consentId, requestId, userId are required"})
		return
	}
	if body.Scopes == "" {
		body.Scopes = "accounts.read,transfers.write"
	}
	tenantID := getTenantID(r)

	// Idempotency check
	if body.IdempotencyKey != "" {
		var existingID string
		err := db.QueryRowContext(r.Context(),
			`SELECT id FROM pisp_consents WHERE idempotency_key = $1 AND tenant_id = $2`,
			body.IdempotencyKey, tenantID).Scan(&existingID)
		if err == nil {
			var c Consent
			err := db.QueryRowContext(r.Context(),
				`SELECT id, consent_id, request_id, user_id, scopes, status, auth_token, tenant_id, idempotency_key, created_at, updated_at FROM pisp_consents WHERE id = $1`,
				existingID).Scan(&c.ID, &c.ConsentID, &c.RequestID, &c.UserID, &c.Scopes, &c.Status, &c.AuthToken, &c.TenantID, &c.IdempotencyKey, &c.CreatedAt, &c.UpdatedAt)
			if err == nil {
				respondJSON(w, http.StatusOK, map[string]interface{}{"id": c.ID, "consentId": c.ConsentID, "status": c.Status, "idempotent": true})
				return
			}
		}
	}

	var id string
	err := db.QueryRowContext(r.Context(),
		`INSERT INTO pisp_consents (consent_id, request_id, user_id, scopes, status, tenant_id, idempotency_key) VALUES ($1, $2, $3, $4, 'pending', $5, $6) RETURNING id`,
		body.ConsentID, body.RequestID, body.UserID, body.Scopes, tenantID, body.IdempotencyKey).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "consentId": body.ConsentID, "status": "pending"})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "pisp_consent.created", body.ConsentID, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "consentId": body.ConsentID, "status": "pending"})
}

func getConsent(w http.ResponseWriter, r *http.Request, id string) {
	var c Consent
	err := db.QueryRowContext(r.Context(),
		`SELECT id, consent_id, request_id, user_id, scopes, status, auth_token, tenant_id, idempotency_key, created_at, updated_at FROM pisp_consents WHERE consent_id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&c.ID, &c.ConsentID, &c.RequestID, &c.UserID, &c.Scopes, &c.Status, &c.AuthToken, &c.TenantID, &c.IdempotencyKey, &c.CreatedAt, &c.UpdatedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	respondJSON(w, http.StatusOK, c)
}

func listConsents(w http.ResponseWriter, r *http.Request) {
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
		`SELECT id, consent_id, request_id, user_id, scopes, status, auth_token, tenant_id, idempotency_key, created_at, updated_at FROM pisp_consents WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at DESC LIMIT $3`,
		tenantID, status, limit)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []Consent
	for rows.Next() {
		var c Consent
		if err := rows.Scan(&c.ID, &c.ConsentID, &c.RequestID, &c.UserID, &c.Scopes, &c.Status, &c.AuthToken, &c.TenantID, &c.IdempotencyKey, &c.CreatedAt, &c.UpdatedAt); err != nil {
			continue
		}
		items = append(items, c)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"consents": items, "count": len(items)})
}

func authorizeConsent(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT/PATCH required"})
		return
	}
	var body struct {
		AuthToken string `json:"authToken"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	tenantID := getTenantID(r)

	var currentStatus string
	err := db.QueryRowContext(r.Context(),
		`SELECT status FROM pisp_consents WHERE consent_id = $1 AND tenant_id = $2`,
		id, tenantID).Scan(&currentStatus)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if !validConsentTransition(currentStatus, "authorized") {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid state transition from %s to authorized", currentStatus)})
		return
	}

	res, err := db.ExecContext(r.Context(),
		`UPDATE pisp_consents SET status = 'authorized', auth_token = $1, updated_at = NOW() WHERE consent_id = $2 AND tenant_id = $3`,
		body.AuthToken, id, tenantID)
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"consentId": id, "status": "authorized"})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "pisp_consent.authorized", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"consentId": id, "status": "authorized"})
}

func revokeConsent(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT/PATCH required"})
		return
	}
	tenantID := getTenantID(r)
	var currentStatus string
	err := db.QueryRowContext(r.Context(),
		`SELECT status FROM pisp_consents WHERE consent_id = $1 AND tenant_id = $2`,
		id, tenantID).Scan(&currentStatus)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if !validConsentTransition(currentStatus, "revoked") {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid state transition from %s to revoked", currentStatus)})
		return
	}
	res, err := db.ExecContext(r.Context(),
		`UPDATE pisp_consents SET status = 'revoked', updated_at = NOW() WHERE consent_id = $1 AND tenant_id = $2`,
		id, tenantID)
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"consentId": id, "status": "revoked"})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "pisp_consent.revoked", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"consentId": id, "status": "revoked"})
}

// ─── Handlers: PISP Transfers ───────────────────────────────────────────────

func createPISPTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		TransferID     string `json:"transferId"`
		ConsentID      string `json:"consentId"`
		RequestID      string `json:"requestId"`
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
	if body.TransferID == "" || body.ConsentID == "" || body.PayerFSP == "" || body.PayeeFSP == "" || body.Amount == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "transferId, consentId, payerFsp, payeeFsp, amount are required"})
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	tenantID := getTenantID(r)

	// Verify consent is authorized
	var consentStatus string
	err := db.QueryRowContext(r.Context(),
		`SELECT status FROM pisp_consents WHERE consent_id = $1 AND tenant_id = $2`,
		body.ConsentID, tenantID).Scan(&consentStatus)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "consent not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if consentStatus != "authorized" {
		respondJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("consent is %s, must be authorized", consentStatus)})
		return
	}

	// Idempotency check
	if body.IdempotencyKey != "" {
		var existingID string
		err := db.QueryRowContext(r.Context(),
			`SELECT id FROM pisp_transfers WHERE idempotency_key = $1 AND tenant_id = $2`,
			body.IdempotencyKey, tenantID).Scan(&existingID)
		if err == nil {
			var t PISPTransfer
			err := db.QueryRowContext(r.Context(),
				`SELECT id, transfer_id, consent_id, request_id, payer_fsp, payee_fsp, amount, currency, status, condition, fulfillment, tenant_id, idempotency_key, created_at, updated_at FROM pisp_transfers WHERE id = $1`,
				existingID).Scan(&t.ID, &t.TransferID, &t.ConsentID, &t.RequestID, &t.PayerFSP, &t.PayeeFSP, &t.Amount, &t.Currency, &t.Status, &t.Condition, &t.Fulfillment, &t.TenantID, &t.IdempotencyKey, &t.CreatedAt, &t.UpdatedAt)
			if err == nil {
				respondJSON(w, http.StatusOK, map[string]interface{}{"id": t.ID, "transferId": t.TransferID, "status": t.Status, "idempotent": true})
				return
			}
		}
	}

	var id string
	err = db.QueryRowContext(r.Context(),
		`INSERT INTO pisp_transfers (transfer_id, consent_id, request_id, payer_fsp, payee_fsp, amount, currency, status, condition, tenant_id, idempotency_key) VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8, $9, $10) RETURNING id`,
		body.TransferID, body.ConsentID, body.RequestID, body.PayerFSP, body.PayeeFSP, body.Amount, body.Currency, body.Condition, tenantID, body.IdempotencyKey).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "transferId": body.TransferID, "status": "pending"})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "pisp_transfer.created", body.TransferID, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "transferId": body.TransferID, "status": "pending"})
}

func getPISPTransfer(w http.ResponseWriter, r *http.Request, id string) {
	var t PISPTransfer
	err := db.QueryRowContext(r.Context(),
		`SELECT id, transfer_id, consent_id, request_id, payer_fsp, payee_fsp, amount, currency, status, condition, fulfillment, tenant_id, idempotency_key, created_at, updated_at FROM pisp_transfers WHERE transfer_id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&t.ID, &t.TransferID, &t.ConsentID, &t.RequestID, &t.PayerFSP, &t.PayeeFSP, &t.Amount, &t.Currency, &t.Status, &t.Condition, &t.Fulfillment, &t.TenantID, &t.IdempotencyKey, &t.CreatedAt, &t.UpdatedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	respondJSON(w, http.StatusOK, t)
}

func listPISPTransfers(w http.ResponseWriter, r *http.Request) {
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
		`SELECT id, transfer_id, consent_id, request_id, payer_fsp, payee_fsp, amount, currency, status, condition, fulfillment, tenant_id, idempotency_key, created_at, updated_at FROM pisp_transfers WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at DESC LIMIT $3`,
		tenantID, status, limit)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []PISPTransfer
	for rows.Next() {
		var t PISPTransfer
		if err := rows.Scan(&t.ID, &t.TransferID, &t.ConsentID, &t.RequestID, &t.PayerFSP, &t.PayeeFSP, &t.Amount, &t.Currency, &t.Status, &t.Condition, &t.Fulfillment, &t.TenantID, &t.IdempotencyKey, &t.CreatedAt, &t.UpdatedAt); err != nil {
			continue
		}
		items = append(items, t)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"transfers": items, "count": len(items)})
}

func updatePISPTransferStatus(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT/PATCH required"})
		return
	}
	var body struct {
		Status      string `json:"status"`
		Fulfillment string `json:"fulfillment"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.Status == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "status is required"})
		return
	}
	tenantID := getTenantID(r)
	var currentStatus string
	err := db.QueryRowContext(r.Context(),
		`SELECT status FROM pisp_transfers WHERE transfer_id = $1 AND tenant_id = $2`,
		id, tenantID).Scan(&currentStatus)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if !validTransferTransition(currentStatus, body.Status) {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid state transition from %s to %s", currentStatus, body.Status)})
		return
	}
	res, err := db.ExecContext(r.Context(),
		`UPDATE pisp_transfers SET status = $1, fulfillment = $2, updated_at = NOW() WHERE transfer_id = $3 AND tenant_id = $4`,
		body.Status, body.Fulfillment, id, tenantID)
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"transferId": id, "status": body.Status})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "pisp_transfer.updated", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"transferId": id, "status": body.Status})
}

// ─── Health / Readiness / Metrics ───────────────────────────────────────────

func healthHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "healthy",
		"service": "mojaloop-pisp-go",
		"version": "1.0.0",
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if err := db.Ping(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "not ready", "error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	var reqCount, consentCount, transferCount int
	db.QueryRow(`SELECT COUNT(*) FROM pisp_requests`).Scan(&reqCount)
	db.QueryRow(`SELECT COUNT(*) FROM pisp_consents`).Scan(&consentCount)
	db.QueryRow(`SELECT COUNT(*) FROM pisp_transfers`).Scan(&transferCount)
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"service":         "mojaloop-pisp-go",
		"paymentRequests": reqCount,
		"consents":        consentCount,
		"transfers":       transferCount,
	})
}

// ─── Router ─────────────────────────────────────────────────────────────────

func router() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) { respondJSON(w, 200, map[string]string{"status": "alive"}) })
	mux.HandleFunc("/metrics", metricsHandler)

	mux.HandleFunc("/api/v1/pisp/payment-requests", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listPaymentRequests(w, r)
		case http.MethodPost:
			createPaymentRequest(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/api/v1/pisp/payment-requests/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/pisp/payment-requests/")
		if strings.Contains(id, "/") {
			parts := strings.SplitN(id, "/", 2)
			if len(parts) == 2 && parts[1] == "status" {
				updatePaymentRequestStatus(w, r, parts[0])
				return
			}
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if r.Method == http.MethodGet {
			getPaymentRequest(w, r, id)
		} else if r.Method == http.MethodPut || r.Method == http.MethodPatch {
			updatePaymentRequestStatus(w, r, id)
		} else {
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	mux.HandleFunc("/api/v1/pisp/consents", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listConsents(w, r)
		case http.MethodPost:
			createConsent(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/api/v1/pisp/consents/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/pisp/consents/")
		if strings.Contains(id, "/") {
			parts := strings.SplitN(id, "/", 2)
			if len(parts) == 2 {
				if parts[1] == "authorize" {
					authorizeConsent(w, r, parts[0])
					return
				}
				if parts[1] == "revoke" {
					revokeConsent(w, r, parts[0])
					return
				}
			}
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if r.Method == http.MethodGet {
			getConsent(w, r, id)
		} else {
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	mux.HandleFunc("/api/v1/pisp/transfers", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listPISPTransfers(w, r)
		case http.MethodPost:
			createPISPTransfer(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/api/v1/pisp/transfers/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/pisp/transfers/")
		if strings.Contains(id, "/") {
			parts := strings.SplitN(id, "/", 2)
			if len(parts) == 2 && parts[1] == "status" {
				updatePISPTransferStatus(w, r, parts[0])
				return
			}
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if r.Method == http.MethodGet {
			getPISPTransfer(w, r, id)
		} else if r.Method == http.MethodPut || r.Method == http.MethodPatch {
			updatePISPTransferStatus(w, r, id)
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
	dbName := "mojaloop_pisp_go"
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
	port := envOr("PORT", "8587")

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
		log.Printf("[mojaloop-pisp-go] listening on :%s", port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("[mojaloop-pisp-go] shutting down...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	server.Shutdown(shutdownCtx)
	if db != nil {
		db.Close()
	}
	log.Println("[mojaloop-pisp-go] stopped")
}
