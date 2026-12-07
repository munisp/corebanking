package main

// W35g: branch queue management endpoints (tenant-admin tellerApi /queue/*).
// Dedicated PG tables (tenant-scoped), transactional call-next with
// SELECT ... FOR UPDATE SKIP LOCKED, fail-closed 503 on any store error.

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func ensureW35QueueSchema() {
	if db == nil {
		return
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS queue_tickets (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			branch_code TEXT,
			customer_name TEXT,
			service_type TEXT,
			position INT NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'waiting'
				CHECK (status IN ('waiting','called','serving','completed','cancelled','no_show')),
			window_id TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_queue_tickets_tenant ON queue_tickets(tenant_id, status, created_at)`,
		`CREATE TABLE IF NOT EXISTS queue_windows (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			branch_code TEXT,
			label TEXT,
			status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open','closed')),
			current_ticket_id TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_queue_windows_tenant ON queue_windows(tenant_id)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			log.Printf("[branch-operations-go] w35 queue schema init failed: %v — queue endpoints will 503", err)
			return
		}
	}
}

func w35QueueTenant(r *http.Request) (string, bool) {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		t = r.Header.Get("x-tenant-id")
	}
	return t, t != ""
}

func w35QueueID() string { return "Q" + strconv.FormatInt(time.Now().UnixNano(), 36) }

// handles POST /v1/queue/tickets/{id}/cancel|no-show|recall
func w35QueueTicketActionHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35QueueTenant(r)
	if !ok {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if r.Method != http.MethodPost {
		jsonResp(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/queue/tickets/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" {
		jsonResp(w, 404, map[string]string{"error": "not found"})
		return
	}
	ticketID, action := parts[0], parts[1]
	var newStatus string
	switch action {
	case "cancel":
		newStatus = "cancelled"
	case "no-show":
		newStatus = "no_show"
	case "recall":
		newStatus = "waiting"
	default:
		jsonResp(w, 404, map[string]string{"error": "not found"})
		return
	}
	var status string
	err := db.QueryRow(
		`UPDATE queue_tickets SET status=$1, updated_at=NOW()
		  WHERE id=$2 AND tenant_id=$3
		 RETURNING status`, newStatus, ticketID, tenantID).Scan(&status)
	if err == sql.ErrNoRows {
		jsonResp(w, 404, map[string]string{"error": "ticket not found"})
		return
	}
	if err != nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	jsonResp(w, 200, map[string]interface{}{"id": ticketID, "status": status})
}

// POST /v1/queue/call-next — atomically claim the oldest waiting ticket.
func w35QueueCallNextHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35QueueTenant(r)
	if !ok {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if r.Method != http.MethodPost {
		jsonResp(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	var req struct {
		WindowID   string `json:"window_id"`
		BranchCode string `json:"branch_code"`
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&req)
	}

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	defer tx.Rollback()

	var ticketID, status string
	var position int
	err = tx.QueryRowContext(r.Context(),
		`SELECT id, status, position FROM queue_tickets
		  WHERE tenant_id=$1 AND status='waiting'
		  ORDER BY created_at ASC
		  LIMIT 1 FOR UPDATE SKIP LOCKED`, tenantID).Scan(&ticketID, &status, &position)
	if err == sql.ErrNoRows {
		jsonResp(w, 404, map[string]string{"error": "no waiting tickets"})
		return
	}
	if err != nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	var windowPtr *string
	if req.WindowID != "" {
		windowPtr = &req.WindowID
	}
	if _, err = tx.ExecContext(r.Context(),
		`UPDATE queue_tickets SET status='called', window_id=$1, updated_at=NOW() WHERE id=$2`,
		windowPtr, ticketID); err != nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	if windowPtr != nil {
		if _, err = tx.ExecContext(r.Context(),
			`UPDATE queue_windows SET current_ticket_id=$1, updated_at=NOW() WHERE id=$2 AND tenant_id=$3`,
			ticketID, req.WindowID, tenantID); err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
	}
	if err = tx.Commit(); err != nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	jsonResp(w, 200, map[string]interface{}{
		"ticket_id": ticketID, "status": "called", "position": position, "window_id": windowPtr,
	})
}

// GET /v1/queue/windows — list service windows for the tenant.
func w35QueueWindowsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35QueueTenant(r)
	if !ok {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if r.Method != http.MethodGet {
		jsonResp(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	rows, err := db.Query(
		`SELECT id, branch_code, label, status, current_ticket_id, created_at, updated_at
		 FROM queue_windows WHERE tenant_id=$1 ORDER BY created_at ASC LIMIT 200`, tenantID)
	if err != nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	defer rows.Close()
	items := []interface{}{}
	for rows.Next() {
		var id, status string
		var branch, label, current *string
		var created, updated time.Time
		if err := rows.Scan(&id, &branch, &label, &status, &current, &created, &updated); err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		items = append(items, map[string]interface{}{
			"id": id, "branch_code": branch, "label": label, "status": status,
			"current_ticket_id": current, "created_at": created, "updated_at": updated,
		})
	}
	jsonResp(w, 200, map[string]interface{}{"windows": items, "total": len(items)})
}
