package main

import (
	"bytes"
	"context"
	"crypto"
	crand "crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"github.com/IBM/sarama"
	_ "github.com/lib/pq"
	"math/big"
	"math/rand"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"

	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// _jitterW11 applies full jitter to retry backoff sleeps (GPT-04): returns a
// duration in [d/2, d), matching the service-framework-go Retry pattern.
func _jitterW11(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int63n(int64(d)/2))
}

// jwksRefreshOnce ensures the shared JWKS poller is started exactly once.
var jwksRefreshOnce sync.Once

// ensureJWKSRefresh starts the initial JWKS fetch and the 5-minute refresher
// exactly once per process, no matter how many routes register the middleware
// (GPT-10: was one poller goroutine pair per route registration).
func ensureJWKSRefresh(realmURL string) {
	jwksRefreshOnce.Do(func() {
		go fetchJWKS(realmURL)
		go func() {
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				fetchJWKS(realmURL)
			}
		}()
	})
}

// sharedHTTPClient is a process-wide pooled HTTP client for outbound calls
// (replaces per-call &http.Client{} construction).
var sharedHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 25,
		IdleConnTimeout:     90 * time.Second,
	},
}

// secureUint32 returns a CSPRNG-derived uint32 for internal record IDs (L-16).
// Fails fast if the system CSPRNG is unavailable.
func secureUint32() uint32 {
	var b [4]byte
	if _, err := crand.Read(b[:]); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return binary.BigEndian.Uint32(b[:])
}

var serviceName = "developer-portal-go"

var startTime = time.Now()

// ─── Domain Types ───────────────────────────────────────────────────────────

type Record struct {
	ID        string                 `json:"id"`
	Type      string                 `json:"type"`
	Status    string                 `json:"status"`
	Data      map[string]interface{} `json:"data"`
	CreatedAt string                 `json:"createdAt"`
	UpdatedAt string                 `json:"updatedAt"`
	CreatedBy string                 `json:"createdBy,omitempty"`
	TenantID  string                 `json:"tenantId,omitempty"`
	Version   int                    `json:"version"`
}

type AuditEntry struct {
	ID        string `json:"id"`
	Action    string `json:"action"`
	RecordID  string `json:"recordId"`
	Actor     string `json:"actor"`
	Timestamp string `json:"timestamp"`
	Details   string `json:"details"`
}

type DomainStats struct {
	TotalRecords   int                    `json:"totalRecords"`
	ActiveRecords  int                    `json:"activeRecords"`
	PendingRecords int                    `json:"pendingRecords"`
	ProcessedToday int                    `json:"processedToday"`
	Domain         string                 `json:"domain"`
	Metrics        map[string]interface{} `json:"metrics"`
}

var (
	mu      sync.RWMutex
	records = []Record{
		{ID: "DEV-001", Type: "primary", Status: "active", Data: map[string]interface{}{"domain": "Platform", "priority": "high", "region": "lagos"}, CreatedAt: "2026-05-09T10:00:00Z", UpdatedAt: "2026-05-09T10:00:00Z", Version: 1},
		{ID: "DEV-002", Type: "secondary", Status: "processing", Data: map[string]interface{}{"domain": "Platform", "priority": "medium", "region": "abuja"}, CreatedAt: "2026-05-09T11:00:00Z", UpdatedAt: "2026-05-09T11:30:00Z", Version: 2},
		{ID: "DEV-003", Type: "primary", Status: "completed", Data: map[string]interface{}{"domain": "Platform", "priority": "low", "region": "ph"}, CreatedAt: "2026-05-08T14:00:00Z", UpdatedAt: "2026-05-09T08:00:00Z", Version: 1},
	}
	auditLog    = []AuditEntry{}
	domainStats = DomainStats{
		TotalRecords: 3, ActiveRecords: 1, PendingRecords: 1, ProcessedToday: 12,
		Domain: "Platform",
		Metrics: map[string]interface{}{
			"avgProcessingMs": 245, "successRate": 98.5, "errorRate": 1.5,
			"peakHour": "14:00", "throughput": 156,
		},
	}
)

const (
	maxInMemoryRecords = 5000
	maxAuditEntries    = 2000
)

// appendRecord persists to Postgres FIRST (PG-authoritative, W12-C3P2B1) and
// updates the bounded in-memory mirror only after a successful INSERT. When no
// database is configured the service runs in documented degraded-memory mode
// and the mirror is the only copy. An error means the record was NOT persisted
// and NOT mirrored; callers must fail the request (503).
func appendRecord(rec Record) error {
	if db != nil {
		dataBytes, merr := json.Marshal(rec.Data)
		if merr != nil {
			return merr
		}
		if err := dbInsert(rec.ID, serviceName, rec.Type, rec.Status, dataBytes); err != nil {
			return err
		}
	}
	records = append(records, rec)
	if len(records) > maxInMemoryRecords {
		copy(records, records[len(records)-maxInMemoryRecords:])
		records = records[:maxInMemoryRecords]
	}
	return nil
}

// appendAudit persists to the audit_log table FIRST (PG-authoritative,
// W12-C3P2B1) and updates the bounded in-memory mirror only after a successful
// INSERT; on insert failure the entry is deliberately NOT mirrored so the
// memory mirror never claims durability Postgres does not have. When no
// database is configured the mirror is the only copy (degraded-memory mode).
func appendAudit(e AuditEntry) {
	if db != nil {
		if err := dbAuditInsert(e); err != nil {
			log.Printf("[%s] audit_log insert failed - entry NOT mirrored in memory: %v", serviceName, err)
			return
		}
	}
	auditLog = append(auditLog, e)
	if len(auditLog) > maxAuditEntries {
		copy(auditLog, auditLog[len(auditLog)-maxAuditEntries:])
		auditLog = auditLog[:maxAuditEntries]
	}
}

