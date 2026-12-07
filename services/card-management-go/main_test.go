package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"card-management-go/hsm"
)

func TestHealthEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	healthHandler(w, req)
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
	handler := jwtAuthMiddleware(http.HandlerFunc(listHandler))
	handler.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Errorf("expected 401 without JWT, got %d", w.Code)
	}
}

func TestRateLimiting(t *testing.T) {
	for i := 0; i < 200; i++ {
		req := httptest.NewRequest("GET", "/healthz", nil)
		w := httptest.NewRecorder()
		rateLimitMiddleware(http.HandlerFunc(healthHandler)).ServeHTTP(w, req)
	}
}

func TestJWTForgedTokenRejected(t *testing.T) {
	// A structurally valid RS256-shaped token with a forged signature must be
	// rejected: the middleware performs real JWKS signature verification and
	// never trusts token structure or claims without a valid signature.
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"forged-key"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"attacker","exp":9999999999}`))
	sig := base64.RawURLEncoding.EncodeToString([]byte("forged-signature"))
	req := httptest.NewRequest("GET", "/api/list", nil)
	req.Header.Set("Authorization", "Bearer "+header+"."+payload+"."+sig)
	w := httptest.NewRecorder()
	handler := jwtAuthMiddleware(http.HandlerFunc(listHandler))
	handler.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Errorf("expected 401 for forged JWT, got %d", w.Code)
	}
}

// TestHSMProviderInitialization verifies the software HSM provider can be
// initialized and performs basic encrypt/decrypt.
func TestHSMProviderInitialization(t *testing.T) {
	p, err := hsm.DefaultRegistry().Create("software", map[string]string{
		"kek_env": "", // uses dev seed
	})
	if err != nil {
		t.Fatalf("failed to create software HSM provider: %v", err)
	}
	defer p.Close()

	ctx := context.Background()
	keyID, err := p.GenerateKey(ctx, "test-tenant", hsm.PurposePINBlock, "AES-256")
	if err != nil {
		t.Fatalf("generate key failed: %v", err)
	}

	plain := []byte("hello-hsm-world")
	cipher, err := p.Encrypt(ctx, "test-tenant", keyID, plain)
	if err != nil {
		t.Fatalf("encrypt failed: %v", err)
	}
	dec, err := p.Decrypt(ctx, "test-tenant", keyID, cipher)
	if err != nil {
		t.Fatalf("decrypt failed: %v", err)
	}
	if string(dec) != string(plain) {
		t.Errorf("decrypt mismatch: got %q want %q", dec, plain)
	}

	// Tenant isolation
	_, err = p.Decrypt(ctx, "other-tenant", keyID, cipher)
	if err != hsm.ErrTenantMismatch {
		t.Errorf("expected tenant mismatch, got %v", err)
	}
}

// TestPINBlockFormat0 validates ISO 9564 Format 0 packing and unpacking.
func TestPINBlockFormat0(t *testing.T) {
	pin := "1234"
	pan := "5399123456789012"
	// Use the software provider for a full round-trip
	p, _ := hsm.DefaultRegistry().Create("software", map[string]string{})
	defer p.Close()

	ctx := context.Background()
	keyID, _ := p.GenerateKey(ctx, "t1", hsm.PurposePINBlock, "AES-256")

	enc, err := hsm.FormatPINBlockForStorage(ctx, p, "t1", keyID, pin, pan, 0)
	if err != nil {
		t.Fatalf("format failed: %v", err)
	}

	// Verify the same PIN
	if err := hsm.VerifyClearPIN(ctx, p, "t1", keyID, pin, pan, 0, enc); err != nil {
		t.Errorf("verify same PIN failed: %v", err)
	}
	// Verify wrong PIN fails
	if err := hsm.VerifyClearPIN(ctx, p, "t1", keyID, "9999", pan, 0, enc); err != hsm.ErrPINVerification {
		t.Errorf("expected verification failure for wrong PIN, got %v", err)
	}
}

// TestPINBlockFormat3 validates ISO 9564 Format 3.
func TestPINBlockFormat3(t *testing.T) {
	pin := "5678"
	pan := "4061123456789012"
	p, _ := hsm.DefaultRegistry().Create("software", map[string]string{})
	defer p.Close()

	ctx := context.Background()
	keyID, _ := p.GenerateKey(ctx, "t1", hsm.PurposePINBlock, "AES-256")

	enc, err := hsm.FormatPINBlockForStorage(ctx, p, "t1", keyID, pin, pan, 3)
	if err != nil {
		t.Fatalf("format failed: %v", err)
	}
	if err := hsm.VerifyClearPIN(ctx, p, "t1", keyID, pin, pan, 3, enc); err != nil {
		t.Errorf("verify format 3 failed: %v", err)
	}
}

// TestPINBlockTranslation tests PIN block translation between two keys.
func TestPINBlockTranslation(t *testing.T) {
	pin := "4321"
	pan := "5399987654321098"
	p, _ := hsm.DefaultRegistry().Create("software", map[string]string{})
	defer p.Close()

	ctx := context.Background()
	srcKey, _ := p.GenerateKey(ctx, "t1", hsm.PurposePINBlock, "AES-256")
	dstKey, _ := p.GenerateKey(ctx, "t1", hsm.PurposePINBlock, "AES-256")

	srcEnc, _ := hsm.FormatPINBlockForStorage(ctx, p, "t1", srcKey, pin, pan, 0)

	translated, err := p.TranslatePINBlock(ctx, "t1", hsm.PINBlockParams{
		Format:       0,
		PAN:          pan,
		EncryptedPIN: srcEnc,
		KeyID:        srcKey,
	}, dstKey)
	if err != nil {
		t.Fatalf("translate failed: %v", err)
	}

	// Verify under destination key
	if err := hsm.VerifyClearPIN(ctx, p, "t1", dstKey, pin, pan, 0, translated); err != nil {
		t.Errorf("verify translated block failed: %v", err)
	}
}

// TestMACGeneration verifies AES-CMAC and HMAC-SHA256 MAC operations.
func TestMACGeneration(t *testing.T) {
	p, _ := hsm.DefaultRegistry().Create("software", map[string]string{})
	defer p.Close()

	ctx := context.Background()
	keyID, _ := p.GenerateKey(ctx, "t1", hsm.PurposeMAC, "AES-256")

	data := []byte("transaction-payload")
	mac, err := p.GenerateMAC(ctx, "t1", hsm.MACParams{Data: data, KeyID: keyID})
	if err != nil {
		t.Fatalf("mac generation failed: %v", err)
	}
	if len(mac) == 0 {
		t.Error("MAC is empty")
	}

	// Verify same MAC
	if err := p.VerifyMAC(ctx, "t1", hsm.MACParams{Data: data, KeyID: keyID, MAC: mac}); err != nil {
		t.Errorf("mac verification failed: %v", err)
	}

	// Verify tampered data fails
	if err := p.VerifyMAC(ctx, "t1", hsm.MACParams{Data: []byte("tampered"), KeyID: keyID, MAC: mac}); err != hsm.ErrMACVerification {
		t.Errorf("expected mac verification failure, got %v", err)
	}
}

// TestKeyRotation verifies key rotation generates a new key and re-encrypts data.
func TestKeyRotation(t *testing.T) {
	p, _ := hsm.DefaultRegistry().Create("software", map[string]string{})
	defer p.Close()

	ctx := context.Background()
	oldKey, _ := p.GenerateKey(ctx, "t1", hsm.PurposePINBlock, "AES-256")
	plain := []byte("sensitive-data")
	oldCipher, _ := p.Encrypt(ctx, "t1", oldKey, plain)

	newKey, reencrypt, err := p.RotateKey(ctx, "t1", oldKey)
	if err != nil {
		t.Fatalf("rotate failed: %v", err)
	}
	if newKey == "" {
		t.Fatal("newKey is empty")
	}

	newCipher, err := reencrypt(oldCipher)
	if err != nil {
		t.Fatalf("reencrypt failed: %v", err)
	}

	dec, err := p.Decrypt(ctx, "t1", newKey, newCipher)
	if err != nil {
		t.Fatalf("decrypt after rotation failed: %v", err)
	}
	if string(dec) != string(plain) {
		t.Errorf("rotation data mismatch: got %q want %q", dec, plain)
	}
}

// TestFailClosed503 verifies that when the HSM is unavailable, protected
// endpoints return 503.
func TestFailClosed503(t *testing.T) {
	// Simulate HSM unavailable by forcing a bad config
	os.Setenv("HSM_PROVIDER", "software")
	os.Setenv("HSM_SOFTWARE_KEK", "bad")
	// Reset singleton so next getHSM() re-initializes
	hsmOnce = sync.Once{}
	hsmInitErr = nil
	hsmProvider = nil

	req := httptest.NewRequest("POST", "/v1/cards/pin-gen", strings.NewReader(`{"card_id":"test"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "test-tenant")
	// Simulate JWT claims in context to bypass tenant enforcement
	ctx := context.WithValue(req.Context(), "jwt_claims", map[string]interface{}{"tenant": "test-tenant"})
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	pinGenHandler(w, req)
	if w.Code != 503 {
		t.Errorf("expected 503 when HSM unavailable, got %d body=%s", w.Code, w.Body.String())
	}
}

