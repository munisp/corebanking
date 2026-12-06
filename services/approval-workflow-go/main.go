// approval-workflow-go — Multi-stage approval chains with PostgreSQL persistence.
//
// Complementary to maker-checker-go (which enforces four-eyes segregation of
// duties). This service models *organisational* approval hierarchies:
//   loan_application → branch_manager → regional_head → credit_committee
//
// Port: 8650
//
// Required environment variables:
//   DATABASE_URL — PostgreSQL DSN

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
)

var serviceName = "approval-workflow-go"

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ── Database ──────────────────────────────────────────────────────────────────

var db *sql.DB

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatalf("[%s] DATABASE_URL is required", serviceName)
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("[%s] DB open: %v", serviceName, err)
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Fatalf("[%s] DB ping: %v", serviceName, err)
	}
	if err = ensureSchema(); err != nil {
		log.Fatalf("[%s] Schema: %v", serviceName, err)
	}
	log.Printf("[%s] PostgreSQL connected and schema ready", serviceName)
}

func ensureSchema() error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS approval_chains (
			id          SERIAL PRIMARY KEY,
			tenant_id   TEXT NOT NULL,
			name        TEXT NOT NULL,
			description TEXT,
			is_active   BOOLEAN NOT NULL DEFAULT true,
			created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE (tenant_id, name)
		);

		CREATE TABLE IF NOT EXISTS approval_steps (
			id           SERIAL PRIMARY KEY,
			chain_id     INT NOT NULL REFERENCES approval_chains(id) ON DELETE CASCADE,
			step_number  INT NOT NULL CHECK (step_number > 0),
			role_required TEXT NOT NULL,
			min_amount_kobo BIGINT NOT NULL DEFAULT 0,
			max_amount_kobo BIGINT NOT NULL DEFAULT 9223372036854775807,
			created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE (chain_id, step_number)
		);

		CREATE TABLE IF NOT EXISTS approvals (
			id           SERIAL PRIMARY KEY,
			tenant_id    TEXT NOT NULL,
			chain_id     INT NOT NULL REFERENCES approval_chains(id),
			reference    TEXT NOT NULL,
			entity_type  TEXT NOT NULL,
			entity_id    TEXT NOT NULL,
			amount_kobo  BIGINT NOT NULL DEFAULT 0,
			currency     TEXT NOT NULL DEFAULT 'NGN',
			status       TEXT NOT NULL DEFAULT 'pending'
			             CHECK (status IN ('pending','approved','rejected','escalated')),
			current_step INT NOT NULL DEFAULT 1,
			max_step     INT NOT NULL DEFAULT 1,
			requester_id TEXT NOT NULL,
			requester_name TEXT NOT NULL,
			payload      TEXT NOT NULL DEFAULT '{}',
			callback_url TEXT,
			created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
			resolved_at  TIMESTAMPTZ,
			remarks      TEXT,
			UNIQUE (tenant_id, reference)
		);

		CREATE TABLE IF NOT EXISTS approval_events (
			id          SERIAL PRIMARY KEY,
			approval_id INT NOT NULL REFERENCES approvals(id) ON DELETE CASCADE,
			tenant_id   TEXT NOT NULL,
			event_type  TEXT NOT NULL CHECK (event_type IN ('submitted','approved','rejected','escalated','step_advanced','comment')),
			actor_id    TEXT NOT NULL,
			actor_name  TEXT NOT NULL,
			actor_role  TEXT NOT NULL DEFAULT '',
			step_number INT NOT NULL DEFAULT 0,
			remarks     TEXT,
			created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		);

		CREATE INDEX IF NOT EXISTS idx_chains_tenant ON approval_chains(tenant_id, is_active);
		CREATE INDEX IF NOT EXISTS idx_steps_chain ON approval_steps(chain_id, step_number);
		CREATE INDEX IF NOT EXISTS idx_approvals_tenant_status ON approvals(tenant_id, status, created_at DESC);
		CREATE INDEX IF NOT EXISTS idx_approvals_tenant_ref ON approvals(tenant_id, reference);
		CREATE INDEX IF NOT EXISTS idx_approvals_requester ON approvals(requester_id, status);
		CREATE INDEX IF NOT EXISTS idx_events_approval ON approval_events(approval_id, created_at);
	`)
	return err
}

// ── JSON helpers ──────────────────────────────────────────────────────────────

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func failClosed(w http.ResponseWriter, err error) {
	log.Printf("[%s] DB error (fail-closed): %v", serviceName, err)
	respondJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "service_unavailable",
		"detail": err.Error(),
	})
}

func tenantID(r *http.Request) string {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		return "default"
	}
	return t
}

// ── Middleware ────────────────────────────────────────────────────────────────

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

// ── Health / Metrics ──────────────────────────────────────────────────────────

func healthHandler(w http.ResponseWriter, r *http.Request) {
	pg := "connected"
	if err := db.Ping(); err != nil {
		pg = "unavailable"
	}
	respondJSON(w, 200, map[string]interface{}{
		"status":  "healthy",
		"service": serviceName,
		"version": "1.0.0",
		"postgres": pg,
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if err := db.Ping(); err != nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "error": err.Error()})
		return
	}
	respondJSON(w, 200, map[string]string{"status": "ready"})
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]string{"status": "alive"})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	reqs := atomic.LoadUint64(&_reqCount)
	errs := atomic.LoadUint64(&_errCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=%q} %d\n", serviceName, reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=%q} %d\n", serviceName, errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=%q} %.0f\n", serviceName, time.Since(_bootTime).Seconds())
}

// ── Approval Chains ───────────────────────────────────────────────────────────

type ChainRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type StepRequest struct {
	StepNumber   int    `json:"stepNumber"`
	RoleRequired string `json:"roleRequired"`
	MinAmountKobo int64 `json:"minAmountKobo,omitempty"`
	MaxAmountKobo int64 `json:"maxAmountKobo,omitempty"`
}

func handleCreateChain(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var body struct {
		ChainRequest
		Steps []StepRequest `json:"steps"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.Name == "" || len(body.Steps) == 0 {
		respondJSON(w, 400, map[string]string{"error": "name and at least one step required"})
		return
	}
	tid := tenantID(r)

	tx, err := db.Begin()
	if err != nil {
		failClosed(w, err)
		return
	}
	defer tx.Rollback()

	var chainID int
	err = tx.QueryRow(`
		INSERT INTO approval_chains (tenant_id, name, description)
		VALUES ($1, $2, $3)
		RETURNING id`, tid, body.Name, body.Description).Scan(&chainID)
	if err != nil {
		if strings.Contains(err.Error(), "unique") {
			respondJSON(w, 409, map[string]string{"error": "chain name already exists for tenant"})
			return
		}
		failClosed(w, err)
		return
	}

	for _, s := range body.Steps {
		if s.StepNumber <= 0 || s.RoleRequired == "" {
			respondJSON(w, 400, map[string]string{"error": "each step requires stepNumber > 0 and roleRequired"})
			return
		}
		_, err = tx.Exec(`
			INSERT INTO approval_steps (chain_id, step_number, role_required, min_amount_kobo, max_amount_kobo)
			VALUES ($1, $2, $3, $4, $5)`,
			chainID, s.StepNumber, s.RoleRequired, s.MinAmountKobo, s.MaxAmountKobo)
		if err != nil {
			failClosed(w, err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		failClosed(w, err)
		return
	}
	respondJSON(w, 201, map[string]interface{}{"id": chainID, "name": body.Name, "steps": len(body.Steps)})
}

func handleListChains(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	tid := tenantID(r)
	rows, err := db.Query(`
		SELECT id, name, description, is_active, created_at
		FROM approval_chains
		WHERE tenant_id = $1
		ORDER BY created_at DESC`, tid)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()

	var chains []map[string]interface{}
	for rows.Next() {
		var id int
		var name, desc string
		var active bool
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &desc, &active, &createdAt); err == nil {
			chains = append(chains, map[string]interface{}{
				"id": id, "name": name, "description": desc,
				"isActive": active, "createdAt": createdAt,
			})
		}
	}
	respondJSON(w, 200, map[string]interface{}{"chains": chains, "total": len(chains)})
}

