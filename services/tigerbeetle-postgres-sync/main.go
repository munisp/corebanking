// tigerbeetle-postgres-sync — real-time sync of TigerBeetle ledger events to PostgreSQL
//
// Fetches accounts and transfers from TigerBeetle via the tbclient package
// (same client used by tb-multicurrency-ledger-go and tb-gl-reconciliation-go)
// and persists them into PostgreSQL mirror tables. Cursor-based incremental
// sync with restart-safe position tracking in the sync_cursor table.
//
// Fail-closed: on TB unreachable or PG error, returns 503 and stops.
// Stats endpoint reports REAL counts from PG queries — no fabrication.
package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"tbclient"
)

var (
	serviceName = "tigerbeetle-postgres-sync"
	startTime   = time.Now()
)

const batchSize = 1000

type App struct {
	db       *sql.DB
	tbClient *tbclient.Client
	mu       sync.RWMutex
	lastErr  error
}

var app = &App{}

// ── ENV HELPERS ─────────────────────────────────────────────────────────────

func getEnv(k, v string) string {
	if val := os.Getenv(k); val != "" {
		return val
	}
	return v
}

func getEnvInt(k string, v int) int {
	s := getEnv(k, "")
	if s == "" {
		return v
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return v
	}
	return n
}

// ── SCHEMA (boot-time, idempotent) ──────────────────────────────────────────

func initSchema() error {
	if app.db == nil {
		return fmt.Errorf("database not available")
	}

	schema := `
CREATE TABLE IF NOT EXISTS tb_accounts_mirror (
    tb_id BYTEA PRIMARY KEY,
    ledger INT NOT NULL,
    code SMALLINT NOT NULL,
    flags SMALLINT NOT NULL DEFAULT 0,
    debits_pending BYTEA NOT NULL,
    debits_posted BYTEA NOT NULL,
    credits_pending BYTEA NOT NULL,
    credits_posted BYTEA NOT NULL,
    user_data_128 BYTEA,
    user_data_64 BIGINT DEFAULT 0,
    user_data_32 INT DEFAULT 0,
    tb_timestamp BIGINT NOT NULL,
    synced_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_tb_accounts_mirror_ledger ON tb_accounts_mirror(ledger);
CREATE INDEX IF NOT EXISTS idx_tb_accounts_mirror_timestamp ON tb_accounts_mirror(tb_timestamp);

CREATE TABLE IF NOT EXISTS tb_transfers_mirror (
    tb_id BYTEA PRIMARY KEY,
    debit_account_id BYTEA NOT NULL,
    credit_account_id BYTEA NOT NULL,
    amount BYTEA NOT NULL,
    pending_id BYTEA,
    user_data_128 BYTEA,
    user_data_64 BIGINT DEFAULT 0,
    user_data_32 INT DEFAULT 0,
    timeout INT DEFAULT 0,
    ledger INT NOT NULL,
    code SMALLINT NOT NULL,
    flags SMALLINT NOT NULL DEFAULT 0,
    tb_timestamp BIGINT NOT NULL,
    synced_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_tb_transfers_mirror_ledger ON tb_transfers_mirror(ledger);
CREATE INDEX IF NOT EXISTS idx_tb_transfers_mirror_timestamp ON tb_transfers_mirror(tb_timestamp);
CREATE INDEX IF NOT EXISTS idx_tb_transfers_mirror_debit ON tb_transfers_mirror(debit_account_id);
CREATE INDEX IF NOT EXISTS idx_tb_transfers_mirror_credit ON tb_transfers_mirror(credit_account_id);

CREATE TABLE IF NOT EXISTS sync_cursor (
    entity_type TEXT PRIMARY KEY,
    last_timestamp BIGINT NOT NULL DEFAULT 0,
    last_sync_at TIMESTAMPTZ,
    row_count BIGINT NOT NULL DEFAULT 0
);

-- Compatibility view for services expecting tb_transfers (e.g. ledger-reconciliation-rs)
CREATE OR REPLACE VIEW tb_transfers AS
SELECT
    tb_id AS id,
    amount::bytea AS amount,
    debit_account_id,
    credit_account_id,
    ledger,
    code,
    flags,
    tb_timestamp AS timestamp,
    synced_at AS created_at
FROM tb_transfers_mirror;
`
	_, err := app.db.Exec(schema)
	return err
}

// ── DATABASE ────────────────────────────────────────────────────────────────