// TestValidatePINPolicy verifies PIN policy enforcement.
func TestValidatePINPolicy(t *testing.T) {
	tests := []struct {
		pin   string
		valid bool
	}{
		{"1357", true},
		{"246802", true},
		{"12", false},    // too short
		{"1111", false},  // all same
		{"12345", false}, // sequential
		{"54321", false}, // sequential desc
		{"abc", false},   // non-numeric
	}
	for _, tc := range tests {
		err := hsm.ValidatePINPolicy(tc.pin)
		if tc.valid && err != nil {
			t.Errorf("PIN %q should be valid, got %v", tc.pin, err)
		}
		if !tc.valid && err == nil {
			t.Errorf("PIN %q should be invalid", tc.pin)
		}
	}
}

// TestSecureRandomPIN verifies PIN generation.
func TestSecureRandomPIN(t *testing.T) {
	pin, err := hsm.SecureRandomPIN(4)
	if err != nil {
		t.Fatalf("random PIN failed: %v", err)
	}
	if len(pin) != 4 {
		t.Errorf("expected 4 digits, got %d", len(pin))
	}
	if err := hsm.ValidatePINPolicy(pin); err != nil {
		t.Errorf("generated PIN failed policy: %v", err)
	}
}

// TestCardActionHandler validates card state transitions.
func TestCardActionHandler(t *testing.T) {
	tests := []struct {
		action, status string
		wantValid      bool
	}{
		{"activate", "inactive", true},
		{"activate", "active", false},
		{"block", "active", true},
		{"block", "inactive", false},
		{"unblock", "blocked", true},
		{"replace", "cancelled", false},
	}
	for _, tc := range tests {
		got := validateCardAction(tc.action, tc.status)
		if got != tc.wantValid {
			t.Errorf("validateCardAction(%q, %q) = %v, want %v", tc.action, tc.status, got, tc.wantValid)
		}
	}
}

// TestPINVerifyHandlerWithoutDB verifies the 503 when DB is unavailable.
func TestPINVerifyHandlerWithoutDB(t *testing.T) {
	// Ensure no DB
	oldDB := db
	db = nil
	defer func() { db = oldDB }()

	body, _ := json.Marshal(map[string]string{"card_id": "c1", "pin": "1234"})
	req := httptest.NewRequest("POST", "/v1/cards/pin-verify", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "test-tenant")
	ctx := context.WithValue(req.Context(), "jwt_claims", map[string]interface{}{"tenant": "test-tenant"})
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	pinVerifyHandler(w, req)
	if w.Code != 503 {
		t.Errorf("expected 503 when DB unavailable, got %d", w.Code)
	}
}
