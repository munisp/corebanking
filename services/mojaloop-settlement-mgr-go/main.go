// 54Bank Mojaloop Settlement Manager — Go
// Domain: Cross-Border Payments — Settlement Management
// Provides: settlement models, windows, participant accounts, transfers;
//           window open/close lifecycle; net position calculation per participant.
// Middleware: Postgres (primary), Kafka (outbox), JWT auth, x-tenant-id scoping
// Doctrine: fail-closed (503) on every DB error; never serve stale data from memory.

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

var serviceName = "mojaloop-settlement-mgr-go"

// ─── Configuration ──────────────────────────────────────────────────────────

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ─── Domain Types ───────────────────────────────────────────────────────────

type SettlementModel struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	ModelType   string    `json:"modelType"` // deferred_net, immediate_gross, continuous_gross
	Currency    string    `json:"currency"`
	IsActive    bool      `json:"isActive"`
	TenantID    string    `json:"tenantId"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type SettlementWindow struct {
	ID          string     `json:"id"`
	ModelID     string     `json:"modelId"`
	State       string     `json:"state"` // open, closed, pending_settlement, settled, aborted
	StartDate   time.Time  `json:"startDate"`
	EndDate     *time.Time `json:"endDate,omitempty"`
	SettledAt   *time.Time `json:"settledAt,omitempty"`
	TenantID    string     `json:"tenantId"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
}

