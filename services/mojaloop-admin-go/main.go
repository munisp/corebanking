// 54Bank Mojaloop Admin Service — Go
// Domain: Cross-Border Payments — Operations & Administration
// Provides: participant registry, transfer search, settlement status views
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

// ─── Configuration ──────────────────────────────────────────────────────────

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ─── Domain Types ───────────────────────────────────────────────────────────

type Participant struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Type         string    `json:"type"` // payer, payee, both
	Currency     string    `json:"currency"`
	Status       string    `json:"status"` // active, inactive, suspended
	TenantID     string    `json:"tenantId"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

type Transfer struct {
	ID            string    `json:"id"`
	TransferID    string    `json:"transferId"`
	PayerFSP      string    `json:"payerFsp"`
	PayeeFSP      string    `json:"payeeFsp"`
	Amount        string    `json:"amount"`
	Currency      string    `json:"currency"`
	Status        string    `json:"status"` // pending, committed, aborted, resolved
	Scenario      string    `json:"scenario,omitempty"`
	TenantID      string    `json:"tenantId"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type SettlementWindow struct {
	ID          string    `json:"id"`
	State       string    `json:"state"` // open, closed, pending_settlement, settled, aborted
	StartDate   time.Time `json:"startDate"`
	EndDate     *time.Time `json:"endDate,omitempty"`
	TenantID    string    `json:"tenantId"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type SettlementParticipant struct {
	ID            string `json:"id"`
	WindowID      string `json:"windowId"`
	ParticipantID string `json:"participantId"`
	NetDebit      string `json:"netDebit"`
	NetCredit     string `json:"netCredit"`
	Currency      string `json:"currency"`
	Status        string `json:"status"` // pending, settled, adjusted
	TenantID      string `json:"tenantId"`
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
		`CREATE TABLE IF NOT EXISTS participants (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			name VARCHAR(128) NOT NULL,
			type VARCHAR(16) NOT NULL DEFAULT 'both',
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			status VARCHAR(16) NOT NULL DEFAULT 'active',
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(name, tenant_id)
		)`,
		`CREATE TABLE IF NOT EXISTS transfers (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			transfer_id VARCHAR(128) NOT NULL UNIQUE,
			payer_fsp VARCHAR(128) NOT NULL,
			payee_fsp VARCHAR(128) NOT NULL,
			amount VARCHAR(32) NOT NULL,
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			scenario VARCHAR(64),
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS settlement_windows (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			state VARCHAR(32) NOT NULL DEFAULT 'open',
			start_date TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			end_date TIMESTAMPTZ,
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS settlement_participants (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			window_id UUID NOT NULL REFERENCES settlement_windows(id) ON DELETE CASCADE,
			participant_id UUID NOT NULL REFERENCES participants(id) ON DELETE CASCADE,
			net_debit VARCHAR(32) NOT NULL DEFAULT '0',
			net_credit VARCHAR(32) NOT NULL DEFAULT '0',
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS outbox (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			event_type VARCHAR(64) NOT NULL,
			aggregate_id VARCHAR(128) NOT NULL,
			payload JSONB NOT NULL,
			published BOOLEAN DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_participants_tenant ON participants(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_tenant ON transfers(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_status ON transfers(status)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_created ON transfers(created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_settlement_windows_tenant ON settlement_windows(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_settlement_participants_window ON settlement_participants(window_id)`,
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
			Topic: "mojaloop-admin.events",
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
	w.Header().Set("X-Service", "mojaloop-admin-go")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

// ─── Handlers: Participants ─────────────────────────────────────────────────

func listParticipants(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	tenantID := getTenantID(r)
	status := r.URL.Query().Get("status")
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, name, type, currency, status, tenant_id, created_at, updated_at FROM participants WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at DESC LIMIT 200`,
		tenantID, status)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []Participant
	for rows.Next() {
		var p Participant
		if err := rows.Scan(&p.ID, &p.Name, &p.Type, &p.Currency, &p.Status, &p.TenantID, &p.CreatedAt, &p.UpdatedAt); err != nil {
			continue
		}
		items = append(items, p)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"participants": items, "count": len(items)})
}

func createParticipant(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Currency string `json:"currency"`
		Status   string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.Name == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	if body.Type == "" {
		body.Type = "both"
	}
	if body.Currency == "" {
		body.Currency = "NGN"
	}
	if body.Status == "" {
		body.Status = "active"
	}
	tenantID := getTenantID(r)
	var id string
	err := db.QueryRowContext(r.Context(),
		`INSERT INTO participants (name, type, currency, status, tenant_id) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		body.Name, body.Type, body.Currency, body.Status, tenantID).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "name": body.Name, "type": body.Type, "currency": body.Currency, "status": body.Status, "tenantId": tenantID})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "participant.created", id, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "status": "created"})
}

func getParticipant(w http.ResponseWriter, r *http.Request, id string) {
	var p Participant
	err := db.QueryRowContext(r.Context(),
		`SELECT id, name, type, currency, status, tenant_id, created_at, updated_at FROM participants WHERE id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&p.ID, &p.Name, &p.Type, &p.Currency, &p.Status, &p.TenantID, &p.CreatedAt, &p.UpdatedAt)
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

func updateParticipant(w http.ResponseWriter, r *http.Request, id string) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	status, _ := body["status"].(string)
	if status == "" {
		status = "active"
	}
	res, err := db.ExecContext(r.Context(),
		`UPDATE participants SET status = $1, updated_at = NOW() WHERE id = $2 AND tenant_id = $3`,
		status, id, getTenantID(r))
	if err != nil {
		failClosed(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "status": status})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "participant.updated", id, string(payload))
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "status": status})
}

// ─── Handlers: Transfers ────────────────────────────────────────────────────

func searchTransfers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	tenantID := getTenantID(r)
	status := r.URL.Query().Get("status")
	payerFSP := r.URL.Query().Get("payerFsp")
	payeeFSP := r.URL.Query().Get("payeeFsp")
	limitStr := r.URL.Query().Get("limit")
	limit := 50
	if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 200 {
		limit = l
	}
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, transfer_id, payer_fsp, payee_fsp, amount, currency, status, scenario, tenant_id, created_at, updated_at FROM transfers WHERE tenant_id = $1 AND ($2 = '' OR status = $2) AND ($3 = '' OR payer_fsp ILIKE $3) AND ($4 = '' OR payee_fsp ILIKE $4) ORDER BY created_at DESC LIMIT $5`,
		tenantID, status, "%"+payerFSP+"%", "%"+payeeFSP+"%", limit)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []Transfer
	for rows.Next() {
		var t Transfer
		if err := rows.Scan(&t.ID, &t.TransferID, &t.PayerFSP, &t.PayeeFSP, &t.Amount, &t.Currency, &t.Status, &t.Scenario, &t.TenantID, &t.CreatedAt, &t.UpdatedAt); err != nil {
			continue
		}
		items = append(items, t)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"transfers": items, "count": len(items)})
}

func getTransfer(w http.ResponseWriter, r *http.Request, id string) {
	var t Transfer
	err := db.QueryRowContext(r.Context(),
		`SELECT id, transfer_id, payer_fsp, payee_fsp, amount, currency, status, scenario, tenant_id, created_at, updated_at FROM transfers WHERE transfer_id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&t.ID, &t.TransferID, &t.PayerFSP, &t.PayeeFSP, &t.Amount, &t.Currency, &t.Status, &t.Scenario, &t.TenantID, &t.CreatedAt, &t.UpdatedAt)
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

func createTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		TransferID string `json:"transferId"`
		PayerFSP   string `json:"payerFsp"`
		PayeeFSP   string `json:"payeeFsp"`
		Amount     string `json:"amount"`
		Currency   string `json:"currency"`
		Status     string `json:"status"`
		Scenario   string `json:"scenario"`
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
	if body.Status == "" {
		body.Status = "pending"
	}
	tenantID := getTenantID(r)
	var id string
	err := db.QueryRowContext(r.Context(),
		`INSERT INTO transfers (transfer_id, payer_fsp, payee_fsp, amount, currency, status, scenario, tenant_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
		body.TransferID, body.PayerFSP, body.PayeeFSP, body.Amount, body.Currency, body.Status, body.Scenario, tenantID).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(body)
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "transfer.created", body.TransferID, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "transferId": body.TransferID, "status": "created"})
}

// ─── Handlers: Settlement Windows ───────────────────────────────────────────

func listSettlementWindows(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	tenantID := getTenantID(r)
	state := r.URL.Query().Get("state")
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, state, start_date, end_date, tenant_id, created_at, updated_at FROM settlement_windows WHERE tenant_id = $1 AND ($2 = '' OR state = $2) ORDER BY created_at DESC LIMIT 100`,
		tenantID, state)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()
	var items []SettlementWindow
	for rows.Next() {
		var s SettlementWindow
		var endDate sql.NullTime
		if err := rows.Scan(&s.ID, &s.State, &s.StartDate, &endDate, &s.TenantID, &s.CreatedAt, &s.UpdatedAt); err != nil {
			continue
		}
		if endDate.Valid {
			s.EndDate = &endDate.Time
		}
		items = append(items, s)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"windows": items, "count": len(items)})
}

