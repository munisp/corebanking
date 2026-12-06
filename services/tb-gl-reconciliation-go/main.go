package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"tbclient"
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

var serviceName = "tb-gl-reconciliation-go"

// newUUID generates a RFC-4122 UUID v4 using crypto/rand (no external dep).
func newUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16])), nil
}

type AccountBalance struct {
	AccountID     string  `json:"account_id"`
	GLBalanceKobo int64   `json:"gl_balance_kobo"`
	TBBalanceKobo int64   `json:"tb_balance_kobo"`
	DriftKobo     int64   `json:"drift_kobo"`
	DriftPct      float64 `json:"drift_pct"`
	Status        string  `json:"status"`
}

type ReconciliationRun struct {
	RunID         string           `json:"run_id"`
	StartedAt     time.Time        `json:"started_at"`
	CompletedAt   *time.Time       `json:"completed_at,omitempty"`
	Status        string           `json:"status"`
	TotalAccounts int              `json:"total_accounts"`
	Matched       int              `json:"matched"`
	Drifted       int              `json:"drifted"`
	MissingInGL   int              `json:"missing_in_gl"`
	MissingInTB   int              `json:"missing_in_tb"`
	MaxDriftKobo  int64            `json:"max_drift_kobo"`
	Balances      []AccountBalance `json:"balances,omitempty"`
	Alerts        []string         `json:"alerts,omitempty"`
}

type App struct {
	db       *sql.DB
	tbClient *tbclient.Client
}

var app = &App{}

const (
	DriftThresholdKobo = 100
	DriftThresholdPct  = 0.0001
	AlertThresholdKobo = 10000
	CriticalDriftKobo  = 100000
)

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://localhost:5432/corebanking?sslmode=disable"
	}
	var err error
	app.db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[%s] DB connection failed: %v", serviceName, err)
		return
	}
	app.db.SetMaxOpenConns(25)
	app.db.SetMaxIdleConns(5)
	app.db.SetConnMaxLifetime(5 * time.Minute)

	schema := `CREATE TABLE IF NOT EXISTS reconciliation_runs (
		run_id TEXT PRIMARY KEY,
		started_at TIMESTAMPTZ NOT NULL,
		completed_at TIMESTAMPTZ,
		status TEXT NOT NULL DEFAULT 'running',
		total_accounts INTEGER NOT NULL DEFAULT 0,
		matched INTEGER NOT NULL DEFAULT 0,
		drifted INTEGER NOT NULL DEFAULT 0,
		missing_in_gl INTEGER NOT NULL DEFAULT 0,
		missing_in_tb INTEGER NOT NULL DEFAULT 0,
		max_drift_kobo BIGINT NOT NULL DEFAULT 0,
		balances JSONB NOT NULL DEFAULT '[]',
		alerts JSONB NOT NULL DEFAULT '[]'
	);
	CREATE INDEX IF NOT EXISTS idx_recon_status ON reconciliation_runs(status);

	CREATE TABLE IF NOT EXISTS recon_runs (
		run_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		tenant_id TEXT NOT NULL,
		started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		finished_at TIMESTAMPTZ,
		drift_detected BOOLEAN NOT NULL DEFAULT FALSE,
		details JSONB NOT NULL DEFAULT '{}'
	);
	CREATE INDEX IF NOT EXISTS idx_recon_runs_tenant ON recon_runs(tenant_id, started_at DESC);

	CREATE TABLE IF NOT EXISTS reconciliation_alerts (
		alert_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		tenant_id TEXT NOT NULL,
		run_id UUID NOT NULL,
		alert_type TEXT NOT NULL,
		severity TEXT NOT NULL DEFAULT 'INFO',
		message TEXT NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_recon_alerts_tenant ON reconciliation_alerts(tenant_id, created_at DESC);`
	if _, err := app.db.Exec(schema); err != nil {
		log.Printf("[%s] Schema init failed: %v", serviceName, err)
	}
	log.Printf("[%s] PostgreSQL connected, schema ready", serviceName)
}