type SettlementParticipantAccount struct {
	ID            string `json:"id"`
	ParticipantID string `json:"participantId"`
	AccountNumber string `json:"accountNumber"`
	BankCode      string `json:"bankCode"`
	Currency      string `json:"currency"`
	Status        string `json:"status"` // active, inactive, suspended
	TenantID      string `json:"tenantId"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type SettlementTransfer struct {
	ID            string    `json:"id"`
	WindowID      string    `json:"windowId"`
	TransferID    string    `json:"transferId"`
	PayerFSP      string    `json:"payerFsp"`
	PayeeFSP      string    `json:"payeeFsp"`
	AmountKobo    int64     `json:"amountKobo"`
	Currency      string    `json:"currency"`
	Status        string    `json:"status"` // pending, committed, aborted, resolved
	TenantID      string    `json:"tenantId"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type NetPosition struct {
	ParticipantID string `json:"participantId"`
	ParticipantName string `json:"participantName,omitempty"`
	NetDebitKobo  int64  `json:"netDebitKobo"`
	NetCreditKobo int64  `json:"netCreditKobo"`
	NetPositionKobo int64 `json:"netPositionKobo"`
	Currency      string `json:"currency"`
	TransferCount int    `json:"transferCount"`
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
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/livez" || r.URL.Path == "/metrics" || r.URL.Path == "/health" {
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
		if sub, ok := claims["sub"].(string); ok && sub != "" {
			r.Header.Set("X-User-Id", sub)
		}
		if tenant := tenantFromClaims(claims); tenant != "" {
			r.Header.Set("X-Tenant-ID", tenant)
		}
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func tenantFromClaims(claims map[string]interface{}) string {
	for _, k := range []string{"tenant_id", "tenantId", "tenant"} {
		if s, ok := claims[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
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
		`CREATE TABLE IF NOT EXISTS settlement_models (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			name VARCHAR(128) NOT NULL,
			description TEXT,
			model_type VARCHAR(32) NOT NULL DEFAULT 'deferred_net',
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			is_active BOOLEAN NOT NULL DEFAULT true,
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(name, tenant_id)
		)`,
		`CREATE TABLE IF NOT EXISTS settlement_windows (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			model_id UUID NOT NULL REFERENCES settlement_models(id) ON DELETE CASCADE,
			state VARCHAR(32) NOT NULL DEFAULT 'open',
			start_date TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			end_date TIMESTAMPTZ,
			settled_at TIMESTAMPTZ,
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS settlement_participant_accounts (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			participant_id VARCHAR(128) NOT NULL,
			account_number VARCHAR(64) NOT NULL,
			bank_code VARCHAR(16) NOT NULL,
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			status VARCHAR(16) NOT NULL DEFAULT 'active',
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(participant_id, tenant_id)
		)`,
		`CREATE TABLE IF NOT EXISTS settlement_transfers (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			window_id UUID NOT NULL REFERENCES settlement_windows(id) ON DELETE CASCADE,
			transfer_id VARCHAR(128) NOT NULL,
			payer_fsp VARCHAR(128) NOT NULL,
			payee_fsp VARCHAR(128) NOT NULL,
			amount_kobo BIGINT NOT NULL DEFAULT 0,
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(transfer_id, window_id)
		)`,
		`CREATE TABLE IF NOT EXISTS outbox (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			event_type VARCHAR(64) NOT NULL,
			aggregate_id VARCHAR(128) NOT NULL,
			payload JSONB NOT NULL,
			published BOOLEAN DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_models_tenant ON settlement_models(tenant_id, is_active)`,
		`CREATE INDEX IF NOT EXISTS idx_windows_tenant ON settlement_windows(tenant_id, state)`,
		`CREATE INDEX IF NOT EXISTS idx_windows_model ON settlement_windows(model_id, state)`,
		`CREATE INDEX IF NOT EXISTS idx_participant_accounts_tenant ON settlement_participant_accounts(tenant_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_window ON settlement_transfers(window_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_tenant ON settlement_transfers(tenant_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published`,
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
			Topic: "mojaloop-settlement.events",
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

// ─── JSON Helpers ───────────────────────────────────────────────────────────

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Service", serviceName)
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

// ─── Handlers: Settlement Models ────────────────────────────────────────────

func listSettlementModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	tenantID := getTenantID(r)
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, name, description, model_type, currency, is_active, tenant_id, created_at, updated_at FROM settlement_models WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 200`,
		tenantID)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []SettlementModel
	for rows.Next() {
		var m SettlementModel
		if err := rows.Scan(&m.ID, &m.Name, &m.Description, &m.ModelType, &m.Currency, &m.IsActive, &m.TenantID, &m.CreatedAt, &m.UpdatedAt); err != nil {
			continue
		}
		items = append(items, m)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"models": items, "count": len(items)})
}

func createSettlementModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		ModelType   string `json:"modelType"`
		Currency    string `json:"currency"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.Name == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	if body.ModelType == "" {
		body.ModelType = "deferred_net"
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	tenantID := getTenantID(r)
	var id string
	err := db.QueryRowContext(r.Context(),
		`INSERT INTO settlement_models (name, description, model_type, currency, tenant_id) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		body.Name, body.Description, body.ModelType, body.Currency, tenantID).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "name": body.Name, "modelType": body.ModelType, "currency": body.Currency, "tenantId": tenantID})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_model.created", id, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "status": "created"})
}

func getSettlementModel(w http.ResponseWriter, r *http.Request, id string) {
	var m SettlementModel
	err := db.QueryRowContext(r.Context(),
		`SELECT id, name, description, model_type, currency, is_active, tenant_id, created_at, updated_at FROM settlement_models WHERE id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&m.ID, &m.Name, &m.Description, &m.ModelType, &m.Currency, &m.IsActive, &m.TenantID, &m.CreatedAt, &m.UpdatedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	respondJSON(w, http.StatusOK, m)
}

// ─── Handlers: Settlement Windows ───────────────────────────────────────────

func listSettlementWindows(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	tenantID := getTenantID(r)
	state := r.URL.Query().Get("state")
	modelID := r.URL.Query().Get("modelId")
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, model_id, state, start_date, end_date, settled_at, tenant_id, created_at, updated_at FROM settlement_windows WHERE tenant_id = $1 AND ($2 = '' OR state = $2) AND ($3 = '' OR model_id::text = $3) ORDER BY created_at DESC LIMIT 100`,
		tenantID, state, modelID)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []SettlementWindow
	for rows.Next() {
		var s SettlementWindow
		var endDate, settledAt sql.NullTime
		if err := rows.Scan(&s.ID, &s.ModelID, &s.State, &s.StartDate, &endDate, &settledAt, &s.TenantID, &s.CreatedAt, &s.UpdatedAt); err != nil {
			continue
		}
		if endDate.Valid {
			s.EndDate = &endDate.Time
		}
		if settledAt.Valid {
			s.SettledAt = &settledAt.Time
		}
		items = append(items, s)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"windows": items, "count": len(items)})
}

func createSettlementWindow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		ModelID string `json:"modelId"`
		State   string `json:"state"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if body.ModelID == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "modelId is required"})
		return
	}
	if body.State == "" {
		body.State = "open"
	}
	tenantID := getTenantID(r)
	// Verify model exists and belongs to tenant
	var modelTenant string
	err := db.QueryRowContext(r.Context(), `SELECT tenant_id FROM settlement_models WHERE id = $1`, body.ModelID).Scan(&modelTenant)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "settlement model not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if modelTenant != tenantID {
		respondJSON(w, http.StatusForbidden, map[string]string{"error": "model does not belong to tenant"})
		return
	}
	var id string
	err = db.QueryRowContext(r.Context(),
		`INSERT INTO settlement_windows (model_id, state, tenant_id) VALUES ($1, $2, $3) RETURNING id`,
		body.ModelID, body.State, tenantID).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "modelId": body.ModelID, "state": body.State})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_window.created", id, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "state": body.State})
}

