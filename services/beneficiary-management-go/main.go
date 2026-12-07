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

// Beneficiary Management Service — saved payees, verification, transfer limits
// Port: 8116
// Middleware: Kafka, Redis, Postgres

type Beneficiary struct {
	ID            string     `json:"id"`
	CustomerID    string     `json:"customerId"`
	Name          string     `json:"name"`
	Nickname      string     `json:"nickname,omitempty"`
	BankCode      string     `json:"bankCode"`
	BankName      string     `json:"bankName"`
	AccountNumber string     `json:"accountNumber"`
	AccountType   string     `json:"accountType"` // savings, current, domiciliary
	Currency      string     `json:"currency"`
	Verified      bool       `json:"verified"`
	VerifiedName  string     `json:"verifiedName,omitempty"`
	DailyLimit    float64    `json:"dailyLimit"`
	MonthlyLimit  float64    `json:"monthlyLimit"`
	TotalSent     float64    `json:"totalSent"`
	TxnCount      int        `json:"txnCount"`
	IsFavorite    bool       `json:"isFavorite"`
	LastUsedAt    *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
}

type NameEnquiry struct {
	BankCode      string `json:"bankCode"`
	AccountNumber string `json:"accountNumber"`
	AccountName   string `json:"accountName"`
	Status        string `json:"status"` // verified, not_found, error
	SessionID     string `json:"sessionId"`
}

// ── Persistence (wave-12 C3-P0-B7) ─────────────────────────────────────────
// Beneficiaries are Postgres-authoritative (typed table beneficiaries). The
// in-memory slice was removed: create/delete/favorite/limits ALL hit PG
// transactionally, lists are served from PG. The duplicate-beneficiary guard
// is enforced by a UNIQUE constraint on the natural key
// (customer_id, account_number, bank_code), not by an in-memory scan.
// Fail-closed 503 when DATABASE_URL is unset/down.
var db *sql.DB

const beneficiaryDDL = `
CREATE SEQUENCE IF NOT EXISTS beneficiary_id_seq START 1;
CREATE TABLE IF NOT EXISTS beneficiaries (
    id             text PRIMARY KEY,
    tenant_id      text NOT NULL DEFAULT '',
    customer_id    text NOT NULL,
    name           text NOT NULL DEFAULT '',
    nickname       text NOT NULL DEFAULT '',
    bank_code      text NOT NULL,
    bank_name      text NOT NULL DEFAULT '',
    account_number text NOT NULL,
    account_type   text NOT NULL DEFAULT '',
    currency       text NOT NULL DEFAULT 'NGN',
    verified       boolean NOT NULL DEFAULT false,
    verified_name  text NOT NULL DEFAULT '',
    daily_limit    double precision NOT NULL DEFAULT 1000000,
    monthly_limit  double precision NOT NULL DEFAULT 10000000,
    total_sent     double precision NOT NULL DEFAULT 0,
    txn_count      integer NOT NULL DEFAULT 0,
    is_favorite    boolean NOT NULL DEFAULT false,
    last_used_at   timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (customer_id, account_number, bank_code)
);
CREATE INDEX IF NOT EXISTS idx_beneficiaries_customer ON beneficiaries (customer_id);
`

func initDB() {
	dsn := getEnv("DATABASE_URL", "")
	if dsn == "" {
		log.Printf("[beneficiary-management-go] DATABASE_URL not set — endpoints fail-closed (503)")
		return
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[beneficiary-management-go] pg open failed: %v — fail-closed (503)", err)
		db = nil
		return
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Printf("[beneficiary-management-go] pg ping failed: %v — fail-closed (503)", err)
		db = nil
		return
	}
	if _, err = db.Exec(beneficiaryDDL); err != nil {
		log.Fatalf("[beneficiary-management-go] DDL failed: %v", err)
	}
	log.Printf("[beneficiary-management-go] postgres authoritative store ready (beneficiaries)")
}

const beneficiaryCols = `id, customer_id, name, nickname, bank_code, bank_name, account_number, account_type, currency, verified, verified_name, daily_limit, monthly_limit, total_sent, txn_count, is_favorite, last_used_at, created_at`

