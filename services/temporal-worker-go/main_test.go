package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthzEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	healthzHandler(w, req)
	if w.Code != 200 {
		t.Errorf("healthz returned %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "healthy") {
		t.Error("missing healthy status")
	}
}

func TestReadyzEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/readyz", nil)
	w := httptest.NewRecorder()
	readyzHandler(w, req)
	if w.Code != 503 {
		t.Errorf("readyz without DB returned %d, want 503", w.Code)
	}
}

func TestLivezEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/livez", nil)
	w := httptest.NewRecorder()
	livezHandler(w, req)
	if w.Code != 200 {
		t.Errorf("livez returned %d", w.Code)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	metricsHandler(w, req)
	if w.Code != 200 {
		t.Errorf("metrics returned %d", w.Code)
	}
}

func TestListWorkflows(t *testing.T) {
	req := httptest.NewRequest("GET", "/workflows", nil)
	w := httptest.NewRecorder()
	listActivitiesHandler(w, req)
	if w.Code != 200 {
		t.Errorf("listActivitiesHandler returned %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "AccountOpeningWorkflow") {
		t.Error("missing AccountOpeningWorkflow")
	}
}
