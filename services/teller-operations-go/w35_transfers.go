package main

// W35g: teller transfer endpoints (tenant-admin tellerApi GET/POST /transfers).
// Dedicated PG table, tenant-scoped, idempotent POST via Idempotency-Key,
// fail-closed 503 on any store error.

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
)

func ensureW35TransfersSchema() {
	if db == nil {
		return
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS teller_transfers (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			from_till TEXT,
			to_till TEXT,
			amount DOUBLE PRECISION NOT NULL DEFAULT 0,
			currency TEXT NOT NULL DEFAULT 'NGN',
			reference TEXT,
			status TEXT NOT NULL DEFAULT 'completed',
			idempotency_key TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_teller_transfers_tenant ON teller_transfers(tenant_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_teller_transfers_idem ON teller_transfers(tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			log.Printf("[teller-operations-go] w35 transfers schema init failed: %v — /v1/transfers will 503", err)
			return
		}
	}
}

func w35TransfersHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35Tenant(r)
	if !ok {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		limit := 50
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
				limit = n
			}
		}
		offset := 0
		if v := r.URL.Query().Get("offset"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				offset = n
			}
		}
		rows, err := db.Query(
			`SELECT id, from_till, to_till, amount, currency, reference, status, created_at
			 FROM teller_transfers WHERE tenant_id=$1
			 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, offset)
		if err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		defer rows.Close()
		items := []interface{}{}
		for rows.Next() {
			var id, currency, status string
			var fromTill, toTill, ref *string
			var amount float64
			var created interface{}
			if err := rows.Scan(&id, &fromTill, &toTill, &amount, &currency, &ref, &status, &created); err != nil {
				jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
				return
			}
			items = append(items, map[string]interface{}{
				"id": id, "from_till": fromTill, "to_till": toTill, "amount": amount,
				"currency": currency, "reference": ref, "status": status, "created_at": created,
			})
		}
		var total int
		if err := db.QueryRow(`SELECT COUNT(*) FROM teller_transfers WHERE tenant_id=$1`, tenantID).Scan(&total); err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		jsonResp(w, 200, map[string]interface{}{"transfers": items, "total": total})
	case http.MethodPost:
		var req struct {
			FromTill  string  `json:"from_till"`
			ToTill    string  `json:"to_till"`
			Amount    float64 `json:"amount"`
			Currency  string  `json:"currency"`
			Reference string  `json:"reference"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			jsonResp(w, 400, map[string]string{"error": "invalid JSON body"})
			return
		}
		if req.Amount <= 0 {
			jsonResp(w, 422, map[string]string{"error": "amount must be positive"})
			return
		}
		if req.Currency == "" {
			req.Currency = "NGN"
		}
		idem := r.Header.Get("Idempotency-Key")
		if idem == "" {
			idem = r.Header.Get("X-Idempotency-Key")
		}
		var idemPtr *string
		if idem != "" {
			idemPtr = &idem
		}
		if idemPtr != nil {
			var existingID, existingStatus string
			err := db.QueryRow(
				`SELECT id, status FROM teller_transfers WHERE tenant_id=$1 AND idempotency_key=$2`,
				tenantID, idem).Scan(&existingID, &existingStatus)
			if err == nil {
				jsonResp(w, 200, map[string]interface{}{"id": existingID, "status": existingStatus, "idempotent_replay": true})
				return
			}
		}
		id := w35ID()
		_, err := db.Exec(
			`INSERT INTO teller_transfers (id, tenant_id, from_till, to_till, amount, currency, reference, status, idempotency_key)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,'completed',$8)`,
			id, tenantID, req.FromTill, req.ToTill, req.Amount, req.Currency, req.Reference, idemPtr)
		if err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		jsonResp(w, 201, map[string]interface{}{"id": id, "status": "completed"})
	default:
		jsonResp(w, 405, map[string]string{"error": "method not allowed"})
	}
}