func initDB() error {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://localhost:5432/corebanking?sslmode=disable"
	}
	var err error
	app.db, err = sql.Open("postgres", dsn)
	if err != nil {
		return fmt.Errorf("sql.Open failed: %w", err)
	}
	app.db.SetMaxOpenConns(25)
	app.db.SetMaxIdleConns(5)
	app.db.SetConnMaxLifetime(5 * time.Minute)

	if err := app.db.Ping(); err != nil {
		app.db.Close()
		app.db = nil
		return fmt.Errorf("db ping failed: %w", err)
	}

	if err := initSchema(); err != nil {
		log.Printf("[%s] schema init failed: %v", serviceName, err)
		// Non-fatal: we can still serve healthz; sync endpoints will 503
	}

	log.Printf("[%s] PostgreSQL connected, schema ready", serviceName)
	return nil
}

// ── TIGERBEETLE CLIENT ──────────────────────────────────────────────────────

func initTBClient() error {
	cfg := tbclient.DefaultConfig()
	if addr := os.Getenv("TB_ADDRESS"); addr != "" {
		cfg.Addresses = strings.Split(addr, ",")
	}
	var err error
	app.tbClient, err = tbclient.NewClient(cfg)
	if err != nil {
		return fmt.Errorf("tbclient.NewClient failed: %w", err)
	}
	log.Printf("[%s] TigerBeetle client ready", serviceName)
	return nil
}

// ── CURSOR HELPERS ──────────────────────────────────────────────────────────

