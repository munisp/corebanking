package main

// W35: tills + vaults management endpoints (tenant-admin branch-ops screens).
// Dedicated PG tables (tenant-scoped), fail-closed 503 on any store error.
// Also replaces the hardcoded vaultBalanceHandler body with a real query.

import (
	"log"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func ensureW35BranchSchema() {
	if db == nil {
		return
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS tills (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			teller_id TEXT,
			branch_code TEXT,
			currency TEXT NOT NULL DEFAULT 'NGN',
			balance DOUBLE PRECISION NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'closed',
			opened_at TIMESTAMPTZ,
			closed_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_tills_tenant ON tills(tenant_id)`,
		`CREATE TABLE IF NOT EXISTS vaults (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			branch_code TEXT,
			currency TEXT NOT NULL DEFAULT 'NGN',
			balance DOUBLE PRECISION NOT NULL DEFAULT 0,
			vault_limit DOUBLE PRECISION NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'closed',
			opened_at TIMESTAMPTZ,
			closed_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_vaults_tenant ON vaults(tenant_id)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			log.Printf("[teller-operations-go] w35 schema init failed: %v — tills/vaults endpoints will 503", err)
			return
		}
	}
}

func w35Tenant(r *http.Request) (string, bool) {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		t = r.Header.Get("x-tenant-id")
	}
	if t == "" {
		return "", false
	}
	return t, true
}

func w35ID() string { return "W35" + strconv.FormatInt(time.Now().UnixNano(), 36) }

// ---------- tills ----------

func tillsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35Tenant(r)
	if !ok {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		if db == nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		rows, err := db.Query(
			`SELECT id, teller_id, branch_code, currency, balance, status, created_at, updated_at
			 FROM tills WHERE tenant_id=$1 ORDER BY created_at DESC LIMIT 500`, tenantID)
		if err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		defer rows.Close()
		items := []interface{}{}
		for rows.Next() {
			var id, currency, status string
			var tellerID, branch *string
			var balance float64
			var created, updated time.Time
			if err := rows.Scan(&id, &tellerID, &branch, &currency, &balance, &status, &created, &updated); err != nil {
				jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
				return
			}
			items = append(items, map[string]interface{}{
				"id": id, "teller_id": tellerID, "branch_code": branch, "currency": currency,
				"balance": balance, "status": status, "created_at": created, "updated_at": updated,
			})
		}
		jsonResp(w, 200, map[string]interface{}{"tills": items, "total": len(items)})
	case http.MethodPost:
		if db == nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		var req struct {
			TellerID   string `json:"teller_id"`
			BranchCode string `json:"branch_code"`
			Currency   string `json:"currency"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Currency == "" {
			req.Currency = "NGN"
		}
		id := w35ID()
		_, err := db.Exec(
			`INSERT INTO tills (id, tenant_id, teller_id, branch_code, currency, status)
			 VALUES ($1, $2, $3, $4, $5, 'closed')`,
			id, tenantID, req.TellerID, req.BranchCode, req.Currency)
		if err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		jsonResp(w, 201, map[string]interface{}{"id": id, "status": "closed", "currency": req.Currency})
	default:
		jsonResp(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
	}
}

func tillSubHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35Tenant(r)
	if !ok {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/tills/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		jsonResp(w, 404, map[string]string{"error": "not_found"})
		return
	}
	id := parts[0]
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		var currency, status string
		var tellerID, branch *string
		var balance float64
		var created, updated time.Time
		err := db.QueryRow(
			`SELECT teller_id, branch_code, currency, balance, status, created_at, updated_at
			 FROM tills WHERE id=$1 AND tenant_id=$2`, id, tenantID).
			Scan(&tellerID, &branch, &currency, &balance, &status, &created, &updated)
		if err != nil {
			jsonResp(w, 404, map[string]string{"error": "till_not_found"})
			return
		}
		jsonResp(w, 200, map[string]interface{}{
			"id": id, "teller_id": tellerID, "branch_code": branch, "currency": currency,
			"balance": balance, "status": status, "created_at": created, "updated_at": updated,
		})
	case action == "balance" && r.Method == http.MethodGet:
		var balance float64
		err := db.QueryRow(`SELECT balance FROM tills WHERE id=$1 AND tenant_id=$2`, id, tenantID).Scan(&balance)
		if err != nil {
			jsonResp(w, 404, map[string]string{"error": "till_not_found"})
			return
		}
		jsonResp(w, 200, map[string]interface{}{"id": id, "balance": balance})
	case (action == "open" || action == "close") && r.Method == http.MethodPost:
		newStatus := action + "ed" // opened / closed
		tsCol := "opened_at"
		if action == "close" {
			tsCol = "closed_at"
		}
		res, err := db.Exec(
			`UPDATE tills SET status=$1, `+tsCol+`=NOW(), updated_at=NOW() WHERE id=$2 AND tenant_id=$3`,
			newStatus, id, tenantID)
		if err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			jsonResp(w, 404, map[string]string{"error": "till_not_found"})
			return
		}
		jsonResp(w, 200, map[string]interface{}{"id": id, "status": newStatus})
	case action == "balancing" && r.Method == http.MethodPost:
		// Till balancing: record the declared vs system balance.
		var req struct {
			DeclaredBalance float64 `json:"declared_balance"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		var sysBalance float64
		err := db.QueryRow(`SELECT balance FROM tills WHERE id=$1 AND tenant_id=$2`, id, tenantID).Scan(&sysBalance)
		if err != nil {
			jsonResp(w, 404, map[string]string{"error": "till_not_found"})
			return
		}
		variance := req.DeclaredBalance - sysBalance
		status := "balanced"
		if variance != 0 {
			status = "variance"
		}
		jsonResp(w, 200, map[string]interface{}{
			"id": id, "system_balance": sysBalance, "declared_balance": req.DeclaredBalance,
			"variance": variance, "status": status,
		})
	default:
		jsonResp(w, 404, map[string]string{"error": "not_found"})
	}
}

// ---------- vaults ----------

func vaultsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35Tenant(r)
	if !ok {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		if db == nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		rows, err := db.Query(
			`SELECT id, branch_code, currency, balance, vault_limit, status, created_at, updated_at
			 FROM vaults WHERE tenant_id=$1 ORDER BY created_at DESC LIMIT 500`, tenantID)
		if err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		defer rows.Close()
		items := []interface{}{}
		for rows.Next() {
			var id, currency, status string
			var branch *string
			var balance, limit float64
			var created, updated time.Time
			if err := rows.Scan(&id, &branch, &currency, &balance, &limit, &status, &created, &updated); err != nil {
				jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
				return
			}
			items = append(items, map[string]interface{}{
				"id": id, "branch_code": branch, "currency": currency, "balance": balance,
				"limit": limit, "status": status, "created_at": created, "updated_at": updated,
			})
		}
		jsonResp(w, 200, map[string]interface{}{"vaults": items, "total": len(items)})
	case http.MethodPost:
		if db == nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		var req struct {
			BranchCode string  `json:"branch_code"`
			Currency   string  `json:"currency"`
			Limit      float64 `json:"limit"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Currency == "" {
			req.Currency = "NGN"
		}
		id := w35ID()
		_, err := db.Exec(
			`INSERT INTO vaults (id, tenant_id, branch_code, currency, vault_limit, status)
			 VALUES ($1, $2, $3, $4, $5, 'closed')`,
			id, tenantID, req.BranchCode, req.Currency, req.Limit)
		if err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		jsonResp(w, 201, map[string]interface{}{"id": id, "status": "closed", "currency": req.Currency})
	default:
		jsonResp(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
	}
}

func vaultSubHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35Tenant(r)
	if !ok {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/vaults/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		jsonResp(w, 404, map[string]string{"error": "not_found"})
		return
	}
	id := parts[0]
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		var currency, status string
		var branch *string
		var balance, limit float64
		var created, updated time.Time
		err := db.QueryRow(
			`SELECT branch_code, currency, balance, vault_limit, status, created_at, updated_at
			 FROM vaults WHERE id=$1 AND tenant_id=$2`, id, tenantID).
			Scan(&branch, &currency, &balance, &limit, &status, &created, &updated)
		if err != nil {
			jsonResp(w, 404, map[string]string{"error": "vault_not_found"})
			return
		}
		jsonResp(w, 200, map[string]interface{}{
			"id": id, "branch_code": branch, "currency": currency, "balance": balance,
			"limit": limit, "status": status, "created_at": created, "updated_at": updated,
		})
	case action == "balance" && r.Method == http.MethodGet:
		var balance, limit float64
		err := db.QueryRow(`SELECT balance, vault_limit FROM vaults WHERE id=$1 AND tenant_id=$2`, id, tenantID).Scan(&balance, &limit)
		if err != nil {
			jsonResp(w, 404, map[string]string{"error": "vault_not_found"})
			return
		}
		status := "within_limit"
		if limit > 0 && balance > limit {
			status = "over_limit"
		}
		jsonResp(w, 200, map[string]interface{}{"id": id, "balance": balance, "limit": limit, "status": status})
	case (action == "open" || action == "close") && r.Method == http.MethodPost:
		newStatus := action + "ed"
		tsCol := "opened_at"
		if action == "close" {
			tsCol = "closed_at"
		}
		res, err := db.Exec(
			`UPDATE vaults SET status=$1, `+tsCol+`=NOW(), updated_at=NOW() WHERE id=$2 AND tenant_id=$3`,
			newStatus, id, tenantID)
		if err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			jsonResp(w, 404, map[string]string{"error": "vault_not_found"})
			return
		}
		jsonResp(w, 200, map[string]interface{}{"id": id, "status": newStatus})
	default:
		jsonResp(w, 404, map[string]string{"error": "not_found"})
	}
}

// w35VaultBalanceHandler replaces the hardcoded vaultBalanceHandler body:
// aggregates real vault balances for the tenant, fail-closed on store error.
func w35VaultBalanceHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35Tenant(r)
	if !ok {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	var balance, limit float64
	err := db.QueryRow(
		`SELECT COALESCE(SUM(balance),0), COALESCE(SUM(vault_limit),0) FROM vaults WHERE tenant_id=$1`,
		tenantID).Scan(&balance, &limit)
	if err != nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	status := "within_limit"
	if limit > 0 && balance > limit {
		status = "over_limit"
	}
	jsonResp(w, 200, map[string]interface{}{"vault_balance": balance, "limit": limit, "status": status})
}
