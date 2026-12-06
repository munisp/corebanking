package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/lib/pq"
)

var serviceName = "temporal-sagas-go"

var db *sql.DB
var sagaMu sync.RWMutex

// SagaStatus represents the 6 canonical saga states.
type SagaStatus string

const (
	SagaPending      SagaStatus = "pending"
	SagaRunning      SagaStatus = "running"
	SagaCompleted    SagaStatus = "completed"
	SagaFailed       SagaStatus = "failed"
	SagaCancelled    SagaStatus = "cancelled"
	SagaCompensating SagaStatus = "compensating"
)

// StepStatus represents the 5 canonical step states.
type StepStatus string

const (
	StepPending    StepStatus = "pending"
	StepRunning    StepStatus = "running"
	StepCompleted  StepStatus = "completed"
	StepFailed     StepStatus = "failed"
	StepCompensated StepStatus = "compensated"
)

// SagaDefinition holds the template for a saga type.
type SagaDefinition struct {
	Type             string   `json:"type"`
	Steps            []string `json:"steps"`
	CompensationSteps []string `json:"compensation_steps"`
}

var sagaDefinitions = map[string]SagaDefinition{
	"account-opening": {
		Type: "account-opening",
		Steps: []string{
			"validate-customer",
			"kyc-check",
			"risk-assessment",
			"create-account-ledger",
			"notify-customer",
		},
		CompensationSteps: []string{
			"reverse-notify-customer",
			"rollback-ledger-entry",
			"release-risk-hold",
			"clear-kyc-cache",
			"release-customer-lock",
		},
	},
	"payment-transfer": {
		Type: "payment-transfer",
		Steps: []string{
			"validate-accounts",
			"fraud-screening",
			"debit-source",
			"credit-destination",
			"notify-parties",
			"reconcile",
		},
		CompensationSteps: []string{
			"reverse-reconcile",
			"reverse-notify-parties",
			"debit-destination",
			"credit-source",
			"release-fraud-hold",
			"release-account-locks",
		},
	},
	"loan-disbursement": {
		Type: "loan-disbursement",
		Steps: []string{
			"validate-loan-agreement",
			"collateral-check",
			"approve-disbursement",
			"post-ledger-entry",
			"transfer-funds",
			"notify-borrower",
			"update-credit-bureau",
		},
		CompensationSteps: []string{
			"reverse-credit-bureau",
			"reverse-notify-borrower",
			"recall-funds",
			"rollback-ledger-entry",
			"release-collateral",
			"void-approval",
			"release-agreement-lock",
		},
	},
}

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func dbErr503(w http.ResponseWriter, op string, err error) {
	log.Printf("[%s] DB error during %s: %v", serviceName, op, err)
	respondJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error":  "service_unavailable",
		"detail": fmt.Sprintf("database error during %s", op),
	})
}

func tenantFromHeader(r *http.Request) string {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		t = "default"
	}
	return t
}

func genID() string {
	return fmt.Sprintf("SAG-%d-%x", time.Now().UnixNano(), time.Now().UnixNano()%0xFFFF)
}