func handleGetChain(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/chains/"), "/")
	chainID, err := strconv.Atoi(parts[0])
	if err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid chain id"})
		return
	}
	tid := tenantID(r)

	var name, desc string
	var active bool
	var createdAt time.Time
	err = db.QueryRow(`
		SELECT name, description, is_active, created_at
		FROM approval_chains
		WHERE id = $1 AND tenant_id = $2`, chainID, tid).Scan(&name, &desc, &active, &createdAt)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "chain not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}

	rows, err := db.Query(`
		SELECT step_number, role_required, min_amount_kobo, max_amount_kobo
		FROM approval_steps
		WHERE chain_id = $1
		ORDER BY step_number`, chainID)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()

	var steps []map[string]interface{}
	for rows.Next() {
		var sn int
		var role string
		var minAmt, maxAmt int64
		if err := rows.Scan(&sn, &role, &minAmt, &maxAmt); err == nil {
			steps = append(steps, map[string]interface{}{
				"stepNumber": sn, "roleRequired": role,
				"minAmountKobo": minAmt, "maxAmountKobo": maxAmt,
			})
		}
	}

	respondJSON(w, 200, map[string]interface{}{
		"id": chainID, "name": name, "description": desc,
		"isActive": active, "createdAt": createdAt, "steps": steps,
	})
}

