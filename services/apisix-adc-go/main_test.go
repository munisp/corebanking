package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func validCfg() *Config {
	return &Config{
		Version: "1",
		Services: []Service{{
			ID: "core-svc",
			Upstream: Upstream{Type: "roundrobin",
				Nodes: map[string]int{"core-svc:8080": 1}},
			Plugins: map[string]interface{}{"prometheus": map[string]interface{}{}},
		}},
		Routes: []Route{{
			ID: "core-accounts", URI: "/v1/accounts/*",
			Methods: []string{"GET", "POST"}, Service: "core-svc",
			Plugins: map[string]interface{}{
				"jwt-auth":    map[string]interface{}{},
				"limit-count": map[string]interface{}{"count": 100, "time_window": 60},
			},
		}},
	}
}

func TestLintValid(t *testing.T) {
	if errs := lint(validCfg()); len(errs) != 0 {
		t.Fatalf("expected clean lint, got %v", errs)
	}
}

func TestLintBadURIAndMethod(t *testing.T) {
	c := validCfg()
	c.Routes[0].URI = "http://evil.example.com/x"
	c.Routes[0].Methods = []string{"TELEPORT"}
	errs := lint(c)
	if len(errs) < 2 {
		t.Fatalf("expected >=2 errors, got %v", errs)
	}
}

func TestLintDuplicateAndMissingService(t *testing.T) {
	c := validCfg()
	c.Routes = append(c.Routes, c.Routes[0]) // duplicate id
	c.Routes[1].Service = "ghost-svc"
	errs := lint(c)
	joined := ""
	for _, e := range errs {
		joined += e.Error() + ";"
	}
	if !strings.Contains(joined, "duplicate id") || !strings.Contains(joined, "not declared") {
		t.Fatalf("missing expected errors: %v", errs)
	}
}

func TestLintPluginAllowlist(t *testing.T) {
	c := validCfg()
	c.Routes[0].Plugins["grpc-transcode"] = map[string]interface{}{}
	c.Routes[0].Plugins["evil-plugin"] = map[string]interface{}{}
	// W40 plugins must be allowed
	c.Routes[0].Plugins["openid-connect"] = map[string]interface{}{}
	c.Routes[0].Plugins["request-validation"] = map[string]interface{}{}
	c.Routes[0].Plugins["http-logger"] = map[string]interface{}{}
	errs := lint(c)
	joined := ""
	for _, e := range errs {
		joined += e.Error() + ";"
	}
	if !strings.Contains(joined, "disabled for 54Bank") || !strings.Contains(joined, "not in allowlist") {
		t.Fatalf("expected allowlist errors, got %v", errs)
	}
}

func TestLintUpstreamRules(t *testing.T) {
	c := validCfg()
	c.Services[0].Upstream.Type = "magic"
	c.Services[0].Upstream.Nodes = map[string]int{"no-port": 0}
	errs := lint(c)
	joined := ""
	for _, e := range errs {
		joined += e.Error() + ";"
	}
	if !strings.Contains(joined, "roundrobin|chash|least_conn") ||
		!strings.Contains(joined, "host:port") ||
		!strings.Contains(joined, "out of range") {
		t.Fatalf("expected upstream errors, got %v", errs)
	}
}

func TestResolveEnv(t *testing.T) {
	os.Setenv("ADC_TEST_SECRET", "s3cret")
	defer os.Unsetenv("ADC_TEST_SECRET")
	in := map[string]interface{}{
		"key-auth": map[string]interface{}{"key": "env:ADC_TEST_SECRET"},
		"plain":    "value",
	}
	out, err := resolveEnv(in, "route r")
	if err != nil {
		t.Fatal(err)
	}
	got := out.(map[string]interface{})["key-auth"].(map[string]interface{})["key"]
	if got != "s3cret" {
		t.Fatalf("env not resolved: %v", got)
	}
	if _, err := resolveEnv(map[string]interface{}{"x": "env:ADC_MISSING_VAR"}, "r"); err == nil {
		t.Fatal("expected fail-closed error for missing env var")
	}
}

func TestPlanDiff(t *testing.T) {
	desired := map[string]interface{}{
		"a": map[string]string{"id": "a"},
		"b": map[string]string{"id": "b", "v": "2"},
	}
	liveB, _ := json.Marshal(map[string]interface{}{"id": "b", "v": "1", "create_time": 123})
	liveC, _ := json.Marshal(map[string]interface{}{"id": "c"})
	live := map[string]json.RawMessage{"b": liveB, "c": liveC}
	ops := planDiff("route", desired, live, true)
	var verbs []string
	for _, o := range ops {
		verbs = append(verbs, o.Verb+":"+o.ID)
	}
	joined := strings.Join(verbs, ",")
	if !strings.Contains(joined, "create:a") || !strings.Contains(joined, "update:b") || !strings.Contains(joined, "delete:c") {
		t.Fatalf("bad plan: %v", verbs)
	}
	// converged: b updated to match
	liveA, _ := json.Marshal(map[string]interface{}{"id": "a"})
	live["a"] = liveA
	liveB2, _ := json.Marshal(map[string]interface{}{"id": "b", "v": "2", "update_time": 9})
	live["b"] = liveB2
	delete(live, "c")
	if ops := planDiff("route", desired, live, true); len(ops) != 0 {
		t.Fatalf("expected converged, got %v", ops)
	}
}

func TestYAMLLiteRoundTrip(t *testing.T) {
	src := `
version: "1"
services:
  - id: core-svc
    upstream:
      type: roundrobin
      nodes:
        "core-svc:8080": 1
    plugins:
      prometheus: {}
routes:
  - id: core-accounts
    uri: /v1/accounts/*
    methods: [GET, POST]
    service_id: core-svc
    plugins:
      jwt-auth: {}
      limit-count: {count: 100, time_window: 60}
`
	c, err := parseYAMLLite(src)
	if err != nil {
		t.Fatal(err)
	}
	if c.Version != "1" || len(c.Services) != 1 || len(c.Routes) != 1 {
		t.Fatalf("bad parse: %+v", c)
	}
	if c.Services[0].Upstream.Nodes["core-svc:8080"] != 1 {
		t.Fatalf("nodes not parsed: %+v", c.Services[0].Upstream)
	}
	if c.Routes[0].Methods[1] != "POST" || c.Routes[0].Service != "core-svc" {
		t.Fatalf("route fields: %+v", c.Routes[0])
	}
	lc := c.Routes[0].Plugins["limit-count"].(map[string]interface{})
	if lc["count"] != 100 {
		t.Fatalf("flow map parse: %v", lc)
	}
	if errs := lint(c); len(errs) != 0 {
		t.Fatalf("parsed config should lint clean: %v", errs)
	}
}

func TestYAMLLiteRejectsGarbage(t *testing.T) {
	if _, err := parseYAMLLite("routes:\n\t- id: x\n"); err == nil {
		t.Fatal("tabs must be rejected")
	}
	if _, err := parseYAMLLite("version: 1\nroutes: 42\n"); err == nil {
		t.Fatal("non-list routes must be rejected")
	}
}
