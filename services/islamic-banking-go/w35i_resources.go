package main

// Wave 35i: generic Shariah-product resource endpoints.
// The islamic-banking admin frontend issues templated calls
//   DELETE /api/v1/{resource}/{id}
//   PUT    /api/v1/{resource}/{id}/status
// against this service. Backed by the PG service_records store
// (type = resource), tenant-scoped, fail-closed.

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
)

// w35iInitDB opens the Postgres store (fail-closed: endpoints 503 without it).
func w35iInitDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Printf("[islamic-banking-go] DATABASE_URL not set — resource endpoints will 503")
		return
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[islamic-banking-go] postgres open failed: %v", err)
		db = nil
		return
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	if err := db.Ping(); err != nil {
		log.Printf("[islamic-banking-go] postgres ping failed: %v", err)
		db.Close()
		db = nil
	}
}

var w35iResourceRe = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

func ensureW35iIBSchema() {
	if db == nil {
		return
	}
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS service_records (
		id TEXT PRIMARY KEY,
		service TEXT NOT NULL,
		type TEXT NOT NULL DEFAULT 'default',
		tenant_id TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'active',
		data JSONB NOT NULL DEFAULT '{}',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_service_records_svc_type_tenant ON service_records (service, type, tenant_id)`)
}

func w35iJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// w35iResourceHandler dispatches /api/v1/{resource}/{id}[/status].
func w35iResourceHandler(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || !w35iResourceRe.MatchString(parts[0]) || parts[1] == "" {
		w35iJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	resource, id := parts[0], parts[1]
	sub := ""
	if len(parts) == 3 {
		sub = parts[2]
	} else if len(parts) > 3 {
		w35iJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		w35iJSON(w, http.StatusBadRequest, map[string]string{"error": "X-Tenant-ID header is required"})
		return
	}
	if db == nil {
		w35iJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}

	switch {
	case sub == "" && r.Method == http.MethodDelete:
		res, err := db.Exec(`UPDATE service_records SET status = 'deleted', updated_at = NOW()
			WHERE service = $1 AND type = $2 AND id = $3 AND tenant_id = $4 AND status <> 'deleted'`,
			serviceName, resource, id, tenantID)
		if err != nil {
			w35iJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			w35iJSON(w, http.StatusNotFound, map[string]string{"error": "record not found"})
			return
		}
		w35iJSON(w, http.StatusOK, map[string]interface{}{"id": id, "resource": resource, "status": "deleted"})

	case sub == "status" && r.Method == http.MethodPut:
		var req struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Status == "" {
			w35iJSON(w, http.StatusBadRequest, map[string]string{"error": "status is required"})
			return
		}
		var st string
		err := db.QueryRow(`UPDATE service_records SET status = $5, updated_at = NOW()
			WHERE service = $1 AND type = $2 AND id = $3 AND tenant_id = $4
			RETURNING status`, serviceName, resource, id, tenantID, req.Status).Scan(&st)
		if err == sql.ErrNoRows {
			w35iJSON(w, http.StatusNotFound, map[string]string{"error": "record not found"})
			return
		}
		if err != nil {
			w35iJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
			return
		}
		w35iJSON(w, http.StatusOK, map[string]interface{}{"id": id, "resource": resource, "status": st})

	default:
		w35iJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}