// ── Approvals ─────────────────────────────────────────────────────────────────

type SubmitApprovalRequest struct {
	ChainID      int                    `json:"chainId"`
	Reference    string                 `json:"reference"`
	EntityType   string                 `json:"entityType"`
	EntityID     string                 `json:"entityId"`
	AmountKobo   int64                  `json:"amountKobo"`
	Currency     string                 `json:"currency,omitempty"`
	Payload      map[string]interface{} `json:"payload,omitempty"`
	CallbackURL  string                 `json:"callbackUrl,omitempty"`
	RequesterID  string                 `json:"requesterId"`
	RequesterName string                `json:"requesterName"`
}

func handleSubmitApproval(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var req SubmitApprovalRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.ChainID <= 0 || req.Reference == "" || req.EntityType == "" || req.EntityID == "" || req.RequesterID == "" {
		respondJSON(w, 400, map[string]string{"error": "chainId, reference, entityType, entityId, requesterId required"})
		return
	}
	tid := tenantID(r)

	// Verify chain exists and get max step
	var maxStep int
	err := db.QueryRow(`
		SELECT COALESCE(MAX(step_number),0)
		FROM approval_steps
		WHERE chain_id = $1`, req.ChainID).Scan(&maxStep)
	if err != nil {
		failClosed(w, err)
		return
	}
	if maxStep == 0 {
		respondJSON(w, 404, map[string]string{"error": "chain not found or has no steps"})
		return
	}

	payloadJSON, _ := json.Marshal(req.Payload)
	if req.Currency == "" {
		req.Currency = "NGN"
	}

	var approvalID int
	err = db.QueryRow(`
		INSERT INTO approvals (tenant_id, chain_id, reference, entity_type, entity_id, amount_kobo, currency,
			status, current_step, max_step, requester_id, requester_name, payload, callback_url)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', 1, $8, $9, $10, $11, $12)
		RETURNING id`,
		tid, req.ChainID, req.Reference, req.EntityType, req.EntityID, req.AmountKobo, req.Currency,
		maxStep, req.RequesterID, req.RequesterName, string(payloadJSON), req.CallbackURL).Scan(&approvalID)
	if err != nil {
		if strings.Contains(err.Error(), "unique") {
			respondJSON(w, 409, map[string]string{"error": "reference already exists for tenant"})
			return
		}
		failClosed(w, err)
		return
	}

	// Record submitted event
	_, _ = db.Exec(`
		INSERT INTO approval_events (approval_id, tenant_id, event_type, actor_id, actor_name, actor_role, step_number, remarks)
		VALUES ($1, $2, 'submitted', $3, $4, '', 0, 'Approval submitted')`,
		approvalID, tid, req.RequesterID, req.RequesterName)

	respondJSON(w, 201, map[string]interface{}{
		"id": approvalID, "reference": req.Reference, "status": "pending",
		"currentStep": 1, "maxStep": maxStep,
	})
}