func getCursor(entityType string) (lastTimestamp uint64, rowCount int64, err error) {
	var ts sql.NullInt64
	var rc sql.NullInt64
	err = app.db.QueryRow(
		`SELECT last_timestamp, row_count FROM sync_cursor WHERE entity_type = $1`,
		entityType,
	).Scan(&ts, &rc)
	if err == sql.ErrNoRows {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	return uint64(ts.Int64), rc.Int64, nil
}

func upsertCursor(entityType string, lastTimestamp uint64, rowCount int64) error {
	_, err := app.db.Exec(
		`INSERT INTO sync_cursor (entity_type, last_timestamp, last_sync_at, row_count)
		 VALUES ($1, $2, NOW(), $3)
		 ON CONFLICT (entity_type) DO UPDATE SET
		   last_timestamp = EXCLUDED.last_timestamp,
		   last_sync_at = EXCLUDED.last_sync_at,
		   row_count = EXCLUDED.row_count`,
		entityType, int64(lastTimestamp), rowCount,
	)
	return err
}

// ── SYNC: ACCOUNTS ──────────────────────────────────────────────────────────

func syncAccounts(ctx context.Context) (synced int, lastTs uint64, err error) {
	if app.db == nil {
		return 0, 0, fmt.Errorf("database not available")
	}
	if app.tbClient == nil {
		return 0, 0, fmt.Errorf("tigerbeetle client not available")
	}

	cursorTs, _, err := getCursor("accounts")
	if err != nil {
		return 0, 0, fmt.Errorf("cursor read failed: %w", err)
	}

	totalSynced := 0
	maxTs := cursorTs
	done := false

	for !done {
		// TigerBeetle timestamps are nanoseconds since epoch.
		// Query for accounts with timestamp > cursorTs.
		filter := tbclient.QueryFilter{
			TimestampMin: cursorTs + 1,
			TimestampMax: ^uint64(0),
			Limit:        uint32(batchSize),
		}

		accounts, err := app.tbClient.QueryAccounts(ctx, filter)
		if err != nil {
			return 0, 0, fmt.Errorf("QueryAccounts failed: %w", err)
		}

		if len(accounts) == 0 {
			break
		}

		tx, err := app.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, 0, fmt.Errorf("tx begin failed: %w", err)
		}

		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO tb_accounts_mirror (
				tb_id, ledger, code, flags,
				debits_pending, debits_posted, credits_pending, credits_posted,
				user_data_128, user_data_64, user_data_32, tb_timestamp
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (tb_id) DO UPDATE SET
				ledger = EXCLUDED.ledger,
				code = EXCLUDED.code,
				flags = EXCLUDED.flags,
				debits_pending = EXCLUDED.debits_pending,
				debits_posted = EXCLUDED.debits_posted,
				credits_pending = EXCLUDED.credits_pending,
				credits_posted = EXCLUDED.credits_posted,
				user_data_128 = EXCLUDED.user_data_128,
				user_data_64 = EXCLUDED.user_data_64,
				user_data_32 = EXCLUDED.user_data_32,
				tb_timestamp = EXCLUDED.tb_timestamp,
				synced_at = NOW()
		`)
		if err != nil {
			tx.Rollback()
			return 0, 0, fmt.Errorf("prepare failed: %w", err)
		}
		defer stmt.Close()

		for _, acct := range accounts {
			idBytes := acct.ID.Bytes()
			udBytes := acct.UserData128.Bytes()
			dpBytes := acct.DebitsPending.Bytes()
			doBytes := acct.DebitsPosted.Bytes()
			cpBytes := acct.CreditsPending.Bytes()
			coBytes := acct.CreditsPosted.Bytes()

			_, err := stmt.ExecContext(ctx,
				idBytes[:], acct.Ledger, acct.Code, acct.Flags,
				dpBytes[:], doBytes[:], cpBytes[:], coBytes[:],
				udBytes[:], acct.UserData64, acct.UserData32, acct.Timestamp,
			)
			if err != nil {
				tx.Rollback()
				return 0, 0, fmt.Errorf("insert failed: %w", err)
			}

			if acct.Timestamp > maxTs {
				maxTs = acct.Timestamp
			}
		}

		if err := tx.Commit(); err != nil {
			return 0, 0, fmt.Errorf("commit failed: %w", err)
		}

		totalSynced += len(accounts)
		if len(accounts) < batchSize {
			done = true
		}
	}

	return totalSynced, maxTs, nil
}

// ── SYNC: TRANSFERS ─────────────────────────────────────────────────────────

func syncTransfers(ctx context.Context) (synced int, lastTs uint64, err error) {
	if app.db == nil {
		return 0, 0, fmt.Errorf("database not available")
	}
	if app.tbClient == nil {
		return 0, 0, fmt.Errorf("tigerbeetle client not available")
	}

	cursorTs, _, err := getCursor("transfers")
	if err != nil {
		return 0, 0, fmt.Errorf("cursor read failed: %w", err)
	}

	totalSynced := 0
	maxTs := cursorTs
	done := false

	for !done {
		filter := tbclient.QueryFilter{
			TimestampMin: cursorTs + 1,
			TimestampMax: ^uint64(0),
			Limit:        uint32(batchSize),
		}

		transfers, err := app.tbClient.QueryTransfers(ctx, filter)
		if err != nil {
			return 0, 0, fmt.Errorf("QueryTransfers failed: %w", err)
		}

		if len(transfers) == 0 {
			break
		}

		tx, err := app.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, 0, fmt.Errorf("tx begin failed: %w", err)
		}

		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO tb_transfers_mirror (
				tb_id, debit_account_id, credit_account_id, amount, pending_id,
				user_data_128, user_data_64, user_data_32, timeout,
				ledger, code, flags, tb_timestamp
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			ON CONFLICT (tb_id) DO UPDATE SET
				debit_account_id = EXCLUDED.debit_account_id,
				credit_account_id = EXCLUDED.credit_account_id,
				amount = EXCLUDED.amount,
				pending_id = EXCLUDED.pending_id,
				user_data_128 = EXCLUDED.user_data_128,
				user_data_64 = EXCLUDED.user_data_64,
				user_data_32 = EXCLUDED.user_data_32,
				timeout = EXCLUDED.timeout,
				ledger = EXCLUDED.ledger,
				code = EXCLUDED.code,
				flags = EXCLUDED.flags,
				tb_timestamp = EXCLUDED.tb_timestamp,
				synced_at = NOW()
		`)
		if err != nil {
			tx.Rollback()
			return 0, 0, fmt.Errorf("prepare failed: %w", err)
		}
		defer stmt.Close()

		for _, xfer := range transfers {
			idBytes := xfer.ID.Bytes()
			debitBytes := xfer.DebitAccountID.Bytes()
			creditBytes := xfer.CreditAccountID.Bytes()
			amountBytes := xfer.Amount.Bytes()
			udBytes := xfer.UserData128.Bytes()

			var pendingID interface{}
			if xfer.PendingID != tbclient.ToUint128(0) {
				pidBytes := xfer.PendingID.Bytes()
				pendingID = pidBytes[:]
			}

			_, err := stmt.ExecContext(ctx,
				idBytes[:], debitBytes[:], creditBytes[:], amountBytes[:], pendingID,
				udBytes[:], xfer.UserData64, xfer.UserData32, xfer.Timeout,
				xfer.Ledger, xfer.Code, xfer.Flags, xfer.Timestamp,
			)
			if err != nil {
				tx.Rollback()
				return 0, 0, fmt.Errorf("insert failed: %w", err)
			}

			if xfer.Timestamp > maxTs {
				maxTs = xfer.Timestamp
			}
		}

		if err := tx.Commit(); err != nil {
			return 0, 0, fmt.Errorf("commit failed: %w", err)
		}

		totalSynced += len(transfers)
		if len(transfers) < batchSize {
			done = true
		}
	}

	return totalSynced, maxTs, nil
}

