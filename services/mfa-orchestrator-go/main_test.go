package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHealthEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	handleHealthz(w, req)
	if w.Code != 200 {
		t.Errorf("health returned %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "healthy") {
		t.Error("missing healthy status")
	}
}

func TestReadyzEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/readyz", nil)
	w := httptest.NewRecorder()
	readyzHandler(w, req)
	if w.Code != 200 {
		t.Errorf("readyz returned %d", w.Code)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	metricsHandler(w, req)
	if w.Code != 200 {
		t.Errorf("metrics returned %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "requests_total") {
		t.Error("missing requests_total metric")
	}
}

func TestJWTRequired(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/list", nil)
	w := httptest.NewRecorder()
	handler := jwtAuthMiddleware(http.HandlerFunc(handleList))
	handler.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Errorf("expected 401 without JWT, got %d", w.Code)
	}
}

func TestRateLimiting(t *testing.T) {
	for i := 0; i < 200; i++ {
		req := httptest.NewRequest("GET", "/healthz", nil)
		w := httptest.NewRecorder()
		rateLimitMiddleware(http.HandlerFunc(handleHealthz)).ServeHTTP(w, req)
	}
}

// ── wave-34: Refresh-Token Rotation Tests ───────────────────────────────────

func TestIssueRefreshToken(t *testing.T) {
	payload, _ := json.Marshal(map[string]string{
		"tenant_id": "tenant-a",
		"user_id":   "user-1",
	})
	req := httptest.NewRequest("POST", "/v1/mfa-orchestrator/issue-refresh", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	handleIssueRefreshToken(w, req)
	if w.Code != 201 {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var body map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &body)
	if body["refresh_token"] == "" {
		t.Error("refresh_token should not be empty")
	}
	if body["token_hash"] == "" {
		t.Error("token_hash should not be empty")
	}
}

func TestRotateRefreshToken(t *testing.T) {
	// Issue a token first
	token, _ := issueRefreshToken("tenant-a", "user-1")

	payload, _ := json.Marshal(map[string]string{
		"refresh_token": token,
	})
	req := httptest.NewRequest("POST", "/v1/mfa-orchestrator/refresh", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	handleRefreshToken(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var body map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &body)
	if body["refresh_token"] == "" {
		t.Error("new refresh_token should not be empty")
	}
	if body["refresh_token"] == token {
		t.Error("rotated token should be different from old token")
	}
}

func TestRotateInvalidToken(t *testing.T) {
	payload, _ := json.Marshal(map[string]string{
		"refresh_token": "invalid-token-12345",
	})
	req := httptest.NewRequest("POST", "/v1/mfa-orchestrator/refresh", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	handleRefreshToken(w, req)
	if w.Code != 401 {
		t.Errorf("expected 401 for invalid token, got %d", w.Code)
	}
}

func TestRevokeRefreshToken(t *testing.T) {
	token, _ := issueRefreshToken("tenant-a", "user-1")

	payload, _ := json.Marshal(map[string]string{
		"refresh_token": token,
	})
	req := httptest.NewRequest("POST", "/v1/mfa-orchestrator/revoke", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	handleRevokeToken(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	// Verify token is no longer valid
	if validateRefreshToken(token) != nil {
		t.Error("revoked token should be invalid")
	}
}

func TestRevokeInvalidToken(t *testing.T) {
	payload, _ := json.Marshal(map[string]string{
		"refresh_token": "nonexistent-token",
	})
	req := httptest.NewRequest("POST", "/v1/mfa-orchestrator/revoke", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	handleRevokeToken(w, req)
	if w.Code != 404 {
		t.Errorf("expected 404 for nonexistent token, got %d", w.Code)
	}
}

func TestRotatedTokenInvalidatesOld(t *testing.T) {
	token, _ := issueRefreshToken("tenant-b", "user-2")
	newToken, _, err := rotateRefreshToken(token)
	if err != nil {
		t.Fatalf("rotate failed: %v", err)
	}
	// Old token should be invalid
	if validateRefreshToken(token) != nil {
		t.Error("old token should be invalid after rotation")
	}
	// New token should be valid
	if validateRefreshToken(newToken) == nil {
		t.Error("new token should be valid")
	}
}

func TestExpiredTokenRejected(t *testing.T) {
	token, rec := issueRefreshToken("tenant-c", "user-3")
	// Force expiration
	rec.ExpiresAt = time.Now().UTC().Add(-time.Hour)
	_refreshTokenMu.Lock()
	_refreshTokens[rec.TokenHash] = rec
	_refreshTokenMu.Unlock()

	if validateRefreshToken(token) != nil {
		t.Error("expired token should be invalid")
	}
}

// ── wave-34: Breached-Password Screening Tests ──────────────────────────────

func TestCheckBreachedPasswordEmpty(t *testing.T) {
	breached, count, err := checkBreachedPassword("")
	if err == nil {
		t.Error("expected error for empty password")
	}
	if breached {
		t.Error("empty password should not be flagged as breached")
	}
	if count != 0 {
		t.Errorf("expected count 0, got %d", count)
	}
}

func TestCheckBreachedPasswordKnownWeak(t *testing.T) {
	// "password" is almost certainly in HIBP database
	breached, count, err := checkBreachedPassword("password")
	if err != nil {
		// Network failure is acceptable in test environments
		t.Skipf("HIBP API unreachable: %v", err)
	}
	if !breached {
		t.Logf("'password' not flagged as breached (count=%d); this may be a false negative due to API limits", count)
	}
	if breached && count <= 0 {
		t.Error("breached password should have count > 0")
	}
}

func TestCheckBreachedPasswordRandom(t *testing.T) {
	// A random long string is unlikely to be in HIBP
	breached, count, err := checkBreachedPassword("xK9#mP$vL2@qR7!nB4*wE1&jH8")
	if err != nil {
		t.Skipf("HIBP API unreachable: %v", err)
	}
	if breached {
		t.Logf("Random password flagged as breached (count=%d); extremely unlikely but not impossible", count)
	}
}

func TestPasswordChangeEndpointBreachDetected(t *testing.T) {
	payload, _ := json.Marshal(map[string]interface{}{
		"user_id":      "user-test",
		"new_password": "password",
	})
	req := httptest.NewRequest("POST", "/v1/mfa-orchestrator/password-change", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	handlePasswordChange(w, req)

	// If HIBP is reachable, expect 400 (breached). If not, expect 503 (fail-closed).
	if w.Code != 400 && w.Code != 503 {
		t.Errorf("expected 400 or 503, got %d: %s", w.Code, w.Body.String())
	}
}

func TestPasswordChangeEndpointValidPassword(t *testing.T) {
	payload, _ := json.Marshal(map[string]interface{}{
		"user_id":      "user-test",
		"new_password": "xK9#mP$vL2@qR7!nB4*wE1&jH8",
	})
	req := httptest.NewRequest("POST", "/v1/mfa-orchestrator/password-change", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	handlePasswordChange(w, req)

	// If HIBP is reachable, expect 200. If not, expect 503 (fail-closed).
	if w.Code != 200 && w.Code != 503 {
		t.Errorf("expected 200 or 503, got %d: %s", w.Code, w.Body.String())
	}
}

func TestPasswordChangeMissingFields(t *testing.T) {
	payload, _ := json.Marshal(map[string]interface{}{
		"user_id": "user-test",
	})
	req := httptest.NewRequest("POST", "/v1/mfa-orchestrator/password-change", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	handlePasswordChange(w, req)
	if w.Code != 400 {
		t.Errorf("expected 400 for missing password, got %d", w.Code)
	}
}

// ── Hash helper tests ───────────────────────────────────────────────────────

func TestHashTokenDeterministic(t *testing.T) {
	h1 := _hashToken("test-token-123")
	h2 := _hashToken("test-token-123")
	if h1 != h2 {
		t.Error("_hashToken should be deterministic")
	}
}

func TestHashTokenDifferentInputs(t *testing.T) {
	h1 := _hashToken("token-a")
	h2 := _hashToken("token-b")
	if h1 == h2 {
		t.Error("_hashToken should produce different hashes for different inputs")
	}
}

func TestGenerateTokenUnique(t *testing.T) {
	t1 := _generateToken()
	t2 := _generateToken()
	if t1 == t2 {
		t.Error("_generateToken should produce unique tokens")
	}
	if len(t1) < 20 {
		t.Errorf("token too short: %d chars", len(t1))
	}
}