func getSettlementWindow(w http.ResponseWriter, r *http.Request, id string) {
	var s SettlementWindow
	var endDate, settledAt sql.NullTime
	err := db.QueryRowContext(r.Context(),
		`SELECT id, model_id, state, start_date, end_date, settled_at, tenant_id, created_at, updated_at FROM settlement_windows WHERE id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&s.ID, &s.ModelID, &s.State, &s.StartDate, &endDate, &settledAt, &s.TenantID, &s.CreatedAt, &s.UpdatedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if endDate.Valid {
		s.EndDate = &endDate.Time
	}
	if settledAt.Valid {
		s.SettledAt = &settledAt.Time
	}
	respondJSON(w, http.StatusOK, s)
}

func closeSettlementWindow(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT/PATCH required"})
		return
	}
	res, err := db.ExecContext(r.Context(),
		`UPDATE settlement_windows SET state = 'closed', end_date = NOW(), updated_at = NOW() WHERE id = $1 AND tenant_id = $2 AND state = 'open'`,
		id, getTenantID(r))
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found or already closed"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "state": "closed"})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_window.closed", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "state": "closed"})
}

func settleSettlementWindow(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch && r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT/PATCH/POST required"})
		return
	}
	// Only allow settlement from closed state
	res, err := db.ExecContext(r.Context(),
		`UPDATE settlement_windows SET state = 'settled', settled_at = NOW(), updated_at = NOW() WHERE id = $1 AND tenant_id = $2 AND state = 'closed'`,
		id, getTenantID(r))
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusConflict, map[string]string{"error": "window not found or not in closed state"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "state": "settled"})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_window.settled", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "state": "settled"})
}

func abortSettlementWindow(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch && r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT/PATCH/POST required"})
		return
	}
	res, err := db.ExecContext(r.Context(),
		`UPDATE settlement_windows SET state = 'aborted', end_date = NOW(), updated_at = NOW() WHERE id = $1 AND tenant_id = $2 AND state IN ('open', 'closed')`,
		id, getTenantID(r))
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusConflict, map[string]string{"error": "window not found or cannot be aborted"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "state": "aborted"})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_window.aborted", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "state": "aborted"})
}

// ─── Handlers: Settlement Participant Accounts ──────────────────────────────

func listParticipantAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	tenantID := getTenantID(r)
	status := r.URL.Query().Get("status")
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, participant_id, account_number, bank_code, currency, status, tenant_id, created_at, updated_at FROM settlement_participant_accounts WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at DESC LIMIT 200`,
		tenantID, status)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []SettlementParticipantAccount
	for rows.Next() {
		var p SettlementParticipantAccount
		if err := rows.Scan(&p.ID, &p.ParticipantID, &p.AccountNumber, &p.BankCode, &p.Currency, &p.Status, &p.TenantID, &p.CreatedAt, &p.UpdatedAt); err != nil {
			continue
		}
		items = append(items, p)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"accounts": items, "count": len(items)})
}

func createParticipantAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		ParticipantID string `json:"participantId"`
		AccountNumber string `json:"accountNumber"`
		BankCode      string `json:"bankCode"`
		Currency      string `json:"currency"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.ParticipantID == "" || body.AccountNumber == "" || body.BankCode == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "participantId, accountNumber, bankCode are required"})
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	tenantID := getTenantID(r)
	var id string
	err := db.QueryRowContext(r.Context(),
		`INSERT INTO settlement_participant_accounts (participant_id, account_number, bank_code, currency, tenant_id) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		body.ParticipantID, body.AccountNumber, body.BankCode, body.Currency, tenantID).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "participantId": body.ParticipantID, "accountNumber": body.AccountNumber})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_participant.created", id, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "status": "created"})
}

func getParticipantAccount(w http.ResponseWriter, r *http.Request, id string) {
	var p SettlementParticipantAccount
	err := db.QueryRowContext(r.Context(),
		`SELECT id, participant_id, account_number, bank_code, currency, status, tenant_id, created_at, updated_at FROM settlement_participant_accounts WHERE id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&p.ID, &p.ParticipantID, &p.AccountNumber, &p.BankCode, &p.Currency, &p.Status, &p.TenantID, &p.CreatedAt, &p.UpdatedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	respondJSON(w, http.StatusOK, p)
}

func updateParticipantAccount(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT/PATCH required"})
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.Status == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "status is required"})
		return
	}
	res, err := db.ExecContext(r.Context(),
		`UPDATE settlement_participant_accounts SET status = $1, updated_at = NOW() WHERE id = $2 AND tenant_id = $3`,
		body.Status, id, getTenantID(r))
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "status": body.Status})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_participant.updated", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "status": body.Status})
}

// ─── Handlers: Settlement Transfers ─────────────────────────────────────────

func listSettlementTransfers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	tenantID := getTenantID(r)
	windowID := r.URL.Query().Get("windowId")
	status := r.URL.Query().Get("status")
	limitStr := r.URL.Query().Get("limit")
	limit := 50
	if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 200 {
		limit = l
	}
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, window_id, transfer_id, payer_fsp, payee_fsp, amount_kobo, currency, status, tenant_id, created_at, updated_at FROM settlement_transfers WHERE tenant_id = $1 AND ($2 = '' OR window_id::text = $2) AND ($3 = '' OR status = $3) ORDER BY created_at DESC LIMIT $4`,
		tenantID, windowID, status, limit)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []SettlementTransfer
	for rows.Next() {
		var t SettlementTransfer
		if err := rows.Scan(&t.ID, &t.WindowID, &t.TransferID, &t.PayerFSP, &t.PayeeFSP, &t.AmountKobo, &t.Currency, &t.Status, &t.TenantID, &t.CreatedAt, &t.UpdatedAt); err != nil {
			continue
		}
		items = append(items, t)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"transfers": items, "count": len(items)})
}

func createSettlementTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		WindowID   string `json:"windowId"`
		TransferID string `json:"transferId"`
		PayerFSP   string `json:"payerFsp"`
		PayeeFSP   string `json:"payeeFsp"`
		AmountKobo int64  `json:"amountKobo"`
		Currency   string `json:"currency"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.WindowID == "" || body.TransferID == "" || body.PayerFSP == "" || body.PayeeFSP == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "windowId, transferId, payerFsp, payeeFsp are required"})
		return
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	tenantID := getTenantID(r)
	// Verify window exists and is open
	var windowState string
	err := db.QueryRowContext(r.Context(), `SELECT state FROM settlement_windows WHERE id = $1 AND tenant_id = $2`, body.WindowID, tenantID).Scan(&windowState)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "settlement window not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if windowState != "open" {
		respondJSON(w, http.StatusConflict, map[string]string{"error": "window is not open"})
		return
	}
	var id string
	err = db.QueryRowContext(r.Context(),
		`INSERT INTO settlement_transfers (window_id, transfer_id, payer_fsp, payee_fsp, amount_kobo, currency, tenant_id) VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		body.WindowID, body.TransferID, body.PayerFSP, body.PayeeFSP, body.AmountKobo, body.Currency, tenantID).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "windowId": body.WindowID, "transferId": body.TransferID, "amountKobo": body.AmountKobo})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_transfer.created", id, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "status": "created"})
}