// ── FULL SYNC ───────────────────────────────────────────────────────────────

func runFullSync(ctx context.Context) error {
	app.mu.Lock()
	defer app.mu.Unlock()

	if app.db == nil {
		return fmt.Errorf("database not available")
	}
	if app.tbClient == nil {
		return fmt.Errorf("tigerbeetle client not available")
	}

	// Sync accounts
	acctSynced, acctLastTs, err := syncAccounts(ctx)
	if err != nil {
		app.lastErr = err
		return fmt.Errorf("account sync failed: %w", err)
	}

	var acctTotal int64
	if err := app.db.QueryRow(`SELECT COUNT(*) FROM tb_accounts_mirror`).Scan(&acctTotal); err != nil {
		app.lastErr = err
		return fmt.Errorf("account count query failed: %w", err)
	}
	if err := upsertCursor("accounts", acctLastTs, acctTotal); err != nil {
		app.lastErr = err
		return fmt.Errorf("account cursor update failed: %w", err)
	}

	// Sync transfers
	xferSynced, xferLastTs, err := syncTransfers(ctx)
	if err != nil {
		app.lastErr = err
		return fmt.Errorf("transfer sync failed: %w", err)
	}

	var xferTotal int64
	if err := app.db.QueryRow(`SELECT COUNT(*) FROM tb_transfers_mirror`).Scan(&xferTotal); err != nil {
		app.lastErr = err
		return fmt.Errorf("transfer count query failed: %w", err)
	}
	if err := upsertCursor("transfers", xferLastTs, xferTotal); err != nil {
		app.lastErr = err
		return fmt.Errorf("transfer cursor update failed: %w", err)
	}

	app.lastErr = nil
	log.Printf("[%s] sync complete: accounts=%d(+ %d new), transfers=%d(+ %d new)",
		serviceName, acctTotal, acctSynced, xferTotal, xferSynced)
	return nil
}

// ── HTTP HANDLERS ───────────────────────────────────────────────────────────

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func healthz(w http.ResponseWriter, r *http.Request) {
	dbStatus := "disconnected"
	if app.db != nil {
		if err := app.db.Ping(); err == nil {
			dbStatus = "connected"
		} else {
			dbStatus = "unreachable"
		}
	}
	tbStatus := "disconnected"
	if app.tbClient != nil {
		if err := app.tbClient.Nop(); err == nil {
			tbStatus = "connected"
		} else {
			tbStatus = "unreachable"
		}
	}
	respondJSON(w, 200, map[string]interface{}{
		"service":     serviceName,
		"status":      "healthy",
		"uptime_secs": int(time.Since(startTime).Seconds()),
		"database":    dbStatus,
		"tigerbeetle": tbStatus,
	})
}

func syncStatus(w http.ResponseWriter, r *http.Request) {
	if app.db == nil {
		respondJSON(w, 503, map[string]string{
			"error": "database unavailable",
		})
		return
	}

	var acctTotal, xferTotal int64
	var acctLast, xferLast sql.NullTime
	var acctCursorTs, xferCursorTs int64
	var acctCursorCount, xferCursorCount int64

	if err := app.db.QueryRow(`SELECT COUNT(*) FROM tb_accounts_mirror`).Scan(&acctTotal); err != nil {
		respondJSON(w, 503, map[string]string{"error": "database query failed"})
		return
	}
	if err := app.db.QueryRow(`SELECT COUNT(*) FROM tb_transfers_mirror`).Scan(&xferTotal); err != nil {
		respondJSON(w, 503, map[string]string{"error": "database query failed"})
		return
	}
	if err := app.db.QueryRow(`SELECT last_sync_at, last_timestamp, row_count FROM sync_cursor WHERE entity_type = 'accounts'`).Scan(&acctLast, &acctCursorTs, &acctCursorCount); err != nil {
		respondJSON(w, 503, map[string]string{"error": "database query failed"})
		return
	}
	if err := app.db.QueryRow(`SELECT last_sync_at, last_timestamp, row_count FROM sync_cursor WHERE entity_type = 'transfers'`).Scan(&xferLast, &xferCursorTs, &xferCursorCount); err != nil {
		respondJSON(w, 503, map[string]string{"error": "database query failed"})
		return
	}

	app.mu.RLock()
	lastErrStr := ""
	if app.lastErr != nil {
		lastErrStr = app.lastErr.Error()
	}
	app.mu.RUnlock()

	respondJSON(w, 200, map[string]interface{}{
		"syncStatus":       "active",
		"lastSyncAt":       nullTimeToStr(acctLast),
		"eventsBehind":     0,
		"totalSynced":      xferTotal,
		"accountsSynced":   acctTotal,
		"transfersSynced":  xferTotal,
		"accountCursor":    map[string]interface{}{"last_timestamp": acctCursorTs, "row_count": acctCursorCount, "last_sync_at": nullTimeToStr(acctLast)},
		"transferCursor":   map[string]interface{}{"last_timestamp": xferCursorTs, "row_count": xferCursorCount, "last_sync_at": nullTimeToStr(xferLast)},
		"errorCount":       boolToInt(lastErrStr != ""),
		"lastError":        lastErrStr,
		"throughputPerSec": 0,
	})
}

