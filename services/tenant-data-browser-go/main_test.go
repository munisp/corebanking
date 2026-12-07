package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResourceAllowlistComplete(t *testing.T) {
	want := []string{
		"agent-banking-agents", "agri-esg-impact", "aml-alerts", "audit-trail",
		"billing-accounts", "customer-approvals", "efass-returns", "escrow-documents",
		"esusu-groups", "fx-trades", "gl-accounts", "regulatory-reports",
		"sw-cache-strategies", "tenant-feature-flags", "tenants", "virtual-accounts",
	}
	if len(resourceTables) != len(want) {
		t.Fatalf("allowlist size %d, want %d", len(resourceTables), len(want))
	}
	for _, r := range want {
		if _, ok := resourceTables[r]; !ok {
			t.Errorf("missing resource %s", r)
		}
	}
}

func TestResourceTableNamesQuoted(t *testing.T) {
	for r, tbl := range resourceTables {
		if !strings.HasPrefix(tbl, `"`) || !strings.HasSuffix(tbl, `"`) {
			t.Errorf("resource %s table %q not quoted", r, tbl)
		}
		if strings.ContainsAny(strings.Trim(tbl, `"`), `"';-- `) {
			t.Errorf("resource %s table %q contains unsafe characters", r, tbl)
		}
	}
}

func TestIdentRe(t *testing.T) {
	valid := []string{"tenant-1", "abc123", "T_42"}
	for _, v := range valid {
		if !identRe.MatchString(v) {
			t.Errorf("expected valid: %s", v)
		}
	}
	invalid := []string{"", "a b", `x" OR 1=1 --`, strings.Repeat("a", 65), "ten;ant"}
	for _, v := range invalid {
		if identRe.MatchString(v) {
			t.Errorf("expected invalid: %q", v)
		}
	}
}

func TestClampLimit(t *testing.T) {
	cases := map[string]int{"": 50, "10": 10, "0": 50, "-5": 50, "abc": 50, "10000": 500, "500": 500}
	for in, want := range cases {
		if got := clampLimit(in); got != want {
			t.Errorf("clampLimit(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestTenantGuardMissingHeader(t *testing.T) {
	s := &server{}
	h := s.tenantGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("handler should not run without tenant")
	}))
	req := httptest.NewRequest("GET", "/api/db/tenants", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("want 400, got %d", rec.Code)
	}
}

func TestTenantGuardInvalidHeader(t *testing.T) {
	s := &server{}
	h := s.tenantGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("handler should not run with invalid tenant")
	}))
	req := httptest.NewRequest("GET", "/api/db/tenants", nil)
	req.Header.Set("X-Tenant-ID", `bad"; DROP TABLE tenants; --`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("want 400, got %d", rec.Code)
	}
}

func TestTenantGuardValid(t *testing.T) {
	s := &server{}
	called := false
	h := s.tenantGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true }))
	req := httptest.NewRequest("GET", "/api/db/tenants", nil)
	req.Header.Set("X-Tenant-ID", "tenant-abc")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !called {
		t.Fatal("handler should run with valid tenant")
	}
}

func TestWriteErrorShape(t *testing.T) {
	rec := httptest.NewRecorder()
	writeError(rec, 503, "database error")
	if rec.Code != 503 {
		t.Fatalf("want 503, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"error":"database error"`) {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}
