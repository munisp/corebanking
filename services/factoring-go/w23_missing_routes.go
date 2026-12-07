package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// registerMissingRoutes registers all W23 FTA missing backend routes.
func registerMissingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/applications/:param/invoices", getApiV1ApplicationsByParamInvoices)
	mux.HandleFunc("/api/v1/applications/:param/invoices", postApiV1ApplicationsByParamInvoices)
}

func getApiV1ApplicationsByParamInvoices(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	parts := strings.Split(r.URL.Path, "/")
	param := parts[len(parts)-1]
	if param == "" { param = parts[len(parts)-2] }
	var id, name, status string
	var createdAt time.Time
	err := db.QueryRow(`SELECT id, name, status, created_at FROM api WHERE id = $1 AND tenant_id = $2`, param, tenantID).Scan(&id, &name, &status, &createdAt)
	if err == sql.ErrNoRows {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "id": id, "name": name, "status": status, "createdAt": createdAt })
}

func postApiV1ApplicationsByParamInvoices(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid body"})
		return
	}
	id := fmt.Sprintf("%d", time.Now().UnixNano())
	_, err := db.Exec(`INSERT INTO api (id, tenant_id, data, created_at) VALUES ($1, $2, $3, NOW())`, id, tenantID, body)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{ "id": id, "status": "created" })
}