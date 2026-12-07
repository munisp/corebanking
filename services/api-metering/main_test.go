package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandleHealthz(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	handleHealthz(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var body map[string]interface{}
	json.NewDecoder(w.Body).Decode(&body)
	if body["service"] != "api-metering" {
		t.Fatalf("expected service=api-metering, got %v", body["service"])
	}
}

func TestHandleReadyWithoutDB(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	w := httptest.NewRecorder()
	handleReady(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200 when db is nil, got %d", w.Code)
	}
}

func TestTenantScopeMiddlewareBlocksMissingTenant(t *testing.T) {
	handler := tenantScopeMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/metering/usage", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != 403 {
		t.Fatalf("expected 403 for missing tenant, got %d", w.Code)
	}
}

func TestTenantScopeMiddlewareAllowsHealth(t *testing.T) {
	handler := tenantScopeMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	})
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200 for healthz, got %d", w.Code)
	}
}

func TestHashBody(t *testing.T) {
	h1 := hashBody([]byte("test"))
	h2 := hashBody([]byte("test"))
	h3 := hashBody([]byte("different"))
	if h1 != h2 {
		t.Fatal("same body should produce same hash")
	}
	if h1 == h3 {
		t.Fatal("different body should produce different hash")
	}
}

func TestIdempotencyMiddlewareNoKey(t *testing.T) {
	handler := idempotencyMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		w.Write([]byte(`{"ok":true}`))
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/metering/usage", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != 201 {
		t.Fatalf("expected 201, got %d", w.Code)
	}
}

func TestIdempotencyMiddlewareMissingTenant(t *testing.T) {
	handler := idempotencyMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/metering/usage", nil)
	req.Header.Set("Idempotency-Key", "test-key-123")
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != 403 {
		t.Fatalf("expected 403 for missing tenant, got %d", w.Code)
	}
}

func TestHandleUsageMissingTenant(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/v1/metering/usage", nil)
	w := httptest.NewRecorder()
	handleUsage(w, req)
	if w.Code != 403 {
		t.Fatalf("expected 403, got %d", w.Code)
	}
}

func TestHandleIngestMissingTenant(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/metering/usage", nil)
	w := httptest.NewRecorder()
	handleIngest(w, req)
	if w.Code != 403 {
		t.Fatalf("expected 403, got %d", w.Code)
	}
}

func TestHandleIngestInvalidJSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/metering/usage", bytes.NewReader([]byte("not json")))
	req.Header.Set("X-Tenant-ID", "tenant-1")
	w := httptest.NewRecorder()
	handleIngest(w, req)
	if w.Code != 400 {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestHandleIngestMissingQuantity(t *testing.T) {
	body, _ := json.Marshal(map[string]string{"metric": "api_calls"})
	req := httptest.NewRequest(http.MethodPost, "/v1/metering/usage", bytes.NewReader(body))
	req.Header.Set("X-Tenant-ID", "tenant-1")
	w := httptest.NewRecorder()
	handleIngest(w, req)
	if w.Code != 400 {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestHandleQuotasMissingTenant(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/v1/metering/quotas", nil)
	w := httptest.NewRecorder()
	handleQuotas(w, req)
	if w.Code != 403 {
		t.Fatalf("expected 403, got %d", w.Code)
	}
}

func TestHandleStatsMissingTenant(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/v1/metering/stats", nil)
	w := httptest.NewRecorder()
	handleStats(w, req)
	if w.Code != 403 {
		t.Fatalf("expected 403, got %d", w.Code)
	}
}

func TestCorsMiddleware(t *testing.T) {
	handler := corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	req := httptest.NewRequest(http.MethodOptions, "/v1/metering/usage", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 204 {
		t.Fatalf("expected 204 for OPTIONS, got %d", w.Code)
	}
}
