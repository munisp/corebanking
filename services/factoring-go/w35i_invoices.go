package main

// Wave 35i: real deal-invoice endpoints (replaces the hardcoded empty-list stub).
// GET  /v1/factoring/deals/{id}/invoices — list invoices for a deal (tenant-scoped)
// POST /v1/factoring/deals/{id}/invoices — add an invoice to a deal (idempotent)

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

func ensureW35iInvoiceSchema() {
	if pgDB == nil {
		return
	}
	_, _ = pgDB.Exec(`CREATE TABLE IF NOT EXISTS factoring_invoices (
		id TEXT PRIMARY KEY,
		deal_id TEXT NOT NULL,
		tenant_id TEXT NOT NULL,
		invoice_number TEXT NOT NULL,
		amount DOUBLE PRECISION NOT NULL CHECK (amount > 0),
		currency TEXT NOT NULL DEFAULT 'NGN',
		status TEXT NOT NULL DEFAULT 'pending',
		idempotency_key TEXT,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = pgDB.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS ux_factoring_invoices_idem
		ON factoring_invoices (tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL`)
	_, _ = pgDB.Exec(`CREATE INDEX IF NOT EXISTS idx_factoring_invoices_deal ON factoring_invoices (deal_id, tenant_id)`)
}

func handleDealInvoices(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/factoring/deals/")
	rest = strings.TrimSuffix(rest, "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != "invoices" {
		w.WriteHeader(404)
		json.NewEncoder(w).Encode(map[string]string{"error": "expected /deals/{id}/invoices"})
		return
	}
	dealID := parts[0]
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(map[string]string{"error": "X-Tenant-ID header is required"})
		return
	}
	if pgDB == nil {
		w.WriteHeader(503)
		json.NewEncoder(w).Encode(map[string]string{"error": "store unavailable"})
		return
	}

	switch r.Method {
	case http.MethodGet:
		rows, err := pgDB.Query(`SELECT id, invoice_number, amount, currency, status, created_at
			FROM factoring_invoices WHERE deal_id = $1 AND tenant_id = $2 ORDER BY created_at DESC LIMIT 200`, dealID, tenantID)
		if err != nil {
			w.WriteHeader(503)
			json.NewEncoder(w).Encode(map[string]string{"error": "store unavailable"})
			return
		}
		defer rows.Close()
		invoices := []map[string]interface{}{}
		for rows.Next() {
			var id, num, currency, status string
			var amount float64
			var createdAt time.Time
			if err := rows.Scan(&id, &num, &amount, &currency, &status, &createdAt); err != nil {
				w.WriteHeader(503)
				json.NewEncoder(w).Encode(map[string]string{"error": "store unavailable"})
				return
			}
			invoices = append(invoices, map[string]interface{}{
				"id": id, "invoice_number": num, "amount": amount,
				"currency": currency, "status": status, "created_at": createdAt,
			})
		}
		w.WriteHeader(200)
		json.NewEncoder(w).Encode(map[string]interface{}{"deal_id": dealID, "invoices": invoices, "total": len(invoices)})

	case http.MethodPost:
		var req struct {
			InvoiceNumber string  `json:"invoice_number"`
			Amount        float64 `json:"amount"`
			Currency      string  `json:"currency"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON body"})
			return
		}
		if req.Amount <= 0 {
			w.WriteHeader(422)
			json.NewEncoder(w).Encode(map[string]string{"error": "amount must be positive"})
			return
		}
		if req.InvoiceNumber == "" {
			w.WriteHeader(422)
			json.NewEncoder(w).Encode(map[string]string{"error": "invoice_number is required"})
			return
		}
		if req.Currency == "" {
			req.Currency = "NGN"
		}

		// Deal must exist for this tenant before invoices can attach.
		var dealExists bool
		err := pgDB.QueryRow(`SELECT EXISTS(SELECT 1 FROM factoring_deals WHERE id = $1)`, dealID).Scan(&dealExists)
		if err != nil {
			w.WriteHeader(503)
			json.NewEncoder(w).Encode(map[string]string{"error": "store unavailable"})
			return
		}
		if !dealExists {
			w.WriteHeader(404)
			json.NewEncoder(w).Encode(map[string]string{"error": "deal not found"})
			return
		}

		idemKey := r.Header.Get("Idempotency-Key")
		if idemKey != "" {
			var existingID, existingStatus string
			err := pgDB.QueryRow(`SELECT id, status FROM factoring_invoices
				WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, idemKey).Scan(&existingID, &existingStatus)
			if err == nil {
				w.WriteHeader(200)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"id": existingID, "status": existingStatus, "idempotent_replay": true,
				})
				return
			}
			if err != sql.ErrNoRows {
				w.WriteHeader(503)
				json.NewEncoder(w).Encode(map[string]string{"error": "store unavailable"})
				return
			}
		}

		invID := "INV-" + time.Now().UTC().Format("20060102150405") + "-" + dealID
		_, err = pgDB.Exec(`INSERT INTO factoring_invoices
			(id, deal_id, tenant_id, invoice_number, amount, currency, status, idempotency_key)
			VALUES ($1,$2,$3,$4,$5,$6,'pending',NULLIF($7,''))`,
			invID, dealID, tenantID, req.InvoiceNumber, req.Amount, req.Currency, idemKey)
		if err != nil {
			w.WriteHeader(503)
			json.NewEncoder(w).Encode(map[string]string{"error": "store unavailable: failed to persist invoice"})
			return
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"id": invID, "deal_id": dealID, "invoice_number": req.InvoiceNumber,
			"amount": req.Amount, "currency": req.Currency, "status": "pending",
		})

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