func initSchema() {
	if db == nil {
		return
	}
	schema := `
CREATE TABLE IF NOT EXISTS sagas (
    id TEXT PRIMARY KEY,
    saga_type TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending','running','completed','failed','cancelled','compensating')),
    input_payload JSONB NOT NULL DEFAULT '{}',
    output_payload JSONB DEFAULT NULL,
    tenant_id TEXT NOT NULL DEFAULT 'default',
    correlation_id TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_sagas_tenant ON sagas(tenant_id);
CREATE INDEX IF NOT EXISTS idx_sagas_status ON sagas(status);
CREATE INDEX IF NOT EXISTS idx_sagas_type ON sagas(saga_type);

CREATE TABLE IF NOT EXISTS saga_steps (
    id TEXT PRIMARY KEY DEFAULT gen_random_uuid()::text,
    saga_id TEXT NOT NULL REFERENCES sagas(id) ON DELETE CASCADE,
    step_name TEXT NOT NULL,
    step_order INT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending','running','completed','failed','compensated')),
    input_payload JSONB DEFAULT NULL,
    output_payload JSONB DEFAULT NULL,
    error_msg TEXT DEFAULT NULL,
    compensated BOOLEAN NOT NULL DEFAULT FALSE,
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    compensation_payload JSONB DEFAULT NULL
);
CREATE INDEX IF NOT EXISTS idx_saga_steps_saga ON saga_steps(saga_id);
CREATE INDEX IF NOT EXISTS idx_saga_steps_status ON saga_steps(status);
`
	if _, err := db.Exec(schema); err != nil {
		log.Printf("[%s] schema init failed: %v", serviceName, err)
	} else {
		log.Printf("[%s] schema initialized", serviceName)
	}
}

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@localhost:5432/temporal_sagas_go?sslmode=disable"
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[%s] DB open failed: %v", serviceName, err)
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		log.Printf("[%s] DB ping failed: %v", serviceName, err)
		db.Close()
		db = nil
		return
	}
	log.Printf("[%s] PostgreSQL connected", serviceName)
	initSchema()
}

