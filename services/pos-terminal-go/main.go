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
	"shared/otel/go/otelkit"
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

type POSTerminal struct {
	ID              string  `json:"id"`
	TerminalID      string  `json:"terminalId"`
	MerchantName    string  `json:"merchantName"`
	MerchantID      string  `json:"merchantId"`
	Location        string  `json:"location"`
	State           string  `json:"state"`
	Category        string  `json:"category"`
	Model           string  `json:"model"`
	Status          string  `json:"status"`
	DailyTxnCount   int     `json:"dailyTransactionCount"`
	DailyVolume     float64 `json:"dailyVolume"`
	MonthlyVolume   float64 `json:"monthlyVolume"`
	LastTransaction string  `json:"lastTransaction"`
	CommissionRate  float64 `json:"commissionRate"`
	DeployedDate    string  `json:"deployedDate"`
}

type POSTransaction struct {
	ID           string  `json:"id"`
	TerminalID   string  `json:"terminalId"`
	MerchantName string  `json:"merchantName"`
	Type         string  `json:"type"`
	Amount       float64 `json:"amount"`
	Currency     string  `json:"currency"`
	CardScheme   string  `json:"cardScheme"`
	ResponseCode string  `json:"responseCode"`
	RRN          string  `json:"rrn"`
	Timestamp    string  `json:"timestamp"`
	Status       string  `json:"status"`
}

var (
	mu        sync.Mutex
	terminals []POSTerminal
)

func init() {
	terminals = []POSTerminal{}
}

// ── Persistence (wave-12 C3-P0-B7) ─────────────────────────────────────────
// POS transactions are Postgres-authoritative (typed table pos_transactions).
// The in-memory transactions slice was removed (NOTE: the terminals slice is
// a different register item owned by another batch and is intentionally
// untouched here). Creates are idempotent on the natural key rrn (partial
// UNIQUE index where rrn is present): a replayed POST returns the stored row
// with X-Idempotent-Replayed. Fail-closed 503 when DATABASE_URL is unset/down.
var db *sql.DB

const posDDL = `
CREATE SEQUENCE IF NOT EXISTS pos_txn_id_seq START 1;
CREATE TABLE IF NOT EXISTS pos_transactions (
    id            text PRIMARY KEY,
    tenant_id     text NOT NULL DEFAULT '',
    terminal_id   text NOT NULL,
    merchant_name text NOT NULL DEFAULT '',
    type          text NOT NULL,
    amount        double precision NOT NULL CHECK (amount > 0),
    currency      text NOT NULL DEFAULT 'NGN',
    card_scheme   text NOT NULL DEFAULT '',
    response_code text NOT NULL DEFAULT '',
    rrn           text NOT NULL DEFAULT '',
    txn_timestamp text NOT NULL DEFAULT '',
    status        text NOT NULL DEFAULT 'pending',
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_pos_txn_rrn ON pos_transactions (rrn) WHERE rrn <> '';
CREATE INDEX IF NOT EXISTS idx_pos_txn_terminal ON pos_transactions (terminal_id);
`

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Printf("[pos-terminal-go] DATABASE_URL not set — transaction endpoints fail-closed (503)")
		return
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[pos-terminal-go] pg open failed: %v — fail-closed (503)", err)
		db = nil
		return
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Printf("[pos-terminal-go] pg ping failed: %v — fail-closed (503)", err)
		db = nil
		return
	}
	if _, err = db.Exec(posDDL); err != nil {
		log.Fatalf("[pos-terminal-go] DDL failed: %v", err)
	}
	log.Printf("[pos-terminal-go] postgres authoritative store ready (pos_transactions)")
}

const posTxnCols = `id, terminal_id, merchant_name, type, amount, currency, card_scheme, response_code, rrn, txn_timestamp, status`

func scanPOSTxn(row interface{ Scan(...interface{}) error }) (POSTransaction, error) {
	var t POSTransaction
	err := row.Scan(&t.ID, &t.TerminalID, &t.MerchantName, &t.Type, &t.Amount, &t.Currency, &t.CardScheme, &t.ResponseCode, &t.RRN, &t.Timestamp, &t.Status)
	return t, err
}

func respondJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// CORS middleware
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

		// Allow frontend origins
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

		// Allowed methods
		w.Header().Set(
			"Access-Control-Allow-Methods",
			"GET, POST, PUT, PATCH, DELETE, OPTIONS",
		)

		// Allowed headers
		w.Header().Set(
			"Access-Control-Allow-Headers",
			"Content-Type, Authorization",
		)

		// Handle preflight request
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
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
			fmt.Fprintf(w, `{"error":"unauthorized","service":%q}`, "pos-terminal-go")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"malformed token","service":%q}`, "pos-terminal-go")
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
	shutdown, oerr := otelkit.Init(context.Background(), "pos-terminal-go")
	if oerr != nil {
		log.Fatalf("otelkit init: %v", oerr)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := shutdown(sctx); serr != nil {
			log.Printf("otelkit shutdown: %v", serr)
		}
	}()
	initDB()
	startJWKSRefresh()

	mux := http.NewServeMux()

	// Health endpoint
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/metrics", metricsHandler)

	// Terminals — GET list / POST create
	mux.HandleFunc("/v1/pos/terminals", permifyAuthzGuard("terminal", "manage", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			mu.Lock()
			defer mu.Unlock()
			respondJSON(w, http.StatusOK, map[string]interface{}{
				"items": terminals,
				"total": len(terminals),
			})

		case http.MethodPost:
			var t POSTerminal
			if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
				http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
				return
			}
			if t.TerminalID == "" || t.MerchantName == "" || t.MerchantID == "" {
				http.Error(w, `{"error":"terminalId, merchantName and merchantId are required"}`, http.StatusBadRequest)
				return
			}
			if t.Status == "" {
				t.Status = "active"
			}
			t.ID = fmt.Sprintf("POS-%04d", len(terminals)+1)
			mu.Lock()
			terminals = append(terminals, t)
			mu.Unlock()
			respondJSON(w, http.StatusCreated, t)

		default:
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		}
	}))

	// Transactions — GET list / POST create (Postgres-authoritative)
	mux.HandleFunc("/v1/pos/transactions", permifyAuthzGuard("payment_order", "create", func(w http.ResponseWriter, r *http.Request) {
		if db == nil {
			respondJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "postgres unavailable — fail-closed"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			rows, err := db.Query(`SELECT ` + posTxnCols + ` FROM pos_transactions ORDER BY created_at, id`)
			if err != nil {
				respondJSON(w, http.StatusInternalServerError, map[string]string{"error": "list failed: " + err.Error()})
				return
			}
			defer rows.Close()
			items := []POSTransaction{}
			for rows.Next() {
				t, err := scanPOSTxn(rows)
				if err != nil {
					respondJSON(w, http.StatusInternalServerError, map[string]string{"error": "list failed: " + err.Error()})
					return
				}
				items = append(items, t)
			}
			respondJSON(w, http.StatusOK, map[string]interface{}{
				"items":  items,
				"total":  len(items),
				"source": "postgres",
			})

		case http.MethodPost:
			var tx POSTransaction
			if err := json.NewDecoder(r.Body).Decode(&tx); err != nil {
				http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
				return
			}
			if tx.TerminalID == "" || tx.Amount <= 0 || tx.Type == "" {
				http.Error(w, `{"error":"terminalId, type and amount are required"}`, http.StatusBadRequest)
				return
			}
			if tx.Currency == "" {
				tx.Currency = "NGN"
			}
			if tx.Status == "" {
				tx.Status = "pending"
			}
			// Idempotent create on the natural key rrn (when provided): a
			// replayed POST returns the stored row instead of double-recording
			// a card transaction.
			err := db.QueryRow(
				`INSERT INTO pos_transactions (id, terminal_id, merchant_name, type, amount, currency, card_scheme, response_code, rrn, txn_timestamp, status)
				 VALUES ('PTX-' || lpad(nextval('pos_txn_id_seq')::text, 4, '0'), $1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
				 ON CONFLICT (rrn) WHERE rrn <> '' DO NOTHING
				 RETURNING id`,
				tx.TerminalID, tx.MerchantName, tx.Type, tx.Amount, tx.Currency, tx.CardScheme, tx.ResponseCode, tx.RRN, tx.Timestamp, tx.Status).
				Scan(&tx.ID)
			if err == sql.ErrNoRows {
				stored, serr := scanPOSTxn(db.QueryRow(`SELECT `+posTxnCols+` FROM pos_transactions WHERE rrn = $1`, tx.RRN))
				if serr != nil {
					respondJSON(w, http.StatusInternalServerError, map[string]string{"error": "replay fetch failed: " + serr.Error()})
					return
				}
				w.Header().Set("X-Idempotent-Replayed", "true")
				respondJSON(w, http.StatusOK, stored)
				return
			}
			if err != nil {
				respondJSON(w, http.StatusInternalServerError, map[string]string{"error": "persist failed: " + err.Error()})
				return
			}
			respondJSON(w, http.StatusCreated, tx)

		default:
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		}
	}))

	// Stats endpoint
	mux.HandleFunc("/v1/pos/stats", func(w http.ResponseWriter, _ *http.Request) {
	registerMissingRoutes(mux)
		mu.Lock()

		byCategory := map[string]int{}
		byStatus := map[string]int{}
		totalVolume := 0.0
		totalTxns := 0

		for _, t := range terminals {
			byCategory[t.Category]++
			byStatus[t.Status]++
			totalVolume += t.DailyVolume
			totalTxns += t.DailyTxnCount
		}

		approvedTxns := 0
		declinedTxns := 0

		if db != nil {
			_ = db.QueryRow(`SELECT count(*) FILTER (WHERE status = 'approved'),
			        count(*) FILTER (WHERE status <> 'approved') FROM pos_transactions`).
				Scan(&approvedTxns, &declinedTxns)
		}

		mu.Unlock()

		respondJSON(w, http.StatusOK, map[string]interface{}{
			"totalTerminals":    len(terminals),
			"dailyTransactions": totalTxns,
			"dailyVolume":       totalVolume,
			"approvedTxns":      approvedTxns,
			"declinedTxns":      declinedTxns,
			"byCategory":        byCategory,
			"byStatus":          byStatus,
		})
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "9297"
	}
	addr := ":" + port

	fmt.Printf("pos-terminal-management listening on %s\n", addr)

	// Wrap mux with CORS middleware
	handler := corsMiddleware(mux)

	if err := (&http.Server{Addr: addr, Handler: otelkit.HTTPMiddleware(rateLimitMiddleware(jwtAuthMiddleware(countingMiddleware(handler)))), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}).ListenAndServe(); err != nil {
		fmt.Fprintf(os.Stderr, "server error: %v\n", err)
		os.Exit(1)
	}
}

// healthHandler serves /healthz (extracted from the inline closure in main; behavior unchanged).
func healthHandler(w http.ResponseWriter, _ *http.Request) {
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "ok",
		"service": "pos-terminal-management",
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
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"pos-terminal-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"pos-terminal-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"pos-terminal-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"pos-terminal-go"}`)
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
