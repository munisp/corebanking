package main

import (
	"net/http/httptest"
	"strings"
	"testing"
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

func TestTenantID(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	if tenantID(req) != "default" {
		t.Error("expected default tenant")
	}
	req.Header.Set("X-Tenant-ID", "t1")
	if tenantID(req) != "t1" {
		t.Error("expected t1 tenant")
	}
}
