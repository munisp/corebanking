// custody-service-go — custody holdings and corporate actions API.
//
// Serves the treasury-investments Dapr group on port 9644 (see
// infrastructure/charts/treasury-investments/values.yaml SERVICES list).
// Frontend: tenant-admin tradeFinanceApi via gateway prefix /custody/*
// (strip rewrite) -> /api/v1/accounts/{id}/holdings, /api/v1/corporate-actions.
//
// PostgreSQL-backed, tenant-scoped via X-Tenant-ID, fail-closed 503 on any
// store error. No in-memory fallback on data paths.
package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
)

var serviceName = "custody-service-go"

var db *sql.DB

var (
	reqCount  uint64
	errCount  uint64
	bootTime  = time.Now()
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	initDB()
	ensureSchema()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		jsonResp(w, 200, map[string]string{"status": "healthy", "service": serviceName})
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		jsonResp(w, 200, map[string]string{"ready": "true", "service": serviceName})
	})
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		jsonResp(w, 200, map[string]string{"alive": "true", "service": serviceName})
	})
	mux.HandleFunc("/metrics", metricsHandler)
	mux.HandleFunc("/api/v1/accounts/", accountSubHandler)
	mux.HandleFunc("/api/v1/corporate-actions", corporateActionsHandler)

	log.Printf("%s listening on :%s", serviceName, port)
	log.Fatal((&http.Server{
		Addr:              ":" + port,
		Handler:           countingMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}).ListenAndServe())
}

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Printf("[%s] DATABASE_URL not set — data endpoints will 503", serviceName)
		return
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[%s] DB open failed: %v — data endpoints will 503", serviceName, err)
		db = nil
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Printf("[%s] DB ping failed: %v — data endpoints will 503", serviceName, err)
		db = nil
		return
	}
}

func ensureSchema() {
	if db == nil {
		return
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS custody_holdings (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			account_id TEXT NOT NULL,
			security_id TEXT,
			security_name TEXT,
			asset_class TEXT,
			quantity DOUBLE PRECISION NOT NULL DEFAULT 0,
			market_value DOUBLE PRECISION NOT NULL DEFAULT 0,
			currency TEXT NOT NULL DEFAULT 'NGN',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_custody_holdings_tenant ON custody_holdings(tenant_id, account_id)`,
		`CREATE TABLE IF NOT EXISTS corporate_actions (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			security_id TEXT,
			action_type TEXT NOT NULL,
			announcement_date TIMESTAMPTZ,
			record_date TIMESTAMPTZ,
			payment_date TIMESTAMPTZ,
			ratio TEXT,
			amount DOUBLE PRECISION,
			currency TEXT NOT NULL DEFAULT 'NGN',
			status TEXT NOT NULL DEFAULT 'announced',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_corporate_actions_tenant ON corporate_actions(tenant_id)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			log.Printf("[%s] schema init failed: %v — data endpoints will 503", serviceName, err)
			return
		}
	}
}

func tenantOf(w http.ResponseWriter, r *http.Request) (string, bool) {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		t = r.Header.Get("x-tenant-id")
	}
	if t == "" {
		jsonResp(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return "", false
	}
	return t, true
}

// /api/v1/accounts/{id}/holdings
func accountSubHandler(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/accounts/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 2 && parts[1] == "holdings" && r.Method == http.MethodGet {
		holdingsHandler(w, r, parts[0])
		return
	}
	jsonResp(w, 404, map[string]string{"error": "not found"})
}

func holdingsHandler(w http.ResponseWriter, r *http.Request, accountID string) {
	tenantID, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, security_id, security_name, asset_class, quantity, market_value, currency, created_at, updated_at
		 FROM custody_holdings WHERE tenant_id=$1 AND account_id=$2
		 ORDER BY created_at DESC LIMIT 500`, tenantID, accountID)
	if err != nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	defer rows.Close()
	items := []interface{}{}
	for rows.Next() {
		var id string
		var secID, secName, assetClass *string
		var qty, mv float64
		var currency string
		var created, updated time.Time
		if err := rows.Scan(&id, &secID, &secName, &assetClass, &qty, &mv, &currency, &created, &updated); err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		items = append(items, map[string]interface{}{
			"id": id, "security_id": secID, "security_name": secName, "asset_class": assetClass,
			"quantity": qty, "market_value": mv, "currency": currency,
			"created_at": created, "updated_at": updated,
		})
	}
	jsonResp(w, 200, map[string]interface{}{"account_id": accountID, "holdings": items, "total": len(items)})
}

func corporateActionsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		jsonResp(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	rows, err := db.QueryContext(r.Context(),
		`SELECT id, security_id, action_type, announcement_date, record_date, payment_date,
		        ratio, amount, currency, status, created_at
		 FROM corporate_actions WHERE tenant_id=$1
		 ORDER BY created_at DESC LIMIT 500`, tenantID)
	if err != nil {
		jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	defer rows.Close()
	items := []interface{}{}
	for rows.Next() {
		var id, actionType, currency, status string
		var secID, ratio *string
		var ann, rec, pay *time.Time
		var amount *float64
		var created time.Time
		if err := rows.Scan(&id, &secID, &actionType, &ann, &rec, &pay, &ratio, &amount, &currency, &status, &created); err != nil {
			jsonResp(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		items = append(items, map[string]interface{}{
			"id": id, "security_id": secID, "action_type": actionType,
			"announcement_date": ann, "record_date": rec, "payment_date": pay,
			"ratio": ratio, "amount": amount, "currency": currency, "status": status,
			"created_at": created,
		})
	}
	jsonResp(w, 200, map[string]interface{}{"corporate_actions": items, "total": len(items)})
}

func jsonResp(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

func countingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddUint64(&reqCount, 1)
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		if sw.status >= 400 {
			atomic.AddUint64(&errCount, 1)
		}
	})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"%s\"} %d\n", serviceName, atomic.LoadUint64(&reqCount))
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"%s\"} %d\n", serviceName, atomic.LoadUint64(&errCount))
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"%s\"} %.0f\n", serviceName, time.Since(bootTime).Seconds())
}
