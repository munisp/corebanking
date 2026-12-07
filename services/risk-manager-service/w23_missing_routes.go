package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/mux"
)

var db *sql.DB

// RegisterMissingRoutes registers all W23 FTA missing backend routes.
func (s *RiskServer) RegisterMissingRoutes(r *mux.Router) {
	r.HandleFunc("/v1/scores/{param}", s.getV1ScoresByParam).Methods("GET")
	r.HandleFunc("/v1/distribution", s.getV1Distribution).Methods("GET")
	r.HandleFunc("/api/v1/profiles", s.getApiV1Profiles).Methods("GET")
	r.HandleFunc("/api/v1/profiles/{param}", s.getApiV1ProfilesByParam).Methods("GET")
	r.HandleFunc("/api/v1/assess", s.postApiV1Assess).Methods("POST")
	r.HandleFunc("/api/v1/distribution", s.getApiV1Distribution).Methods("GET")
	r.HandleFunc("/api/v1/batch/assess", s.postApiV1BatchAssess).Methods("POST")
}

func (s *RiskServer) getV1ScoresByParam(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM v1_scores_:param WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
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
	db.QueryRow(`SELECT COUNT(*) FROM v1_scores_:param WHERE tenant_id = $1`, tenantID).Scan(&total)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "items": items, "total": total, "page": page, "limit": limit })
}

func (s *RiskServer) getV1Distribution(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM v1_distribution WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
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
	db.QueryRow(`SELECT COUNT(*) FROM v1_distribution WHERE tenant_id = $1`, tenantID).Scan(&total)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "items": items, "total": total, "page": page, "limit": limit })
}

func (s *RiskServer) getApiV1Profiles(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM api_v1_profiles WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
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
	db.QueryRow(`SELECT COUNT(*) FROM api_v1_profiles WHERE tenant_id = $1`, tenantID).Scan(&total)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "items": items, "total": total, "page": page, "limit": limit })
}

func (s *RiskServer) getApiV1ProfilesByParam(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM api_v1_profiles_:param WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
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
	db.QueryRow(`SELECT COUNT(*) FROM api_v1_profiles_:param WHERE tenant_id = $1`, tenantID).Scan(&total)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "items": items, "total": total, "page": page, "limit": limit })
}

func (s *RiskServer) postApiV1Assess(w http.ResponseWriter, r *http.Request) {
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

func (s *RiskServer) getApiV1Distribution(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM api_v1_distribution WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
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
	db.QueryRow(`SELECT COUNT(*) FROM api_v1_distribution WHERE tenant_id = $1`, tenantID).Scan(&total)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "items": items, "total": total, "page": page, "limit": limit })
}

func (s *RiskServer) postApiV1BatchAssess(w http.ResponseWriter, r *http.Request) {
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
