// escrow-service — Escrow accounts, holds, and releases with PostgreSQL persistence.
//
// Port: 8080
//
// Required environment variables:
//   DATABASE_URL — PostgreSQL DSN

package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
)

var serviceName = "escrow-service"

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ── Database ──────────────────────────────────────────────────────────────────

var db *sql.DB

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatalf("[%s] DATABASE_URL is required", serviceName)
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("[%s] DB open: %v", serviceName, err)
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Fatalf("[%s] DB ping: %v", serviceName, err)
	}
	if err = ensureSchema(); err != nil {
		log.Fatalf("[%s] Schema: %v", serviceName, err)
	}
	log.Printf("[%s] PostgreSQL connected and schema ready", serviceName)
}

func ensureSchema() error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS escrow_accounts (
			id          SERIAL PRIMARY KEY,
			tenant_id   TEXT NOT NULL,
			account_ref TEXT NOT NULL,
			party_a_id  TEXT NOT NULL,
			party_b_id  TEXT NOT NULL,
			balance_kobo BIGINT NOT NULL DEFAULT 0,
			currency    TEXT NOT NULL DEFAULT 'NGN',
			status      TEXT NOT NULL DEFAULT 'active'
			            CHECK (status IN ('active','closed','frozen')),
			created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE (tenant_id, account_ref)
		);

		CREATE TABLE IF NOT EXISTS holds (
			id            SERIAL PRIMARY KEY,
			tenant_id     TEXT NOT NULL,
			account_id    INT NOT NULL REFERENCES escrow_accounts(id),
			hold_ref      TEXT NOT NULL,
			amount_kobo   BIGINT NOT NULL CHECK (amount_kobo > 0),
			description   TEXT,
			status        TEXT NOT NULL DEFAULT 'active'
			              CHECK (status IN ('active','released','expired')),
			idempotency_key TEXT,
			created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE (tenant_id, idempotency_key)
		);

		CREATE TABLE IF NOT EXISTS releases (
			id            SERIAL PRIMARY KEY,
			tenant_id     TEXT NOT NULL,
			hold_id       INT NOT NULL REFERENCES holds(id),
			amount_kobo   BIGINT NOT NULL CHECK (amount_kobo > 0),
			released_to   TEXT NOT NULL,
			release_ref   TEXT NOT NULL,
			idempotency_key TEXT,
			created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE (tenant_id, idempotency_key)
		);

		CREATE INDEX IF NOT EXISTS idx_accounts_tenant ON escrow_accounts(tenant_id, status);
		CREATE INDEX IF NOT EXISTS idx_accounts_ref ON escrow_accounts(tenant_id, account_ref);
		CREATE INDEX IF NOT EXISTS idx_holds_account ON holds(account_id, status);
		CREATE INDEX IF NOT EXISTS idx_holds_tenant ON holds(tenant_id, status);
		CREATE INDEX IF NOT EXISTS idx_releases_hold ON releases(hold_id);
	`)
	return err
}

// ── JSON helpers ──────────────────────────────────────────────────────────────

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func failClosed(w http.ResponseWriter, err error) {
	log.Printf("[%s] DB error (fail-closed): %v", serviceName, err)
	respondJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "service_unavailable",
		"detail": err.Error(),
	})
}

func tenantID(r *http.Request) string {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		return "default"
	}
	return t
}

// ── Middleware ────────────────────────────────────────────────────────────────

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
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-User-ID, X-Request-ID, X-Idempotency-Key")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ── Health / Metrics ──────────────────────────────────────────────────────────

func healthHandler(w http.ResponseWriter, r *http.Request) {
	pg := "connected"
	if err := db.Ping(); err != nil {
		pg = "unavailable"
	}
	respondJSON(w, 200, map[string]interface{}{
		"status":  "healthy",
		"service": serviceName,
		"version": "1.0.0",
		"postgres": pg,
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if err := db.Ping(); err != nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "error": err.Error()})
		return
	}
	respondJSON(w, 200, map[string]string{"status": "ready"})
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]string{"status": "alive"})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	reqs := atomic.LoadUint64(&_reqCount)
	errs := atomic.LoadUint64(&_errCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=%q} %d\n", serviceName, reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=%q} %d\n", serviceName, errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=%q} %.0f\n", serviceName, time.Since(_bootTime).Seconds())
}

// ── Escrow Accounts ───────────────────────────────────────────────────────────

type CreateAccountRequest struct {
	AccountRef string `json:"accountRef"`
	PartyAID   string `json:"partyAId"`
	PartyBID   string `json:"partyBId"`
	Currency   string `json:"currency,omitempty"`
}

func handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var req CreateAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.AccountRef == "" || req.PartyAID == "" || req.PartyBID == "" {
		respondJSON(w, 400, map[string]string{"error": "accountRef, partyAId, partyBId required"})
		return
	}
	tid := tenantID(r)
	currency := req.Currency
	if currency == "" {
		currency = "NGN"
	}

	var id int
	err := db.QueryRow(`
		INSERT INTO escrow_accounts (tenant_id, account_ref, party_a_id, party_b_id, currency)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id`, tid, req.AccountRef, req.PartyAID, req.PartyBID, currency).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "unique") {
			respondJSON(w, 409, map[string]string{"error": "accountRef already exists for tenant"})
			return
		}
		failClosed(w, err)
		return
	}
	respondJSON(w, 201, map[string]interface{}{
		"id": id, "accountRef": req.AccountRef, "partyAId": req.PartyAID,
		"partyBId": req.PartyBID, "currency": currency, "balanceKobo": 0,
	})
}

func handleGetAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/accounts/"), "/")
	accountID, err := strconv.Atoi(parts[0])
	if err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid account id"})
		return
	}
	tid := tenantID(r)

	var ref, partyA, partyB, currency, status string
	var balanceKobo int64
	var createdAt time.Time
	err = db.QueryRow(`
		SELECT account_ref, party_a_id, party_b_id, balance_kobo, currency, status, created_at
		FROM escrow_accounts
		WHERE id = $1 AND tenant_id = $2`, accountID, tid).Scan(
		&ref, &partyA, &partyB, &balanceKobo, &currency, &status, &createdAt)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "account not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}

	// Sum active holds
	var heldKobo sql.NullInt64
	_ = db.QueryRow(`
		SELECT COALESCE(SUM(amount_kobo),0)
		FROM holds
		WHERE account_id = $1 AND status = 'active'`, accountID).Scan(&heldKobo)

	respondJSON(w, 200, map[string]interface{}{
		"id": accountID, "accountRef": ref, "partyAId": partyA, "partyBId": partyB,
		"balanceKobo": balanceKobo, "heldKobo": heldKobo.Int64,
		"availableKobo": balanceKobo - heldKobo.Int64,
		"currency": currency, "status": status, "createdAt": createdAt,
	})
}

func handleListAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	tid := tenantID(r)
	rows, err := db.Query(`
		SELECT id, account_ref, party_a_id, party_b_id, balance_kobo, currency, status, created_at
		FROM escrow_accounts
		WHERE tenant_id = $1
		ORDER BY created_at DESC`, tid)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()

	var accounts []map[string]interface{}
	for rows.Next() {
		var id int
		var ref, partyA, partyB, currency, status string
		var balanceKobo int64
		var createdAt time.Time
		if err := rows.Scan(&id, &ref, &partyA, &partyB, &balanceKobo, &currency, &status, &createdAt); err == nil {
			accounts = append(accounts, map[string]interface{}{
				"id": id, "accountRef": ref, "partyAId": partyA, "partyBId": partyB,
				"balanceKobo": balanceKobo, "currency": currency, "status": status, "createdAt": createdAt,
			})
		}
	}
	respondJSON(w, 200, map[string]interface{}{"accounts": accounts, "total": len(accounts)})
}

// ── Holds ─────────────────────────────────────────────────────────────────────

type HoldRequest struct {
	AccountID      int64  `json:"accountId"`
	AmountKobo     int64  `json:"amountKobo"`
	Description    string `json:"description,omitempty"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
}

