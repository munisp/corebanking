package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "github.com/lib/pq"
)

var serviceName = "temporal-memoizer-go"

var (
	db        *sql.DB
	hitCount  uint64
	missCount uint64
	putCount  uint64
)

type memoEntry struct {
	KeyHash       string          `json:"key_hash"`
	ResultPayload json.RawMessage `json:"result_payload"`
	TenantID      string          `json:"tenant_id"`
	ExpiresAt     time.Time       `json:"expires_at"`
	CreatedAt     time.Time       `json:"created_at"`
	HitCount      int             `json:"hit_count"`
}

type memoPutRequest struct {
	Key       string          `json:"key"`
	Result    json.RawMessage `json:"result"`
	TTLSeconds int            `json:"ttl_seconds"`
}

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func dbErr503(w http.ResponseWriter, op string, err error) {
	log.Printf("[%s] DB error during %s: %v", serviceName, op, err)
	respondJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "service_unavailable",
		"detail": fmt.Sprintf("database error during %s", op),
	})
}

func tenantFromHeader(r *http.Request) string {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		t = "default"
	}
	return t
}

func hashKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

func initSchema() {
	if db == nil {
		return
	}
	schema := `
CREATE TABLE IF NOT EXISTS memo_entries (
    key_hash TEXT PRIMARY KEY,
    result_payload JSONB NOT NULL,
    tenant_id TEXT NOT NULL DEFAULT 'default',
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    hit_count INT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_memo_entries_tenant ON memo_entries(tenant_id);
CREATE INDEX IF NOT EXISTS idx_memo_entries_expires ON memo_entries(expires_at);
`
	if _, err := db.Exec(schema); err != nil {
		log.Printf("[%s] schema init failed: %v", serviceName, err)
	} else {
		log.Printf("[%s] schema initialized", serviceName)
	}
}

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@localhost:5432/temporal_memoizer_go?sslmode=disable"
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[%s] DB open failed: %v", serviceName, err)
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		log.Printf("[%s] DB ping failed: %v", serviceName, err)
		db.Close()
		db = nil
		return
	}
	log.Printf("[%s] PostgreSQL connected", serviceName)
	initSchema()
}

func getMemo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/memo/")
	keyHash := strings.Split(path, "/")[0]
	if keyHash == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "key_hash required"})
		return
	}
	tenantID := tenantFromHeader(r)

	if db == nil {
		dbErr503(w, "getMemo", fmt.Errorf("database not connected"))
		return
	}

	var entry memoEntry
	err := db.QueryRowContext(r.Context(),
		`SELECT key_hash, result_payload, tenant_id, expires_at, created_at, hit_count
		 FROM memo_entries
		 WHERE key_hash = $1 AND tenant_id = $2 AND expires_at > NOW()`,
		keyHash, tenantID,
	).Scan(&entry.KeyHash, &entry.ResultPayload, &entry.TenantID, &entry.ExpiresAt, &entry.CreatedAt, &entry.HitCount)

	if err == sql.ErrNoRows {
		missCount++
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "cache_miss"})
		return
	}
	if err != nil {
		dbErr503(w, "getMemo", err)
		return
	}

	_, _ = db.ExecContext(r.Context(),
		`UPDATE memo_entries SET hit_count = hit_count + 1 WHERE key_hash = $1`,
		keyHash,
	)
	hitCount++
	w.Header().Set("X-Cache", "HIT")
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"key_hash": entry.KeyHash,
		"result":   json.RawMessage(entry.ResultPayload),
		"tenant_id": entry.TenantID,
		"expires_at": entry.ExpiresAt.Format(time.RFC3339),
		"created_at": entry.CreatedAt.Format(time.RFC3339),
		"hit_count": entry.HitCount + 1,
	})
}

func putMemo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req memoPutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.Key == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "key required"})
		return
	}
	if req.TTLSeconds <= 0 {
		req.TTLSeconds = 3600
	}
	keyHash := hashKey(req.Key)
	tenantID := tenantFromHeader(r)
	expiresAt := time.Now().UTC().Add(time.Duration(req.TTLSeconds) * time.Second)

	if db == nil {
		dbErr503(w, "putMemo", fmt.Errorf("database not connected"))
		return
	}

	payload, _ := json.Marshal(req.Result)
	_, err := db.ExecContext(r.Context(),
		`INSERT INTO memo_entries (key_hash, result_payload, tenant_id, expires_at, hit_count)
		 VALUES ($1, $2, $3, $4, 0)
		 ON CONFLICT (key_hash) DO UPDATE SET
		   result_payload = EXCLUDED.result_payload,
		   expires_at = EXCLUDED.expires_at,
		   tenant_id = EXCLUDED.tenant_id,
		   created_at = NOW(),
		   hit_count = 0`,
		keyHash, payload, tenantID, expiresAt,
	)
	if err != nil {
		dbErr503(w, "putMemo", err)
		return
	}
	putCount++
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"key_hash":   keyHash,
		"stored":     true,
		"expires_at": expiresAt.Format(time.RFC3339),
		"tenant_id":  tenantID,
	})
}

