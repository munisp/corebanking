package main

// W35: /v1/stats alias + /v1/beneficiaries for the mobile app
// (remittance_service.dart calls /v1/stats and /v1/beneficiaries; only
// /v1/remittance/stats existed). PG-backed, tenant-scoped, fail-closed 503.

import (
	"log"
	"encoding/json"
	"net/http"
)

func ensureW35Schema() {
	if pgDB == nil {
		return
	}
	if _, err := pgDB.Exec(`CREATE TABLE IF NOT EXISTS remittance_beneficiaries (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		name TEXT NOT NULL,
		account_number TEXT,
		bank TEXT,
		corridor TEXT,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Printf("[remittance-go] w35 schema init failed: %v — beneficiaries endpoint will 503", err)
		return
	}
	if _, err := pgDB.Exec(`CREATE INDEX IF NOT EXISTS idx_remittance_beneficiaries_tenant ON remittance_beneficiaries(tenant_id)`); err != nil {
		log.Printf("[remittance-go] w35 index init failed: %v", err)
	}
}

// getV1Stats serves GET /v1/stats — same payload as /v1/remittance/stats.
func getV1Stats(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	getStats(w, r)
}

// listBeneficiaries serves GET /v1/beneficiaries (tenant-scoped).
func listBeneficiaries(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if pgDB == nil {
		storeUnavailable(w)
		return
	}
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" {
		tenantID = r.Header.Get("X-Tenant-ID")
	}
	if tenantID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "x-tenant-id header required"})
		return
	}
	rows, err := pgDB.Query(
		`SELECT id, name, account_number, bank, corridor, created_at
		 FROM remittance_beneficiaries WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 500`, tenantID)
	if err != nil {
		storeUnavailable(w)
		return
	}
	defer rows.Close()
	items := []map[string]interface{}{}
	for rows.Next() {
		var id, name string
		var account, bank, corridor *string
		var createdAt interface{}
		if err := rows.Scan(&id, &name, &account, &bank, &corridor, &createdAt); err != nil {
			storeUnavailable(w)
			return
		}
		items = append(items, map[string]interface{}{
			"id": id, "name": name, "account_number": account,
			"bank": bank, "corridor": corridor, "created_at": createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		storeUnavailable(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"beneficiaries": items, "total": len(items)})
}