// createSaga starts a new saga with its steps.
func createSaga(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		SagaType      string                 `json:"saga_type"`
		Input         map[string]interface{} `json:"input"`
		CorrelationID string                 `json:"correlation_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	def, ok := sagaDefinitions[req.SagaType]
	if !ok {
		valid := make([]string, 0, len(sagaDefinitions))
		for k := range sagaDefinitions {
			valid = append(valid, k)
		}
		respondJSON(w, http.StatusBadRequest, map[string]interface{}{
			"error":        "unknown saga_type",
			"valid_types":  valid,
		})
		return
	}
	if db == nil {
		dbErr503(w, "createSaga", fmt.Errorf("database not connected"))
		return
	}

	sagaID := genID()
	tenantID := tenantFromHeader(r)
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = fmt.Sprintf("corr-%d", time.Now().UnixNano())
	}
	inputPayload, _ := json.Marshal(req.Input)

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		dbErr503(w, "createSaga begin", err)
		return
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(r.Context(),
		`INSERT INTO sagas (id, saga_type, status, input_payload, tenant_id, correlation_id)
		 VALUES ($1, $2, 'pending', $3, $4, $5)`,
		sagaID, def.Type, inputPayload, tenantID, corrID,
	)
	if err != nil {
		dbErr503(w, "createSaga insert saga", err)
		return
	}
	for i, stepName := range def.Steps {
		_, err = tx.ExecContext(r.Context(),
			`INSERT INTO saga_steps (saga_id, step_name, step_order, status)
			 VALUES ($1, $2, $3, 'pending')`,
			sagaID, stepName, i,
		)
		if err != nil {
			dbErr503(w, "createSaga insert step", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		dbErr503(w, "createSaga commit", err)
		return
	}

	respondJSON(w, http.StatusCreated, map[string]interface{}{
		"saga_id":        sagaID,
		"saga_type":      def.Type,
		"status":         "pending",
		"correlation_id": corrID,
		"tenant_id":      tenantID,
	})
}

// getSaga retrieves a saga and its steps.
func getSaga(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 2 {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "saga_id required"})
		return
	}
	sagaID := parts[len(parts)-1]
	tenantID := tenantFromHeader(r)

	if db == nil {
		dbErr503(w, "getSaga", fmt.Errorf("database not connected"))
		return
	}

	var saga struct {
		ID            string     `json:"id"`
		SagaType      string     `json:"saga_type"`
		Status        string     `json:"status"`
		InputPayload  []byte     `json:"input_payload"`
		OutputPayload []byte     `json:"output_payload"`
		TenantID      string     `json:"tenant_id"`
		CorrelationID string     `json:"correlation_id"`
		CreatedAt     time.Time  `json:"created_at"`
		UpdatedAt     time.Time  `json:"updated_at"`
		CompletedAt   *time.Time `json:"completed_at,omitempty"`
	}
	err := db.QueryRowContext(r.Context(),
		`SELECT id, saga_type, status, input_payload, output_payload, tenant_id, correlation_id, created_at, updated_at, completed_at
		 FROM sagas WHERE id = $1 AND tenant_id = $2`,
		sagaID, tenantID,
	).Scan(&saga.ID, &saga.SagaType, &saga.Status, &saga.InputPayload, &saga.OutputPayload,
		&saga.TenantID, &saga.CorrelationID, &saga.CreatedAt, &saga.UpdatedAt, &saga.CompletedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "saga not found"})
		return
	}
	if err != nil {
		dbErr503(w, "getSaga", err)
		return
	}

	rows, err := db.QueryContext(r.Context(),
		`SELECT step_name, step_order, status, input_payload, output_payload, error_msg, compensated, started_at, completed_at
		 FROM saga_steps WHERE saga_id = $1 ORDER BY step_order`,
		sagaID,
	)
	if err != nil {
		dbErr503(w, "getSaga steps", err)
		return
	}
	defer rows.Close()

	var steps []map[string]interface{}
	for rows.Next() {
		var name, status string
		var order int
		var inputP, outputP, errMsg []byte
		var compensated bool
		var startedAt, completedAt sql.NullTime
		if err := rows.Scan(&name, &order, &status, &inputP, &outputP, &errMsg, &compensated, &startedAt, &completedAt); err != nil {
			continue
		}
		step := map[string]interface{}{
			"step_name":   name,
			"step_order":  order,
			"status":      status,
			"compensated": compensated,
		}
		if startedAt.Valid {
			step["started_at"] = startedAt.Time.Format(time.RFC3339)
		}
		if completedAt.Valid {
			step["completed_at"] = completedAt.Time.Format(time.RFC3339)
		}
		if len(errMsg) > 0 {
			step["error_msg"] = string(errMsg)
		}
		steps = append(steps, step)
	}

	resp := map[string]interface{}{
		"id":             saga.ID,
		"saga_type":      saga.SagaType,
		"status":         saga.Status,
		"tenant_id":      saga.TenantID,
		"correlation_id": saga.CorrelationID,
		"created_at":     saga.CreatedAt.Format(time.RFC3339),
		"updated_at":     saga.UpdatedAt.Format(time.RFC3339),
		"steps":          steps,
	}
	if saga.CompletedAt != nil {
		resp["completed_at"] = saga.CompletedAt.Format(time.RFC3339)
	}
	if len(saga.InputPayload) > 0 {
		var inputObj map[string]interface{}
		json.Unmarshal(saga.InputPayload, &inputObj)
		resp["input"] = inputObj
	}
	if len(saga.OutputPayload) > 0 {
		var outputObj map[string]interface{}
		json.Unmarshal(saga.OutputPayload, &outputObj)
		resp["output"] = outputObj
	}
	respondJSON(w, http.StatusOK, resp)
}

// advanceSaga advances the next pending step.
func advanceSaga(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "saga_id required"})
		return
	}
	sagaID := parts[1]
	tenantID := tenantFromHeader(r)

	var body struct {
		Output map[string]interface{} `json:"output"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	outputPayload, _ := json.Marshal(body.Output)

	if db == nil {
		dbErr503(w, "advanceSaga", fmt.Errorf("database not connected"))
		return
	}

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		dbErr503(w, "advanceSaga begin", err)
		return
	}
	defer tx.Rollback()

	// Verify saga exists and belongs to tenant
	var status string
	err = tx.QueryRowContext(r.Context(),
		`SELECT status FROM sagas WHERE id = $1 AND tenant_id = $2`,
		sagaID, tenantID,
	).Scan(&status)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "saga not found"})
		return
	}
	if err != nil {
		dbErr503(w, "advanceSaga select", err)
		return
	}
	if status == string(SagaCompleted) || status == string(SagaFailed) || status == string(SagaCancelled) {
		respondJSON(w, http.StatusConflict, map[string]string{"error": "saga already terminal", "status": status})
		return
	}

	now := time.Now().UTC()
	// Complete current running step
	res, err := tx.ExecContext(r.Context(),
		`UPDATE saga_steps SET status = 'completed', output_payload = $1, completed_at = $2
		 WHERE saga_id = $3 AND status = 'running'`,
		outputPayload, now, sagaID,
	)
	if err != nil {
		dbErr503(w, "advanceSaga complete running", err)
		return
	}
	runningCompleted, _ := res.RowsAffected()

	// If no running step, this might be the first advance — mark saga as running
	if status == string(SagaPending) {
		_, err = tx.ExecContext(r.Context(),
			`UPDATE sagas SET status = 'running', updated_at = $1 WHERE id = $2`,
			now, sagaID,
		)
		if err != nil {
			dbErr503(w, "advanceSaga start saga", err)
			return
		}
	}

	// Start next pending step
	var nextStepID string
	err = tx.QueryRowContext(r.Context(),
		`SELECT id FROM saga_steps WHERE saga_id = $1 AND status = 'pending' ORDER BY step_order LIMIT 1`,
		sagaID,
	).Scan(&nextStepID)
	if err == sql.ErrNoRows {
		// No more steps — saga complete
		_, err = tx.ExecContext(r.Context(),
			`UPDATE sagas SET status = 'completed', output_payload = $1, completed_at = $2, updated_at = $2 WHERE id = $3`,
			outputPayload, now, sagaID,
		)
		if err != nil {
			dbErr503(w, "advanceSaga complete saga", err)
			return
		}
	} else if err != nil {
		dbErr503(w, "advanceSaga find next", err)
		return
	} else {
		_, err = tx.ExecContext(r.Context(),
			`UPDATE saga_steps SET status = 'running', started_at = $1 WHERE id = $2`,
			now, nextStepID,
		)
		if err != nil {
			dbErr503(w, "advanceSaga start step", err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		dbErr503(w, "advanceSaga commit", err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"saga_id":   sagaID,
		"advanced":  true,
		"step_done": runningCompleted > 0,
	})
}

// failSaga marks the current running step as failed and triggers compensation.
func failSaga(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "saga_id required"})
		return
	}
	sagaID := parts[1]
	tenantID := tenantFromHeader(r)

	var body struct {
		Error string `json:"error"`
	}
	json.NewDecoder(r.Body).Decode(&body)

	if db == nil {
		dbErr503(w, "failSaga", fmt.Errorf("database not connected"))
		return
	}

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		dbErr503(w, "failSaga begin", err)
		return
	}
	defer tx.Rollback()

	var status string
	err = tx.QueryRowContext(r.Context(),
		`SELECT status FROM sagas WHERE id = $1 AND tenant_id = $2`,
		sagaID, tenantID,
	).Scan(&status)
	if err == sql.ErrNoRows {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "saga not found"})
		return
	}
	if err != nil {
		dbErr503(w, "failSaga select", err)
		return
	}
	if status == string(SagaCompleted) || status == string(SagaFailed) || status == string(SagaCancelled) {
		respondJSON(w, http.StatusConflict, map[string]string{"error": "saga already terminal", "status": status})
		return
	}

	now := time.Now().UTC()
	// Mark running step as failed
	_, err = tx.ExecContext(r.Context(),
		`UPDATE saga_steps SET status = 'failed', error_msg = $1, completed_at = $2
		 WHERE saga_id = $3 AND status = 'running'`,
		body.Error, now, sagaID,
	)
	if err != nil {
		dbErr503(w, "failSaga mark failed", err)
		return
	}

	// Mark saga as compensating
	_, err = tx.ExecContext(r.Context(),
		`UPDATE sagas SET status = 'compensating', updated_at = $1 WHERE id = $2`,
		now, sagaID,
	)
	if err != nil {
		dbErr503(w, "failSaga compensating", err)
		return
	}

	// Mark all completed steps as compensated (reverse order)
	_, err = tx.ExecContext(r.Context(),
		`UPDATE saga_steps SET status = 'compensated', compensated = TRUE, completed_at = $1
		 WHERE saga_id = $2 AND status = 'completed'`,
		now, sagaID,
	)
	if err != nil {
		dbErr503(w, "failSaga compensate", err)
		return
	}

	// Mark saga as failed
	_, err = tx.ExecContext(r.Context(),
		`UPDATE sagas SET status = 'failed', updated_at = $1 WHERE id = $2`,
		now, sagaID,
	)
	if err != nil {
		dbErr503(w, "failSaga final", err)
		return
	}

	if err := tx.Commit(); err != nil {
		dbErr503(w, "failSaga commit", err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"saga_id":     sagaID,
		"status":      "failed",
		"compensated": true,
	})
}

