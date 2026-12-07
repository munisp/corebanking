package main

// Wave 35i: single-message endpoints.
//   GET   /v1/whatsapp/messages/{id} — message detail (tenant-scoped)
//   PATCH /v1/whatsapp/messages/{id} — status update (allowlisted statuses)

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gorilla/mux"
)

func ensureW35iWASchema() {
	if db == nil {
		return
	}
	_, _ = db.Exec(`ALTER TABLE wa_messages ADD COLUMN IF NOT EXISTS tenant_id TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_wa_messages_tenant ON wa_messages(tenant_id)`)
}

func waMessageGet(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "store unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 400, map[string]string{"error": "X-Tenant-ID header is required"})
		return
	}
	id := mux.Vars(r)["id"]
	var m WAMessage
	var createdAt time.Time
	err := db.QueryRow(`SELECT id, wa_message_id, phone_number, direction, template_name, message_type, content, status, delivered_at, read_at, created_at
		FROM wa_messages WHERE (id = $1 OR wa_message_id = $1) AND tenant_id = $2`, id, tenantID).Scan(
		&m.ID, &m.WAMessageID, &m.PhoneNumber, &m.Direction, &m.TemplateName, &m.MessageType, &m.Content, &m.Status, &m.DeliveredAt, &m.ReadAt, &createdAt)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "message not found"})
		return
	}
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "store unavailable"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{
		"id": m.ID, "waMessageId": m.WAMessageID, "phoneNumber": m.PhoneNumber,
		"direction": m.Direction, "templateName": m.TemplateName, "messageType": m.MessageType,
		"content": m.Content, "status": m.Status, "deliveredAt": m.DeliveredAt,
		"readAt": m.ReadAt, "createdAt": createdAt,
	})
}

func waMessagePatch(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "store unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 400, map[string]string{"error": "X-Tenant-ID header is required"})
		return
	}
	id := mux.Vars(r)["id"]
	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON body"})
		return
	}
	switch req.Status {
	case "sent", "delivered", "read", "failed":
	default:
		respondJSON(w, 422, map[string]string{"error": "status must be one of sent, delivered, read, failed"})
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var q string
	switch req.Status {
	case "delivered":
		q = `UPDATE wa_messages SET status = $3, delivered_at = $4 WHERE (id = $1 OR wa_message_id = $1) AND tenant_id = $2`
	case "read":
		q = `UPDATE wa_messages SET status = $3, read_at = $4 WHERE (id = $1 OR wa_message_id = $1) AND tenant_id = $2`
	default:
		q = `UPDATE wa_messages SET status = $3 WHERE (id = $1 OR wa_message_id = $1) AND tenant_id = $2`
	}
	var res sql.Result
	var err error
	if req.Status == "delivered" || req.Status == "read" {
		res, err = db.Exec(q, id, tenantID, req.Status, now)
	} else {
		res, err = db.Exec(q, id, tenantID, req.Status)
	}
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "store unavailable"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, 404, map[string]string{"error": "message not found"})
		return
	}
	respondJSON(w, 200, map[string]string{"id": id, "status": req.Status})
}

func registerW35iWARoutes(r *mux.Router) {
	r.HandleFunc("/v1/whatsapp/messages/{id}", permifyAuthzGuard("notification", "view", waMessageGet)).Methods("GET")
	r.HandleFunc("/v1/whatsapp/messages/{id}", permifyAuthzGuard("notification", "manage", waMessagePatch)).Methods("PATCH")
}
