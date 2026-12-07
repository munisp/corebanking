package main

// W35h: trade finance gaps not covered by apiV1RouterHandler —
// PUT /api/v1/lc/{id} and /api/v1/guarantees/{id}[/extend|/cancel].
// New trade_guarantees table; letters_of_credit/trade_transactions gain a
// tenant_id column (existing tables predated tenant scoping).
// Tenant-scoped, 404 on missing rows, fail-closed 503.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

func ensureW35TradeSchema() {
	if db == nil {
		return
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS trade_guarantees (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL DEFAULT '',
			guarantee_type TEXT,
			beneficiary TEXT,
			amount NUMERIC(15,2) NOT NULL DEFAULT 0,
			currency TEXT NOT NULL DEFAULT 'NGN',
			expiry_date TIMESTAMPTZ,
			status TEXT NOT NULL DEFAULT 'active'
				CHECK (status IN ('active','extended','cancelled','expired','claimed')),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_trade_guarantees_tenant ON trade_guarantees(tenant_id)`,
		`ALTER TABLE letters_of_credit ADD COLUMN IF NOT EXISTS tenant_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE trade_transactions ADD COLUMN IF NOT EXISTS tenant_id TEXT NOT NULL DEFAULT ''`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			fmt.Printf("[trade-finance-go] w35 schema init failed: %v — lc/guarantee endpoints will 503\n", err)
			return
		}
	}
}

// PUT /api/v1/lc/{id}
func w35UpdateLC(w http.ResponseWriter, r *http.Request, id string) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		tenantID = r.Header.Get("x-tenant-id")
	}
	if tenantID == "" {
		respondJSON(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON body"})
		return
	}
	dataBytes, _ := json.Marshal(body)
	res, err := db.ExecContext(r.Context(),
		`UPDATE letters_of_credit SET data=$1, updated_at=NOW() WHERE id=$2 AND tenant_id=$3`,
		string(dataBytes), id, tenantID)
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		respondJSON(w, 404, map[string]string{"error": "LC not found"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{"id": id, "updated": true})
}

// /api/v1/guarantees/{id}[/extend|/cancel] — segments[1:] from the switch.
func w35GuaranteeHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		tenantID = r.Header.Get("x-tenant-id")
	}
	if tenantID == "" {
		respondJSON(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	id := segments[0]

	if len(segments) == 2 && (segments[1] == "extend" || segments[1] == "cancel") {
		if r.Method != http.MethodPost {
			respondJSON(w, 405, map[string]string{"error": "method not allowed"})
			return
		}
		if segments[1] == "extend" {
			var req struct {
				ExpiryDate string `json:"expiry_date"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			var status string
			var err error
			if req.ExpiryDate != "" {
				err = db.QueryRowContext(r.Context(),
					`UPDATE trade_guarantees SET status='extended', expiry_date=$3, updated_at=NOW()
					 WHERE id=$1 AND tenant_id=$2 AND status IN ('active','extended') RETURNING status`,
					id, tenantID, req.ExpiryDate).Scan(&status)
			} else {
				err = db.QueryRowContext(r.Context(),
					`UPDATE trade_guarantees SET status='extended', updated_at=NOW()
					 WHERE id=$1 AND tenant_id=$2 AND status IN ('active','extended') RETURNING status`,
					id, tenantID).Scan(&status)
			}
			if err == sql.ErrNoRows {
				respondJSON(w, 404, map[string]string{"error": "guarantee not found or not extendable"})
				return
			}
			if err != nil {
				respondJSON(w, 503, map[string]string{"error": "db unavailable"})
				return
			}
			respondJSON(w, 200, map[string]interface{}{"id": id, "status": status, "expiry_date": req.ExpiryDate})
			return
		}
		var status string
		err := db.QueryRowContext(r.Context(),
			`UPDATE trade_guarantees SET status='cancelled', updated_at=NOW()
			 WHERE id=$1 AND tenant_id=$2 AND status IN ('active','extended') RETURNING status`,
			id, tenantID).Scan(&status)
		if err == sql.ErrNoRows {
			respondJSON(w, 404, map[string]string{"error": "guarantee not found or not modifiable"})
			return
		}
		if err != nil {
			respondJSON(w, 503, map[string]string{"error": "db unavailable"})
			return
		}
		respondJSON(w, 200, map[string]interface{}{"id": id, "status": status})
		return
	}

	if len(segments) == 1 && r.Method == http.MethodGet {
		var gtype, currency, status string
		var beneficiary *string
		var amount float64
		var expiry *time.Time
		var created, updated time.Time
		err := db.QueryRowContext(r.Context(),
			`SELECT guarantee_type, beneficiary, amount, currency, expiry_date, status, created_at, updated_at
			 FROM trade_guarantees WHERE id=$1 AND tenant_id=$2`, id, tenantID,
		).Scan(&gtype, &beneficiary, &amount, &currency, &expiry, &status, &created, &updated)
		if err == sql.ErrNoRows {
			respondJSON(w, 404, map[string]string{"error": "guarantee not found"})
			return
		}
		if err != nil {
			respondJSON(w, 503, map[string]string{"error": "db unavailable"})
			return
		}
		respondJSON(w, 200, map[string]interface{}{
			"id": id, "guarantee_type": gtype, "beneficiary": beneficiary, "amount": amount,
			"currency": currency, "expiry_date": expiry, "status": status,
			"created_at": created, "updated_at": updated,
		})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}