func handleGetApproval(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/approvals/"), "/")
	approvalID, err := strconv.Atoi(parts[0])
	if err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid approval id"})
		return
	}
	tid := tenantID(r)

	var a struct {
		ID            int
		ChainID       int
		Reference     string
		EntityType    string
		EntityID      string
		AmountKobo    int64
		Currency      string
		Status        string
		CurrentStep   int
		MaxStep       int
		RequesterID   string
		RequesterName string
		Payload       string
		CallbackURL   sql.NullString
		CreatedAt     time.Time
		ResolvedAt    sql.NullTime
		Remarks       sql.NullString
	}
	err = db.QueryRow(`
		SELECT id, chain_id, reference, entity_type, entity_id, amount_kobo, currency, status,
			current_step, max_step, requester_id, requester_name, payload, callback_url, created_at, resolved_at, remarks
		FROM approvals
		WHERE id = $1 AND tenant_id = $2`, approvalID, tid).Scan(
		&a.ID, &a.ChainID, &a.Reference, &a.EntityType, &a.EntityID, &a.AmountKobo, &a.Currency,
		&a.Status, &a.CurrentStep, &a.MaxStep, &a.RequesterID, &a.RequesterName, &a.Payload,
		&a.CallbackURL, &a.CreatedAt, &a.ResolvedAt, &a.Remarks)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "approval not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}

	var payload map[string]interface{}
	json.Unmarshal([]byte(a.Payload), &payload)

	respondJSON(w, 200, map[string]interface{}{
		"id": a.ID, "chainId": a.ChainID, "reference": a.Reference,
		"entityType": a.EntityType, "entityId": a.EntityID,
		"amountKobo": a.AmountKobo, "currency": a.Currency,
		"status": a.Status, "currentStep": a.CurrentStep, "maxStep": a.MaxStep,
		"requesterId": a.RequesterID, "requesterName": a.RequesterName,
		"payload": payload, "callbackUrl": a.CallbackURL.String,
		"createdAt": a.CreatedAt, "resolvedAt": a.ResolvedAt.Time, "remarks": a.Remarks.String,
	})
}

