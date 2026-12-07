package main

// W35h: lease lifecycle endpoints (frontend /leasing/* ->
// GET/POST /v1/leases, GET /v1/leases/{id}, GET /v1/leases/{id}/schedule).
// lease_contracts is the system of record; schedule is computed from the
// stored contract terms (straight-line amortization over tenor).
// Fail-closed 503 when the store is unavailable.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
)

func w35LeaseTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		t = r.Header.Get("x-tenant-id")
	}
	if t == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":"x-tenant-id header required"}`)
		return "", false
	}
	return t, true
}

// GET/POST /v1/leases
func w35LeasesHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := w35LeaseTenant(w, r); !ok {
		return
	}
	if pgDB == nil {
		storeUnavailable(w)
		return
	}
	switch r.Method {
	case http.MethodGet:
		listItems(w, r)
	case http.MethodPost:
		var req struct {
			LeaseType        string  `json:"lease_type"`
			Lessee           string  `json:"lessee"`
			AssetDescription string  `json:"asset_description"`
			AssetValue       float64 `json:"asset_value"`
			Currency         string  `json:"currency"`
			MonthlyRental    float64 `json:"monthly_rental"`
			TenorMonths      int     `json:"tenor_months"`
			ResidualValue    float64 `json:"residual_value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
			return
		}
		if req.AssetValue <= 0 || req.TenorMonths <= 0 || req.MonthlyRental < 0 {
			http.Error(w, `{"error":"asset_value and tenor_months must be positive, monthly_rental non-negative"}`, http.StatusUnprocessableEntity)
			return
		}
		if req.Currency == "" {
			req.Currency = "NGN"
		}
		id := fmt.Sprintf("LEASE-%d", time.Now().UnixNano())
		_, err := pgDB.ExecContext(r.Context(),
			`INSERT INTO lease_contracts (id, lease_type, lessee, asset_description, asset_value, currency, monthly_rental, tenor_months, residual_value, status)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'active')`,
			id, req.LeaseType, req.Lessee, req.AssetDescription, req.AssetValue, req.Currency, req.MonthlyRental, req.TenorMonths, req.ResidualValue)
		if err != nil {
			storeUnavailable(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": "active"})
	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

// GET /v1/leases/{id} and GET /v1/leases/{id}/schedule
func w35LeaseSubHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := w35LeaseTenant(w, r); !ok {
		return
	}
	if pgDB == nil {
		storeUnavailable(w)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/leases/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	id := parts[0]

	var leaseType, lessee, assetDesc, currency, status string
	var assetValue, monthlyRental, residualValue float64
	var tenorMonths int
	var createdAt time.Time
	err := pgDB.QueryRowContext(r.Context(),
		`SELECT lease_type, lessee, asset_description, asset_value, currency, monthly_rental, tenor_months, residual_value, status, created_at
		 FROM lease_contracts WHERE id=$1`, id,
	).Scan(&leaseType, &lessee, &assetDesc, &assetValue, &currency, &monthlyRental, &tenorMonths, &residualValue, &status, &createdAt)
	if err == sql.ErrNoRows {
		http.Error(w, `{"error":"lease not found"}`, http.StatusNotFound)
		return
	}
	if err != nil {
		storeUnavailable(w)
		return
	}

	if len(parts) == 2 && parts[1] == "schedule" && r.Method == http.MethodGet {
		// Straight-line amortization: principal portion per month derived from
		// (asset_value - residual_value) / tenor; interest portion is the
		// remainder of the contractual rental. Computed from stored terms —
		// no fixtures.
		months := make([]interface{}, 0, tenorMonths)
		principalTotal := assetValue - residualValue
		if principalTotal < 0 {
			principalTotal = 0
		}
		principalPerMonth := principalTotal / float64(tenorMonths)
		balance := assetValue
		for m := 1; m <= tenorMonths; m++ {
			interest := monthlyRental - principalPerMonth
			if interest < 0 {
				interest = 0
			}
			principal := monthlyRental - interest
			balance = math.Max(0, balance-principal)
			months = append(months, map[string]interface{}{
				"month": m, "payment": monthlyRental, "principal": principal,
				"interest": interest, "balance": balance,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"lease_id": id, "tenor_months": tenorMonths, "monthly_rental": monthlyRental,
			"asset_value": assetValue, "residual_value": residualValue, "schedule": months,
		})
		return
	}

	if len(parts) == 1 && r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"id": id, "lease_type": leaseType, "lessee": lessee, "asset_description": assetDesc,
			"asset_value": assetValue, "currency": currency, "monthly_rental": monthlyRental,
			"tenor_months": tenorMonths, "residual_value": residualValue, "status": status,
			"created_at": createdAt,
		})
		return
	}
	http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
}
