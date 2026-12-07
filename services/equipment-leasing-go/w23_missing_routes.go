package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// registerMissingRoutes registers all W23 FTA missing backend routes.
func registerMissingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/leases", getV1Leases)
	mux.HandleFunc("/v1/leases/:param", getV1LeasesByParam)
	mux.HandleFunc("/v1/leases", postV1Leases)
	mux.HandleFunc("/v1/leases/:param/schedule", getV1LeasesByParamSchedule)
	mux.HandleFunc("/v1/leases", getV1Leases1)
}

func getV1Leases(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM v1_leases WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, name, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &status, &createdAt); err != nil { continue }
		items = append(items, map[string]interface{}{ "id": id, "name": name, "status": status, "createdAt": createdAt })
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM v1_leases WHERE tenant_id = $1`, tenantID).Scan(&total)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "items": items, "total": total, "page": page, "limit": limit })
}

func getV1LeasesByParam(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	parts := strings.Split(r.URL.Path, "/")
	param := parts[len(parts)-1]
	if param == "" { param = parts[len(parts)-2] }
	var id, name, status string
	var createdAt time.Time
	err := db.QueryRow(`SELECT id, name, status, created_at FROM v1 WHERE id = $1 AND tenant_id = $2`, param, tenantID).Scan(&id, &name, &status, &createdAt)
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

func postV1Leases(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid body"})
		return
	}
	id := fmt.Sprintf("%d", time.Now().UnixNano())
	_, err := db.Exec(`INSERT INTO v1 (id, tenant_id, data, created_at) VALUES ($1, $2, $3, NOW())`, id, tenantID, body)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{ "id": id, "status": "created" })
}

func getV1LeasesByParamSchedule(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	parts := strings.Split(r.URL.Path, "/")
	param := parts[len(parts)-1]
	if param == "" { param = parts[len(parts)-2] }
	var id, name, status string
	var createdAt time.Time
	err := db.QueryRow(`SELECT id, name, status, created_at FROM v1 WHERE id = $1 AND tenant_id = $2`, param, tenantID).Scan(&id, &name, &status, &createdAt)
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

func getV1Leases1(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM v1_leases WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, name, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &status, &createdAt); err != nil { continue }
		items = append(items, map[string]interface{}{ "id": id, "name": name, "status": status, "createdAt": createdAt })
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM v1_leases WHERE tenant_id = $1`, tenantID).Scan(&total)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "items": items, "total": total, "page": page, "limit": limit })
}