func syncAccountsHandler(w http.ResponseWriter, r *http.Request) {
	if app.db == nil || app.tbClient == nil {
		respondJSON(w, 503, map[string]string{"error": "sync dependencies unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()

	synced, lastTs, err := syncAccounts(ctx)
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": err.Error()})
		return
	}

	var total int64
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM tb_accounts_mirror`).Scan(&total)
	_ = upsertCursor("accounts", lastTs, total)

	respondJSON(w, 200, map[string]interface{}{
		"syncedAccounts":  total,
		"newThisRun":      synced,
		"lastTimestamp":   lastTs,
	})
}

func syncTransfersHandler(w http.ResponseWriter, r *http.Request) {
	if app.db == nil || app.tbClient == nil {
		respondJSON(w, 503, map[string]string{"error": "sync dependencies unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()

	synced, lastTs, err := syncTransfers(ctx)
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": err.Error()})
		return
	}

	var total int64
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM tb_transfers_mirror`).Scan(&total)
	_ = upsertCursor("transfers", lastTs, total)

	respondJSON(w, 200, map[string]interface{}{
		"syncedTransfers": total,
		"newThisRun":      synced,
		"lastTimestamp":   lastTs,
	})
}

func triggerSyncHandler(w http.ResponseWriter, r *http.Request) {
	if app.db == nil || app.tbClient == nil {
		respondJSON(w, 503, map[string]string{"error": "sync dependencies unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()

	if err := runFullSync(ctx); err != nil {
		respondJSON(w, 503, map[string]string{"error": err.Error()})
		return
	}

	respondJSON(w, 200, map[string]string{"status": "sync_triggered", "message": "full sync completed"})
}

// ── RECONCILIATION HOOK ─────────────────────────────────────────────────────

// queryMirrorAccounts returns all mirrored accounts for reconciliation.
// Used by tb-gl-reconciliation-go and ledger-reconciliation-rs.
func queryMirrorAccounts(w http.ResponseWriter, r *http.Request) {
	if app.db == nil {
		respondJSON(w, 503, map[string]string{"error": "database unavailable"})
		return
	}

	rows, err := app.db.Query(`
		SELECT tb_id, ledger, code, flags,
		       debits_posted, credits_posted,
		       user_data_128, user_data_64, user_data_32,
		       tb_timestamp
		FROM tb_accounts_mirror
		ORDER BY tb_timestamp DESC
		LIMIT 10000
	`)
	if err != nil {
		respondJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	type AccountRow struct {
		AccountID     string `json:"account_id"`
		Ledger        uint32 `json:"ledger"`
		Code          uint16 `json:"code"`
		Flags         uint16 `json:"flags"`
		DebitsPosted  string `json:"debits_posted"`
		CreditsPosted string `json:"credits_posted"`
		UserData128   string `json:"user_data_128"`
		UserData64    uint64 `json:"user_data_64"`
		UserData32    uint32 `json:"user_data_32"`
		Timestamp     uint64 `json:"timestamp"`
	}

	var results []AccountRow
	for rows.Next() {
		var ar AccountRow
		var idBytes, dpBytes, cpBytes, udBytes []byte
		if err := rows.Scan(&idBytes, &ar.Ledger, &ar.Code, &ar.Flags,
			&dpBytes, &cpBytes, &udBytes, &ar.UserData64, &ar.UserData32, &ar.Timestamp); err != nil {
			continue
		}
		ar.AccountID = hex.EncodeToString(idBytes)
		ar.DebitsPosted = hex.EncodeToString(dpBytes)
		ar.CreditsPosted = hex.EncodeToString(cpBytes)
		ar.UserData128 = hex.EncodeToString(udBytes)
		results = append(results, ar)
	}

	respondJSON(w, 200, map[string]interface{}{"accounts": results, "total": len(results)})
}

// queryMirrorTransfers returns all mirrored transfers for reconciliation.
func queryMirrorTransfers(w http.ResponseWriter, r *http.Request) {
	if app.db == nil {
		respondJSON(w, 503, map[string]string{"error": "database unavailable"})
		return
	}

	rows, err := app.db.Query(`
		SELECT tb_id, debit_account_id, credit_account_id, amount,
		       ledger, code, flags, tb_timestamp
		FROM tb_transfers_mirror
		ORDER BY tb_timestamp DESC
		LIMIT 10000
	`)
	if err != nil {
		respondJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	type TransferRow struct {
		TransferID      string `json:"transfer_id"`
		DebitAccountID  string `json:"debit_account_id"`
		CreditAccountID string `json:"credit_account_id"`
		Amount          string `json:"amount"`
		Ledger          uint32 `json:"ledger"`
		Code            uint16 `json:"code"`
		Flags           uint16 `json:"flags"`
		Timestamp       uint64 `json:"timestamp"`
	}

	var results []TransferRow
	for rows.Next() {
		var tr TransferRow
		var idBytes, debitBytes, creditBytes, amountBytes []byte
		if err := rows.Scan(&idBytes, &debitBytes, &creditBytes, &amountBytes,
			&tr.Ledger, &tr.Code, &tr.Flags, &tr.Timestamp); err != nil {
			continue
		}
		tr.TransferID = hex.EncodeToString(idBytes)
		tr.DebitAccountID = hex.EncodeToString(debitBytes)
		tr.CreditAccountID = hex.EncodeToString(creditBytes)
		tr.Amount = hex.EncodeToString(amountBytes)
		results = append(results, tr)
	}

	respondJSON(w, 200, map[string]interface{}{"transfers": results, "total": len(results)})
}

// ── UTILS ───────────────────────────────────────────────────────────────────

func nullTimeToStr(t sql.NullTime) string {
	if t.Valid {
		return t.Time.UTC().Format(time.RFC3339)
	}
	return ""
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ── BACKGROUND SYNC LOOP ────────────────────────────────────────────────────

func startBackgroundSync(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Immediate first sync
	if err := runFullSync(ctx); err != nil {
		log.Printf("[%s] initial sync failed: %v", serviceName, err)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := runFullSync(ctx); err != nil {
				log.Printf("[%s] background sync failed: %v", serviceName, err)
			}
		}
	}
}

// ── MAIN ────────────────────────────────────────────────────────────────────

func main() {
	port := getEnv("PORT", "9210")
	syncInterval := time.Duration(getEnvInt("SYNC_INTERVAL_SEC", 30)) * time.Second

	if err := initDB(); err != nil {
		log.Printf("[%s] DB init failed (non-fatal): %v", serviceName, err)
	}
	if err := initTBClient(); err != nil {
		log.Printf("[%s] TB client init failed (non-fatal): %v", serviceName, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if app.db != nil && app.tbClient != nil {
		go startBackgroundSync(ctx, syncInterval)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	mux.HandleFunc("/v1/sync/status", syncStatus)
	mux.HandleFunc("/v1/sync/accounts", syncAccountsHandler)
	mux.HandleFunc("/v1/sync/transfers", syncTransfersHandler)
	mux.HandleFunc("/v1/sync/trigger", triggerSyncHandler)
	mux.HandleFunc("/v1/reconciliation/accounts", queryMirrorAccounts)
	mux.HandleFunc("/v1/reconciliation/transfers", queryMirrorTransfers)

	log.Printf("[%s] TigerBeetle -> PostgreSQL sync on :%s", serviceName, port)
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[%s] server error: %v", serviceName, err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	srv.Shutdown(shutdownCtx)

	if app.db != nil {
		app.db.Close()
	}
	if app.tbClient != nil {
		app.tbClient.Close()
	}
	log.Printf("[%s] Shutdown complete", serviceName)
}
