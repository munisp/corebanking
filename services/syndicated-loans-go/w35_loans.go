package main

// W35h: syndicated loan endpoints (frontend /syndicated-loans/* ->
// GET/POST /v1/syndicated-loans, GET /v1/syndicated-loans/{id},
// GET /v1/syndicated-loans/{id}/participants).
// syndicated_facilities is the system of record; participants live in a
// dedicated table. Fail-closed 503 when the store is unavailable.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func ensureW35SyndicatedSchema() {
	if pgDB == nil {
		return
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS syndicated_participants (
			id TEXT PRIMARY KEY,
			facility_id TEXT NOT NULL,
			participant_name TEXT NOT NULL,
			share_pct DOUBLE PRECISION NOT NULL DEFAULT 0,
			amount DOUBLE PRECISION NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'committed',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_syndicated_participants_facility ON syndicated_participants(facility_id)`,
	}
	for _, q := range stmts {
		if _, err := pgDB.Exec(q); err != nil {
			fmt.Printf("[syndicated-loans-go] w35 schema init failed: %v — participants endpoint will 503\n", err)
			return
		}
	}
}

func w35SyndicatedTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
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

// GET/POST /v1/syndicated-loans
func w35SyndicatedLoansHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := w35SyndicatedTenant(w, r); !ok {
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
			FacilityName  string  `json:"facility_name"`
			Borrower      string  `json:"borrower"`
			TotalAmount   float64 `json:"total_amount"`
			Currency      string  `json:"currency"`
			LeadArranger  string  `json:"lead_arranger"`
			InterestRate  float64 `json:"interest_rate"`
			Tenor         string  `json:"tenor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
			return
		}
		if req.TotalAmount <= 0 || req.FacilityName == "" || req.Borrower == "" {
			http.Error(w, `{"error":"facility_name, borrower and positive total_amount are required"}`, http.StatusUnprocessableEntity)
			return
		}
		if req.Currency == "" {
			req.Currency = "NGN"
		}
		id := fmt.Sprintf("SYN-%d", time.Now().UnixNano())
		_, err := pgDB.ExecContext(r.Context(),
			`INSERT INTO syndicated_facilities (id, facility_name, borrower, total_amount, currency, lead_arranger, participant_count, interest_rate, tenor, status)
			 VALUES ($1,$2,$3,$4,$5,$6,0,$7,$8,'open')`,
			id, req.FacilityName, req.Borrower, req.TotalAmount, req.Currency, req.LeadArranger, req.InterestRate, req.Tenor)
		if err != nil {
			storeUnavailable(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": "open"})
	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

// GET /v1/syndicated-loans/{id} and GET /v1/syndicated-loans/{id}/participants
func w35SyndicatedSubHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := w35SyndicatedTenant(w, r); !ok {
		return
	}
	if pgDB == nil {
		storeUnavailable(w)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/syndicated-loans/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" || r.Method != http.MethodGet {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	id := parts[0]

	if len(parts) == 2 && parts[1] == "participants" {
		rows, err := pgDB.QueryContext(r.Context(),
			`SELECT id, participant_name, share_pct, amount, status, created_at
			 FROM syndicated_participants WHERE facility_id=$1 ORDER BY created_at ASC`, id)
		if err != nil {
			storeUnavailable(w)
			return
		}
		defer rows.Close()
		items := []interface{}{}
		for rows.Next() {
			var pid, name, status string
			var share, amount float64
			var created time.Time
			if err := rows.Scan(&pid, &name, &share, &amount, &status, &created); err != nil {
				storeUnavailable(w)
				return
			}
			items = append(items, map[string]interface{}{
				"id": pid, "participant_name": name, "share_pct": share,
				"amount": amount, "status": status, "created_at": created,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"facility_id": id, "participants": items, "total": len(items)})
		return
	}

	if len(parts) == 1 {
		var name, borrower, currency, arranger, tenor, status string
		var total, rate float64
		var participants int
		err := pgDB.QueryRowContext(r.Context(),
			`SELECT facility_name, borrower, total_amount, currency, lead_arranger, participant_count, interest_rate, tenor, status
			 FROM syndicated_facilities WHERE id=$1`, id,
		).Scan(&name, &borrower, &total, &currency, &arranger, &participants, &rate, &tenor, &status)
		if err == sql.ErrNoRows {
			http.Error(w, `{"error":"facility not found"}`, http.StatusNotFound)
			return
		}
		if err != nil {
			storeUnavailable(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"id": id, "facility_name": name, "borrower": borrower, "total_amount": total,
			"currency": currency, "lead_arranger": arranger, "participant_count": participants,
			"interest_rate": rate, "tenor": tenor, "status": status,
		})
		return
	}
	http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
}