func getSettlementWindow(w http.ResponseWriter, r *http.Request, id string) {
	var s SettlementWindow
	var endDate sql.NullTime
	err := db.QueryRowContext(r.Context(),
		`SELECT id, state, start_date, end_date, tenant_id, created_at, updated_at FROM settlement_windows WHERE id = $1 AND tenant_id = $2`,
		id, getTenantID(r)).Scan(&s.ID, &s.State, &s.StartDate, &endDate, &s.TenantID, &s.CreatedAt, &s.UpdatedAt)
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
	// Fetch participant balances
	pRows, err := db.QueryContext(r.Context(),
		`SELECT sp.id, sp.window_id, sp.participant_id, sp.net_debit, sp.net_credit, sp.currency, sp.status, sp.tenant_id
		 FROM settlement_participants sp WHERE sp.window_id = $1 AND sp.tenant_id = $2`,
		id, getTenantID(r))
	if err != nil {
		failClosed(w, err)
		return
	}
	defer pRows.Close()
	var participants []SettlementParticipant
	for pRows.Next() {
		var sp SettlementParticipant
		if err := pRows.Scan(&sp.ID, &sp.WindowID, &sp.ParticipantID, &sp.NetDebit, &sp.NetCredit, &sp.Currency, &sp.Status, &sp.TenantID); err != nil {
			continue
		}
		participants = append(participants, sp)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"window":       s,
		"participants": participants,
	})
}