func deleteMemo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/memo/")
	keyHash := strings.Split(path, "/")[0]
	if keyHash == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "key_hash required"})
		return
	}
	tenantID := tenantFromHeader(r)

	if db == nil {
		dbErr503(w, "deleteMemo", fmt.Errorf("database not connected"))
		return
	}

	res, err := db.ExecContext(r.Context(),
		`DELETE FROM memo_entries WHERE key_hash = $1 AND tenant_id = $2`,
		keyHash, tenantID,
	)
	if err != nil {
		dbErr503(w, "deleteMemo", err)
		return
	}
	rows, _ := res.RowsAffected()
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"deleted": rows > 0,
		"key_hash": keyHash,
	})
}

func listMemo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	tenantID := tenantFromHeader(r)
	limit := 50
	if db == nil {
		dbErr503(w, "listMemo", fmt.Errorf("database not connected"))
		return
	}
	rows, err := db.QueryContext(r.Context(),
		`SELECT key_hash, tenant_id, expires_at, created_at, hit_count
		 FROM memo_entries
		 WHERE tenant_id = $1 AND expires_at > NOW()
		 ORDER BY created_at DESC LIMIT $2`,
		tenantID, limit,
	)
	if err != nil {
		dbErr503(w, "listMemo", err)
		return
	}
	defer rows.Close()

	var items []map[string]interface{}
	for rows.Next() {
		var keyHash, tenant string
		var expiresAt, createdAt time.Time
		var hitCount int
		if err := rows.Scan(&keyHash, &tenant, &expiresAt, &createdAt, &hitCount); err != nil {
			continue
		}
		items = append(items, map[string]interface{}{
			"key_hash":   keyHash,
			"tenant_id":  tenant,
			"expires_at": expiresAt.Format(time.RFC3339),
			"created_at": createdAt.Format(time.RFC3339),
			"hit_count":  hitCount,
		})
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"entries": items,
		"count":   len(items),
	})
}

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "healthy",
		"service": serviceName,
		"version": "1.0.0",
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "reason": "database not connected"})
		return
	}
	if err := db.PingContext(r.Context()); err != nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "reason": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]string{"status": "alive"})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# TYPE memo_hit_total counter\nmemo_hit_total{service=%q} %d\n", serviceName, hitCount)
	fmt.Fprintf(w, "# TYPE memo_miss_total counter\nmemo_miss_total{service=%q} %d\n", serviceName, missCount)
	fmt.Fprintf(w, "# TYPE memo_put_total counter\nmemo_put_total{service=%q} %d\n", serviceName, putCount)
	if db != nil {
		var total int
		db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM memo_entries WHERE expires_at > NOW()`).Scan(&total)
		fmt.Fprintf(w, "# TYPE memo_entries gauge\nmemo_entries{service=%q} %d\n", serviceName, total)
	}
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/healthz") && !strings.HasPrefix(r.URL.Path, "/livez") && !strings.HasPrefix(r.URL.Path, "/readyz") {
			log.Printf("[%s] %s %s %v", serviceName, r.Method, r.URL.Path, time.Since(start))
		}
	})
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	initDB()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", livezHandler)
	mux.HandleFunc("/metrics", metricsHandler)
	mux.HandleFunc("/memo/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if strings.Count(strings.TrimPrefix(r.URL.Path, "/memo/"), "/") == 0 && strings.TrimPrefix(r.URL.Path, "/memo/") != "" {
				getMemo(w, r)
			} else {
				listMemo(w, r)
			}
		case http.MethodPut, http.MethodPost:
			putMemo(w, r)
		case http.MethodDelete:
			deleteMemo(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/memo", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			listMemo(w, r)
		case http.MethodPut, http.MethodPost:
			putMemo(w, r)
		default:
			respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})

	port := getEnv("PORT", "8083")
	server := &http.Server{
		Addr:         ":" + port,
		Handler:      loggingMiddleware(mux),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Printf("[%s] starting on :%s", serviceName, port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[%s] server error: %v", serviceName, err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Printf("[%s] shutting down...", serviceName)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		log.Printf("[%s] shutdown error: %v", serviceName, err)
	}
	if db != nil {
		db.Close()
	}
	log.Printf("[%s] stopped", serviceName)
}
