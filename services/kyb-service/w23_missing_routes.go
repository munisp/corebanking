package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// registerMissingRoutes registers all W23 FTA missing backend routes.
func registerMissingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/kyb/applications/:param", postV1KybApplicationsByParam)
	mux.HandleFunc("/v1/kyb/applications/:param", patchV1KybApplicationsByParam)
	mux.HandleFunc("/v1/kyb/applications/:param", postV1KybApplicationsByParam1)
}

func postV1KybApplicationsByParam(w http.ResponseWriter, r *http.Request) {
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

func patchV1KybApplicationsByParam(w http.ResponseWriter, r *http.Request) {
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

func postV1KybApplicationsByParam1(w http.ResponseWriter, r *http.Request) {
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