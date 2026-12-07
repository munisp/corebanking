package main

// W35g: EOD run verification endpoint (tenant-admin tellerApi
// POST /eod-reports/{id}/verify -> /v1/eod/runs/{id}/verify).
// Adds verified_at/verified_by columns (status CHECK constraint left intact),
// tenant-scoped, 404 on missing run, fail-closed on store errors.

import (
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"time"
)

func ensureW35VerifySchema() {
	if db == nil {
		return
	}
	stmts := []string{
		`ALTER TABLE eod_runs ADD COLUMN IF NOT EXISTS verified_at TIMESTAMPTZ`,
		`ALTER TABLE eod_runs ADD COLUMN IF NOT EXISTS verified_by TEXT`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			log.Printf("[eod-processor-go] w35 verify schema init failed: %v — verify endpoint will 503", err)
			return
		}
	}
}

func handleW35VerifyRun(w http.ResponseWriter, r *http.Request, runIDStr string) {
	tid := tenantID(r)
	if tid == "" {
		errorJSON(w, http.StatusBadRequest, "x-tenant-id required")
		return
	}
	if db == nil {
		errorJSON(w, http.StatusServiceUnavailable, "database_unavailable")
		return
	}
	var id int
	if _, err := fmt.Sscanf(runIDStr, "%d", &id); err != nil || id <= 0 {
		errorJSON(w, http.StatusBadRequest, "invalid run id")
		return
	}
	verifiedBy := r.Header.Get("X-User-ID")
	if verifiedBy == "" {
		verifiedBy = r.Header.Get("X-Keycloak-ID")
	}
	if verifiedBy == "" {
		verifiedBy = "unknown"
	}
	var verifiedAt time.Time
	var status string
	err := db.QueryRow(`
		UPDATE eod_runs
		   SET verified_at = NOW(), verified_by = $3
		 WHERE id = $1 AND tenant_id = $2
		RETURNING verified_at, status`, id, tid, verifiedBy,
	).Scan(&verifiedAt, &status)
	if err == sql.ErrNoRows {
		errorJSON(w, http.StatusNotFound, "EOD run not found")
		return
	}
	if err != nil {
		errorJSON(w, http.StatusServiceUnavailable, "database_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"id": id, "status": status, "verified": true,
		"verified_at": verifiedAt, "verified_by": verifiedBy,
	})
}
