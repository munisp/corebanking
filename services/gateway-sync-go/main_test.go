package main

import (
	"encoding/json"
	"testing"
)

func TestDesiredPluginsAPIKeyCreated(t *testing.T) {
	ev := consumerEvent{EventType: "apikey.created", Payload: map[string]interface{}{"api_key": "secret-key-123"}}
	p, err := desiredPlugins(ev)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ka, ok := p["key-auth"].(map[string]interface{})
	if !ok || ka["key"] != "secret-key-123" {
		t.Fatalf("key-auth plugin wrong: %v", p)
	}
}

func TestDesiredPluginsAPIKeyMissing(t *testing.T) {
	ev := consumerEvent{EventType: "apikey.created", Payload: map[string]interface{}{}}
	if _, err := desiredPlugins(ev); err == nil {
		t.Fatal("expected error for missing api_key")
	}
}

func TestDesiredPluginsIPWhitelist(t *testing.T) {
	ev := consumerEvent{EventType: "ip_whitelist.updated", Payload: map[string]interface{}{"ips": []interface{}{"10.0.0.1", "10.0.0.2"}}}
	p, err := desiredPlugins(ev)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ipr, ok := p["ip-restriction"].(map[string]interface{})
	if !ok {
		t.Fatalf("ip-restriction missing: %v", p)
	}
	wl := ipr["whitelist"].([]string)
	if len(wl) != 2 || wl[0] != "10.0.0.1" {
		t.Fatalf("whitelist wrong: %v", wl)
	}
}

func TestDesiredPluginsRateLimit(t *testing.T) {
	ev := consumerEvent{EventType: "ratelimit.changed", Payload: map[string]interface{}{"count": float64(100), "time_window": float64(60)}}
	p, err := desiredPlugins(ev)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	lc, ok := p["limit-count"].(map[string]interface{})
	if !ok || lc["count"] != 100 || lc["time_window"] != 60 || lc["rejected_code"] != 429 {
		t.Fatalf("limit-count wrong: %v", p)
	}
}

func TestDesiredPluginsRateLimitInvalid(t *testing.T) {
	ev := consumerEvent{EventType: "ratelimit.changed", Payload: map[string]interface{}{"count": float64(0)}}
	if _, err := desiredPlugins(ev); err == nil {
		t.Fatal("expected error for non-positive count")
	}
}

func TestDesiredPluginsUnknownType(t *testing.T) {
	ev := consumerEvent{EventType: "bogus", Payload: map[string]interface{}{}}
	if _, err := desiredPlugins(ev); err == nil {
		t.Fatal("expected error for unknown event_type")
	}
}

func TestPluginDrifts(t *testing.T) {
	if d := pluginDrifts("c1", nil, nil); d != nil {
		t.Fatalf("expected no drift, got %v", d)
	}
	if d := pluginDrifts("c1", nil, map[string]interface{}{"key-auth": true}); d == nil {
		t.Fatal("expected drift: present-but-deleted")
	}
	if d := pluginDrifts("c1", map[string]interface{}{"key-auth": map[string]interface{}{}}, nil); d == nil {
		t.Fatal("expected drift: missing from APISIX")
	}
	d := pluginDrifts("c1", map[string]interface{}{"key-auth": map[string]interface{}{}, "limit-count": map[string]interface{}{}}, map[string]interface{}{"key-auth": true})
	if d == nil || d.Detail != "missing plugins: limit-count" {
		t.Fatalf("expected missing-plugin drift, got %v", d)
	}
	if d := pluginDrifts("c1", map[string]interface{}{"key-auth": map[string]interface{}{}}, map[string]interface{}{"key-auth": true}); d != nil {
		t.Fatalf("expected no drift, got %v", d)
	}
}

func TestHashKeyDeterministic(t *testing.T) {
	h1 := hashKey("abc")
	h2 := hashKey("abc")
	if h1 != h2 || h1 == "abc" || h1 == "" {
		t.Fatalf("hashKey broken: %q %q", h1, h2)
	}
}

func TestTenantFromClaims(t *testing.T) {
	if got := tenantFromClaims(map[string]interface{}{"tenant_id": "t1"}); got != "t1" {
		t.Fatalf("tenant_id: %q", got)
	}
	if got := tenantFromClaims(map[string]interface{}{"sub": "u1"}); got != "" {
		t.Fatalf("expected empty tenant, got %q", got)
	}
}

func TestEventJSONShape(t *testing.T) {
	raw := `{"event_id":"e1","event_type":"apikey.created","consumer":"merchant_42","tenant_id":"t1","payload":{"api_key":"k"}}`
	var ev consumerEvent
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if ev.EventID != "e1" || ev.Consumer != "merchant_42" || ev.TenantID != "t1" {
		t.Fatalf("wrong parse: %+v", ev)
	}
}