// cancelSaga cancels a pending or running saga.
func cancelSaga(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "saga_id required"})
		return
	}
	sagaID := parts[1]
	tenantID := tenantFromHeader(r)

	if db == nil {
		dbErr503(w, "cancelSaga", fmt.Errorf("database not connected"))
		return
	}

	res, err := db.ExecContext(r.Context(),
		`UPDATE sagas SET status = 'cancelled', updated_at = NOW()
		 WHERE id = $1 AND tenant_id = $2 AND status IN ('pending','running')`,
		sagaID, tenantID,
	)
	if err != nil {
		dbErr503(w, "cancelSaga", err)
		return
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		respondJSON(w, http.StatusConflict, map[string]string{"error": "saga not found or not cancellable"})
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"saga_id":  sagaID,
		"status":   "cancelled",
		"cancelled": true,
	})
}

// listSagas returns paginated sagas for a tenant.
func listSagas(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	tenantID := tenantFromHeader(r)
	statusFilter := r.URL.Query().Get("status")
	sagaType := r.URL.Query().Get("saga_type")
	limit := 50

	if db == nil {
		dbErr503(w, "listSagas", fmt.Errorf("database not connected"))
		return
	}

	query := `SELECT id, saga_type, status, tenant_id, correlation_id, created_at, updated_at, completed_at FROM sagas WHERE tenant_id = $1`
	args := []interface{}{tenantID}
	argIdx := 1
	if statusFilter != "" {
		argIdx++
		query += fmt.Sprintf(" AND status = $%d", argIdx)
		args = append(args, statusFilter)
	}
	if sagaType != "" {
		argIdx++
		query += fmt.Sprintf(" AND saga_type = $%d", argIdx)
		args = append(args, sagaType)
	}
	argIdx++
	query += fmt.Sprintf(" ORDER BY created_at DESC LIMIT $%d", argIdx)
	args = append(args, limit)

	rows, err := db.QueryContext(r.Context(), query, args...)
	if err != nil {
		dbErr503(w, "listSagas", err)
		return
	}
	defer rows.Close()

	var items []map[string]interface{}
	for rows.Next() {
		var id, sagaType, status, tenant, corrID string
		var createdAt, updatedAt time.Time
		var completedAt sql.NullTime
		if err := rows.Scan(&id, &sagaType, &status, &tenant, &corrID, &createdAt, &updatedAt, &completedAt); err != nil {
			continue
		}
		item := map[string]interface{}{
			"id":             id,
			"saga_type":      sagaType,
			"status":         status,
			"tenant_id":      tenant,
			"correlation_id": corrID,
			"created_at":     createdAt.Format(time.RFC3339),
			"updated_at":     updatedAt.Format(time.RFC3339),
		}
		if completedAt.Valid {
			item["completed_at"] = completedAt.Time.Format(time.RFC3339)
		}
		items = append(items, item)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"sagas": items,
		"count": len(items),
	})
}