func handleApprove(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/approvals/"), "/")
	approvalID, err := strconv.Atoi(parts[0])
	if err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid approval id"})
		return
	}
	var body struct {
		ActorID   string `json:"actorId"`
		ActorName string `json:"actorName"`
		ActorRole string `json:"actorRole"`
		Remarks   string `json:"remarks,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.ActorID == "" || body.ActorRole == "" {
		respondJSON(w, 400, map[string]string{"error": "actorId and actorRole required"})
		return
	}
	tid := tenantID(r)

	tx, err := db.Begin()
	if err != nil {
		failClosed(w, err)
		return
	}
	defer tx.Rollback()

	// Lock the approval row
	var currentStep, maxStep int
	var status string
	var chainID int
	var amountKobo int64
	err = tx.QueryRow(`
		SELECT current_step, max_step, status, chain_id, amount_kobo
		FROM approvals
		WHERE id = $1 AND tenant_id = $2
		FOR UPDATE`, approvalID, tid).Scan(&currentStep, &maxStep, &status, &chainID, &amountKobo)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "approval not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if status != "pending" {
		respondJSON(w, 409, map[string]string{"error": "approval is not pending"})
		return
	}

	// Verify actor role matches current step requirement and amount bounds
	var requiredRole string
	var minAmt, maxAmt int64
	err = tx.QueryRow(`
		SELECT role_required, min_amount_kobo, max_amount_kobo
		FROM approval_steps
		WHERE chain_id = $1 AND step_number = $2`, chainID, currentStep).Scan(&requiredRole, &minAmt, &maxAmt)
	if err != nil {
		failClosed(w, err)
		return
	}
	if body.ActorRole != requiredRole {
		respondJSON(w, 403, map[string]string{
			"error": fmt.Sprintf("role %s cannot approve step %d (requires %s)", body.ActorRole, currentStep, requiredRole),
		})
		return
	}
	if amountKobo < minAmt || amountKobo > maxAmt {
		respondJSON(w, 403, map[string]string{
			"error": fmt.Sprintf("amount %d kobo outside step bounds [%d, %d]", amountKobo, minAmt, maxAmt),
		})
		return
	}

	newStep := currentStep + 1
	newStatus := "pending"
	var resolvedAt interface{}
	if newStep > maxStep {
		newStatus = "approved"
		resolvedAt = time.Now()
	}

	_, err = tx.Exec(`
		UPDATE approvals
		SET status = $1, current_step = $2, resolved_at = $3, remarks = $4, updated_at = NOW()
		WHERE id = $5`, newStatus, newStep, resolvedAt, body.Remarks, approvalID)
	if err != nil {
		failClosed(w, err)
		return
	}

	_, err = tx.Exec(`
		INSERT INTO approval_events (approval_id, tenant_id, event_type, actor_id, actor_name, actor_role, step_number, remarks)
		VALUES ($1, $2, 'approved', $3, $4, $5, $6, $7)`,
		approvalID, tid, body.ActorID, body.ActorName, body.ActorRole, currentStep, body.Remarks)
	if err != nil {
		failClosed(w, err)
		return
	}

	if newStatus == "approved" {
		_, err = tx.Exec(`
			INSERT INTO approval_events (approval_id, tenant_id, event_type, actor_id, actor_name, actor_role, step_number, remarks)
			VALUES ($1, $2, 'step_advanced', $3, $4, $5, $6, 'Final approval reached')`,
			approvalID, tid, body.ActorID, body.ActorName, body.ActorRole, currentStep)
		if err != nil {
			failClosed(w, err)
			return
		}
		// Fire callback if configured
		go fireCallback(approvalID)
	}

	if err := tx.Commit(); err != nil {
		failClosed(w, err)
		return
	}

	respondJSON(w, 200, map[string]interface{}{
		"id": approvalID, "status": newStatus, "currentStep": newStep, "maxStep": maxStep,
	})
}

func handleReject(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/approvals/"), "/")
	approvalID, err := strconv.Atoi(parts[0])
	if err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid approval id"})
		return
	}
	var body struct {
		ActorID   string `json:"actorId"`
		ActorName string `json:"actorName"`
		ActorRole string `json:"actorRole"`
		Remarks   string `json:"remarks,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if body.ActorID == "" {
		respondJSON(w, 400, map[string]string{"error": "actorId required"})
		return
	}
	tid := tenantID(r)

	tx, err := db.Begin()
	if err != nil {
		failClosed(w, err)
		return
	}
	defer tx.Rollback()

	var status string
	err = tx.QueryRow(`
		SELECT status FROM approvals WHERE id = $1 AND tenant_id = $2 FOR UPDATE`,
		approvalID, tid).Scan(&status)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "approval not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if status != "pending" {
		respondJSON(w, 409, map[string]string{"error": "approval is not pending"})
		return
	}

	_, err = tx.Exec(`
		UPDATE approvals SET status = 'rejected', resolved_at = NOW(), remarks = $1, updated_at = NOW()
		WHERE id = $2`, body.Remarks, approvalID)
	if err != nil {
		failClosed(w, err)
		return
	}

	_, err = tx.Exec(`
		INSERT INTO approval_events (approval_id, tenant_id, event_type, actor_id, actor_name, actor_role, step_number, remarks)
		VALUES ($1, $2, 'rejected', $3, $4, $5, 0, $6)`,
		approvalID, tid, body.ActorID, body.ActorName, body.ActorRole, body.Remarks)
	if err != nil {
		failClosed(w, err)
		return
	}

	if err := tx.Commit(); err != nil {
		failClosed(w, err)
		return
	}

	respondJSON(w, 200, map[string]interface{}{
		"id": approvalID, "status": "rejected",
	})
}