// parsePageParams extracts limit/offset query params with a hard cap (GPT-07).
func parsePageParams(r *http.Request, defLimit, maxLimit int) (limit, offset int) {
	limit = defLimit
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 {
		limit = l
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	if o, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && o > 0 {
		offset = o
	}
	return
}

// paginateRecords bounds list responses (default 100, max 500 per page).
func paginateRecords(all []Record, r *http.Request) []Record {
	limit, offset := parsePageParams(r, 100, 500)
	if offset >= len(all) {
		return []Record{}
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	return all[offset:end]
}

// paginateAudit bounds audit responses (default 100, max 500 per page).
func paginateAudit(all []AuditEntry, r *http.Request) []AuditEntry {
	limit, offset := parsePageParams(r, 100, 500)
	if offset >= len(all) {
		return []AuditEntry{}
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	return all[offset:end]
}

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Service", "developer-portal-go")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

// ─── Handlers ───────────────────────────────────────────────────────────────

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{
		"service": "developer-portal-go", "status": "healthy", "version": "2.0.0",
		"uptime_secs": int(time.Since(startTime).Seconds()),
		"domain":      "Developer Portal — Platform",
		"middleware": map[string]string{
			"kafka":      "developer-portal.events, developer-portal.audit",
			"postgres":   "developer_portal_records",
			"redis":      "developer-portal_cache",
			"temporal":   "DeveloperPortalWorkflow",
			"permify":    "developer-portal:manage, developer-portal:view",
			"opensearch": "developer-portal-2026",
		},
	})
}

func handleList(w http.ResponseWriter, r *http.Request) {
	cacheKey := "developer_portal_list"
	if cached, ok := cacheGet(cacheKey); ok {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", "HIT")
		w.WriteHeader(200)
		w.Write([]byte(cached))
		return
	}
	// DB-first query with in-memory fallback
	if db != nil {
		rows, err := db.Query("SELECT id, service, type, status, data, created_at FROM service_records WHERE service = $1 ORDER BY created_at DESC LIMIT 100", "developer_portal_go")
		if err == nil {
			defer rows.Close()
			var items []map[string]interface{}
			for rows.Next() {
				var id, svc, typ, status, data string
				var createdAt time.Time
				if rows.Scan(&id, &svc, &typ, &status, &data, &createdAt) == nil {
					items = append(items, map[string]interface{}{"id": id, "type": typ, "status": status, "data": data, "created_at": createdAt})
				}
			}
			respondJSON(w, 200, map[string]interface{}{"records": items, "total": len(items), "source": "database"})
			return
		}
		log.Printf("developer-portal-go: DB query failed, falling back to in-memory: %v", err)
	}
	// Degraded-mode fallback (W12-C3P2B1): Postgres is authoritative; the
	// bounded in-memory mirror is served only when the database is unreachable
	// or not configured, and the response is explicitly marked as degraded.
	if db == nil {
		log.Printf("[%s] no database configured - records served from degraded memory mirror", serviceName)
	}
	mu.RLock()
	defer mu.RUnlock()
	respondJSON(w, 200, map[string]interface{}{"records": paginateRecords(records, r), "total": len(records), "source": "degraded-memory"})
}

func handleCreate(w http.ResponseWriter, r *http.Request) {
	cacheSet("developer_portal_list", "", 1) // invalidate list cache on write
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var body map[string]interface{}
	json.NewDecoder(r.Body).Decode(&body)
	// Inter-service call: health_check
	_upstreamURL := os.Getenv("CORE_BANKING_URL")
	if _upstreamURL == "" {
		_upstreamURL = "http://localhost:8100"
	}
	_result, _err := callService("POST", _upstreamURL+"/v1/health", nil)
	if _err != nil {
		log.Printf("developer-portal-go: health_check failed: %v", _err)
	} else {
		log.Printf("developer-portal-go: health_check ok: %v", _result)
	}

	mu.Lock()
	defer mu.Unlock()

	rec := Record{
		ID:        fmt.Sprintf("DEV-%08X", secureUint32()),
		Type:      getString(body, "type"),
		Status:    "pending",
		Data:      body,
		CreatedAt: time.Now().Format(time.RFC3339),
		UpdatedAt: time.Now().Format(time.RFC3339),
		CreatedBy: getString(body, "createdBy"),
		TenantID:  getString(body, "tenantId"),
		Version:   1,
	}
	if rec.Type == "" {
		rec.Type = "primary"
	}
	if err := appendRecord(rec); err != nil {
		log.Printf("[%s] record INSERT failed - record NOT created: %v", serviceName, err)
		respondJSON(w, 503, map[string]string{"error": "persistence unavailable: record not created"})
		return
	}
	domainStats.TotalRecords = len(records)

	appendAudit(AuditEntry{
		ID: fmt.Sprintf("AUD-%08X", secureUint32()), Action: "create",
		RecordID: rec.ID, Actor: rec.CreatedBy,
		Timestamp: rec.CreatedAt, Details: "Record created",
	})

	respondJSON(w, 201, map[string]interface{}{"created": true, "record": rec})
}

func handleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" && r.Method != "PUT" {
		respondJSON(w, 405, map[string]string{"error": "POST/PUT required"})
		return
	}
	var body map[string]interface{}
	json.NewDecoder(r.Body).Decode(&body)

	mu.Lock()
	defer mu.Unlock()

	id := getString(body, "id")
	for i := range records {
		if records[i].ID == id {
			// Build the updated record on a copy FIRST (W12-C3P2B1): the
			// in-memory mirror is mutated only after Postgres accepts the
			// write — PG is authoritative, memory is a mirror.
			updated := records[i]
			newData := make(map[string]interface{}, len(records[i].Data)+len(body))
			for k, v := range records[i].Data {
				newData[k] = v
			}
			updated.Data = newData
			if s := getString(body, "status"); s != "" {
				updated.Status = s
			}
			for k, v := range body {
				if k != "id" {
					updated.Data[k] = v
				}
			}
			updated.UpdatedAt = time.Now().Format(time.RFC3339)
			updated.Version++
			if db != nil {
				dataBytes, merr := json.Marshal(updated.Data)
				if merr != nil {
					respondJSON(w, 500, map[string]string{"error": "record encode failed"})
					return
				}
				res, uerr := db.Exec("UPDATE service_records SET status = $1, data = $2 WHERE id = $3 AND service = $4", updated.Status, string(dataBytes), id, serviceName)
				if uerr != nil {
					log.Printf("[%s] record UPDATE failed - record NOT updated: %v", serviceName, uerr)
					respondJSON(w, 503, map[string]string{"error": "persistence unavailable: record not updated"})
					return
				}
				if n, _ := res.RowsAffected(); n == 0 {
					// Row absent in PG (created before the flip or in degraded
					// mode): backfill via INSERT so PG is authoritative from
					// this write onward.
					if ierr := dbInsert(updated.ID, serviceName, updated.Type, updated.Status, dataBytes); ierr != nil {
						log.Printf("[%s] record UPDATE backfill INSERT failed - record NOT updated: %v", serviceName, ierr)
						respondJSON(w, 503, map[string]string{"error": "persistence unavailable: record not updated"})
						return
					}
				}
			}
			records[i] = updated
			appendAudit(AuditEntry{
				ID: fmt.Sprintf("AUD-%08X", secureUint32()), Action: "update",
				RecordID: id, Actor: getString(body, "updatedBy"),
				Timestamp: records[i].UpdatedAt, Details: "Record updated",
			})
			respondJSON(w, 200, map[string]interface{}{"updated": true, "record": records[i]})
			return
		}
	}
	respondJSON(w, 404, map[string]string{"error": "Record not found: " + id})
}

func handleProcess(w http.ResponseWriter, r *http.Request) {
	// NOT IMPLEMENTED: the scaffold previously FABRICATED processing results here
	// (processingResult="success" and a random score via math/rand). Real domain
	// processing must be implemented before this endpoint is enabled.
	// Fail fast; never fabricate.
	respondJSON(w, 501, map[string]string{"error": "not_implemented"})
}

func handleAudit(w http.ResponseWriter, r *http.Request) {
	// PG-authoritative read (W12-C3P2B1): the audit log is served from
	// Postgres. The bounded in-memory log is only a degraded-mode fallback
	// mirror and is explicitly marked as such.
	if db != nil {
		rows, err := db.Query("SELECT id, action, record_id, actor, timestamp, details FROM audit_log WHERE service = $1 ORDER BY created_at DESC LIMIT 100", serviceName)
		if err == nil {
			defer rows.Close()
			items := []map[string]interface{}{}
			for rows.Next() {
				var id, action, recordID, actor, ts, details string
				if rows.Scan(&id, &action, &recordID, &actor, &ts, &details) == nil {
					items = append(items, map[string]interface{}{"id": id, "action": action, "recordId": recordID, "actor": actor, "timestamp": ts, "details": details})
				}
			}
			respondJSON(w, 200, map[string]interface{}{"auditLog": items, "total": len(items), "source": "database"})
			return
		}
		log.Printf("[%s] audit_log query failed - degraded-memory fallback: %v", serviceName, err)
	} else {
		log.Printf("[%s] no database configured - audit log served from degraded memory mirror", serviceName)
	}
	mu.RLock()
	defer mu.RUnlock()
	respondJSON(w, 200, map[string]interface{}{"auditLog": paginateAudit(auditLog, r), "total": len(auditLog), "source": "degraded-memory"})
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()
	domainStats.TotalRecords = len(records)
	active := 0
	pending := 0
	for _, r := range records {
		if r.Status == "active" || r.Status == "completed" {
			active++
		}
		if r.Status == "pending" || r.Status == "processing" {
			pending++
		}
	}
	domainStats.ActiveRecords = active
	domainStats.PendingRecords = pending
	respondJSON(w, 200, domainStats)
}

