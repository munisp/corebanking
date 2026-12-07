package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestEFASSTypesEndpoint(t *testing.T) {
	req := httptest.NewRequest("GET", "/v1/efass/types", nil)
	w := httptest.NewRecorder()
	handleEFASSTypes(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var body map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &body)
	if body["count"] == nil {
		t.Fatal("expected count in response")
	}
	if int(body["count"].(float64)) == 0 {
		t.Fatal("expected non-zero return types")
	}
}

func TestEFASSValidateValidMPR(t *testing.T) {
	payload := map[string]interface{}{
		"bank_code":              "054",
		"reporting_period":       "2026-01",
		"total_assets":           1000000000,
		"total_liabilities":      800000000,
		"total_equity":           200000000,
		"tier_1_capital":         150000000,
		"tier_2_capital":         50000000,
		"risk_weighted_assets":   700000000,
		"car_ratio":              28.5,
		"liquidity_ratio":        45.0,
		"npl_ratio":              3.2,
		"cost_to_income":         55.0,
		"return_status":          "draft",
	}
	body, _ := json.Marshal(map[string]interface{}{
		"return_type": "MPR",
		"payload":     payload,
	})
	req := httptest.NewRequest("POST", "/v1/efass/validate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handleEFASSValidate(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200 for valid payload, got %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["valid"] != true {
		t.Fatalf("expected valid=true, got %v", resp["valid"])
	}
}