func handleCreateHold(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var req HoldRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.AccountID <= 0 || req.AmountKobo <= 0 {
		respondJSON(w, 400, map[string]string{"error": "accountId and amountKobo > 0 required"})
		return
	}
	tid := tenantID(r)
	idempKey := req.IdempotencyKey
	if idempKey == "" {
		idempKey = fmt.Sprintf("hold-%d-%d-%s", req.AccountID, req.AmountKobo, time.Now().Format(time.RFC3339Nano))
	}

	tx, err := db.Begin()
	if err != nil {
		failClosed(w, err)
		return
	}
	defer tx.Rollback()

	// Check idempotency
	var existingID int
	err = tx.QueryRow(`
		SELECT id FROM holds
		WHERE tenant_id = $1 AND idempotency_key = $2`, tid, idempKey).Scan(&existingID)
	if err == nil {
		respondJSON(w, 200, map[string]interface{}{
			"id": existingID, "status": "active", "idempotencyKey": idempKey,
			"note": "idempotent replay",
		})
		return
	}

	// Lock account and check balance
	var balanceKobo int64
	err = tx.QueryRow(`
		SELECT balance_kobo FROM escrow_accounts
		WHERE id = $1 AND tenant_id = $2 AND status = 'active'
		FOR UPDATE`, req.AccountID, tid).Scan(&balanceKobo)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "account not found or not active"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}

	var heldKobo sql.NullInt64
	err = tx.QueryRow(`
		SELECT COALESCE(SUM(amount_kobo),0)
		FROM holds
		WHERE account_id = $1 AND status = 'active'`, req.AccountID).Scan(&heldKobo)
	if err != nil {
		failClosed(w, err)
		return
	}

	available := balanceKobo - heldKobo.Int64
	if req.AmountKobo > available {
		respondJSON(w, 422, map[string]string{
			"error": "insufficient funds",
			"detail": fmt.Sprintf("available %d kobo, requested %d kobo", available, req.AmountKobo),
		})
		return
	}

	var holdID int
	err = tx.QueryRow(`
		INSERT INTO holds (tenant_id, account_id, hold_ref, amount_kobo, description, idempotency_key)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id`,
		tid, req.AccountID, fmt.Sprintf("HOLD-%d", time.Now().UnixNano()), req.AmountKobo, req.Description, idempKey).Scan(&holdID)
	if err != nil {
		failClosed(w, err)
		return
	}

	if err := tx.Commit(); err != nil {
		failClosed(w, err)
		return
	}
	respondJSON(w, 201, map[string]interface{}{
		"id": holdID, "accountId": req.AccountID, "amountKobo": req.AmountKobo,
		"status": "active", "idempotencyKey": idempKey,
	})
}