func getString(m map[string]interface{}, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func developer_portalComputeScore(value float64, weight float64, threshold float64) float64 {
	score := value * weight
	if score > threshold {
		score = threshold
	}
	return score
}

func developer_portalValidateRequest(data map[string]interface{}) map[string]interface{} {
	errors := []string{}
	required := []string{"id", "type"}
	for _, field := range required {
		if _, ok := data[field]; !ok {
			errors = append(errors, field+" is required")
		}
	}
	return map[string]interface{}{"valid": len(errors) == 0, "errors": errors}
}

func developer_portalScoreHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Value     float64 `json:"value"`
		Weight    float64 `json:"weight"`
		Threshold float64 `json:"threshold"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	score := developer_portalComputeScore(req.Value, req.Weight, req.Threshold)
	respondJSON(w, 200, map[string]interface{}{"score": score})
}

func developer_portalValidateRequestHandler(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	json.NewDecoder(r.Body).Decode(&body)
	result := developer_portalValidateRequest(body)
	respondJSON(w, 200, result)
}

// --- Production Hardening ---
var (
	_reqCount uint64
	_errCount uint64
	_bootTime = time.Now()
)

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"developer-portal-go"}`)
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"alive":true}`)
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	reqs := atomic.LoadUint64(&_reqCount)
	errs := atomic.LoadUint64(&_errCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"developer-portal-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"developer-portal-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"developer-portal-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

// --- Counting Middleware ---
func countingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddUint64(&_reqCount, 1)
		rw := &responseWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(rw, r)
		if rw.status >= 400 {
			atomic.AddUint64(&_errCount, 1)
		}
	})
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

// --- Database Layer ---
var db *sql.DB

// ensureRecordsSchemaW12 creates the PG-authoritative record/audit stores
// (W12-C3P2B1). Idempotent; no-op when the service runs without a database
// (documented degraded-memory mode).
func ensureRecordsSchemaW12() {
	if db == nil {
		return
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS service_records (
		id TEXT PRIMARY KEY, service TEXT NOT NULL, type TEXT DEFAULT 'default',
		status TEXT DEFAULT 'active', data JSONB DEFAULT '{}',
		created_at TIMESTAMPTZ DEFAULT NOW(), updated_at TIMESTAMPTZ DEFAULT NOW(),
		created_by TEXT DEFAULT '', tenant_id TEXT DEFAULT ''
	)`); err != nil {
		log.Printf("[%s] service_records schema init failed: %v", serviceName, err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS audit_log (
		id TEXT PRIMARY KEY, service TEXT NOT NULL, action TEXT NOT NULL,
		record_id TEXT DEFAULT '', actor TEXT DEFAULT '', timestamp TEXT DEFAULT '',
		details TEXT DEFAULT '', created_at TIMESTAMPTZ DEFAULT NOW()
	)`); err != nil {
		log.Printf("[%s] audit_log schema init failed: %v", serviceName, err)
	}
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_audit_log_svc_created ON audit_log(service, created_at DESC)`)
}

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
	log.Printf("[%s] Postgres connected (pool: 25/5)", serviceName)
}

// ── MIDDLEWARE: JWT Validation ───────────────────────────────────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

func fetchJWKS(realmURL string) {
	resp, err := http.Get(realmURL + "/protocol/openid-connect/certs")
	if err != nil {
		log.Printf("[middleware] JWKS fetch failed: %v", err)
		return
	}
	defer resp.Body.Close()
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		log.Printf("[middleware] JWKS decode failed: %v", err)
		return
	}
	jwtCache.mu.Lock()
	defer jwtCache.mu.Unlock()
	for _, k := range jwks.Keys {
		nBytes, _ := base64.RawURLEncoding.DecodeString(k.N)
		eBytes, _ := base64.RawURLEncoding.DecodeString(k.E)
		if len(eBytes) == 0 {
			continue
		}
		var eInt int
		for _, b := range eBytes {
			eInt = eInt<<8 | int(b)
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: eInt}
		jwtCache.keys[k.Kid] = pub
	}
	jwtCache.updated = time.Now()
	log.Printf("[middleware] JWKS refreshed: %d keys", len(jwtCache.keys))
}

// expectedIssuer returns the expected JWT issuer: KEYCLOAK_ISSUER when set,
// otherwise KEYCLOAK_REALM_URL. Empty means issuer validation is skipped
// (a startup warning is logged by warnIfAuthUnconfigured).
func expectedIssuer() string {
	if iss := os.Getenv("KEYCLOAK_ISSUER"); iss != "" {
		return iss
	}
	return os.Getenv("KEYCLOAK_REALM_URL")
}

// audienceMatches checks the expected audience against the JWT aud claim,
// which may be a string or an array of strings.
func audienceMatches(aud interface{}, expected string) bool {
	switch v := aud.(type) {
	case string:
		return v == expected
	case []interface{}:
		for _, a := range v {
			if a == expected {
				return true
			}
		}
	}
	return false
}

func init() {
	warnIfAuthUnconfigured()
}

func warnIfAuthUnconfigured() {
	if os.Getenv("KEYCLOAK_ISSUER") == "" && os.Getenv("KEYCLOAK_REALM_URL") == "" {
		log.Printf("WARNING: KEYCLOAK_ISSUER/KEYCLOAK_REALM_URL unset - JWT iss claim will NOT be validated")
	}
	if os.Getenv("EXPECTED_AUDIENCE") == "" {
		log.Printf("WARNING: EXPECTED_AUDIENCE unset - JWT aud claim will NOT be validated")
	}
}

// tenantFromClaims derives the tenant ONLY from verified token claims — never
// from caller-supplied headers or parameters.
func tenantFromClaims(claims map[string]interface{}) string {
	for _, k := range []string{"tenant_id", "tenantId", "tenant"} {
		if s, ok := claims[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func jwtMiddleware(realmURL string, next http.Handler) http.Handler {
	// Single shared JWKS poller per process (started once, not per route)
	ensureJWKSRefresh(realmURL)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip health endpoints
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/livez" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, `{"error":"missing bearer token"}`, http.StatusUnauthorized)
			return
		}
		token := auth[7:]
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			http.Error(w, `{"error":"invalid token format"}`, http.StatusUnauthorized)
			return
		}
		// Decode header for kid
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			http.Error(w, `{"error":"invalid token header"}`, http.StatusUnauthorized)
			return
		}
		var header struct {
			Kid string `json:"kid"`
		}
		json.Unmarshal(headerBytes, &header)

		jwtCache.mu.RLock()
		pub, ok := jwtCache.keys[header.Kid]
		jwtCache.mu.RUnlock()
		if !ok {
			// Try refresh
			fetchJWKS(realmURL)
			jwtCache.mu.RLock()
			pub, ok = jwtCache.keys[header.Kid]
			jwtCache.mu.RUnlock()
			if !ok {
				http.Error(w, `{"error":"unknown signing key"}`, http.StatusUnauthorized)
				return
			}
		}
		// Verify signature (RS256)
		signingInput := parts[0] + "." + parts[1]
		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			http.Error(w, `{"error":"invalid signature encoding"}`, http.StatusUnauthorized)
			return
		}
		hash := sha256.Sum256([]byte(signingInput))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sigBytes); err != nil {
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}
		// Decode claims
		claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]interface{}
		json.Unmarshal(claimsBytes, &claims)
		// Check expiry
		exp, ok := claims["exp"].(float64)
		if !ok {
			http.Error(w, `{"error":"token missing exp claim"}`, http.StatusUnauthorized)
			return
		}
		if time.Now().Unix() >= int64(exp) {
			http.Error(w, `{"error":"token expired"}`, http.StatusUnauthorized)
			return
		}
		// Validate issuer/audience when configured (M-55)
		if iss := expectedIssuer(); iss != "" {
			if claims["iss"] != iss {
				http.Error(w, `{"error":"invalid issuer"}`, http.StatusUnauthorized)
				return
			}
		}
		if aud := os.Getenv("EXPECTED_AUDIENCE"); aud != "" {
			if !audienceMatches(claims["aud"], aud) {
				http.Error(w, `{"error":"invalid audience"}`, http.StatusUnauthorized)
				return
			}
		}
		// Pass claims in context
		// Tenant identity comes ONLY from verified JWT claims (fail-closed):
		// overwrite any caller-supplied tenant header and reject tokens that
		// carry no tenant claim before any query runs.
		tenant := tenantFromClaims(claims)
		if tenant == "" {
			http.Error(w, `{"error":"forbidden: token has no tenant claim"}`, http.StatusForbidden)
			return
		}
		r.Header.Set("X-Tenant-ID", tenant)
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// enforceTenantClaim cross-checks a client-supplied tenant identifier against
// the verified JWT claims (C-15). When the token carries a tenant (or
// tenant_id) claim and it does not match the requested tenant, the request is
// rejected with 403 and false is returned. Fail-closed (wave-7.5): an empty
// requested tenant, missing verified claims, or a token without a tenant claim
// is rejected instead of being allowed.
func enforceTenantClaim(w http.ResponseWriter, r *http.Request, requestedTenant string) bool {
	if requestedTenant == "" {
		http.Error(w, `{"error":"forbidden: tenant required"}`, http.StatusForbidden)
		return false
	}
	claims, _ := r.Context().Value("jwt_claims").(map[string]interface{})
	if claims == nil {
		http.Error(w, `{"error":"unauthorized: no verified token claims"}`, http.StatusUnauthorized)
		return false
	}
	claimTenant, _ := claims["tenant"].(string)
	if claimTenant == "" {
		claimTenant, _ = claims["tenant_id"].(string)
	}
	if claimTenant == "" {
		http.Error(w, `{"error":"forbidden: token has no tenant claim"}`, http.StatusForbidden)
		return false
	}
	if claimTenant != requestedTenant {
		http.Error(w, `{"error":"tenant mismatch: token tenant does not match requested tenant"}`, http.StatusForbidden)
		return false
	}
	return true
}