func TestEFASSValidateMissingRequiredField(t *testing.T) {
	payload := map[string]interface{}{
		"bank_code":        "054",
		"reporting_period": "2026-01",
		// missing total_assets
	}
	body, _ := json.Marshal(map[string]interface{}{
		"return_type": "MPR",
		"payload":     payload,
	})
	req := httptest.NewRequest("POST", "/v1/efass/validate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handleEFASSValidate(w, req)
	if w.Code != 422 {
		t.Fatalf("expected 422 for missing field, got %d", w.Code)
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["valid"] != false {
		t.Fatal("expected valid=false")
	}
	errs := resp["errors"].([]interface{})
	found := false
	for _, e := range errs {
		m := e.(map[string]interface{})
		if m["field"] == "total_assets" && m["code"] == "REQUIRED" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected REQUIRED error for total_assets, got %v", errs)
	}
}

func TestEFASSValidateInvalidBankCodePattern(t *testing.T) {
	payload := map[string]interface{}{
		"bank_code":        "ABC", // not digits
		"reporting_period": "2026-01",
		"total_assets":     1000000,
		"total_liabilities": 800000,
		"total_equity":     200000,
		"tier_1_capital":   150000,
		"tier_2_capital":   50000,
		"risk_weighted_assets": 700000,
		"car_ratio":        28.5,
		"liquidity_ratio":  45.0,
		"npl_ratio":        3.2,
		"cost_to_income":   55.0,
		"return_status":    "draft",
	}
	body, _ := json.Marshal(map[string]interface{}{
		"return_type": "MPR",
		"payload":     payload,
	})
	req := httptest.NewRequest("POST", "/v1/efass/validate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handleEFASSValidate(w, req)
	if w.Code != 422 {
		t.Fatalf("expected 422 for invalid bank_code, got %d", w.Code)
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	errs := resp["errors"].([]interface{})
	found := false
	for _, e := range errs {
		m := e.(map[string]interface{})
		if m["field"] == "bank_code" && m["code"] == "PATTERN" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected PATTERN error for bank_code, got %v", errs)
	}
}

func TestEFASSValidateOutOfRangeValue(t *testing.T) {
	payload := map[string]interface{}{
		"bank_code":        "054",
		"reporting_period": "2026-01",
		"total_assets":     1000000,
		"total_liabilities": 800000,
		"total_equity":     200000,
		"tier_1_capital":   150000,
		"tier_2_capital":   50000,
		"risk_weighted_assets": 700000,
		"car_ratio":        150.0, // exceeds max 100
		"liquidity_ratio":  45.0,
		"npl_ratio":        3.2,
		"cost_to_income":   55.0,
		"return_status":    "draft",
	}
	body, _ := json.Marshal(map[string]interface{}{
		"return_type": "MPR",
		"payload":     payload,
	})
	req := httptest.NewRequest("POST", "/v1/efass/validate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handleEFASSValidate(w, req)
	if w.Code != 422 {
		t.Fatalf("expected 422 for out-of-range value, got %d", w.Code)
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	errs := resp["errors"].([]interface{})
	found := false
	for _, e := range errs {
		m := e.(map[string]interface{})
		if m["field"] == "car_ratio" && m["code"] == "MAX_VALUE" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected MAX_VALUE error for car_ratio, got %v", errs)
	}
}

func TestEFASSValidateInvalidEnum(t *testing.T) {
	payload := map[string]interface{}{
		"bank_code":        "054",
		"reporting_period": "2026-01",
		"total_assets":     1000000,
		"total_liabilities": 800000,
		"total_equity":     200000,
		"tier_1_capital":   150000,
		"tier_2_capital":   50000,
		"risk_weighted_assets": 700000,
		"car_ratio":        28.5,
		"liquidity_ratio":  45.0,
		"npl_ratio":        3.2,
		"cost_to_income":   55.0,
		"return_status":    "invalid_status",
	}
	body, _ := json.Marshal(map[string]interface{}{
		"return_type": "MPR",
		"payload":     payload,
	})
	req := httptest.NewRequest("POST", "/v1/efass/validate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handleEFASSValidate(w, req)
	if w.Code != 422 {
		t.Fatalf("expected 422 for invalid enum, got %d", w.Code)
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	errs := resp["errors"].([]interface{})
	found := false
	for _, e := range errs {
		m := e.(map[string]interface{})
		if m["field"] == "return_status" && m["code"] == "INVALID_ENUM" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected INVALID_ENUM error for return_status, got %v", errs)
	}
}

func TestEFASSSubmitSandbox(t *testing.T) {
	resetEFASSGateway()
	os.Setenv("EFASS_GATEWAY_MODE", "sandbox")
	payload := map[string]interface{}{
		"bank_code":        "054",
		"reporting_period": "2026-01",
		"total_assets":     1000000,
		"total_liabilities": 800000,
		"total_equity":     200000,
		"tier_1_capital":   150000,
		"tier_2_capital":   50000,
		"risk_weighted_assets": 700000,
		"car_ratio":        28.5,
		"liquidity_ratio":  45.0,
		"npl_ratio":        3.2,
		"cost_to_income":   55.0,
		"return_status":    "draft",
	}
	body, _ := json.Marshal(map[string]interface{}{
		"return_type":  "MPR",
		"period":       "2026-01",
		"bank_code":    "054",
		"payload":      payload,
		"submitted_by": "test-user",
	})
	req := httptest.NewRequest("POST", "/v1/efass/submit", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "tenant-001")
	w := httptest.NewRecorder()
	handleEFASSSubmit(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200 for sandbox submit, got %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["success"] != true {
		t.Fatalf("expected success=true, got %v", resp)
	}
	if !strings.HasPrefix(resp["gateway_ref"].(string), "EFASS-SANDBOX-MPR-") {
		t.Fatalf("expected sandbox ref prefix, got %s", resp["gateway_ref"])
	}
}

func TestEFASSSubmitMissingTenant(t *testing.T) {
	payload := map[string]interface{}{
		"bank_code":        "054",
		"reporting_period": "2026-01",
		"total_assets":     1000000,
		"total_liabilities": 800000,
		"total_equity":     200000,
		"tier_1_capital":   150000,
		"tier_2_capital":   50000,
		"risk_weighted_assets": 700000,
		"car_ratio":        28.5,
		"liquidity_ratio":  45.0,
		"npl_ratio":        3.2,
		"cost_to_income":   55.0,
		"return_status":    "draft",
	}
	body, _ := json.Marshal(map[string]interface{}{
		"return_type": "MPR",
		"period":      "2026-01",
		"bank_code":   "054",
		"payload":     payload,
	})
	req := httptest.NewRequest("POST", "/v1/efass/submit", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	// No X-Tenant-ID header
	w := httptest.NewRecorder()
	handleEFASSSubmit(w, req)
	if w.Code != 403 {
		t.Fatalf("expected 403 for missing tenant, got %d", w.Code)
	}
}

func TestEFASSSubmitValidationFailure(t *testing.T) {
	resetEFASSGateway()
	os.Setenv("EFASS_GATEWAY_MODE", "sandbox")
	payload := map[string]interface{}{
		"bank_code":        "054",
		"reporting_period": "2026-01",
		// missing required fields
	}
	body, _ := json.Marshal(map[string]interface{}{
		"return_type": "MPR",
		"period":      "2026-01",
		"bank_code":   "054",
		"payload":     payload,
	})
	req := httptest.NewRequest("POST", "/v1/efass/submit", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "tenant-001")
	w := httptest.NewRecorder()
	handleEFASSSubmit(w, req)
	if w.Code != 422 {
		t.Fatalf("expected 422 for validation failure, got %d: %s", w.Code, w.Body.String())
	}
}

func TestEFASSGatewayHealth(t *testing.T) {
	resetEFASSGateway()
	os.Setenv("EFASS_GATEWAY_MODE", "sandbox")
	req := httptest.NewRequest("GET", "/v1/efass/gateway-health", nil)
	w := httptest.NewRecorder()
	handleEFASSGatewayHealth(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["mode"] != "sandbox" {
		t.Fatalf("expected sandbox mode, got %v", resp["mode"])
	}
	if resp["reachable"] != true {
		t.Fatal("expected reachable=true")
	}
}

func TestEFASSValidateUnknownReturnType(t *testing.T) {
	payload := map[string]interface{}{"bank_code": "054"}
	body, _ := json.Marshal(map[string]interface{}{
		"return_type": "UNKNOWN",
		"payload":     payload,
	})
	req := httptest.NewRequest("POST", "/v1/efass/validate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handleEFASSValidate(w, req)
	if w.Code != 422 {
		t.Fatalf("expected 422 for unknown type, got %d", w.Code)
	}
	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	errs := resp["errors"].([]interface{})
	if len(errs) == 0 {
		t.Fatal("expected errors for unknown return type")
	}
	m := errs[0].(map[string]interface{})
	if m["code"] != "UNKNOWN_TYPE" {
		t.Fatalf("expected UNKNOWN_TYPE error, got %v", m)
	}
}
