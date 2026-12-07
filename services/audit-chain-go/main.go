// audit-chain-go — Tamper-evident audit log chain service (wave-34)
//
// Append-only audit log where each entry includes a SHA-256 hash of the
// previous entry, forming a cryptographic hash chain. PG-backed, tenant-scoped.
//
// Endpoints:
//   POST /v1/audit/append    — Append a new audit entry
//   GET  /v1/audit/chain     — Read the chain for a tenant
//   POST /v1/audit/verify    — Re-verify the entire chain integrity
//   GET  /healthz            — Health probe
//   GET  /readyz             — Readiness probe
//
// Fail-closed: any DB error returns 503.

package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

var db *sql.DB

func main() {
	if err := initDB(); err != nil {
		log.Fatalf("FATAL: database init failed: %v", err)
	}
	defer db.Close()

	port := os.Getenv("PORT")
	if port == "" {
		port = "9160"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/readyz", handleReady)
	mux.HandleFunc("/v1/audit/append", withMethod("POST", handleAppend))
	mux.HandleFunc("/v1/audit/chain", withMethod("GET", handleChain))
	mux.HandleFunc("/v1/audit/verify", withMethod("POST", handleVerify))

	log.Printf("audit-chain-go on :%s", port)
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           tenantHeaderMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}

// ── Database ─────────────────────────────────────────────────────────────────

func initDB() error {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" || dsn == "postgresql://banking:banking_dev_password@postgres:5432/banking54" {
		dsn = "postgres://banking:banking_dev_password@localhost:5432/banking54?sslmode=disable"
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := db.Ping(); err != nil {
		return fmt.Errorf("db ping failed: %w", err)
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS audit_chain_entries (
			id          BIGSERIAL PRIMARY KEY,
			tenant_id   UUID NOT NULL,
			event_type  VARCHAR(128) NOT NULL,
			actor_id    VARCHAR(128) NOT NULL,
			resource_id VARCHAR(256),
			action      VARCHAR(64) NOT NULL,
			details     JSONB,
			prev_hash   VARCHAR(64) NOT NULL DEFAULT '',
			entry_hash  VARCHAR(64) NOT NULL,
			created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`)
	if err != nil {
		return fmt.Errorf("create table failed: %w", err)
	}

	_, err = db.Exec(`CREATE INDEX IF NOT EXISTS idx_audit_chain_tenant ON audit_chain_entries(tenant_id, id)`)
	if err != nil {
		return fmt.Errorf("create index failed: %w", err)
	}

	return nil
}

// ── Hash Chain ───────────────────────────────────────────────────────────────

// computeHash returns SHA-256 hex of: prevHash + "|" + tenantID + "|" + eventType + "|" + actorID + "|" + resourceID + "|" + action + "|" + detailsJSON + "|" + createdAtRFC3339
func computeHash(prevHash, tenantID, eventType, actorID, resourceID, action, detailsJSON, createdAt string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s|%s|%s|%s", prevHash, tenantID, eventType, actorID, resourceID, action, detailsJSON, createdAt)
	return hex.EncodeToString(h.Sum(nil))
}

func getLastHash(tenantID string) (string, error) {
	var prevHash string
	err := db.QueryRow(`
		SELECT entry_hash FROM audit_chain_entries
		WHERE tenant_id = $1
		ORDER BY id DESC
		LIMIT 1
	`, tenantID).Scan(&prevHash)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return prevHash, nil
}

func appendEntry(tenantID, eventType, actorID, resourceID, action string, details map[string]interface{}) (*auditEntry, error) {
	prevHash, err := getLastHash(tenantID)
	if err != nil {
		return nil, err
	}

	createdAt := time.Now().UTC()
	detailsJSON, _ := json.Marshal(details)

	entryHash := computeHash(prevHash, tenantID, eventType, actorID, resourceID, action, string(detailsJSON), createdAt.Format(time.RFC3339Nano))

	var id int64
	err = db.QueryRow(`
		INSERT INTO audit_chain_entries (tenant_id, event_type, actor_id, resource_id, action, details, prev_hash, entry_hash, created_at)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9)
		RETURNING id
	`, tenantID, eventType, actorID, resourceID, action, string(detailsJSON), prevHash, entryHash, createdAt).Scan(&id)
	if err != nil {
		return nil, err
	}

	return &auditEntry{
		ID:         id,
		TenantID:   tenantID,
		EventType:  eventType,
		ActorID:    actorID,
		ResourceID: resourceID,
		Action:     action,
		Details:    details,
		PrevHash:   prevHash,
		EntryHash:  entryHash,
		CreatedAt:  createdAt,
	}, nil
}

func getChain(tenantID string, limit int) ([]auditEntry, error) {
	if limit <= 0 || limit > 10000 {
		limit = 10000
	}
	rows, err := db.Query(`
		SELECT id, tenant_id, event_type, actor_id, resource_id, action, details, prev_hash, entry_hash, created_at
		FROM audit_chain_entries
		WHERE tenant_id = $1
		ORDER BY id ASC
		LIMIT $2
	`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []auditEntry
	for rows.Next() {
		var e auditEntry
		var detailsRaw []byte
		var createdAt time.Time
		err := rows.Scan(&e.ID, &e.TenantID, &e.EventType, &e.ActorID, &e.ResourceID, &e.Action, &detailsRaw, &e.PrevHash, &e.EntryHash, &createdAt)
		if err != nil {
			return nil, err
		}
		json.Unmarshal(detailsRaw, &e.Details)
		e.CreatedAt = createdAt
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// verifyChain re-computes every entry hash and checks the chain integrity.
// Returns verifyResult with the first broken link if any.
func verifyChain(tenantID string) (*verifyResult, error) {
	entries, err := getChain(tenantID, 10000)
	if err != nil {
		return nil, err
	}

	result := &verifyResult{
		TenantID:    tenantID,
		TotalEntries: len(entries),
		Valid:       true,
	}

	if len(entries) == 0 {
		result.Valid = true
		result.Message = "chain empty"
		return result, nil
	}

	var expectedPrevHash string
	for i, e := range entries {
		detailsJSON, _ := json.Marshal(e.Details)
		computed := computeHash(e.PrevHash, e.TenantID, e.EventType, e.ActorID, e.ResourceID, e.Action, string(detailsJSON), e.CreatedAt.Format(time.RFC3339Nano))

		if computed != e.EntryHash {
			result.Valid = false
			result.FirstBrokenIndex = i
			result.FirstBrokenID = e.ID
			result.Message = fmt.Sprintf("entry %d (id=%d) hash mismatch: computed=%s stored=%s", i, e.ID, computed, e.EntryHash)
			return result, nil
		}

		if i > 0 && e.PrevHash != expectedPrevHash {
			result.Valid = false
			result.FirstBrokenIndex = i
			result.FirstBrokenID = e.ID
			result.Message = fmt.Sprintf("entry %d (id=%d) prev_hash mismatch: expected=%s got=%s", i, e.ID, expectedPrevHash, e.PrevHash)
			return result, nil
		}

		expectedPrevHash = e.EntryHash
	}

	result.Message = fmt.Sprintf("chain verified: %d entries intact", len(entries))
	return result, nil
}

// ── Models ───────────────────────────────────────────────────────────────────

type auditEntry struct {
	ID         int64                  `json:"id"`
	TenantID   string                 `json:"tenant_id"`
	EventType  string                 `json:"event_type"`
	ActorID    string                 `json:"actor_id"`
	ResourceID string                 `json:"resource_id,omitempty"`
	Action     string                 `json:"action"`
	Details    map[string]interface{} `json:"details,omitempty"`
	PrevHash   string                 `json:"prev_hash"`
	EntryHash  string                 `json:"entry_hash"`
	CreatedAt  time.Time              `json:"created_at"`
}

type appendRequest struct {
	EventType  string                 `json:"event_type"`
	ActorID    string                 `json:"actor_id"`
	ResourceID string                 `json:"resource_id,omitempty"`
	Action     string                 `json:"action"`
	Details    map[string]interface{} `json:"details,omitempty"`
}

type verifyResult struct {
	TenantID         string `json:"tenant_id"`
	TotalEntries     int    `json:"total_entries"`
	Valid            bool   `json:"valid"`
	FirstBrokenIndex int    `json:"first_broken_index,omitempty"`
	FirstBrokenID    int64  `json:"first_broken_id,omitempty"`
	Message          string `json:"message"`
}

// ── HTTP Handlers ────────────────────────────────────────────────────────────

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Service", "audit-chain-go")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func failClosed(w http.ResponseWriter, err error) {
	log.Printf("[audit-chain] ERROR: %v", err)
	respondJSON(w, 503, map[string]string{"error": "service_unavailable", "detail": err.Error()})
}

func withMethod(method string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			respondJSON(w, 405, map[string]string{"error": "method_not_allowed"})
			return
		}
		next(w, r)
	}
}

func tenantHeaderMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/livez" {
			next.ServeHTTP(w, r)
			return
		}
		tenant := r.Header.Get("X-Tenant-ID")
		if tenant == "" {
			tenant = r.Header.Get("x-tenant-id")
		}
		if tenant == "" {
			respondJSON(w, 400, map[string]string{"error": "missing_tenant_header", "detail": "X-Tenant-ID or x-tenant-id header required"})
			return
		}
		r.Header.Set("X-Tenant-ID", tenant)
		next.ServeHTTP(w, r)
	})
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{
		"status":  "healthy",
		"service": "audit-chain-go",
	})
}

func handleReady(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		failClosed(w, fmt.Errorf("database not initialized"))
		return
	}
	if err := db.Ping(); err != nil {
		failClosed(w, err)
		return
	}
	respondJSON(w, 200, map[string]interface{}{"status": "ready"})
}

func handleAppend(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")

	var req appendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid_json", "detail": err.Error()})
		return
	}
	if req.EventType == "" || req.ActorID == "" || req.Action == "" {
		respondJSON(w, 400, map[string]string{"error": "missing_required_field", "detail": "event_type, actor_id, action are required"})
		return
	}

	entry, err := appendEntry(tenantID, req.EventType, req.ActorID, req.ResourceID, req.Action, req.Details)
	if err != nil {
		failClosed(w, err)
		return
	}

	respondJSON(w, 201, entry)
}

func handleChain(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")

	entries, err := getChain(tenantID, 10000)
	if err != nil {
		failClosed(w, err)
		return
	}

	respondJSON(w, 200, map[string]interface{}{
		"tenant_id": tenantID,
		"entries":   entries,
		"count":     len(entries),
	})
}

func handleVerify(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")

	result, err := verifyChain(tenantID)
	if err != nil {
		failClosed(w, err)
		return
	}

	code := 200
	if !result.Valid {
		code = 409 // Conflict: chain integrity compromised
	}
	respondJSON(w, code, result)
}
