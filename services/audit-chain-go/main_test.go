// audit-chain-go tests — wave-34
// Requires a PostgreSQL instance (or uses the DATABASE_URL env).
// Tests are skipped if no database is available.

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	_ "github.com/lib/pq"
)

func initTestDB(t *testing.T) {
	if db != nil {
		// Clean table for isolation
		_, err := db.Exec("TRUNCATE TABLE audit_chain_entries RESTART IDENTITY CASCADE")
		if err != nil {
			t.Skipf("DB truncate failed (likely no real DB): %v", err)
		}
		return
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://banking:banking_dev_password@localhost:5432/banking54?sslmode=disable"
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		t.Skipf("DB open failed: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Skipf("DB ping failed: %v", err)
	}
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS audit_chain_entries (
			id          BIGSERIAL PRIMARY KEY,
			tenant_id   UUID NOT NULL,
			event_type  VARCHAR(128) NOT NULL,
			actor_id    VARCHAR(128) NOT NULL,
			resource_id VARCHAR(256),
			action      VARCHAR(64) NOT NULL,
			details     JSONB,
			prev_hash   VARCHAR(64) NOT NULL DEFAULT '',
			entry_hash  VARCHAR(64) NOT NULL,
			created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`)
	if err != nil {
		t.Skipf("create table failed: %v", err)
	}
	_, _ = db.Exec("TRUNCATE TABLE audit_chain_entries RESTART IDENTITY CASCADE")
}

// Test 1: computeHash is deterministic
func TestComputeHashDeterministic(t *testing.T) {
	h1 := computeHash("abc", "t1", "login", "u1", "r1", "read", "{}", "2024-01-01T00:00:00Z")
	h2 := computeHash("abc", "t1", "login", "u1", "r1", "read", "{}", "2024-01-01T00:00:00Z")
	if h1 != h2 {
		t.Errorf("computeHash not deterministic: %s vs %s", h1, h2)
	}
	if len(h1) != 64 {
		t.Errorf("expected hex SHA-256 length 64, got %d", len(h1))
	}
}

// Test 2: computeHash changes with different inputs
func TestComputeHashSensitivity(t *testing.T) {
	h1 := computeHash("abc", "t1", "login", "u1", "r1", "read", "{}", "2024-01-01T00:00:00Z")
	h2 := computeHash("abc", "t1", "login", "u1", "r1", "read", "{}", "2024-01-01T00:00:01Z")
	if h1 == h2 {
		t.Error("computeHash should differ with different timestamp")
	}
}

// Test 3: appendEntry creates chain with correct prev_hash linkage
func TestAppendEntryChainLinkage(t *testing.T) {
	initTestDB(t)

	tenant := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	e1, err := appendEntry(tenant, "login", "user-1", "res-1", "read", map[string]interface{}{"ip": "1.2.3.4"})
	if err != nil {
		t.Fatalf("appendEntry 1 failed: %v", err)
	}
	if e1.PrevHash != "" {
		t.Errorf("first entry prev_hash should be empty, got %s", e1.PrevHash)
	}

	e2, err := appendEntry(tenant, "logout", "user-1", "res-1", "write", nil)
	if err != nil {
		t.Fatalf("appendEntry 2 failed: %v", err)
	}
	if e2.PrevHash != e1.EntryHash {
		t.Errorf("second entry prev_hash (%s) != first entry_hash (%s)", e2.PrevHash, e1.EntryHash)
	}
}

// Test 4: appendEntry is tenant-isolated
func TestAppendEntryTenantIsolation(t *testing.T) {
	initTestDB(t)

	tenantA := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	tenantB := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"

	_, err := appendEntry(tenantA, "event", "a", "r", "act", nil)
	if err != nil {
		t.Fatalf("append A failed: %v", err)
	}
	_, err = appendEntry(tenantB, "event", "b", "r", "act", nil)
	if err != nil {
		t.Fatalf("append B failed: %v", err)
	}

	chainA, err := getChain(tenantA, 100)
	if err != nil {
		t.Fatalf("getChain A failed: %v", err)
	}
	chainB, err := getChain(tenantB, 100)
	if err != nil {
		t.Fatalf("getChain B failed: %v", err)
	}
	if len(chainA) != 1 || len(chainB) != 1 {
		t.Errorf("expected 1 entry each, got A=%d B=%d", len(chainA), len(chainB))
	}
	if chainA[0].TenantID != tenantA || chainB[0].TenantID != tenantB {
		t.Error("tenant isolation broken")
	}
}

// Test 5: verifyChain returns valid for intact chain
func TestVerifyChainValid(t *testing.T) {
	initTestDB(t)

	tenant := "cccccccc-cccc-cccc-cccc-cccccccccccc"
	for i := 0; i < 5; i++ {
		_, err := appendEntry(tenant, fmt.Sprintf("evt-%d", i), "actor", "res", "act", nil)
		if err != nil {
			t.Fatalf("append failed: %v", err)
		}
	}

	result, err := verifyChain(tenant)
	if err != nil {
		t.Fatalf("verifyChain failed: %v", err)
	}
	if !result.Valid {
		t.Errorf("expected valid chain, got: %s", result.Message)
	}
	if result.TotalEntries != 5 {
		t.Errorf("expected 5 entries, got %d", result.TotalEntries)
	}
}

// Test 6: verifyChain detects tampered entry_hash
func TestVerifyChainDetectsTamperedHash(t *testing.T) {
	initTestDB(t)

	tenant := "dddddddd-dddd-dddd-dddd-dddddddddddd"
	_, err := appendEntry(tenant, "evt-1", "actor", "res", "act", nil)
	if err != nil {
		t.Fatalf("append failed: %v", err)
	}
	_, err = appendEntry(tenant, "evt-2", "actor", "res", "act", nil)
	if err != nil {
		t.Fatalf("append failed: %v", err)
	}

	// Tamper: corrupt the entry_hash of the first entry
	_, err = db.Exec("UPDATE audit_chain_entries SET entry_hash = 'deadbeef' WHERE tenant_id = $1 AND id = (SELECT MIN(id) FROM audit_chain_entries WHERE tenant_id = $1)", tenant)
	if err != nil {
		t.Fatalf("tamper update failed: %v", err)
	}

	result, err := verifyChain(tenant)
	if err != nil {
		t.Fatalf("verifyChain failed: %v", err)
	}
	if result.Valid {
		t.Error("expected chain to be invalid after tampering")
	}
	if result.FirstBrokenIndex != 0 {
		t.Errorf("expected first broken at index 0, got %d", result.FirstBrokenIndex)
	}
}

// Test 7: verifyChain detects tampered prev_hash linkage
func TestVerifyChainDetectsTamperedPrevHash(t *testing.T) {
	initTestDB(t)

	tenant := "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	_, err := appendEntry(tenant, "evt-1", "actor", "res", "act", nil)
	if err != nil {
		t.Fatalf("append failed: %v", err)
	}
	_, err = appendEntry(tenant, "evt-2", "actor", "res", "act", nil)
	if err != nil {
		t.Fatalf("append failed: %v", err)
	}

	// Tamper: set second entry's prev_hash to a wrong value
	_, err = db.Exec("UPDATE audit_chain_entries SET prev_hash = 'tampered' WHERE tenant_id = $1 AND id = (SELECT MAX(id) FROM audit_chain_entries WHERE tenant_id = $1)", tenant)
	if err != nil {
		t.Fatalf("tamper update failed: %v", err)
	}

	result, err := verifyChain(tenant)
	if err != nil {
		t.Fatalf("verifyChain failed: %v", err)
	}
	if result.Valid {
		t.Error("expected chain to be invalid after prev_hash tampering")
	}
	if result.FirstBrokenIndex != 1 {
		t.Errorf("expected first broken at index 1, got %d", result.FirstBrokenIndex)
	}
}

// Test 8: HTTP handler missing tenant header returns 400
func TestHTTPMissingTenantHeader(t *testing.T) {
	req := httptest.NewRequest("POST", "/v1/audit/append", bytes.NewReader([]byte(`{}`)))
	w := httptest.NewRecorder()
	handler := tenantHeaderMiddleware(http.HandlerFunc(handleAppend))
	handler.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Errorf("expected 400 for missing tenant header, got %d", w.Code)
	}
	var body map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &body)
	if body["error"] != "missing_tenant_header" {
		t.Errorf("expected missing_tenant_header error, got %v", body["error"])
	}
}

// Test 9: HTTP append endpoint returns 201 with correct structure
func TestHTTPAppendSuccess(t *testing.T) {
	initTestDB(t)

	payload, _ := json.Marshal(map[string]interface{}{
		"event_type": "account_access",
		"actor_id":   "user-99",
		"resource_id": "acc-123",
		"action":     "read",
		"details":    map[string]interface{}{"ip": "10.0.0.1"},
	})
	req := httptest.NewRequest("POST", "/v1/audit/append", bytes.NewReader(payload))
	req.Header.Set("X-Tenant-ID", "ffffffff-ffff-ffff-ffff-ffffffffffff")
	w := httptest.NewRecorder()
	handleAppend(w, req)

	if w.Code != 201 {
		t.Errorf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var entry auditEntry
	if err := json.Unmarshal(w.Body.Bytes(), &entry); err != nil {
		t.Fatalf("failed to decode entry: %v", err)
	}
	if entry.EntryHash == "" {
		t.Error("entry_hash should not be empty")
	}
	if entry.TenantID != "ffffffff-ffff-ffff-ffff-ffffffffffff" {
		t.Errorf("wrong tenant_id: %s", entry.TenantID)
	}
}

// Test 10: HTTP verify endpoint returns 409 on tampered chain
func TestHTTPVerifyDetectsTamper(t *testing.T) {
	initTestDB(t)

	tenant := "99999999-9999-9999-9999-999999999999"
	_, err := appendEntry(tenant, "evt-1", "a", "r", "act", nil)
	if err != nil {
		t.Fatalf("append failed: %v", err)
	}

	// Tamper
	_, err = db.Exec("UPDATE audit_chain_entries SET entry_hash = 'badhash' WHERE tenant_id = $1", tenant)
	if err != nil {
		t.Fatalf("tamper failed: %v", err)
	}

	req := httptest.NewRequest("POST", "/v1/audit/verify", nil)
	req.Header.Set("X-Tenant-ID", tenant)
	w := httptest.NewRecorder()
	handleVerify(w, req)

	if w.Code != 409 {
		t.Errorf("expected 409 for tampered chain, got %d", w.Code)
	}
	var result verifyResult
	json.Unmarshal(w.Body.Bytes(), &result)
	if result.Valid {
		t.Error("expected Valid=false for tampered chain")
	}
}

// Test 11: verifyChain on empty tenant returns valid
func TestVerifyEmptyChain(t *testing.T) {
	initTestDB(t)

	result, err := verifyChain("00000000-0000-0000-0000-000000000000")
	if err != nil {
		t.Fatalf("verifyChain failed: %v", err)
	}
	if !result.Valid {
		t.Error("empty chain should be valid")
	}
	if result.TotalEntries != 0 {
		t.Errorf("expected 0 entries, got %d", result.TotalEntries)
	}
}

// Test 12: Health endpoints
func TestHealthz(t *testing.T) {
	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	handleHealthz(w, req)
	if w.Code != 200 {
		t.Errorf("expected 200, got %d", w.Code)
	}
}

func TestReadyWhenDBDown(t *testing.T) {
	// Temporarily break db connection
	oldDB := db
	db = nil
	req := httptest.NewRequest("GET", "/readyz", nil)
	w := httptest.NewRecorder()
	handleReady(w, req)
	if w.Code != 503 {
		t.Errorf("expected 503 when DB down, got %d", w.Code)
	}
	db = oldDB
}
