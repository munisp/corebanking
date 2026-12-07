package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

// registerMissingRoutes registers all W23 FTA missing backend routes.
func registerMissingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/ensemble/weights", getV1EnsembleWeights)
}

func getV1EnsembleWeights(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, transaction_id, status, created_at FROM fraud_cases WHERE status = 'scored' ORDER BY created_at DESC LIMIT $1 OFFSET $2`, limit, (page-1)*limit)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, txnID, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &txnID, &status, &createdAt); err != nil { continue }
		items = append(items, map[string]interface{}{ "id": id, "transaction_id": txnID, "status": status, "createdAt": createdAt })
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM fraud_cases WHERE status = 'scored'`).Scan(&total)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "items": items, "total": total, "page": page, "limit": limit })
}