// sanitizeLogValue strips CR/LF and other control characters from
// client-supplied values (e.g. trace headers) before they reach log
// statements, preventing log injection/forgery (L-18). Output length is
// bounded to keep log lines small.
func sanitizeLogValue(s string) string {
	const maxLen = 128
	if len(s) > maxLen {
		s = s[:maxLen]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// --- Distributed Tracing ---
func traceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceID := sanitizeLogValue(r.Header.Get("X-Trace-Id"))
		if traceID == "" {
			traceID = sanitizeLogValue(r.Header.Get("traceparent"))
		}
		if traceID == "" {
			traceID = fmt.Sprintf("%x-%x", time.Now().UnixNano(), os.Getpid())
		}
		w.Header().Set("X-Trace-Id", traceID)
		r.Header.Set("X-Trace-Id", traceID)
		log.Printf("[%s] %s %s trace=%s", serviceName, r.Method, r.URL.Path, traceID)
		next.ServeHTTP(w, r)
	})
}

// --- JWT Auth Middleware ---
func jwtAuthMiddleware(next http.Handler) http.Handler {
	// Chain-level guard delegates to the canonical RS256/JWKS verifier
	// (jwtMiddleware): every non-probe request gets real Keycloak signature
	// verification with exp/iss/aud enforcement; probe/health paths stay exempt.
	inner := jwtMiddleware(jwtRealmURL(), next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" || p == "/readyz" || p == "/livez" || p == "/metrics" || p == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// --- Redis Caching Layer ---
var redisAddr string

func init() {
	redisAddr = os.Getenv("REDIS_URL")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
}

// W11 GPT-01: pooled go-redis client shared per service (replaces per-op TCP dial).
// Lazy init so REDIS_URL env override in init() is honored; DialTimeout kept as dial fallback.
var (
	redisClientOnce sync.Once
	redisClient     *redis.Client
	redisCtx        = context.Background()
)

func getRedisClient() *redis.Client {
	redisClientOnce.Do(func() {
		redisClient = redis.NewClient(&redis.Options{
			Addr:         redisAddr,
			DialTimeout:  2 * time.Second,
			ReadTimeout:  3 * time.Second,
			WriteTimeout: 3 * time.Second,
			PoolSize:     50,
		})
	})
	return redisClient
}

func cacheGet(key string) (string, bool) {
	s, err := getRedisClient().Get(redisCtx, key).Result()
	if err != nil {
		return "", false
	}
	return s, true
}
func cacheSet(key, value string, ttlSeconds int) {
	if err := getRedisClient().Set(redisCtx, key, value, time.Duration(ttlSeconds)*time.Second).Err(); err != nil {
		log.Printf("[%s] cacheSet(%s) failed: %v", serviceName, key, err)
	}
}

// --- mTLS Configuration ---
func getTLSConfig() (bool, string, string) {
	if os.Getenv("TLS_ENABLED") != "true" {
		return false, "", ""
	}
	cert := os.Getenv("TLS_CERT_PATH")
	key := os.Getenv("TLS_KEY_PATH")
	if cert == "" {
		cert = "/etc/54bank/certs/service.crt"
	}
	if key == "" {
		key = "/etc/54bank/certs/service.key"
	}
	return true, cert, key
}

// --- CORS + Security Headers Middleware ---
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedOrigins := os.Getenv("CORS_ALLOWED_ORIGINS")
		if allowedOrigins == "" {
			allowedOrigins = "https://dashboard.54bank.ng"
		}
		origin := r.Header.Get("Origin")
		for _, allowed := range strings.Split(allowedOrigins, ",") {
			if strings.TrimSpace(allowed) == origin {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Trace-Id")
		w.Header().Set("Access-Control-Max-Age", "86400")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ── MIDDLEWARE: Outbox Relay (Kafka) ────────────────────────────────────────

func startOutboxRelay(ctx context.Context, brokers string, topic string) {
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				relayOutbox(brokers, topic)
			}
		}
	}()
}

func relayOutbox(brokers string, topic string) {
	if db == nil {
		return
	}

	// Events are marked published ONLY after a confirmed Kafka produce.
	producer, err := getKafkaProducer(brokers)
	if err != nil {
		log.Printf("[outbox-relay] kafka unavailable: %v — events remain unpublished for retry", err)
		return
	}

	rows, err := db.Query(`SELECT id, event_type, aggregate_id, payload FROM outbox WHERE published = FALSE ORDER BY created_at LIMIT 100`)
	if err != nil {
		return
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id, eventType, aggID string
		var payload []byte
		if err := rows.Scan(&id, &eventType, &aggID, &payload); err != nil {
			continue
		}
		_, _, err := producer.SendMessage(&sarama.ProducerMessage{
			Topic: topic,
			Key:   sarama.StringEncoder(aggID),
			Value: sarama.ByteEncoder(payload),
		})
		if err != nil {
			log.Printf("[outbox-relay] publish failed for event %s: %v — leaving unpublished for retry", id, err)
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return
	}
	for _, id := range ids {
		if _, err := db.Exec(`UPDATE outbox SET published = TRUE WHERE id = $1`, id); err != nil {
			log.Printf("[outbox-relay] failed to mark event %s published: %v", id, err)
		}
	}
	if len(ids) > 0 {
		log.Printf("[outbox-relay] published %d events to kafka topic=%s", len(ids), topic)
	}
}

// getKafkaProducer lazily creates a shared sarama SyncProducer.
var kafkaProducer sarama.SyncProducer
var kafkaProducerMu sync.Mutex

func getKafkaProducer(brokers string) (sarama.SyncProducer, error) {
	kafkaProducerMu.Lock()
	defer kafkaProducerMu.Unlock()
	if kafkaProducer != nil {
		return kafkaProducer, nil
	}
	cfg := sarama.NewConfig()
	cfg.Producer.Return.Successes = true
	cfg.Producer.RequiredAcks = sarama.WaitForAll
	cfg.Producer.Retry.Max = 3
	p, err := sarama.NewSyncProducer(strings.Split(brokers, ","), cfg)
	if err != nil {
		return nil, err
	}
	kafkaProducer = p
	return kafkaProducer, nil
}

func initSchema() {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS service_configs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    config_key VARCHAR(128) NOT NULL,
    config_value JSONB NOT NULL,
    environment VARCHAR(20) NOT NULL DEFAULT 'production',
    version INT NOT NULL DEFAULT 1,
    description TEXT,
    is_active BOOLEAN NOT NULL DEFAULT TRUE,
    updated_by UUID,
    tenant_id UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(config_key, environment, tenant_id)
	)`)
	if err != nil {
		log.Fatalf("schema init failed: %v", err)
	}

	// Outbox for event sourcing
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS outbox (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		event_type VARCHAR(64) NOT NULL,
		aggregate_id VARCHAR(128) NOT NULL,
		payload JSONB NOT NULL,
		published BOOLEAN DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	if err != nil {
		log.Printf("outbox table creation (may already exist): %v", err)
	}

	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_service_configs_tenant ON service_configs(tenant_id)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_service_configs_status ON service_configs(status)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_service_configs_created ON service_configs(created_at DESC)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published`)
}

func domainHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		listRecords(w, r)
	case "POST":
		createRecord(w, r)
	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

func domainDetailHandler(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/service_configs/"), "/")
	id := parts[0]
	if id == "" {
		http.Error(w, `{"error":"id required"}`, http.StatusBadRequest)
		return
	}

	switch r.Method {
	case "GET":
		getRecord(w, r, id)
	case "PUT", "PATCH":
		updateRecord(w, r, id)
	case "DELETE":
		deleteRecord(w, r, id)
	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

func listRecords(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit := 50
	offset := 0

	query := `SELECT id, status, created_at FROM service_configs WHERE tenant_id::text = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`
	rows, err := db.QueryContext(r.Context(), query, tenantID, limit, offset)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var records []map[string]interface{}
	for rows.Next() {
		var id, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &status, &createdAt); err != nil {
			continue
		}
		records = append(records, map[string]interface{}{"id": id, "status": status, "created_at": createdAt})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"data": records, "count": len(records)})
}

func createRecord(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	if tenantID == "" {
		http.Error(w, `{"error":"forbidden: tenant required"}`, http.StatusForbidden)
		return
	}
	body["tenant_id"] = tenantID

	payload, _ := json.Marshal(body)

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	var id string
	err = tx.QueryRowContext(r.Context(),
		`INSERT INTO service_configs (tenant_id, status) VALUES ($1, 'active') RETURNING id`,
		tenantID).Scan(&id)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	// Write to outbox in the SAME transaction as the domain write; an
	// outbox error aborts the transaction (fail closed), so the domain
	// row and its event can never diverge.
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"service_configs.created", id, string(payload)); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": "created"})
}

func getRecord(w http.ResponseWriter, r *http.Request, id string) {
	var status string
	var createdAt time.Time
	err := db.QueryRowContext(r.Context(),
		`SELECT status, created_at FROM service_configs WHERE id = $1`, id).Scan(&status, &createdAt)
	if err == sql.ErrNoRows {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": status, "created_at": createdAt})
}

func updateRecord(w http.ResponseWriter, r *http.Request, id string) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	status, _ := body["status"].(string)
	if status == "" {
		status = "updated"
	}

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(r.Context(),
		`UPDATE service_configs SET status = $1, updated_at = NOW() WHERE id = $2`, status, id)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	payload, _ := json.Marshal(body)
	// Write to outbox in the SAME transaction as the domain write; an
	// outbox error aborts the transaction (fail closed), so the domain
	// row and its event can never diverge.
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"service_configs.updated", id, string(payload)); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": status})
}

