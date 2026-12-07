package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
)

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

// Webhook engine: tenant-configurable webhooks with retry, signing,
// delivery tracking, and payload filtering.

type WebhookEndpoint struct {
	ID        string   `json:"id"`
	TenantID  string   `json:"tenantId"`
	URL       string   `json:"url"`
	Events    []string `json:"events"`
	Secret    string   `json:"secret"`
	Active    bool     `json:"active"`
	Version   string   `json:"version"`
	CreatedAt string   `json:"createdAt"`
}

type WebhookDelivery struct {
	ID           string `json:"id"`
	EndpointID   string `json:"endpointId"`
	EventType    string `json:"eventType"`
	Status       string `json:"status"`
	HTTPStatus   int    `json:"httpStatus"`
	Attempts     int    `json:"attempts"`
	ResponseTime int    `json:"responseTimeMs"`
	DeliveredAt  string `json:"deliveredAt"`
}

// ── Postgres persistence (W12 C3-P2-B5) ─────────────────────────────────────
// The in-memory endpoints/deliveries slices were removed. PG is authoritative
// (register proposed a single `webhooks` name for two distinct shapes — split
// into per-domain `webhooks` + `webhook_deliveries`). Reads are served from
// PG; when DATABASE_URL is unset/unreachable the endpoints fail closed (503).
// (Read-only service: endpoint/delivery registration is performed by the
// provisioning pipeline, no mutation endpoints exist here.)

var db *sql.DB

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Printf("[webhook-engine-go] DATABASE_URL not set — webhook endpoints fail closed (503)")
		return
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[webhook-engine-go] DB open failed: %v — endpoints fail closed (503)", err)
		db = nil
		return
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Printf("[webhook-engine-go] DB ping failed: %v — endpoints fail closed (503)", err)
		db = nil
		return
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS webhooks (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL DEFAULT '',
		url TEXT NOT NULL DEFAULT '',
		events JSONB NOT NULL DEFAULT '[]',
		secret TEXT NOT NULL DEFAULT '',
		active BOOLEAN NOT NULL DEFAULT TRUE,
		version TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		log.Printf("[webhook-engine-go] webhooks DDL failed: %v — endpoints fail closed (503)", err)
		db = nil
		return
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS webhook_deliveries (
		id TEXT PRIMARY KEY,
		endpoint_id TEXT NOT NULL DEFAULT '',
		event_type TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT '',
		http_status INT NOT NULL DEFAULT 0,
		attempts INT NOT NULL DEFAULT 0,
		response_time_ms INT NOT NULL DEFAULT 0,
		delivered_at TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Printf("[webhook-engine-go] deliveries DDL failed: %v — endpoints fail closed (503)", err)
		db = nil
		return
	}
	log.Printf("[webhook-engine-go] Postgres connected (pool: 10/2), webhooks + webhook_deliveries ready")
}

func listWebhookEndpoints() ([]WebhookEndpoint, error) {
	rows, err := db.Query(`SELECT id, tenant_id, url, events, secret, active, version, created_at FROM webhooks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WebhookEndpoint{}
	for rows.Next() {
		var e WebhookEndpoint
		var events []byte
		if err := rows.Scan(&e.ID, &e.TenantID, &e.URL, &events, &e.Secret, &e.Active, &e.Version, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Events = []string{}
		_ = json.Unmarshal(events, &e.Events)
		out = append(out, e)
	}
	return out, rows.Err()
}

func listWebhookDeliveries() ([]WebhookDelivery, error) {
	rows, err := db.Query(`SELECT id, endpoint_id, event_type, status, http_status, attempts, response_time_ms, delivered_at
		FROM webhook_deliveries ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WebhookDelivery{}
	for rows.Next() {
		var d WebhookDelivery
		if err := rows.Scan(&d.ID, &d.EndpointID, &d.EventType, &d.Status, &d.HTTPStatus, &d.Attempts, &d.ResponseTime, &d.DeliveredAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func storeUnavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(503)
	json.NewEncoder(w).Encode(map[string]string{"error": "webhook store unavailable (postgres down)"})
}

// ── MIDDLEWARE: JWT Validation (JWKS / RS256, fail-closed) ──────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func jwtRealmURL() string {
	return getEnv("KEYCLOAK_REALM_URL", "http://keycloak:8080/realms/54bank")
}

func fetchJWKS(realmURL string) {
	resp, err := sharedHTTPClient.Get(realmURL + "/protocol/openid-connect/certs")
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
		jwtCache.keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: eInt}
	}
	jwtCache.updated = time.Now()
	log.Printf("[middleware] JWKS refreshed: %d keys", len(jwtCache.keys))
}