func handleListHolds(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	tid := tenantID(r)
	accountIDStr := r.URL.Query().Get("accountId")
	var rows *sql.Rows
	var err error
	if accountIDStr != "" {
		accountID, _ := strconv.Atoi(accountIDStr)
		rows, err = db.Query(`
			SELECT id, account_id, hold_ref, amount_kobo, description, status, created_at
			FROM holds
			WHERE tenant_id = $1 AND account_id = $2
			ORDER BY created_at DESC`, tid, accountID)
	} else {
		rows, err = db.Query(`
			SELECT id, account_id, hold_ref, amount_kobo, description, status, created_at
			FROM holds
			WHERE tenant_id = $1
			ORDER BY created_at DESC`, tid)
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()

	var holds []map[string]interface{}
	for rows.Next() {
		var id, accountID int
		var holdRef, desc, status string
		var amountKobo int64
		var createdAt time.Time
		if err := rows.Scan(&id, &accountID, &holdRef, &amountKobo, &desc, &status, &createdAt); err == nil {
			holds = append(holds, map[string]interface{}{
				"id": id, "accountId": accountID, "holdRef": holdRef,
				"amountKobo": amountKobo, "description": desc, "status": status, "createdAt": createdAt,
			})
		}
	}
	respondJSON(w, 200, map[string]interface{}{"holds": holds, "total": len(holds)})
}

// ── Releases ──────────────────────────────────────────────────────────────────

type ReleaseRequest struct {
	HoldID         int64  `json:"holdId"`
	AmountKobo     int64  `json:"amountKobo"`
	ReleasedTo     string `json:"releasedTo"`
	ReleaseRef     string `json:"releaseRef"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
}

func handleCreateRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var req ReleaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.HoldID <= 0 || req.AmountKobo <= 0 || req.ReleasedTo == "" || req.ReleaseRef == "" {
		respondJSON(w, 400, map[string]string{"error": "holdId, amountKobo > 0, releasedTo, releaseRef required"})
		return
	}
	tid := tenantID(r)
	idempKey := req.IdempotencyKey
	if idempKey == "" {
		idempKey = fmt.Sprintf("rel-%d-%d-%s", req.HoldID, req.AmountKobo, time.Now().Format(time.RFC3339Nano))
	}

	tx, err := db.Begin()
	if err != nil {
		failClosed(w, err)
		return
	}
	defer tx.Rollback()

	// Check idempotency
	var existingID int
	err = tx.QueryRow(`
		SELECT id FROM releases
		WHERE tenant_id = $1 AND idempotency_key = $2`, tid, idempKey).Scan(&existingID)
	if err == nil {
		respondJSON(w, 200, map[string]interface{}{
			"id": existingID, "status": "released", "idempotencyKey": idempKey,
			"note": "idempotent replay",
		})
		return
	}

	// Lock hold and verify
	var accountID int
	var holdAmountKobo int64
	var holdStatus string
	err = tx.QueryRow(`
		SELECT account_id, amount_kobo, status
		FROM holds
		WHERE id = $1 AND tenant_id = $2
		FOR UPDATE`, req.HoldID, tid).Scan(&accountID, &holdAmountKobo, &holdStatus)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "hold not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	if holdStatus != "active" {
		respondJSON(w, 409, map[string]string{"error": "hold is not active"})
		return
	}
	if req.AmountKobo > holdAmountKobo {
		respondJSON(w, 422, map[string]string{
			"error": "release amount exceeds hold amount",
			"detail": fmt.Sprintf("hold %d kobo, release %d kobo", holdAmountKobo, req.AmountKobo),
		})
		return
	}

	// Lock account
	_, err = tx.Exec(`
		SELECT 1 FROM escrow_accounts
		WHERE id = $1 AND tenant_id = $2
		FOR UPDATE`, accountID, tid)
	if err != nil {
		failClosed(w, err)
		return
	}

	// Deduct from account balance
	_, err = tx.Exec(`
		UPDATE escrow_accounts
		SET balance_kobo = balance_kobo - $1, updated_at = NOW()
		WHERE id = $2`, req.AmountKobo, accountID)
	if err != nil {
		failClosed(w, err)
		return
	}

	// Update or close hold
	remaining := holdAmountKobo - req.AmountKobo
	if remaining > 0 {
		_, err = tx.Exec(`
			UPDATE holds
			SET amount_kobo = $1, updated_at = NOW()
			WHERE id = $2`, remaining, req.HoldID)
	} else {
		_, err = tx.Exec(`
			UPDATE holds
			SET status = 'released', amount_kobo = 0, updated_at = NOW()
			WHERE id = $1`, req.HoldID)
	}
	if err != nil {
		failClosed(w, err)
		return
	}

	// Record release
	var releaseID int
	err = tx.QueryRow(`
		INSERT INTO releases (tenant_id, hold_id, amount_kobo, released_to, release_ref, idempotency_key)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id`,
		tid, req.HoldID, req.AmountKobo, req.ReleasedTo, req.ReleaseRef, idempKey).Scan(&releaseID)
	if err != nil {
		failClosed(w, err)
		return
	}

	if err := tx.Commit(); err != nil {
		failClosed(w, err)
		return
	}

	respondJSON(w, 201, map[string]interface{}{
		"id": releaseID, "holdId": req.HoldID, "amountKobo": req.AmountKobo,
		"releasedTo": req.ReleasedTo, "releaseRef": req.ReleaseRef,
		"status": "released", "idempotencyKey": idempKey,
	})
}

func handleListReleases(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, 405, map[string]string{"error": "GET required"})
		return
	}
	tid := tenantID(r)
	rows, err := db.Query(`
		SELECT id, hold_id, amount_kobo, released_to, release_ref, created_at
		FROM releases
		WHERE tenant_id = $1
		ORDER BY created_at DESC`, tid)
	if err != nil {
		failClosed(w, err)
		return
	}
	defer rows.Close()

	var releases []map[string]interface{}
	for rows.Next() {
		var id, holdID int
		var amountKobo int64
		var releasedTo, releaseRef string
		var createdAt time.Time
		if err := rows.Scan(&id, &holdID, &amountKobo, &releasedTo, &releaseRef, &createdAt); err == nil {
			releases = append(releases, map[string]interface{}{
				"id": id, "holdId": holdID, "amountKobo": amountKobo,
				"releasedTo": releasedTo, "releaseRef": releaseRef, "createdAt": createdAt,
			})
		}
	}
	respondJSON(w, 200, map[string]interface{}{"releases": releases, "total": len(releases)})
}

// ── Fund account ──────────────────────────────────────────────────────────────

type FundRequest struct {
	AccountID  int64  `json:"accountId"`
	AmountKobo int64  `json:"amountKobo"`
	Reference  string `json:"reference"`
}

func handleFundAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, 405, map[string]string{"error": "POST required"})
		return
	}
	var req FundRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.AccountID <= 0 || req.AmountKobo <= 0 || req.Reference == "" {
		respondJSON(w, 400, map[string]string{"error": "accountId, amountKobo > 0, reference required"})
		return
	}
	tid := tenantID(r)

	res, err := db.Exec(`
		UPDATE escrow_accounts
		SET balance_kobo = balance_kobo + $1, updated_at = NOW()
		WHERE id = $2 AND tenant_id = $3 AND status = 'active'`,
		req.AmountKobo, req.AccountID, tid)
	if err != nil {
		failClosed(w, err)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		respondJSON(w, 404, map[string]string{"error": "account not found or not active"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{
		"accountId": req.AccountID, "amountKobo": req.AmountKobo,
		"reference": req.Reference, "status": "funded",
	})
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	initDB()

	port := getEnv("PORT", "8080")
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", livezHandler)
	mux.HandleFunc("/metrics", metricsHandler)

	mux.HandleFunc("/v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			handleCreateAccount(w, r)
		case "GET":
			handleListAccounts(w, r)
		default:
			respondJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
	})
	mux.HandleFunc("/v1/accounts/", handleGetAccount)
	// W35i: frontend contract endpoints
	mux.HandleFunc("/api/v1/escrow/", handleW35iEscrow)
	mux.HandleFunc("/v1/accounts/fund", handleFundAccount)

	mux.HandleFunc("/v1/holds", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			handleCreateHold(w, r)
		case "GET":
			handleListHolds(w, r)
		default:
			respondJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
	})

	mux.HandleFunc("/v1/releases", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			handleCreateRelease(w, r)
		case "GET":
			handleListReleases(w, r)
		default:
			respondJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
	})

	server := &http.Server{
		Addr:         ":" + port,
		Handler:      loggingMiddleware(corsMiddleware(countingMiddleware(mux))),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	log.Printf("[%s] starting on :%s", serviceName, port)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("[%s] server error: %v", serviceName, err)
	}
}