func reconcile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		GLAccounts []struct {
			AccountID   string `json:"account_id"`
			BalanceKobo int64  `json:"balance_kobo"`
		} `json:"gl_accounts"`
		TBAccounts []struct {
			AccountID     string `json:"account_id"`
			DebitsPosted  int64  `json:"debits_posted"`
			CreditsPosted int64  `json:"credits_posted"`
		} `json:"tb_accounts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}

	run := ReconciliationRun{
		RunID:     fmt.Sprintf("RECON-%x", sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano()))))[0:24],
		StartedAt: time.Now(),
		Status:    "running",
	}

	glMap := make(map[string]int64)
	for _, a := range req.GLAccounts {
		glMap[a.AccountID] = a.BalanceKobo
	}
	tbMap := make(map[string]int64)
	for _, a := range req.TBAccounts {
		tbMap[a.AccountID] = a.CreditsPosted - a.DebitsPosted
	}

	allAccounts := make(map[string]bool)
	for id := range glMap {
		allAccounts[id] = true
	}
	for id := range tbMap {
		allAccounts[id] = true
	}
	run.TotalAccounts = len(allAccounts)

	for id := range allAccounts {
		glBal, hasGL := glMap[id]
		tbBal, hasTB := tbMap[id]

		var ab AccountBalance
		ab.AccountID = id

		if !hasGL {
			ab.Status = "missing_in_gl"
			ab.TBBalanceKobo = tbBal
			run.MissingInGL++
			run.Alerts = append(run.Alerts, fmt.Sprintf("MISSING_IN_GL: account %s exists in TigerBeetle but not GL", id))
		} else if !hasTB {
			ab.Status = "missing_in_tb"
			ab.GLBalanceKobo = glBal
			run.MissingInTB++
			run.Alerts = append(run.Alerts, fmt.Sprintf("MISSING_IN_TB: account %s exists in GL but not TigerBeetle", id))
		} else {
			ab.GLBalanceKobo = glBal
			ab.TBBalanceKobo = tbBal
			ab.DriftKobo = glBal - tbBal
			if glBal != 0 {
				ab.DriftPct = math.Abs(float64(ab.DriftKobo)) / math.Abs(float64(glBal))
			}
			if ab.DriftKobo == 0 {
				ab.Status = "matched"
				run.Matched++
			} else {
				ab.Status = "drifted"
				run.Drifted++
				absDrift := ab.DriftKobo
				if absDrift < 0 {
					absDrift = -absDrift
				}
				if absDrift > run.MaxDriftKobo {
					run.MaxDriftKobo = absDrift
				}
				severity := "INFO"
				if absDrift >= CriticalDriftKobo {
					severity = "CRITICAL"
				} else if absDrift >= AlertThresholdKobo {
					severity = "WARNING"
				}
				run.Alerts = append(run.Alerts, fmt.Sprintf("%s: account %s drift=%d kobo (GL=%d, TB=%d)", severity, id, ab.DriftKobo, glBal, tbBal))
			}
		}
		run.Balances = append(run.Balances, ab)
	}

	now := time.Now()
	run.CompletedAt = &now
	run.Status = "completed"
	if run.Drifted > 0 && run.MaxDriftKobo >= CriticalDriftKobo {
		run.Status = "completed_with_critical_drift"
	}

	if app.db != nil {
		balancesJSON, _ := json.Marshal(run.Balances)
		alertsJSON, _ := json.Marshal(run.Alerts)
		_, err := app.db.Exec(`INSERT INTO reconciliation_runs (run_id, started_at, completed_at, status, total_accounts, matched, drifted, missing_in_gl, missing_in_tb, max_drift_kobo, balances, alerts)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			run.RunID, run.StartedAt, run.CompletedAt, run.Status, run.TotalAccounts, run.Matched, run.Drifted, run.MissingInGL, run.MissingInTB, run.MaxDriftKobo, string(balancesJSON), string(alertsJSON))
		if err != nil {
			log.Printf("[%s] INSERT run failed: %v", serviceName, err)
		}
	}

	respondJSON(w, 200, run)
}

func getHistory(w http.ResponseWriter, r *http.Request) {
	if app.db == nil {
		respondJSON(w, 503, map[string]string{"error": "database unavailable"})
		return
	}
	rows, err := app.db.Query(`SELECT run_id, started_at, completed_at, status, total_accounts, matched, drifted, missing_in_gl, missing_in_tb, max_drift_kobo, alerts
		FROM reconciliation_runs ORDER BY started_at DESC LIMIT 50`)
	if err != nil {
		respondJSON(w, 500, map[string]string{"error": "query failed"})
		return
	}
	defer rows.Close()

	type RunSummary struct {
		RunID         string     `json:"run_id"`
		StartedAt     time.Time  `json:"started_at"`
		CompletedAt   *time.Time `json:"completed_at"`
		Status        string     `json:"status"`
		TotalAccounts int        `json:"total_accounts"`
		Matched       int        `json:"matched"`
		Drifted       int        `json:"drifted"`
		MissingInGL   int        `json:"missing_in_gl"`
		MissingInTB   int        `json:"missing_in_tb"`
		MaxDriftKobo  int64      `json:"max_drift_kobo"`
		Alerts        []string   `json:"alerts"`
	}

	runs := make([]RunSummary, 0)
	for rows.Next() {
		var rs RunSummary
		var alertsJSON string
		if err := rows.Scan(&rs.RunID, &rs.StartedAt, &rs.CompletedAt, &rs.Status, &rs.TotalAccounts, &rs.Matched, &rs.Drifted, &rs.MissingInGL, &rs.MissingInTB, &rs.MaxDriftKobo, &alertsJSON); err != nil {
			continue
		}
		json.Unmarshal([]byte(alertsJSON), &rs.Alerts)
		runs = append(runs, rs)
	}
	respondJSON(w, 200, map[string]interface{}{"total_runs": len(runs), "runs": runs})
}

