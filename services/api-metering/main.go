// api-metering — API usage metering and quota enforcement for 54Bank
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
)

var serviceName = "api-metering"
var startTime = time.Now()

func getEnv(k, v string) string {
	if val := os.Getenv(k); val != "" {
		return val
	}
	return v
}

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

// ─── Database Layer ─────────────────────────────────────────────────────────

var db *sql.DB

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Printf("[%s] DATABASE_URL not set — in-memory mode", serviceName)
		return
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[%s] DB open failed: %v — in-memory fallback", serviceName, err)
		db = nil
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Printf("[%s] DB ping failed: %v — in-memory fallback", serviceName, err)
		db = nil
		return
	}
	initSchema()
	log.Printf("[%s] Postgres connected (pool: 25/5)", serviceName)
}

func initSchema() {
	if db == nil {
		return
	}
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS api_usage_counters (
		tenant_id TEXT NOT NULL,
		metric TEXT NOT NULL,
		window TEXT NOT NULL,
		quantity BIGINT NOT NULL DEFAULT 0,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (tenant_id, metric, window)
	)`)
	if err != nil {
		log.Printf("[%s] schema init failed: %v", serviceName, err)
	}
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_api_usage_tenant ON api_usage_counters(tenant_id)`)

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS billing_idempotency_keys (
		tenant_id TEXT NOT NULL,
		idempotency_key TEXT NOT NULL,
		request_hash TEXT NOT NULL,
		status_code INT NOT NULL DEFAULT 0,
		response_body BYTEA,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		expires_at TIMESTAMPTZ NOT NULL DEFAULT NOW() + interval '24 hours',
		PRIMARY KEY (tenant_id, idempotency_key)
	)`)
	if err != nil {
		log.Printf("[%s] idempotency schema init failed: %v", serviceName, err)
	}
}

// ─── Idempotency Layer ──────────────────────────────────────────────────────

type cachedResponse struct {
	Status int
	Body   []byte
}

func idempotencyGet(ctx context.Context, tenantID, key string) (cachedResponse, bool) {
	if db == nil {
		return cachedResponse{}, false
	}
	var status int
	var body []byte
	err := db.QueryRowContext(ctx,
		"SELECT status_code, response_body FROM billing_idempotency_keys WHERE tenant_id = $1 AND idempotency_key = $2 AND status_code > 0 AND expires_at > NOW()",
		tenantID, key).Scan(&status, &body)
	if err == nil && status > 0 {
		return cachedResponse{Status: status, Body: body}, true
	}
	return cachedResponse{}, false
}

func idempotencyAcquire(ctx context.Context, tenantID, key, reqHash string) (replay *cachedResponse, acquired bool, err error) {
	if db == nil {
		return nil, false, fmt.Errorf("idempotency store not configured")
	}
	var claimed string
	cerr := db.QueryRowContext(ctx,
		`INSERT INTO billing_idempotency_keys (tenant_id, idempotency_key, request_hash, status_code, response_body, expires_at)
		 VALUES ($1, $2, $3, 0, $4, NOW() + interval '24 hours')
		 ON CONFLICT (tenant_id, idempotency_key) DO NOTHING RETURNING idempotency_key`,
		tenantID, key, reqHash, []byte("{}")).Scan(&claimed)
	if cerr == nil {
		return nil, true, nil
	}
	if cerr != sql.ErrNoRows {
		log.Printf("[%s] idempotency claim failed: %v", serviceName, cerr)
		return nil, false, fmt.Errorf("idempotency store error")
	}
	// Conflict: check for completed response
	if cached, found := idempotencyGet(ctx, tenantID, key); found {
		return &cached, false, nil
	}
	return nil, false, nil
}

func idempotencyComplete(ctx context.Context, tenantID, key string, status int, body []byte) {
	if db == nil {
		return
	}
	if _, err := db.ExecContext(ctx,
		"UPDATE billing_idempotency_keys SET status_code = $4, response_body = $5, expires_at = NOW() + interval '24 hours' WHERE tenant_id = $1 AND idempotency_key = $2 AND request_hash = $3",
		tenantID, key, "", status, body); err != nil {
		log.Printf("[%s] idempotency completion failed: %v", serviceName, err)
	}
}

func idempotencyAbandon(ctx context.Context, tenantID, key string) {
	if db == nil {
		return
	}
	if _, err := db.ExecContext(ctx,
		"DELETE FROM billing_idempotency_keys WHERE tenant_id = $1 AND idempotency_key = $2 AND status_code = 0",
		tenantID, key); err != nil {
		log.Printf("[%s] idempotency abandon failed: %v", serviceName, err)
	}
}

func hashBody(body []byte) string {
	h := sha256.New()
	h.Write(body)
	return fmt.Sprintf("%x", h.Sum(nil))
}

type responseRecorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *responseRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseRecorder) Write(b []byte) (int, error) {
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

// idempotencyMiddleware wraps mutating handlers with idempotency protection.
func idempotencyMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch {
			next(w, r)
			return
		}
		ikey := r.Header.Get("Idempotency-Key")
		if ikey == "" {
			ikey = r.Header.Get("idempotency-key")
		}
		if ikey == "" {
			next(w, r)
			return
		}
		tenantID := r.Header.Get("X-Tenant-ID")
		if tenantID == "" {
			respondJSON(w, 403, map[string]string{"error": "tenant required"})
			return
		}

		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		reqHash := hashBody(body)

		ctx := r.Context()
		replay, acquired, err := idempotencyAcquire(ctx, tenantID, ikey, reqHash)
		if err != nil {
			respondJSON(w, 503, map[string]interface{}{"error": "idempotency state unavailable", "code": "IDEMPOTENCY_STATE_UNAVAILABLE"})
			return
		}
		if replay != nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Idempotency-Replay", "true")
			w.WriteHeader(replay.Status)
			w.Write(replay.Body)
			return
		}
		if !acquired {
			respondJSON(w, 409, map[string]string{"error": "idempotency key in flight"})
			return
		}

		rw := &responseRecorder{ResponseWriter: w, status: 200}
		next(rw, r)

		if rw.status >= 200 && rw.status < 300 {
			idempotencyComplete(ctx, tenantID, ikey, rw.status, rw.body.Bytes())
		} else {
			idempotencyAbandon(ctx, tenantID, ikey)
		}
	}
}

// ─── Tenant Scoping Middleware ──────────────────────────────────────────────

func tenantScopeMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/livez" || r.URL.Path == "/metrics" {
			next(w, r)
			return
		}
		tenantID := r.Header.Get("X-Tenant-ID")
		if tenantID == "" {
			respondJSON(w, 403, map[string]string{"error": "forbidden: X-Tenant-ID required"})
			return
		}
		next(w, r)
	}
}

// ─── Handlers ───────────────────────────────────────────────────────────────

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{
		"service":     serviceName,
		"status":      "healthy",
		"version":     "2.0.0",
		"uptime_secs": int(time.Since(startTime).Seconds()),
		"middleware": map[string]string{
			"postgres": getEnv("DATABASE_URL", "postgresql://localhost:5432/metering_db"),
			"redis":    getEnv("REDIS_URL", "redis://localhost:6379"),
		},
	})
}

func handleReady(w http.ResponseWriter, r *http.Request) {
	if db != nil {
		if err := db.Ping(); err != nil {
			respondJSON(w, 503, map[string]string{"ready": "false", "error": err.Error()})
			return
		}
	}
	respondJSON(w, 200, map[string]string{"ready": "true"})
}

func handleLive(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]string{"alive": "true"})
}

func handleUsage(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 403, map[string]string{"error": "forbidden: X-Tenant-ID required"})
		return
	}
	metric := r.URL.Query().Get("metric")
	if metric == "" {
		metric = "api_calls"
	}
	window := time.Now().UTC().Format("2006-01")

	if db != nil {
		var quantity int64
		err := db.QueryRowContext(r.Context(),
			"SELECT quantity FROM api_usage_counters WHERE tenant_id = $1 AND metric = $2 AND window = $3",
			tenantID, metric, window).Scan(&quantity)
		if err == nil {
			respondJSON(w, 200, map[string]interface{}{
				"tenant_id": tenantID,
				"metric":    metric,
				"window":    window,
				"quantity":  quantity,
				"source":    "database",
			})
			return
		}
		if err != sql.ErrNoRows {
			log.Printf("[%s] DB query failed: %v", serviceName, err)
			respondJSON(w, 503, map[string]string{"error": "database unavailable"})
			return
		}
	}
	respondJSON(w, 200, map[string]interface{}{
		"tenant_id": tenantID,
		"metric":    metric,
		"window":    window,
		"quantity":  0,
		"source":    "default",
	})
}

func handleIngest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 403, map[string]string{"error": "forbidden: X-Tenant-ID required"})
		return
	}
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	metric, _ := body["metric"].(string)
	if metric == "" {
		metric = "api_calls"
	}
	qtyFloat, ok := body["quantity"].(float64)
	if !ok {
		respondJSON(w, 400, map[string]string{"error": "quantity required"})
		return
	}
	quantity := int64(qtyFloat)
	window := time.Now().UTC().Format("2006-01")

	if db != nil {
		_, err := db.ExecContext(r.Context(),
			`INSERT INTO api_usage_counters (tenant_id, metric, window, quantity) VALUES ($1, $2, $3, $4)
			 ON CONFLICT (tenant_id, metric, window) DO UPDATE SET quantity = api_usage_counters.quantity + EXCLUDED.quantity, updated_at = NOW()`,
			tenantID, metric, window, quantity)
		if err != nil {
			log.Printf("[%s] DB ingest failed: %v", serviceName, err)
			respondJSON(w, 503, map[string]string{"error": "database unavailable"})
			return
		}
	}
	respondJSON(w, 201, map[string]interface{}{
		"tenant_id": tenantID,
		"metric":    metric,
		"window":    window,
		"quantity":  quantity,
		"status":    "ingested",
	})
}

func handleQuotas(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 403, map[string]string{"error": "forbidden: X-Tenant-ID required"})
		return
	}
	if db != nil {
		rows, err := db.QueryContext(r.Context(),
			"SELECT metric, window, quantity FROM api_usage_counters WHERE tenant_id = $1 ORDER BY window DESC, metric LIMIT 100",
			tenantID)
		if err == nil {
			defer rows.Close()
			var quotas []map[string]interface{}
			for rows.Next() {
				var metric, window string
				var quantity int64
				if rows.Scan(&metric, &window, &quantity) == nil {
					quotas = append(quotas, map[string]interface{}{
						"metric":   metric,
						"window":   window,
						"used":     quantity,
						"limit":    1_000_000,
						"tier":     "standard",
					})
				}
			}
			respondJSON(w, 200, map[string]interface{}{"quotas": quotas, "total": len(quotas), "source": "database"})
			return
		}
		log.Printf("[%s] DB query failed: %v", serviceName, err)
		respondJSON(w, 503, map[string]string{"error": "database unavailable"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{
		"quotas": []map[string]interface{}{},
		"total":  0,
		"source": "default",
	})
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 403, map[string]string{"error": "forbidden: X-Tenant-ID required"})
		return
	}
	if db != nil {
		var total int64
		err := db.QueryRowContext(r.Context(),
			"SELECT COALESCE(SUM(quantity),0) FROM api_usage_counters WHERE tenant_id = $1",
			tenantID).Scan(&total)
		if err == nil {
			respondJSON(w, 200, map[string]interface{}{
				"tenant_id":       tenantID,
				"totalRequests":   total,
				"activeMetrics":   1,
				"source":          "database",
			})
			return
		}
		log.Printf("[%s] DB query failed: %v", serviceName, err)
		respondJSON(w, 503, map[string]string{"error": "database unavailable"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{
		"tenant_id":       tenantID,
		"totalRequests":   0,
		"activeMetrics":   0,
		"source":          "default",
	})
}

// ─── Production Hardening ───────────────────────────────────────────────────

var (
	_reqCount uint64
	_errCount uint64
)

type countingResponseWriter struct {
	http.ResponseWriter
	status int
}

func (crw *countingResponseWriter) WriteHeader(code int) {
	crw.status = code
	crw.ResponseWriter.WriteHeader(code)
}

func countingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddUint64(&_reqCount, 1)
		crw := &countingResponseWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(crw, r)
		if crw.status >= 400 {
			atomic.AddUint64(&_errCount, 1)
		}
	})
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		next.ServeHTTP(w, r)
	})
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedOrigins := getEnv("CORS_ALLOWED_ORIGINS", "https://dashboard.54bank.ng")
		origin := r.Header.Get("Origin")
		for _, allowed := range strings.Split(allowedOrigins, ",") {
			if strings.TrimSpace(allowed) == origin && origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-Trace-Id, Idempotency-Key")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ─── Main ───────────────────────────────────────────────────────────────────

func main() {
	port := getEnv("PORT", "9160")
	initDB()
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/readyz", handleReady)
	mux.HandleFunc("/livez", handleLive)
	mux.HandleFunc("/v1/metering/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			handleUsage(w, r)
		} else if r.Method == http.MethodPost {
			handleIngest(w, r)
		} else {
			respondJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/v1/metering/quotas", handleQuotas)
	mux.HandleFunc("/v1/metering/stats", handleStats)

	log.Printf("[%s] API metering service on :%s", serviceName, port)
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           corsMiddleware(securityHeadersMiddleware(countingMiddleware(mux))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}