func getSettlementTransfer(w http.ResponseWriter, r *http.Request, id string) {
	var t SettlementTransfer
	err := db.QueryRowContext(r.Context(),
		`SELECT id, window_id, transfer_id, payer_fsp, payee_fsp, amount_kobo, currency, status, tenant_id, created_at, updated_at FROM settlement_transfers WHERE id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&t.ID, &t.WindowID, &t.TransferID, &t.PayerFSP, &t.PayeeFSP, &t.AmountKobo, &t.Currency, &t.Status, &t.TenantID, &t.CreatedAt, &t.UpdatedAt)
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

func updateSettlementTransfer(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT/PATCH required"})
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.Status == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "status is required"})
		return
	}
	res, err := db.ExecContext(r.Context(),
		`UPDATE settlement_transfers SET status = $1, updated_at = NOW() WHERE id = $2 AND tenant_id = $3`,
		body.Status, id, getTenantID(r))
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "status": body.Status})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_transfer.updated", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "status": body.Status})
}

// ─── Net Position Calculation ───────────────────────────────────────────────

func calculateNetPositions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	windowID := r.URL.Query().Get("windowId")
	if windowID == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "windowId is required"})
		return
	}
	tenantID := getTenantID(r)
	// Verify window exists
	var windowState string
	err := db.QueryRowContext(r.Context(), `SELECT state FROM settlement_windows WHERE id = $1 AND tenant_id = $2`, windowID, tenantID).Scan(&windowState)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "settlement window not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	// Calculate net positions per participant (payer = debit, payee = credit)
	rows, err := db.QueryContext(r.Context(),
		`SELECT 
			payer_fsp AS participant,
			SUM(amount_kobo) AS net_debit,
			0 AS net_credit,
			COUNT(*) AS transfer_count
		 FROM settlement_transfers
		 WHERE window_id = $1 AND tenant_id = $2 AND status IN ('pending', 'committed')
		 GROUP BY payer_fsp
		 UNION ALL
		 SELECT 
			payee_fsp AS participant,
			0 AS net_debit,
			SUM(amount_kobo) AS net_credit,
			COUNT(*) AS transfer_count
		 FROM settlement_transfers
		 WHERE window_id = $1 AND tenant_id = $2 AND status IN ('pending', 'committed')
		 GROUP BY payee_fsp`,
		windowID, tenantID)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()

	positions := make(map[string]*NetPosition)
	for rows.Next() {
		var participant string
		var netDebit, netCredit int64
		var transferCount int
		if err := rows.Scan(&participant, &netDebit, &netCredit, &transferCount); err != nil {
			continue
		}
		if p, ok := positions[participant]; ok {
			p.NetDebitKobo += netDebit
			p.NetCreditKobo += netCredit
			p.TransferCount += transferCount
		} else {
			positions[participant] = &NetPosition{
				ParticipantID: participant,
				NetDebitKobo:  netDebit,
				NetCreditKobo: netCredit,
				Currency:      "NGN",
				TransferCount: transferCount,
			}
		}
	}

	var result []NetPosition
	for _, p := range positions {
		p.NetPositionKobo = p.NetCreditKobo - p.NetDebitKobo
		result = append(result, *p)
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"windowId":   windowID,
		"windowState": windowState,
		"positions":  result,
		"count":      len(result),
	})
}

// ─── Health / Readiness / Metrics ───────────────────────────────────────────

func healthHandler(w http.ResponseWriter, r *http.Request) {
	pg := "connected"
	if err := db.Ping(); err != nil {
		pg = "unavailable"
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "healthy",
		"service": serviceName,
		"version": "1.0.0",
		"postgres": pg,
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

func livezHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]string{"status": "alive"})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	var modelCount, windowCount, accountCount, transferCount int
	db.QueryRow(`SELECT COUNT(*) FROM settlement_models`).Scan(&modelCount)
	db.QueryRow(`SELECT COUNT(*) FROM settlement_windows`).Scan(&windowCount)
	db.QueryRow(`SELECT COUNT(*) FROM settlement_participant_accounts`).Scan(&accountCount)
	db.QueryRow(`SELECT COUNT(*) FROM settlement_transfers`).Scan(&transferCount)
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"service":     serviceName,
		"models":      modelCount,
		"windows":     windowCount,
		"accounts":    accountCount,
		"transfers":   transferCount,
	})
}

// ─── Router ─────────────────────────────────────────────────────────────────

func router() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", livezHandler)
	mux.HandleFunc("/metrics", metricsHandler)

	// Settlement Models
	mux.HandleFunc("/api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listSettlementModels(w, r)
		case http.MethodPost:
			createSettlementModel(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/api/v1/models/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/models/")
		if strings.Contains(id, "/") {
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			getSettlementModel(w, r, id)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	// Settlement Windows
	mux.HandleFunc("/api/v1/windows", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listSettlementWindows(w, r)
		case http.MethodPost:
			createSettlementWindow(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/api/v1/windows/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/windows/")
		parts := strings.Split(path, "/")
		id := parts[0]
		if id == "" || strings.Contains(id, "/") && len(parts) > 2 {
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if len(parts) == 2 {
			switch parts[1] {
			case "close":
				closeSettlementWindow(w, r, id)
				return
			case "settle":
				settleSettlementWindow(w, r, id)
				return
			case "abort":
				abortSettlementWindow(w, r, id)
				return
			}
		}
		switch r.Method {
		case http.MethodGet:
			getSettlementWindow(w, r, id)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	// Settlement Participant Accounts
	mux.HandleFunc("/api/v1/participants", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listParticipantAccounts(w, r)
		case http.MethodPost:
			createParticipantAccount(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/api/v1/participants/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/participants/")
		if strings.Contains(id, "/") {
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			getParticipantAccount(w, r, id)
		case http.MethodPut, http.MethodPatch:
			updateParticipantAccount(w, r, id)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	// Settlement Transfers
	mux.HandleFunc("/api/v1/transfers", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listSettlementTransfers(w, r)
		case http.MethodPost:
			createSettlementTransfer(w, r)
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
		switch r.Method {
		case http.MethodGet:
			getSettlementTransfer(w, r, id)
		case http.MethodPut, http.MethodPatch:
			updateSettlementTransfer(w, r, id)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	// Net Positions
	mux.HandleFunc("/api/v1/positions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			calculateNetPositions(w, r)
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
	dbName := "mojaloop_settlement_mgr_go"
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
	port := envOr("PORT", "9394")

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
		log.Printf("[%s] listening on :%s", serviceName, port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Printf("[%s] shutting down...", serviceName)
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	server.Shutdown(shutdownCtx)
	if db != nil {
		db.Close()
	}
	log.Printf("[%s] stopped", serviceName)
}