func deleteRecord(w http.ResponseWriter, r *http.Request, id string) {
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(r.Context(),
		`UPDATE service_configs SET status = 'deleted', updated_at = NOW() WHERE id = $1`, id)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	// Write to outbox in the SAME transaction as the domain write; an
	// outbox error aborts the transaction (fail closed), so the domain
	// row and its event can never diverge.
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"service_configs.deleted", id, `{"id":"`+id+`"}`); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "healthy",
		"service": "developer-portal-go",
		"version": "1.0.0",
	})
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" && r.URL.Path != "/livez" {
			log.Printf("%s %s %v", r.Method, r.URL.Path, time.Since(start))
		}
	})
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// R3-NEW-6: no wildcard origin — echo the request Origin only when it is
		// on the CORS_ALLOWED_ORIGINS allowlist (comma-separated; restrictive default).
		allowedOrigins := os.Getenv("CORS_ALLOWED_ORIGINS")
		if allowedOrigins == "" {
			allowedOrigins = "https://dashboard.54bank.ng"
		}
		origin := r.Header.Get("Origin")
		for _, allowed := range strings.Split(allowedOrigins, ",") {
			if strings.TrimSpace(allowed) == origin && origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-User-ID, X-Request-ID")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

var _rlTokens int64 = 100
var _rlLastRefill int64 = 0

func rlAllow() bool {
	nowr := time.Now().UnixMilli()
	if nowr-atomic.LoadInt64(&_rlLastRefill) >= 1000 {
		atomic.StoreInt64(&_rlTokens, 100)
		atomic.StoreInt64(&_rlLastRefill, nowr)
	}
	if atomic.AddInt64(&_rlTokens, -1) < 0 {
		atomic.AddInt64(&_rlTokens, 1)
		return false
	}
	return true
}

func rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rlAllow() {
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"rate_limit_exceeded"}`, 429)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func validateAPIRegistration(appName, redirectURI string, scopes []string) (bool, string) {
	if appName == "" {
		return false, "Application name required"
	}
	if redirectURI == "" {
		return false, "Redirect URI required"
	}
	if len(scopes) == 0 {
		return false, "At least one scope required"
	}
	return true, "API registration valid"
}
func computeRateLimitTier(plan string) map[string]int {
	tiers := map[string]map[string]int{
		"free":       {"rpm": 60, "rpd": 1000},
		"basic":      {"rpm": 300, "rpd": 10000},
		"pro":        {"rpm": 1000, "rpd": 100000},
		"enterprise": {"rpm": 5000, "rpd": 1000000},
	}
	if t, ok := tiers[plan]; ok {
		return t
	}
	return tiers["free"]
}

// --- Circuit Breaker + Retry (Production) ---
type circuitBreaker struct {
	failures    int
	lastFailure time.Time
	threshold   int
	resetAfter  time.Duration
	mu          sync.Mutex
}

func (cb *circuitBreaker) allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.failures >= cb.threshold {
		if time.Since(cb.lastFailure) > cb.resetAfter {
			cb.failures = cb.threshold / 2
			return true
		}
		return false
	}
	return true
}

func (cb *circuitBreaker) recordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.failures > 0 {
		cb.failures--
	}
}

func (cb *circuitBreaker) recordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures++
	cb.lastFailure = time.Now()
}

var _cb = &circuitBreaker{threshold: 5, resetAfter: 30 * time.Second}

func callServiceWithRetry(method, url string, body interface{}) (map[string]interface{}, error) {
	if !_cb.allow() {
		return nil, fmt.Errorf("circuit breaker open for %s", url)
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(_jitterW11(time.Duration(1<<uint(attempt)) * 200 * time.Millisecond))
		}
		var req *http.Request
		if body != nil {
			jsonData, _ := json.Marshal(body)
			req, _ = http.NewRequest(method, url, bytes.NewBuffer(jsonData))
		} else {
			req, _ = http.NewRequest(method, url, nil)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Source-Service", serviceName)
		resp, err := sharedHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			_cb.recordFailure()
			log.Printf("[%s] %s %s attempt %d failed: %v", serviceName, method, url, attempt+1, err)
			continue
		}
		if resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream %s returned %d", url, resp.StatusCode)
			_cb.recordFailure()
			continue
		}
		var result map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		_cb.recordSuccess()
		return result, nil
	}
	return nil, fmt.Errorf("all retries exhausted for %s: %w", url, lastErr)
}

// --- Alerting ---
type alertManager struct {
	rules []alertRule
	mu    sync.RWMutex
}

type alertRule struct {
	Name      string
	Metric    string
	Threshold float64
	Severity  string
}

var _alertMgr = &alertManager{
	rules: []alertRule{
		{"high_error_rate", "error_rate", 0.05, "critical"},
		{"high_latency", "p99_latency_ms", 5000, "warning"},
		{"db_connection_failures", "db_failures", 3, "critical"},
	},
}

func (am *alertManager) check() []map[string]interface{} {
	var fired []map[string]interface{}
	errRate := float64(atomic.LoadUint64(&_errCount)) / float64(max64(atomic.LoadUint64(&_reqCount), 1))
	if errRate > 0.05 {
		fired = append(fired, map[string]interface{}{"rule": "high_error_rate", "value": errRate, "severity": "critical"})
	}
	return fired
}

func max64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

func alertsHandler(w http.ResponseWriter, r *http.Request) {
	jsonResp(w, 200, map[string]interface{}{"alerts": _alertMgr.check(), "rules": len(_alertMgr.rules)})
}

// --- Graceful Degradation ---
type degradationState struct {
	dbAvailable    bool
	cacheAvailable bool
	upstreamOK     map[string]bool
	mu             sync.RWMutex
}

var _degrade = &degradationState{
	dbAvailable:    true,
	cacheAvailable: true,
	upstreamOK:     make(map[string]bool),
}

func (d *degradationState) setDB(ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dbAvailable = ok
}

func (d *degradationState) isDBAvailable() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.dbAvailable
}

func (d *degradationState) setUpstream(name string, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.upstreamOK[name] = ok
}

func degradationStatusHandler(w http.ResponseWriter, r *http.Request) {
	_degrade.mu.RLock()
	defer _degrade.mu.RUnlock()
	jsonResp(w, 200, map[string]interface{}{
		"service":         serviceName,
		"db_available":    _degrade.dbAvailable,
		"cache_available": _degrade.cacheAvailable,
		"upstreams":       _degrade.upstreamOK,
		"mode": func() string {
			if _degrade.dbAvailable {
				return "normal"
			}
			return "degraded"
		}(),
	})
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "9349"
	}
	initDB()
	ensureRecordsSchemaW12()
	ensureAdminSchemaW12()
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", readyzHandler)

	mux.HandleFunc("/livez", livezHandler)

	mux.HandleFunc("/metrics", metricsHandler)

	mux.Handle("/v1/alerts", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "view", http.HandlerFunc(alertsHandler))))
	mux.Handle("/v1/degradation", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "view", http.HandlerFunc(degradationStatusHandler))))
	mux.HandleFunc("/healthz", handleHealthz)
	mux.Handle("/v1/developer-portal/list", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "view", http.HandlerFunc(handleList))))
	mux.Handle("/v1/developer-portal/create", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "create", http.HandlerFunc(handleCreate))))
	mux.Handle("/v1/developer-portal/update", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "update", http.HandlerFunc(handleUpdate))))
	mux.Handle("/v1/developer-portal/process", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "process", http.HandlerFunc(handleProcess))))
	mux.Handle("/v1/developer-portal/audit", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "view", http.HandlerFunc(handleAudit))))
	mux.Handle("/v1/developer-portal/stats", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "view", http.HandlerFunc(handleStats))))
	mux.Handle("/v1/developer-portal/score", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "score", http.HandlerFunc(developer_portalScoreHandler))))
	mux.Handle("/v1/developer-portal/validate", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "validate", http.HandlerFunc(developer_portalValidateRequestHandler))))
	// Admin API routes (W15-G3: backend-missing remediation)
	mux.Handle("/api/v1/admin/", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "manage", http.HandlerFunc(adminRouterHandler))))
	mux.Handle("/v1/reports/dashboard-summary", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "view", http.HandlerFunc(reportsDashboardHandler))))
	mux.Handle("/v1/alerts/recent", jwtMiddleware(jwtRealmURL(), permifyAuthzGuard("developer_portal", "view", http.HandlerFunc(alertsRecentHandler))))
	log.Printf("Developer Portal v2.0 (Platform) on :%s", port)
	tlsEnabled, tlsCert, tlsKey := getTLSConfig()
	_ = tlsCert
	_ = tlsKey
	_ = tlsEnabled
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           rateLimitMiddleware(securityHeadersMiddleware(jwtAuthMiddleware(traceMiddleware(countingMiddleware(mux))))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()
	<-quit
	log.Println("[developer-portal-go] Shutdown signal received")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	log.Println("[developer-portal-go] Server stopped gracefully")
}

func jsonResp(w http.ResponseWriter, code int, data interface{}) { respondJSON(w, code, data) }

// ─── Admin API Schema ───────────────────────────────────────────────────────

func ensureAdminSchemaW12() {
	if db == nil {
		return
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS admin_entities (
		id TEXT PRIMARY KEY, entity_type TEXT NOT NULL, status TEXT DEFAULT 'active',
		data JSONB DEFAULT '{}', created_at TIMESTAMPTZ DEFAULT NOW(),
		updated_at TIMESTAMPTZ DEFAULT NOW(), tenant_id TEXT DEFAULT ''
	)`); err != nil {
		log.Printf("[%s] admin_entities schema init failed: %v", serviceName, err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS admin_audit_logs (
		id TEXT PRIMARY KEY, action TEXT NOT NULL, entity_type TEXT NOT NULL,
		entity_id TEXT DEFAULT '', actor TEXT DEFAULT '', timestamp TIMESTAMPTZ DEFAULT NOW(),
		details JSONB DEFAULT '{}', tenant_id TEXT DEFAULT ''
	)`); err != nil {
		log.Printf("[%s] admin_audit_logs schema init failed: %v", serviceName, err)
	}
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_admin_entities_type ON admin_entities(entity_type)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_admin_entities_tenant ON admin_entities(tenant_id)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_admin_audit_timestamp ON admin_audit_logs(timestamp DESC)`)
}

func adminEntityInsert(id, entityType, status string, data []byte, tenantID string) error {
	if db == nil {
		return fmt.Errorf("no db")
	}
	_, err := db.Exec("INSERT INTO admin_entities (id, entity_type, status, data, tenant_id) VALUES ($1,$2,$3,$4,$5)", id, entityType, status, string(data), tenantID)
	return err
}

func adminEntityUpdate(id string, data []byte, status string) error {
	if db == nil {
		return fmt.Errorf("no db")
	}
	_, err := db.Exec("UPDATE admin_entities SET data = $1, status = $2, updated_at = NOW() WHERE id = $3", string(data), status, id)
	return err
}

func adminEntityGetByID(id string) (map[string]interface{}, error) {
	if db == nil {
		return nil, fmt.Errorf("no db")
	}
	var entityType, status, dataStr, tenantID string
	var createdAt, updatedAt time.Time
	err := db.QueryRow("SELECT entity_type, status, data, tenant_id, created_at, updated_at FROM admin_entities WHERE id = $1", id).Scan(&entityType, &status, &dataStr, &tenantID, &createdAt, &updatedAt)
	if err != nil {
		return nil, err
	}
	var data map[string]interface{}
	json.Unmarshal([]byte(dataStr), &data)
	return map[string]interface{}{
		"id": id, "entity_type": entityType, "status": status, "data": data,
		"tenant_id": tenantID, "created_at": createdAt, "updated_at": updatedAt,
	}, nil
}