func handleListPending(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	tid := tenantID(r)
	actorRole := r.URL.Query().Get("role")
	if actorRole == "" {
		respondJSON(w, 400, map[string]string{"error": "role query parameter required"})
		return
	}

	// Find approvals where current step requires this role
	rows, err := db.Query(`
		SELECT a.id, a.reference, a.entity_type, a.entity_id, a.amount_kobo, a.currency,
			a.current_step, a.max_step, a.requester_id, a.requester_name, a.created_at
		FROM approvals a
		JOIN approval_steps s ON s.chain_id = a.chain_id AND s.step_number = a.current_step
		WHERE a.tenant_id = $1 AND a.status = 'pending' AND s.role_required = $2
		ORDER BY a.created_at DESC`, tid, actorRole)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()

	var items []map[string]interface{}
	for rows.Next() {
		var id, currentStep, maxStep int
		var ref, entityType, entityID, currency, requesterID, requesterName string
		var amountKobo int64
		var createdAt time.Time
		if err := rows.Scan(&id, &ref, &entityType, &entityID, &amountKobo, &currency,
			&currentStep, &maxStep, &requesterID, &requesterName, &createdAt); err == nil {
			items = append(items, map[string]interface{}{
				"id": id, "reference": ref, "entityType": entityType, "entityId": entityID,
				"amountKobo": amountKobo, "currency": currency,
				"currentStep": currentStep, "maxStep": maxStep,
				"requesterId": requesterID, "requesterName": requesterName, "createdAt": createdAt,
			})
		}
	}
	respondJSON(w, 200, map[string]interface{}{"pending": items, "total": len(items)})
}

func handleListEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/approvals/"), "/")
	approvalID, err := strconv.Atoi(parts[0])
	if err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid approval id"})
		return
	}
	tid := tenantID(r)

	rows, err := db.Query(`
		SELECT event_type, actor_id, actor_name, actor_role, step_number, remarks, created_at
		FROM approval_events
		WHERE approval_id = $1 AND tenant_id = $2
		ORDER BY created_at ASC`, approvalID, tid)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()

	var events []map[string]interface{}
	for rows.Next() {
		var eventType, actorID, actorName, actorRole, remarks string
		var stepNumber int
		var createdAt time.Time
		if err := rows.Scan(&eventType, &actorID, &actorName, &actorRole, &stepNumber, &remarks, &createdAt); err == nil {
			events = append(events, map[string]interface{}{
				"eventType": eventType, "actorId": actorID, "actorName": actorName,
				"actorRole": actorRole, "stepNumber": stepNumber, "remarks": remarks, "createdAt": createdAt,
			})
		}
	}
	respondJSON(w, 200, map[string]interface{}{"events": events, "total": len(events)})
}

// ── Callback ──────────────────────────────────────────────────────────────────

func fireCallback(approvalID int) {
	var callbackURL string
	var payloadStr string
	err := db.QueryRow(`
		SELECT callback_url, payload FROM approvals WHERE id = $1 AND callback_url IS NOT NULL AND callback_url <> ''`,
		approvalID).Scan(&callbackURL, &payloadStr)
	if err != nil {
		return
	}
	payload := map[string]interface{}{
		"approvalId": approvalID,
		"status":     "approved",
		"payload":    payloadStr,
	}
	body, _ := json.Marshal(payload)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(callbackURL, "application/json", bytes.NewReader(body))
	if err != nil {
		log.Printf("[%s] callback failed for approval %d: %v", serviceName, approvalID, err)
		return
	}
	resp.Body.Close()
	log.Printf("[%s] callback for approval %d: %d", serviceName, approvalID, resp.StatusCode)
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	initDB()

	port := getEnv("PORT", "8650")
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", livezHandler)
	mux.HandleFunc("/metrics", metricsHandler)

	mux.HandleFunc("/v1/chains", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			handleCreateChain(w, r)
		case "GET":
			handleListChains(w, r)
		default:
			respondJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/v1/chains/", handleGetChain)

	mux.HandleFunc("/v1/approvals", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			handleSubmitApproval(w, r)
		case "GET":
			handleListPending(w, r)
		default:
			respondJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/v1/approvals/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1/approvals/")
		if strings.HasSuffix(path, "/approve") {
			handleApprove(w, r)
			return
		}
		if strings.HasSuffix(path, "/reject") {
			handleReject(w, r)
			return
		}
		if strings.HasSuffix(path, "/events") {
			handleListEvents(w, r)
			return
		}
		handleGetApproval(w, r)
	})

	server := &http.Server{
		Addr:         ":" + port,
		Handler:      loggingMiddleware(corsMiddleware(countingMiddleware(mux))),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	log.Printf("[%s] starting on :%s", serviceName, port)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("[%s] server error: %v", serviceName, err)
	}
}