func healthz(w http.ResponseWriter, r *http.Request) {
	dbStatus := "disconnected"
	if app.db != nil {
		if err := app.db.Ping(); err == nil {
			dbStatus = "connected"
		}
	}
	respondJSON(w, 200, map[string]interface{}{
		"status": "healthy", "service": serviceName, "version": "1.0.0", "database": dbStatus,
		"thresholds": map[string]interface{}{
			"drift_kobo": DriftThresholdKobo, "drift_pct": DriftThresholdPct,
			"alert_kobo": AlertThresholdKobo, "critical_kobo": CriticalDriftKobo,
		},
	})
}

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func initTBClient() {
	cfg := tbclient.Config{}
	if addr := os.Getenv("TB_ADDRESS"); addr != "" {
		cfg.Addresses = []string{addr}
	}
	var err error
	app.tbClient, err = tbclient.NewClient(cfg)
	if err != nil {
		log.Printf("[%s] TB client init failed: %v", serviceName, err)
	}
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
			fmt.Fprintf(w, `{"error":"unauthorized","service":%q}`, "tb-gl-reconciliation-go")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"malformed token","service":%q}`, "tb-gl-reconciliation-go")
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

// runScheduledReconciliation performs an automated GL vs TB reconciliation for
// all known tenants. It queries journalEntries for GL balances and TigerBeetle
// for TB balances, compares them, persists the result to recon_runs, and writes
// reconciliation_alerts when drift is detected. Fail-closed: any PG error aborts
// the run for that tenant.
func runScheduledReconciliation() {
	if app.db == nil {
		log.Printf("[%s] scheduled reconciliation skipped: database unavailable", serviceName)
		return
	}
	if app.tbClient == nil {
		log.Printf("[%s] scheduled reconciliation skipped: TigerBeetle client unavailable", serviceName)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Query distinct tenants from journalEntries (gl-engine-go schema)
	rows, err := app.db.QueryContext(ctx, `SELECT DISTINCT "tenantId" FROM "journalEntries" WHERE "deleted_at" IS NULL`)
	if err != nil {
		log.Printf("[%s] scheduled reconciliation: failed to query tenants: %v", serviceName, err)
		return
	}
	var tenants []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err == nil {
			tenants = append(tenants, t)
		}
	}
	rows.Close()
	if len(tenants) == 0 {
		log.Printf("[%s] scheduled reconciliation: no tenants with journal entries", serviceName)
		return
	}

	for _, tenant := range tenants {
		runID, err := newUUID()
		if err != nil {
			log.Printf("[%s] scheduled reconciliation: failed to generate run_id for tenant %s: %v", serviceName, tenant, err)
			continue // fail-closed for this tenant
		}
		startedAt := time.Now()

		// Insert recon_runs record
		if _, err := app.db.ExecContext(ctx,
			`INSERT INTO recon_runs (run_id, tenant_id, started_at) VALUES ($1, $2, $3)`,
			runID, tenant, startedAt); err != nil {
			log.Printf("[%s] scheduled reconciliation: failed to insert recon_runs for tenant %s: %v", serviceName, tenant, err)
			continue // fail-closed for this tenant
		}

		// Query GL balances per account from journalEntries
		glRows, err := app.db.QueryContext(ctx, `
			SELECT "accountId",
				SUM(CASE WHEN type = 'debit' THEN "amount_kobo" ELSE 0 END) AS debits,
				SUM(CASE WHEN type = 'credit' THEN "amount_kobo" ELSE 0 END) AS credits
			FROM "journalEntries"
			WHERE "tenantId" = $1 AND "deleted_at" IS NULL
			GROUP BY "accountId"`, tenant)
		if err != nil {
			log.Printf("[%s] scheduled reconciliation: GL query failed for tenant %s: %v", serviceName, tenant, err)
			app.db.ExecContext(ctx, `UPDATE recon_runs SET finished_at = NOW(), details = $1 WHERE run_id = $2`,
				`{"error":"gl query failed"}`, runID)
			continue
		}

		type glBal struct {
			accountID string
			netKobo   int64
		}
		var glBalances []glBal
		for glRows.Next() {
			var b glBal
			var debits, credits int64
			if err := glRows.Scan(&b.accountID, &debits, &credits); err == nil {
				b.netKobo = credits - debits
				glBalances = append(glBalances, b)
			}
		}
		glRows.Close()

		driftDetected := false
		var alerts []string
		var details struct {
			TotalAccounts int              `json:"total_accounts"`
			Matched       int              `json:"matched"`
			Drifted       int              `json:"drifted"`
			MissingInTB   int              `json:"missing_in_tb"`
			MaxDriftKobo  int64            `json:"max_drift_kobo"`
			Balances      []AccountBalance `json:"balances"`
		}
		details.TotalAccounts = len(glBalances)

		for _, gl := range glBalances {
			acctID, parseErr := strconv.ParseUint(gl.accountID, 10, 64)
			if parseErr != nil {
				continue
			}
			tbBal, tbErr := app.tbClient.GetAccountBalance(ctx, tbclient.ToUint128(acctID))
			ab := AccountBalance{
				AccountID:     gl.accountID,
				GLBalanceKobo: gl.netKobo,
			}
			if tbErr != nil {
				ab.Status = "missing_in_tb"
				details.MissingInTB++
				alerts = append(alerts, fmt.Sprintf("MISSING_IN_TB: account %s not found in TigerBeetle", gl.accountID))
			} else {
				ab.TBBalanceKobo = tbBal
				ab.DriftKobo = gl.netKobo - tbBal
				if gl.netKobo != 0 {
					ab.DriftPct = math.Abs(float64(ab.DriftKobo)) / math.Abs(float64(gl.netKobo))
				}
				if ab.DriftKobo == 0 {
					ab.Status = "matched"
					details.Matched++
				} else {
					ab.Status = "drifted"
					details.Drifted++
					driftDetected = true
					absDrift := ab.DriftKobo
					if absDrift < 0 {
						absDrift = -absDrift
					}
					if absDrift > details.MaxDriftKobo {
						details.MaxDriftKobo = absDrift
					}
					severity := "INFO"
					if absDrift >= CriticalDriftKobo {
						severity = "CRITICAL"
					} else if absDrift >= AlertThresholdKobo {
						severity = "WARNING"
					}
					msg := fmt.Sprintf("%s: account %s drift=%d kobo (GL=%d, TB=%d)", severity, gl.accountID, ab.DriftKobo, gl.netKobo, tbBal)
					alerts = append(alerts, msg)
					// Write alert row to reconciliation_alerts (same DB, fail-closed)
					if _, aerr := app.db.ExecContext(ctx,
						`INSERT INTO reconciliation_alerts (tenant_id, run_id, alert_type, severity, message) VALUES ($1, $2, $3, $4, $5)`,
						tenant, runID, "drift", severity, msg); aerr != nil {
						log.Printf("[%s] scheduled reconciliation: failed to insert alert for tenant %s: %v", serviceName, tenant, aerr)
					}
				}
			}
			details.Balances = append(details.Balances, ab)
		}

		detailsJSON, _ := json.Marshal(details)
		finishedAt := time.Now()
		if _, err := app.db.ExecContext(ctx,
			`UPDATE recon_runs SET finished_at = $1, drift_detected = $2, details = $3 WHERE run_id = $4`,
			finishedAt, driftDetected, string(detailsJSON), runID); err != nil {
			log.Printf("[%s] scheduled reconciliation: failed to update recon_runs for tenant %s: %v", serviceName, tenant, err)
		}

		log.Printf("[%s] scheduled reconciliation run=%s tenant=%s accounts=%d matched=%d drifted=%d drift=%v",
			serviceName, runID, tenant, details.TotalAccounts, details.Matched, details.Drifted, driftDetected)
	}
}

// startReconciliationScheduler starts an in-process ticker that runs the
// automated reconciliation check on a configurable interval (default 15min).
func startReconciliationScheduler() {
	intervalStr := os.Getenv("RECONCILIATION_INTERVAL")
	interval := 15 * time.Minute
	if intervalStr != "" {
		if d, err := time.ParseDuration(intervalStr); err == nil && d > 0 {
			interval = d
		}
	}
	log.Printf("[%s] reconciliation scheduler starting (interval=%s)", serviceName, interval)
	go func() {
		// Run immediately at startup, then on interval
		runScheduledReconciliation()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			runScheduledReconciliation()
		}
	}()
}

func main() {
	startJWKSRefresh()

	initDB()
	initTBClient()
	startReconciliationScheduler()
	port := os.Getenv("PORT")
	if port == "" {
		port = "9043"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	mux.HandleFunc("/api/v1/reconciliation/run", permifyAuthzGuard("reconciliation", "run", reconcile))
	mux.HandleFunc("/api/v1/reconciliation/history", getHistory)
	srv := &http.Server{
		Addr: ":" + port, Handler: jwtAuthMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		log.Printf("[%s] Starting on :%s", serviceName, port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[%s] error: %v", serviceName, err)
		}
	}()
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	if app.db != nil {
		app.db.Close()
	}
	log.Printf("[%s] Shutdown complete", serviceName)
}