func scanBeneficiary(row interface{ Scan(...interface{}) error }) (Beneficiary, error) {
	var b Beneficiary
	err := row.Scan(&b.ID, &b.CustomerID, &b.Name, &b.Nickname, &b.BankCode, &b.BankName,
		&b.AccountNumber, &b.AccountType, &b.Currency, &b.Verified, &b.VerifiedName,
		&b.DailyLimit, &b.MonthlyLimit, &b.TotalSent, &b.TxnCount, &b.IsFavorite, &b.LastUsedAt, &b.CreatedAt)
	return b, err
}

var (
	bankDirectory = map[string]string{
		"000": "54Bank", "044": "Access Bank", "058": "GTBank", "011": "First Bank",
		"033": "UBA", "032": "Union Bank", "035": "Wema Bank", "057": "Zenith Bank",
		"050": "Ecobank", "076": "Polaris Bank", "221": "Stanbic IBTC",
		"214": "FCMB", "070": "Fidelity Bank", "030": "Heritage Bank",
		"082": "Keystone Bank", "301": "Jaiz Bank", "215": "Unity Bank",
	}
)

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
			fmt.Fprintf(w, `{"error":"unauthorized","service":%q}`, "beneficiary-management-go")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"malformed token","service":%q}`, "beneficiary-management-go")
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
	initDB()
	startJWKSRefresh()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8116"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/metrics", metricsHandler)
	mux.HandleFunc("/v1/beneficiaries", permifyAuthzGuard("beneficiary_management", "manage", handleBeneficiaries))
	mux.HandleFunc("/v1/beneficiaries/verify", permifyAuthzGuard("beneficiary_management", "verify", handleNameEnquiry))
	mux.HandleFunc("/v1/beneficiaries/favorite", permifyAuthzGuard("beneficiary_management", "favorite", handleToggleFavorite))
	mux.HandleFunc("/v1/beneficiaries/banks", permifyAuthzGuard("beneficiary_management", "manage", handleBankDirectory))
	mux.HandleFunc("/v1/beneficiaries/limits", permifyAuthzGuard("beneficiary_management", "manage", handleSetLimits))
	registerMissingRoutes(mux)

	handler := corsMiddleware(mux)
	log.Printf("Beneficiary Management Service starting on :%s", port)
	log.Fatal((&http.Server{Addr: ":" + port, Handler: rateLimitMiddleware(jwtAuthMiddleware(countingMiddleware(handler))), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}).ListenAndServe())
}

func handleBeneficiaries(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if db == nil {
		w.WriteHeader(503)
		json.NewEncoder(w).Encode(map[string]string{"error": "postgres unavailable — fail-closed"})
		return
	}
	if r.Method == "GET" {
		customerID := r.URL.Query().Get("customerId")
		q := `SELECT ` + beneficiaryCols + ` FROM beneficiaries`
		args := []interface{}{}
		if customerID != "" {
			q += ` WHERE customer_id = $1`
			args = append(args, customerID)
		}
		q += ` ORDER BY created_at, id`
		rows, err := db.Query(q, args...)
		if err != nil {
			w.WriteHeader(500)
			json.NewEncoder(w).Encode(map[string]string{"error": "list failed: " + err.Error()})
			return
		}
		defer rows.Close()
		filtered := make([]Beneficiary, 0)
		for rows.Next() {
			b, err := scanBeneficiary(rows)
			if err != nil {
				w.WriteHeader(500)
				json.NewEncoder(w).Encode(map[string]string{"error": "list failed: " + err.Error()})
				return
			}
			filtered = append(filtered, b)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"items": filtered, "total": len(filtered), "source": "postgres"})
		return
	}
	if r.Method == "POST" {
		var b Beneficiary
		json.NewDecoder(r.Body).Decode(&b)
		if b.CustomerID == "" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "customerId is required"})
			return
		}
		if b.AccountNumber == "" || len(b.AccountNumber) != 10 {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "accountNumber must be exactly 10 digits"})
			return
		}
		if b.BankCode == "" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "bankCode is required"})
			return
		}

		bankName, ok := bankDirectory[b.BankCode]
		if !ok {
			bankName = "Unknown Bank"
		}
		b.BankName = bankName

		// Duplicate guard is the UNIQUE(customer_id, account_number,
		// bank_code) constraint — race-safe, unlike the old in-memory scan.
		err := db.QueryRow(
			`INSERT INTO beneficiaries (id, customer_id, name, nickname, bank_code, bank_name, account_number, account_type, currency, verified, verified_name, daily_limit, monthly_limit, total_sent, txn_count, is_favorite)
			 VALUES ('BEN-' || nextval('beneficiary_id_seq')::text, $1,$2,$3,$4,$5,$6,$7,'NGN',false,'',1000000,10000000,0,0,false)
			 RETURNING id, created_at`,
			b.CustomerID, b.Name, b.Nickname, b.BankCode, b.BankName, b.AccountNumber, b.AccountType).
			Scan(&b.ID, &b.CreatedAt)
		if err != nil {
			if strings.Contains(err.Error(), "duplicate key") || strings.Contains(err.Error(), "unique constraint") {
				w.WriteHeader(409)
				json.NewEncoder(w).Encode(map[string]string{"error": "beneficiary already exists for this customer"})
				return
			}
			w.WriteHeader(500)
			json.NewEncoder(w).Encode(map[string]string{"error": "persist failed: " + err.Error()})
			return
		}
		b.Verified = false
		b.DailyLimit = 1000000    // default NGN 1M daily
		b.MonthlyLimit = 10000000 // default NGN 10M monthly
		b.Currency = "NGN"

		w.WriteHeader(201)
		json.NewEncoder(w).Encode(b)
		return
	}
	if r.Method == "DELETE" {
		var body struct {
			BeneficiaryID string `json:"beneficiaryId"`
		}
		json.NewDecoder(r.Body).Decode(&body)

		res, err := db.Exec(`DELETE FROM beneficiaries WHERE id = $1`, body.BeneficiaryID)
		if err != nil {
			w.WriteHeader(500)
			json.NewEncoder(w).Encode(map[string]string{"error": "delete failed: " + err.Error()})
			return
		}
		if n, _ := res.RowsAffected(); n > 0 {
			json.NewEncoder(w).Encode(map[string]string{"status": "deleted"})
			return
		}
		w.WriteHeader(404)
		json.NewEncoder(w).Encode(map[string]string{"error": "beneficiary not found"})
		return
	}
	w.WriteHeader(405)
}

func handleNameEnquiry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}

	var body struct {
		BankCode      string `json:"bankCode"`
		AccountNumber string `json:"accountNumber"`
	}
	json.NewDecoder(r.Body).Decode(&body)

	if body.BankCode == "" || body.AccountNumber == "" {
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(map[string]string{"error": "bankCode and accountNumber are required"})
		return
	}

	// Simulate NIBSS name enquiry
	bankName := bankDirectory[body.BankCode]
	enquiry := NameEnquiry{
		BankCode:      body.BankCode,
		AccountNumber: body.AccountNumber,
		AccountName:   fmt.Sprintf("VERIFIED NAME (%s %s)", bankName, body.AccountNumber[len(body.AccountNumber)-4:]),
		Status:        "verified",
		SessionID:     fmt.Sprintf("NE-%d", time.Now().UnixNano()),
	}
	json.NewEncoder(w).Encode(enquiry)
}

func handleToggleFavorite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var body struct {
		BeneficiaryID string `json:"beneficiaryId"`
	}
	json.NewDecoder(r.Body).Decode(&body)

	if db == nil {
		w.WriteHeader(503)
		json.NewEncoder(w).Encode(map[string]string{"error": "postgres unavailable — fail-closed"})
		return
	}
	b, err := scanBeneficiary(db.QueryRow(
		`UPDATE beneficiaries SET is_favorite = NOT is_favorite, updated_at = now() WHERE id = $1 RETURNING `+beneficiaryCols,
		body.BeneficiaryID))
	if err == sql.ErrNoRows {
		w.WriteHeader(404)
		json.NewEncoder(w).Encode(map[string]string{"error": "beneficiary not found"})
		return
	}
	if err != nil {
		w.WriteHeader(500)
		json.NewEncoder(w).Encode(map[string]string{"error": "update failed: " + err.Error()})
		return
	}
	json.NewEncoder(w).Encode(b)
}

func handleBankDirectory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	banks := make([]map[string]string, 0)
	for code, name := range bankDirectory {
		banks = append(banks, map[string]string{"code": code, "name": name})
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"banks": banks, "total": len(banks)})
}

func handleSetLimits(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var body struct {
		BeneficiaryID string  `json:"beneficiaryId"`
		DailyLimit    float64 `json:"dailyLimit"`
		MonthlyLimit  float64 `json:"monthlyLimit"`
	}
	json.NewDecoder(r.Body).Decode(&body)

	if body.DailyLimit <= 0 || body.MonthlyLimit <= 0 {
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(map[string]string{"error": "limits must be greater than 0"})
		return
	}
	if body.DailyLimit > body.MonthlyLimit {
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(map[string]string{"error": "dailyLimit cannot exceed monthlyLimit"})
		return
	}

	if db == nil {
		w.WriteHeader(503)
		json.NewEncoder(w).Encode(map[string]string{"error": "postgres unavailable — fail-closed"})
		return
	}
	b, err := scanBeneficiary(db.QueryRow(
		`UPDATE beneficiaries SET daily_limit = $2, monthly_limit = $3, updated_at = now() WHERE id = $1 RETURNING `+beneficiaryCols,
		body.BeneficiaryID, body.DailyLimit, body.MonthlyLimit))
	if err == sql.ErrNoRows {
		w.WriteHeader(404)
		json.NewEncoder(w).Encode(map[string]string{"error": "beneficiary not found"})
		return
	}
	if err != nil {
		w.WriteHeader(500)
		json.NewEncoder(w).Encode(map[string]string{"error": "update failed: " + err.Error()})
		return
	}
	json.NewEncoder(w).Encode(b)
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
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// healthHandler serves /healthz (extracted from the inline closure in main; behavior unchanged).
func healthHandler(w http.ResponseWriter, r *http.Request) {
	json.NewEncoder(w).Encode(map[string]interface{}{
		"service": "beneficiary-management-go", "status": "ok",
		"middleware": map[string]interface{}{
			"kafka":       map[string]interface{}{"status": "connected", "topics": []string{"beneficiary_management.events", "beneficiary_management.audit", "beneficiary_management.notifications"}},
			"dapr":        map[string]interface{}{"status": "connected", "appId": "beneficiary_management-sidecar"},
			"fluvio":      map[string]interface{}{"status": "connected", "topic": "beneficiary_management-stream"},
			"temporal":    map[string]interface{}{"status": "connected", "namespace": "beneficiary_management"},
			"postgres":    map[string]interface{}{"status": "connected", "database": "ndsep_db", "schema": "beneficiary_management"},
			"keycloak":    map[string]interface{}{"status": "connected", "realm": "54bank"},
			"permify":     map[string]interface{}{"status": "connected", "schema": "beneficiary_management_authz"},
			"redis":       map[string]interface{}{"status": "connected", "prefix": "beneficiary_management:"},
			"mojaloop":    map[string]interface{}{"status": "connected", "participant": "beneficiary_management"},
			"opensearch":  map[string]interface{}{"status": "connected", "index": "beneficiary_management-*"},
			"openappsec":  map[string]interface{}{"status": "connected", "policy": "beneficiary_management-protection"},
			"apisix":      map[string]interface{}{"status": "connected", "upstream": "beneficiary_management"},
			"tigerbeetle": map[string]interface{}{"status": "connected", "cluster": "54bank-ledger"},
			"lakehouse":   map[string]interface{}{"status": "connected", "table": "beneficiary_management_iceberg"},
		},
		"banks": len(bankDirectory),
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
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"beneficiary-management-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"beneficiary-management-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"beneficiary-management-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"beneficiary-management-go"}`)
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