func adminEntityList(entityType string, limit, offset int) ([]map[string]interface{}, int, error) {
	if db == nil {
		return nil, 0, fmt.Errorf("no db")
	}
	rows, err := db.Query("SELECT id, status, data, tenant_id, created_at, updated_at FROM admin_entities WHERE entity_type = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3", entityType, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, status, dataStr, tenantID string
		var createdAt, updatedAt time.Time
		if rows.Scan(&id, &status, &dataStr, &tenantID, &createdAt, &updatedAt) == nil {
			var data map[string]interface{}
			json.Unmarshal([]byte(dataStr), &data)
			items = append(items, map[string]interface{}{
				"id": id, "status": status, "data": data,
				"tenant_id": tenantID, "created_at": createdAt, "updated_at": updatedAt,
			})
		}
	}
	var total int
	db.QueryRow("SELECT COUNT(*) FROM admin_entities WHERE entity_type = $1", entityType).Scan(&total)
	return items, total, nil
}

func adminAuditInsert(id, action, entityType, entityID, actor string, data []byte, tenantID string) error {
	if db == nil {
		return fmt.Errorf("no db")
	}
	_, err := db.Exec("INSERT INTO admin_audit_logs (id, action, entity_type, entity_id, actor, details, tenant_id) VALUES ($1,$2,$3,$4,$5,$6,$7)", id, action, entityType, entityID, actor, string(data), tenantID)
	return err
}

// ─── Admin API Handlers ─────────────────────────────────────────────────────

func adminRouterHandler(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/admin")
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) == 0 || segments[0] == "" {
		respondJSON(w, 404, map[string]string{"error": "not found"})
		return
	}

	switch segments[0] {
	case "developers":
		adminDevelopersHandler(w, r, segments)
	case "organizations":
		adminOrganizationsHandler(w, r, segments)
	case "kyb":
		adminKybHandler(w, r, segments)
	case "apps":
		adminAppsHandler(w, r, segments)
	case "security":
		adminSecurityHandler(w, r, segments)
	case "marketplace":
		adminMarketplaceHandler(w, r, segments)
	case "fees":
		adminFeesHandler(w, r, segments)
	case "analytics":
		adminAnalyticsHandler(w, r, segments)
	case "tenants":
		adminTenantsHandler(w, r, segments)
	case "config":
		adminConfigHandler(w, r, segments)
	case "system":
		adminSystemHandler(w, r, segments)
	case "audit":
		adminAuditHandler(w, r, segments)
	default:
		respondJSON(w, 404, map[string]string{"error": "not found"})
	}
}

func adminDevelopersHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 1 {
		limit, offset := parsePageParams(r, 25, 100)
		if db != nil {
			items, total, err := adminEntityList("developer", limit, offset)
			if err != nil {
				respondJSON(w, 503, map[string]string{"error": "db unavailable"})
				return
			}
			respondJSON(w, 200, map[string]interface{}{"developers": items, "total": total, "page": offset/limit + 1, "limit": limit})
			return
		}
		respondJSON(w, 200, map[string]interface{}{"developers": []interface{}{}, "total": 0, "page": 1, "limit": 25})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminOrganizationsHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 1 {
		limit, offset := parsePageParams(r, 25, 100)
		if db != nil {
			items, total, err := adminEntityList("organization", limit, offset)
			if err != nil {
				respondJSON(w, 503, map[string]string{"error": "db unavailable"})
				return
			}
			respondJSON(w, 200, map[string]interface{}{"organizations": items, "total": total, "page": offset/limit + 1, "limit": limit})
			return
		}
		respondJSON(w, 200, map[string]interface{}{"organizations": []interface{}{}, "total": 0, "page": 1, "limit": 25})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminKybHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 3 && segments[2] == "review" {
		orgID := segments[1]
		if db != nil {
			item, err := adminEntityGetByID(orgID)
			if err != nil {
				respondJSON(w, 404, map[string]string{"error": "KYB application not found"})
				return
			}
			respondJSON(w, 200, item)
			return
		}
		respondJSON(w, 200, map[string]interface{}{
			"organization_id": orgID, "organization_name": "Demo Org", "legal_name": "Demo Legal",
			"registration_number": "REG-001", "country": "NG", "address": "Lagos", "website": "https://demo.ng",
			"contact_email": "demo@demo.ng", "contact_phone": "+234", "submitted_at": time.Now().Format(time.RFC3339),
			"documents": []interface{}{}, "verification_checks": map[string]interface{}{},
			"risk_score": nil,
		})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminAppsHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 3 && segments[2] == "review" {
		appID := segments[1]
		if db != nil {
			item, err := adminEntityGetByID(appID)
			if err != nil {
				respondJSON(w, 404, map[string]string{"error": "App not found"})
				return
			}
			respondJSON(w, 200, item)
			return
		}
		respondJSON(w, 200, map[string]interface{}{
			"app_id": appID, "name": "Demo App", "description": "A demo app", "developer_id": "dev-1",
			"organization_id": "org-1", "version": "1.0.0", "category": "Finance", "submitted_at": time.Now().Format(time.RFC3339),
			"api_scopes": []string{}, "webhook_url": "", "redirect_uris": []string{}, "screenshots": []string{},
			"privacy_policy_url": "", "terms_url": "", "review_checklist": map[string]interface{}{},
			"risk_assessment": map[string]interface{}{"risk_level": "low", "data_sensitivity": "low", "requires_additional_review": false},
		})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminSecurityHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "POST" && len(segments) == 2 && segments[1] == "scans" {
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		scanID := fmt.Sprintf("SCAN-%08X", secureUint32())
		if db != nil {
			dataBytes, _ := json.Marshal(body)
			if err := adminEntityInsert(scanID, "security_scan", "pending", dataBytes, ""); err != nil {
				respondJSON(w, 503, map[string]string{"error": "db unavailable: scan not created"})
				return
			}
		}
		respondJSON(w, 201, map[string]interface{}{"scan_id": scanID, "status": "pending", "message": "Scan initiated"})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminMarketplaceHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 2 && segments[1] == "stats" {
		respondJSON(w, 200, map[string]interface{}{
			"total_apps": 0, "published_apps": 0, "pending_review": 0, "featured_apps": 0,
			"total_installations": 0, "active_installations": 0, "total_developers": 0, "active_developers": 0,
			"categories": []interface{}{}, "top_apps": []interface{}{},
			"revenue": map[string]interface{}{"monthly_gmv": 0, "platform_fees": 0, "growth_percentage": 0},
		})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminFeesHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 3 && segments[1] == "configs" && segments[2] == "active" {
		respondJSON(w, 200, map[string]interface{}{
			"id": "fee-default", "name": "Default Fee Config", "base_platform_fee": 5.0,
			"tier_fees": map[string]interface{}{}, "transaction_fees": map[string]interface{}{"enabled": false, "fee_model": "flat", "tiered_fees": []interface{}{}},
			"volume_discounts": []interface{}{}, "effective_from": time.Now().Format(time.RFC3339), "is_active": true,
		})
		return
	}
	if r.Method == "POST" && len(segments) == 2 && segments[1] == "configs" {
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		configID := fmt.Sprintf("FEE-%08X", secureUint32())
		if db != nil {
			dataBytes, _ := json.Marshal(body)
			if err := adminEntityInsert(configID, "fee_config", "active", dataBytes, ""); err != nil {
				respondJSON(w, 503, map[string]string{"error": "db unavailable: config not created"})
				return
			}
		}
		respondJSON(w, 201, map[string]interface{}{"id": configID, "message": "Fee config created"})
		return
	}
	if r.Method == "GET" && len(segments) == 3 && segments[1] == "reports" && segments[2] == "revenue" {
		respondJSON(w, 200, map[string]interface{}{
			"period": "month", "total_gmv": 0, "total_platform_fees": 0, "total_transaction_fees": 0,
			"total_volume_discounts": 0, "net_revenue": 0, "breakdown_by_tier": []interface{}{}, "top_revenue_apps": []interface{}{},
		})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminAnalyticsHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 2 && segments[1] == "overview" {
		period := r.URL.Query().Get("period")
		if period == "" {
			period = "today"
		}
		respondJSON(w, 200, map[string]interface{}{
			"period": period, "date_range": map[string]string{"start": time.Now().AddDate(0, 0, -7).Format(time.RFC3339), "end": time.Now().Format(time.RFC3339)},
			"metrics": map[string]interface{}{"total_api_calls": 0, "successful_calls": 0, "failed_calls": 0, "average_latency_ms": 0, "uptime_percentage": 100, "active_developers": 0, "new_developers": 0, "active_apps": 0, "new_apps": 0, "total_installations": 0, "new_installations": 0, "gmv": 0, "platform_revenue": 0},
			"growth": map[string]interface{}{"api_calls": 0, "developers": 0, "apps": 0, "revenue": 0},
			"top_performers": map[string]interface{}{"most_popular_apps": []interface{}{}, "highest_revenue_apps": []interface{}{}, "most_active_developers": []interface{}{}},
		})
		return
	}
	if r.Method == "GET" && len(segments) == 2 && segments[1] == "api-usage" {
		respondJSON(w, 200, map[string]interface{}{
			"total_requests": 0, "by_environment": map[string]int{"production": 0, "sandbox": 0},
			"by_status_code": map[string]int{"2xx": 0, "4xx": 0, "5xx": 0},
			"by_endpoint": []interface{}{},
			"peak_usage": map[string]interface{}{"timestamp": time.Now().Format(time.RFC3339), "requests_per_minute": 0},
		})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminTenantsHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 2 && segments[1] == "installations" {
		respondJSON(w, 200, map[string]interface{}{"installations": []interface{}{}, "total": 0})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminConfigHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "PUT" && len(segments) == 2 && segments[1] == "platform" {
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		configID := "platform-config"
		if db != nil {
			dataBytes, _ := json.Marshal(body)
			if err := adminEntityUpdate(configID, dataBytes, "active"); err != nil {
				// Try insert if update fails
				if err := adminEntityInsert(configID, "platform_config", "active", dataBytes, ""); err != nil {
					respondJSON(w, 503, map[string]string{"error": "db unavailable: config not saved"})
					return
				}
			}
		}
		respondJSON(w, 200, map[string]interface{}{"message": "Platform settings updated"})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminSystemHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 2 && segments[1] == "health" {
		respondJSON(w, 200, map[string]interface{}{
			"status": "healthy", "services": map[string]string{"database": "healthy", "redis": "healthy", "apisix": "healthy", "storage": "healthy"},
			"metrics": map[string]interface{}{"uptime_seconds": int(time.Since(startTime).Seconds()), "cpu_usage_percent": 0, "memory_usage_percent": 0, "disk_usage_percent": 0},
			"last_deployment": time.Now().Format(time.RFC3339),
		})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func adminAuditHandler(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method == "GET" && len(segments) == 2 && segments[1] == "logs" {
		limit, offset := parsePageParams(r, 25, 100)
		if db != nil {
			rows, err := db.Query("SELECT id, action, entity_type, entity_id, actor, timestamp, details FROM admin_audit_logs ORDER BY timestamp DESC LIMIT $1 OFFSET $2", limit, offset)
			if err != nil {
				respondJSON(w, 503, map[string]string{"error": "db unavailable"})
				return
			}
			defer rows.Close()
			var logs []map[string]interface{}
			for rows.Next() {
				var id, action, entityType, entityID, actor string
				var ts time.Time
				var details string
				if rows.Scan(&id, &action, &entityType, &entityID, &actor, &ts, &details) == nil {
					var d map[string]interface{}
					json.Unmarshal([]byte(details), &d)
					logs = append(logs, map[string]interface{}{"id": id, "action": action, "entity_type": entityType, "entity_id": entityID, "actor": actor, "timestamp": ts, "details": d})
				}
			}
			var total int
			db.QueryRow("SELECT COUNT(*) FROM admin_audit_logs").Scan(&total)
			respondJSON(w, 200, map[string]interface{}{"logs": logs, "total": total, "page": offset/limit + 1, "limit": limit})
			return
		}
		respondJSON(w, 200, map[string]interface{}{"logs": []interface{}{}, "total": 0, "page": 1, "limit": 25})
		return
	}
	respondJSON(w, 404, map[string]string{"error": "not found"})
}

func reportsDashboardHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{
		"total_developers": 0, "total_apps": 0, "total_revenue": 0, "pending_reviews": 0,
		"active_installations": 0, "api_calls_today": 0, "avg_latency_ms": 0,
		"uptime_percentage": 100, "alerts_count": 0, "period": "today",
	})
}

func alertsRecentHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	limitStr := r.URL.Query().Get("limit")
	limit := 5
	if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
		limit = l
	}
	respondJSON(w, 200, map[string]interface{}{"alerts": _alertMgr.check(), "limit": limit, "total": len(_alertMgr.rules)})
}

// jwtRealmURL resolves the Keycloak realm URL for jwtMiddleware (added by
// scripts/fix-go-wire-jwt.py).
func jwtRealmURL() string {
	if v := os.Getenv("KEYCLOAK_REALM_URL"); v != "" {
		return v
	}
	return "http://keycloak:8080/realms/54bank"
}

func callService(method, url string, body interface{}) (map[string]interface{}, error) {
	if _cbOpen.Load() && time.Since(time.Unix(0, _cbLastFailUnix.Load())) < 30*time.Second {
		return nil, fmt.Errorf("circuit breaker open for %s", url)
	}
	if _cbOpen.Load() {
		_cbOpen.Store(false)
		_cbFailures.Store(0)
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(_jitterW11(time.Duration(1<<uint(attempt)) * 100 * time.Millisecond))
		}
		var req *http.Request
		if body != nil {
			j, _ := json.Marshal(body)
			j = []byte(sanitizeInput(string(j)))
			req, _ = http.NewRequest(method, url, bytes.NewBuffer(j))
		} else {
			req, _ = http.NewRequest(method, url, nil)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := sharedHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			_cbFailures.Add(1)
			_cbLastFailUnix.Store(time.Now().UnixNano())
			if _cbFailures.Load() >= 5 {
				_cbOpen.Store(true)
			}
			continue
		}
		if resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = fmt.Errorf("%s returned %d", url, resp.StatusCode)
			_cbFailures.Add(1)
			_cbLastFailUnix.Store(time.Now().UnixNano())
			if _cbFailures.Load() >= 5 {
				_cbOpen.Store(true)
			}
			continue
		}
		var result map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		_cbFailures.Store(0)
		_cbOpen.Store(false)
		return result, nil
	}
	return nil, fmt.Errorf("retries exhausted for %s: %w", url, lastErr)
}

// dbAuditInsert persists one audit entry to the shared audit_log table
// (W12-C3P2B1).
func dbAuditInsert(e AuditEntry) error {
	if db == nil {
		return fmt.Errorf("no db")
	}
	_, err := db.Exec("INSERT INTO audit_log (id, service, action, record_id, actor, timestamp, details) VALUES ($1,$2,$3,$4,$5,$6,$7)",
		e.ID, serviceName, e.Action, e.RecordID, e.Actor, e.Timestamp, e.Details)
	return err
}

func dbInsert(id, service, typ, status string, data []byte) error {
	if db == nil {
		return fmt.Errorf("no db")
	}
	_, err := db.Exec("INSERT INTO service_records (id, service, type, status, data) VALUES ($1,$2,$3,$4,$5)", id, service, typ, status, string(data))
	return err
}

var _cbOpen atomic.Bool

var _cbLastFailUnix atomic.Int64

var _cbFailures atomic.Int64

func sanitizeInput(s string) string {
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "'", "&#39;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	s = strings.ReplaceAll(s, "\\", "")
	if len(s) > 10000 {
		s = s[:10000]
	}
	return s
}