// listDefinitions returns available saga definitions.
func listDefinitions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defs := make([]map[string]interface{}, 0, len(sagaDefinitions))
	for _, def := range sagaDefinitions {
		defs = append(defs, map[string]interface{}{
			"type":               def.Type,
			"steps":              def.Steps,
			"compensation_steps": def.CompensationSteps,
		})
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"definitions": defs,
		"count":       len(defs),
	})
}

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "healthy",
		"service": serviceName,
		"version": "1.0.0",
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "reason": "database not connected"})
		return
	}
	if err := db.PingContext(r.Context()); err != nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "reason": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]string{"status": "alive"})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	if db != nil {
		var total, pending, running, completed, failed, cancelled, compensating int
		db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM sagas`).Scan(&total)
		db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM sagas WHERE status='pending'`).Scan(&pending)
		db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM sagas WHERE status='running'`).Scan(&running)
		db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM sagas WHERE status='completed'`).Scan(&completed)
		db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM sagas WHERE status='failed'`).Scan(&failed)
		db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM sagas WHERE status='cancelled'`).Scan(&cancelled)
		db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM sagas WHERE status='compensating'`).Scan(&compensating)
		fmt.Fprintf(w, "# TYPE saga_total gauge\nsaga_total{service=%q} %d\n", serviceName, total)
		fmt.Fprintf(w, "# TYPE saga_status gauge\nsaga_status{service=%q,status=\"pending\"} %d\n", serviceName, pending)
		fmt.Fprintf(w, "saga_status{service=%q,status=\"running\"} %d\n", serviceName, running)
		fmt.Fprintf(w, "saga_status{service=%q,status=\"completed\"} %d\n", serviceName, completed)
		fmt.Fprintf(w, "saga_status{service=%q,status=\"failed\"} %d\n", serviceName, failed)
		fmt.Fprintf(w, "saga_status{service=%q,status=\"cancelled\"} %d\n", serviceName, cancelled)
		fmt.Fprintf(w, "saga_status{service=%q,status=\"compensating\"} %d\n", serviceName, compensating)
	}
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/healthz") && !strings.HasPrefix(r.URL.Path, "/livez") && !strings.HasPrefix(r.URL.Path, "/readyz") {
			log.Printf("[%s] %s %s %v", serviceName, r.Method, r.URL.Path, time.Since(start))
		}
	})
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	initDB()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", livezHandler)
	mux.HandleFunc("/metrics", metricsHandler)
	mux.HandleFunc("/sagas", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			createSaga(w, r)
		} else if r.Method == http.MethodGet {
			listSagas(w, r)
		} else {
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/sagas/definitions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			listDefinitions(w, r)
		} else {
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/sagas/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.Trim(r.URL.Path, "/")
		parts := strings.Split(path, "/")
		if len(parts) < 2 {
			respondJSON(w, http.StatusBadRequest, map[string]string{"error": "saga_id required"})
			return
		}
		switch len(parts) {
		case 2:
			if r.Method == http.MethodGet {
				getSaga(w, r)
			} else {
				respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			}
		case 3:
			action := parts[2]
			switch action {
			case "advance":
				advanceSaga(w, r)
			case "fail":
				failSaga(w, r)
			case "cancel":
				cancelSaga(w, r)
			default:
				respondJSON(w, http.StatusNotFound, map[string]string{"error": "unknown action"})
			}
		default:
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		}
	})

	port := getEnv("PORT", "8044")
	server := &http.Server{
		Addr:         ":" + port,
		Handler:      loggingMiddleware(mux),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Printf("[%s] starting on :%s", serviceName, port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[%s] server error: %v", serviceName, err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Printf("[%s] shutting down...", serviceName)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		log.Printf("[%s] shutdown error: %v", serviceName, err)
	}
	if db != nil {
		db.Close()
	}
	log.Printf("[%s] stopped", serviceName)
}
