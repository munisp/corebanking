package main

// W35g: register the existing (previously unreachable) /api/v1/accounts
// handlers and add explicit activate/deactivate endpoints used by client-web2
// van_service.ts (POST /van/accounts/{id}/activate|deactivate ->
// /api/v1/accounts/{id}/activate|deactivate) and tenant-admin
// (POST /virtual-accounts -> /api/v1/accounts).
// Tenant-scoped, outbox event in the same transaction, fail-closed 503.

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
)

func registerW35AccountRoutes(mux *http.ServeMux) {
	mux.Handle("/api/v1/accounts", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(domainHandler)))
	mux.Handle("/api/v1/accounts/", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(w35AccountSubHandler)))
}

func w35AccountSubHandler(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/accounts/")
	parts := strings.Split(rest, "/")
	if len(parts) == 2 && (parts[1] == "activate" || parts[1] == "deactivate") {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		w35SetAccountStatus(w, r, parts[0], parts[1])
		return
	}
	domainDetailHandler(w, r)
}

func w35SetAccountStatus(w http.ResponseWriter, r *http.Request, id, action string) {
	if id == "" {
		http.Error(w, `{"error":"id required"}`, http.StatusBadRequest)
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	if db == nil {
		http.Error(w, `{"error":"database_unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	status := "active"
	if action == "deactivate" {
		status = "inactive"
	}

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, `{"error":"database_unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(r.Context(),
		`UPDATE accounts SET status = $1, updated_at = NOW() WHERE id = $2 AND tenant_id::text = $3`,
		status, id, tenantID)
	if err != nil {
		http.Error(w, `{"error":"database_unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		http.Error(w, `{"error":"database_unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	if n == 0 {
		// distinguish missing row from driver edge cases
		var exists string
		err := tx.QueryRowContext(r.Context(),
			`SELECT id FROM accounts WHERE id = $1 AND tenant_id::text = $2`, id, tenantID).Scan(&exists)
		if err == sql.ErrNoRows {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, `{"error":"database_unavailable"}`, http.StatusServiceUnavailable)
			return
		}
	}

	payload, _ := json.Marshal(map[string]string{"id": id, "status": status, "tenant_id": tenantID})
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"accounts."+action+"d", id, string(payload)); err != nil {
		http.Error(w, `{"error":"database_unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	if err = tx.Commit(); err != nil {
		http.Error(w, `{"error":"database_unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	jsonResp(w, 200, map[string]interface{}{"id": id, "status": status})
}