func createSettlementWindow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		State string `json:"state"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if body.State == "" {
		body.State = "open"
	}
	tenantID := getTenantID(r)
	var id string
	err := db.QueryRowContext(r.Context(),
		`INSERT INTO settlement_windows (state, tenant_id) VALUES ($1, $2) RETURNING id`,
		body.State, tenantID).Scan(&id)
	if err != nil {
		failClosed(w, err)
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "state": body.State})
	db.ExecContext(r.Context(), `INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`, "settlement_window.created", id, string(payload))
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "state": body.State})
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

// ─── Health / Readiness / Metrics ───────────────────────────────────────────

func healthHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "healthy",
		"service": "mojaloop-admin-go",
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
	var participantCount, transferCount, windowCount int
	db.QueryRow(`SELECT COUNT(*) FROM participants`).Scan(&participantCount)
	db.QueryRow(`SELECT COUNT(*) FROM transfers`).Scan(&transferCount)
	db.QueryRow(`SELECT COUNT(*) FROM settlement_windows`).Scan(&windowCount)
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"service":       "mojaloop-admin-go",
		"participants":  participantCount,
		"transfers":     transferCount,
		"windows":       windowCount,
	})
}

// ─── Router ─────────────────────────────────────────────────────────────────

func router() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) { respondJSON(w, 200, map[string]string{"status": "alive"}) })
	mux.HandleFunc("/metrics", metricsHandler)

	mux.HandleFunc("/api/v1/participants", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listParticipants(w, r)
		case http.MethodPost:
			createParticipant(w, r)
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
			getParticipant(w, r, id)
		case http.MethodPut, http.MethodPatch:
			updateParticipant(w, r, id)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	mux.HandleFunc("/api/v1/transfers", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			searchTransfers(w, r)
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

	mux.HandleFunc("/api/v1/settlements", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listSettlementWindows(w, r)
		case http.MethodPost:
			createSettlementWindow(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/api/v1/settlements/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/settlements/")
		if strings.Contains(id, "/") {
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			getSettlementWindow(w, r, id)
		case http.MethodPut, http.MethodPatch:
			closeSettlementWindow(w, r, id)
		default:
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
	dbName := "mojaloop_admin_go"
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
	port := envOr("PORT", "8585")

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
		log.Printf("[mojaloop-admin-go] listening on :%s", port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("[mojaloop-admin-go] shutting down...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	server.Shutdown(shutdownCtx)
	if db != nil {
		db.Close()
	}
	log.Println("[mojaloop-admin-go] stopped")
}
