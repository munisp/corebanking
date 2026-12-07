package main

// Wave 35i: GET /v1/messages/{id} — single SWIFT message detail
// (tenant-scoped, fail-closed). The gateway strips the /swift prefix, so the
// frontend contract path arrives here as /v1/messages/{id}.

import (
	"database/sql"
	"net/http"
	"strings"
	"time"
)

func handleW35iMessageByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respond(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	if db == nil {
		respond(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respond(w, http.StatusBadRequest, map[string]string{"error": "X-Tenant-ID header is required"})
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/messages/"), "/")
	if id == "" || strings.Contains(id, "/") {
		respond(w, http.StatusNotFound, map[string]string{"error": "message id required"})
		return
	}

	var msgType, direction, senderBIC, receiverBIC, currency, reference, status string
	var amount float64
	var iso bool
	var createdAt, updatedAt time.Time
	err := db.QueryRow(`SELECT message_type, direction, sender_bic, receiver_bic, amount, currency, reference, status, iso20022, created_at, updated_at
		FROM swift_messages WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(
		&msgType, &direction, &senderBIC, &receiverBIC, &amount, &currency, &reference, &status, &iso, &createdAt, &updatedAt)
	if err == sql.ErrNoRows {
		respond(w, http.StatusNotFound, map[string]string{"error": "message not found"})
		return
	}
	if err != nil {
		respond(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	respond(w, http.StatusOK, map[string]interface{}{
		"id": id, "message_type": msgType, "direction": direction,
		"sender_bic": senderBIC, "receiver_bic": receiverBIC,
		"amount": amount, "currency": currency, "reference": reference,
		"status": status, "iso20022": iso, "created_at": createdAt, "updated_at": updatedAt,
	})
}