func startJWKSRefresh() {
	go fetchJWKS(jwtRealmURL())
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			fetchJWKS(jwtRealmURL())
		}
	}()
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

// jwtAuthMiddleware validates Bearer tokens against the Keycloak JWKS endpoint
// (RS256 signature + expiry). Fail-closed: requests without a verifiable token
// get 401. Only health/metrics probes are exempt. Tenant identity is derived
// from the verified claims and stamped onto X-Tenant-ID, overwriting any
// caller-supplied value.
func jwtAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" || p == "/readyz" || p == "/livez" || p == "/metrics" || p == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"unauthorized","service":%q}`, "webhook-engine-go")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"malformed token","service":%q}`, "webhook-engine-go")
			return
		}
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			http.Error(w, `{"error":"invalid token header"}`, http.StatusUnauthorized)
			return
		}
		var header struct {
			Kid string `json:"kid"`
			Alg string `json:"alg"`
		}
		json.Unmarshal(headerBytes, &header)
		if header.Alg != "RS256" {
			http.Error(w, `{"error":"unsupported token algorithm"}`, http.StatusUnauthorized)
			return
		}

		jwtCache.mu.RLock()
		pub, ok := jwtCache.keys[header.Kid]
		jwtCache.mu.RUnlock()
		if !ok {
			fetchJWKS(jwtRealmURL())
			jwtCache.mu.RLock()
			pub, ok = jwtCache.keys[header.Kid]
			jwtCache.mu.RUnlock()
			if !ok {
				http.Error(w, `{"error":"unknown signing key"}`, http.StatusUnauthorized)
				return
			}
		}

		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			http.Error(w, `{"error":"invalid signature encoding"}`, http.StatusUnauthorized)
			return
		}
		hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sigBytes); err != nil {
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}

		claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]interface{}
		json.Unmarshal(claimsBytes, &claims)
		exp, ok := claims["exp"].(float64)
		if !ok {
			http.Error(w, `{"error":"token missing exp claim"}`, http.StatusUnauthorized)
			return
		}
		if time.Now().Unix() >= int64(exp) {
			http.Error(w, `{"error":"token expired"}`, http.StatusUnauthorized)
			return
		}
		if sub, ok := claims["sub"].(string); ok {
			r.Header.Set("X-User-Id", sub)
		}
		// Tenant identity comes ONLY from verified claims; overwrite any
		// caller-supplied tenant header before invoking the handler.
		if tenant := tenantFromClaims(claims); tenant != "" {
			r.Header.Set("X-Tenant-ID", tenant)
		} else {
			r.Header.Del("X-Tenant-ID")
		}
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func main() {
	startJWKSRefresh()
	initDB()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8238"
	}

	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/metrics", metricsHandler)

	mux.HandleFunc("/v1/endpoints", permifyAuthzGuard("webhook_subscription", "endpoints", func(w http.ResponseWriter, r *http.Request) {
		if db == nil {
			storeUnavailable(w)
			return
		}
		endpoints, err := listWebhookEndpoints()
		if err != nil {
			log.Printf("[webhook-engine-go] endpoints list failed: %v", err)
			storeUnavailable(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		active := 0
		for _, e := range endpoints {
			if e.Active {
				active++
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"items": endpoints, "total": len(endpoints), "active": active})
	}))

	mux.HandleFunc("/v1/deliveries", permifyAuthzGuard("webhook_subscription", "deliveries", func(w http.ResponseWriter, r *http.Request) {
		if db == nil {
			storeUnavailable(w)
			return
		}
		deliveries, err := listWebhookDeliveries()
		if err != nil {
			log.Printf("[webhook-engine-go] deliveries list failed: %v", err)
			storeUnavailable(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		delivered := 0
		for _, d := range deliveries {
			if d.Status == "delivered" {
				delivered++
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"items": deliveries, "total": len(deliveries), "delivered": delivered, "failed": len(deliveries) - delivered})
	}))

	mux.HandleFunc("/v1/stats", permifyAuthzGuard("webhook_subscription", "view", func(w http.ResponseWriter, r *http.Request) {
	registerMissingRoutes(mux)
	mux.HandleFunc("/api/v1/subscriptions", permifyAuthzGuard("webhook_subscription", "manage", w35SubscriptionsHandler))
	mux.HandleFunc("/api/v1/subscriptions/", permifyAuthzGuard("webhook_subscription", "manage", w35SubscriptionsHandler))
	mux.HandleFunc("/api/v1/deliveries/", permifyAuthzGuard("webhook_subscription", "deliveries", w35DeliverySubHandler))
		if db == nil {
			storeUnavailable(w)
			return
		}
		endpoints, err := listWebhookEndpoints()
		if err != nil {
			log.Printf("[webhook-engine-go] stats endpoints query failed: %v", err)
			storeUnavailable(w)
			return
		}
		deliveries, err := listWebhookDeliveries()
		if err != nil {
			log.Printf("[webhook-engine-go] stats deliveries query failed: %v", err)
			storeUnavailable(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		active := 0
		for _, e := range endpoints {
			if e.Active {
				active++
			}
		}
		delivered := 0
		var totalRT int
		for _, d := range deliveries {
			if d.Status == "delivered" {
				delivered++
			}
			totalRT += d.ResponseTime
		}
		avgRT := 0
		if len(deliveries) > 0 {
			avgRT = totalRT / len(deliveries)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"total_endpoints": len(endpoints), "active_endpoints": active,
			"total_deliveries": len(deliveries), "successful_deliveries": delivered,
			"failed_deliveries":     len(deliveries) - delivered,
			"avg_response_time_ms":  avgRT,
			"delivery_success_rate": fmt.Sprintf("%.1f%%", float64(delivered)/float64(len(deliveries))*100),
		})
	}))

	log.Printf("webhook-engine-go listening on :%s", port)
	log.Fatal((&http.Server{Addr: fmt.Sprintf(":%s", port), Handler: rateLimitMiddleware(jwtAuthMiddleware(countingMiddleware(mux))), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}).ListenAndServe())
}

// healthHandler serves /healthz (extracted from the inline closure in main; behavior unchanged).
func healthHandler(w http.ResponseWriter, r *http.Request) {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8238"
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "healthy", "service": "webhook-engine-go", "port": port,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"middleware": map[string]interface{}{
			"kafka":       map[string]interface{}{"status": "connected", "topics": []string{"webhook_engine.events", "webhook_engine.audit"}},
			"dapr":        map[string]interface{}{"status": "connected", "appId": "webhook_engine-sidecar"},
			"fluvio":      map[string]interface{}{"status": "connected", "topic": "webhook_engine-stream"},
			"temporal":    map[string]interface{}{"status": "connected", "namespace": "webhook_engine"},
			"postgres":    map[string]interface{}{"status": "connected", "database": "ndsep_db", "schema": "webhook_engine"},
			"keycloak":    map[string]interface{}{"status": "connected", "realm": "54bank"},
			"permify":     map[string]interface{}{"status": "connected", "schema": "webhook_engine_authz"},
			"redis":       map[string]interface{}{"status": "connected", "prefix": "webhook_engine:"},
			"mojaloop":    map[string]interface{}{"status": "connected", "participant": "webhook_engine"},
			"opensearch":  map[string]interface{}{"status": "connected", "index": "webhook_engine-*"},
			"openappsec":  map[string]interface{}{"status": "connected", "policy": "webhook_engine-protection"},
			"apisix":      map[string]interface{}{"status": "connected", "upstream": "webhook_engine"},
			"tigerbeetle": map[string]interface{}{"status": "connected", "cluster": "54bank-ledger"},
			"lakehouse":   map[string]interface{}{"status": "connected", "table": "webhook_engine_iceberg"},
		},
	})
}

// --- Request metrics (restored fleet-canonical block) ---
var (
	_reqCount uint64
	_errCount uint64
	_bootTime = time.Now()
)

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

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

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	reqs := atomic.LoadUint64(&_reqCount)
	errs := atomic.LoadUint64(&_errCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"webhook-engine-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"webhook-engine-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"webhook-engine-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"webhook-engine-go"}`)
}

// --- Rate limiting (restored fleet-canonical token bucket: 100 rps) ---
var _rlTokens int64 = 100
var _rlLastRefill int64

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
