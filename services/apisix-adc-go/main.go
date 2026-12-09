// Command apisix-adc is a lightweight APISIX declarative-config (ADC) tool for
// 54Bank's GitOps gateway pipeline: low-cardinality gateway configuration
// (services, routes, upstreams, plugin metadata) lives in git as declarative
// YAML files; this tool lints them, diffs them against a live APISIX Admin API,
// and syncs them idempotently.
//
// High-cardinality consumers are NOT managed here — they flow through
// gateway-sync-go (W38, Kafka CDC). This tool deliberately refuses to touch
// consumers so the two planes never fight.
//
// Subcommands:
//
//	apisix-adc lint  -f routes.yaml [-f more.yaml]   validate only (CI gate)
//	apisix-adc diff  -f routes.yaml                  show create/update/delete plan
//	apisix-adc sync  -f routes.yaml [--prune]        apply; --prune deletes
//	                                                 APISIX resources tagged
//	                                                 adc-managed that are absent
//	                                                 from the files
//
// Guarantees:
//   - Fail-closed: lint errors exit non-zero; sync aborts entirely if ANY file
//     fails lint (never applies a partial plan).
//   - Idempotent: sync computes a semantic diff and only sends the delta;
//     re-running a converged sync is a no-op.
//   - No secrets in config: any plugin config value of the form
//     "env:VAR_NAME" is resolved from the environment at runtime; a missing
//     variable is a lint error, never a silent empty string.
//   - Label-scoped pruning: --prune only ever deletes resources carrying the
//     label adc-managed=true, so hand-created or consumer-plane resources are
//     untouchable.
//
// Env: APISIX_ADMIN_URL (default http://localhost:9180), APISIX_ADMIN_KEY
// (required for diff/sync; lint is fully offline).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Declarative config model
// ---------------------------------------------------------------------------

// Route is one APISIX route as declared in git.
type Route struct {
	ID       string                 `json:"id" yaml:"id"`
	URI      string                 `json:"uri" yaml:"uri"`
	Methods  []string               `json:"methods,omitempty" yaml:"methods"`
	Hosts    []string               `json:"hosts,omitempty" yaml:"hosts"`
	Service  string                 `json:"service_id,omitempty" yaml:"service_id"`
	Upstream *Upstream              `json:"upstream,omitempty" yaml:"upstream"`
	Plugins  map[string]interface{} `json:"plugins,omitempty" yaml:"plugins"`
	Labels   map[string]string      `json:"labels,omitempty" yaml:"labels"`
	Enable   *bool                  `json:"enable_websocket,omitempty" yaml:"enable_websocket"`
	Desc     string                 `json:"desc,omitempty" yaml:"desc"`
}

// Service is one APISIX service (shared upstream + plugins for routes).
type Service struct {
	ID       string                 `json:"id" yaml:"id"`
	Upstream Upstream               `json:"upstream" yaml:"upstream"`
	Plugins  map[string]interface{} `json:"plugins,omitempty" yaml:"plugins"`
	Labels   map[string]string      `json:"labels,omitempty" yaml:"labels"`
	Desc     string                 `json:"desc,omitempty" yaml:"desc"`
}

// Upstream is a load-balanced set of backend nodes.
type Upstream struct {
	Type    string         `json:"type" yaml:"type"` // roundrobin | chash | least_conn
	Nodes   map[string]int `json:"nodes" yaml:"nodes"`
	Scheme  string         `json:"scheme,omitempty" yaml:"scheme"`
	Retries *int           `json:"retries,omitempty" yaml:"retries"`
	Timeout *Timeout       `json:"timeout,omitempty" yaml:"timeout"`
}

// Timeout holds upstream timeouts in seconds.
type Timeout struct {
	Connect float64 `json:"connect" yaml:"connect"`
	Send    float64 `json:"send" yaml:"send"`
	Read    float64 `json:"read" yaml:"read"`
}

// Config is one declarative file.
type Config struct {
	Version  string    `json:"version" yaml:"version"`
	Services []Service `json:"services,omitempty" yaml:"services"`
	Routes   []Route   `json:"routes,omitempty" yaml:"routes"`
}

// allowedPlugins is the fleet allowlist for low-cardinality route config.
// Consumer-plane plugins (key-auth identity binding) are managed by W38.
var allowedPlugins = map[string]bool{
	"jwt-auth": true, "key-auth": true, "ip-restriction": true,
	"limit-count": true, "limit-req": true, "limit-conn": true,
	"cors": true, "proxy-rewrite": true, "response-rewrite": true,
	"prometheus": true, "gzip": true, "request-id": true,
	"fault-injection": true, "grpc-transcode": false, // not used by 54Bank
	// W40 open banking plane (per API7 open-banking guide): consent-bound
	// OAuth at the edge, OBIE-style schema validation, compliance audit logs.
	"openid-connect": true, "request-validation": true, "http-logger": true,
}

var validID = regexp.MustCompile(`^[a-zA-Z0-9_\-@.:+]{1,128}$`)
var validURI = regexp.MustCompile(`^/[a-zA-Z0-9_\-./:*{}]*$`)
var validMethods = map[string]bool{
	"GET": true, "POST": true, "PUT": true, "DELETE": true,
	"PATCH": true, "HEAD": true, "OPTIONS": true,
}

// ---------------------------------------------------------------------------
// Lint
// ---------------------------------------------------------------------------

// lint validates a merged config. Every rule failure is collected; lint never
// stops at the first error so CI reports the whole gate at once.
func lint(cfg *Config) []error {
	var errs []error
	add := func(format string, args ...interface{}) {
		errs = append(errs, fmt.Errorf(format, args...))
	}
	if cfg.Version == "" {
		add("version is required (e.g. version: \"1\")")
	}
	svcIDs := map[string]bool{}
	for _, s := range cfg.Services {
		if !validID.MatchString(s.ID) {
			add("service %q: invalid id", s.ID)
		}
		if svcIDs[s.ID] {
			add("service %q: duplicate id", s.ID)
		}
		svcIDs[s.ID] = true
		lintUpstream(&s.Upstream, "service "+s.ID, add)
		lintPlugins(s.Plugins, "service "+s.ID, add)
	}
	routeIDs := map[string]bool{}
	for _, r := range cfg.Routes {
		if !validID.MatchString(r.ID) {
			add("route %q: invalid id", r.ID)
		}
		if routeIDs[r.ID] {
			add("route %q: duplicate id", r.ID)
		}
		routeIDs[r.ID] = true
		if !validURI.MatchString(r.URI) {
			add("route %q: invalid uri %q (must start with /, no scheme/host)", r.ID, r.URI)
		}
		for _, m := range r.Methods {
			if !validMethods[strings.ToUpper(m)] {
				add("route %q: invalid method %q", r.ID, m)
			}
		}
		if r.Service == "" && r.Upstream == nil {
			add("route %q: must reference service_id or inline upstream", r.ID)
		}
		if r.Service != "" && !svcIDs[r.Service] {
			add("route %q: service_id %q not declared in this config set", r.ID, r.Service)
		}
		if r.Upstream != nil {
			lintUpstream(r.Upstream, "route "+r.ID, add)
		}
		lintPlugins(r.Plugins, "route "+r.ID, add)
	}
	return errs
}

func lintUpstream(u *Upstream, where string, add func(string, ...interface{})) {
	switch u.Type {
	case "roundrobin", "chash", "least_conn":
	default:
		add("%s: upstream type %q must be roundrobin|chash|least_conn", where, u.Type)
	}
	if len(u.Nodes) == 0 {
		add("%s: upstream has no nodes", where)
	}
	for node, w := range u.Nodes {
		if _, _, ok := strings.Cut(node, ":"); !ok {
			add("%s: node %q must be host:port", where, node)
		}
		if w <= 0 || w > 1000 {
			add("%s: node %q weight %d out of range 1..1000", where, node, w)
		}
	}
	if u.Timeout != nil && (u.Timeout.Connect <= 0 || u.Timeout.Read <= 0) {
		add("%s: upstream timeouts must be positive", where)
	}
}

func lintPlugins(p map[string]interface{}, where string, add func(string, ...interface{})) {
	for name := range p {
		allowed, known := allowedPlugins[name]
		if !known {
			add("%s: plugin %q not in allowlist (extends allowedPlugins deliberately)", where, name)
		} else if !allowed {
			add("%s: plugin %q is known but disabled for 54Bank", where, name)
		}
	}
}

// ---------------------------------------------------------------------------
// env: resolution (no secrets in git)
// ---------------------------------------------------------------------------

var envRef = regexp.MustCompile(`^env:([A-Z][A-Z0-9_]*)$`)

// resolveEnv walks plugin configs replacing "env:VAR" string leaves with the
// environment value. Missing variables are hard errors (fail-closed).
func resolveEnv(v interface{}, path string) (interface{}, error) {
	switch t := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for k, vv := range t {
			r, err := resolveEnv(vv, path+"."+k)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, vv := range t {
			r, err := resolveEnv(vv, fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case string:
		if m := envRef.FindStringSubmatch(t); m != nil {
			val, ok := os.LookupEnv(m[1])
			if !ok || val == "" {
				return nil, fmt.Errorf("%s: env var %s referenced but not set", path, m[1])
			}
			return val, nil
		}
		return t, nil
	default:
		return v, nil
	}
}

// ---------------------------------------------------------------------------
// Admin API client (route plane only — never consumers)
// ---------------------------------------------------------------------------

type adminClient struct {
	base string
	key  string
	hc   *http.Client
}

func newAdminClient() (*adminClient, error) {
	key := os.Getenv("APISIX_ADMIN_KEY")
	if key == "" {
		return nil, errors.New("APISIX_ADMIN_KEY is required for diff/sync (fail-closed)")
	}
	base := os.Getenv("APISIX_ADMIN_URL")
	if base == "" {
		base = "http://localhost:9180"
	}
	return &adminClient{base: strings.TrimRight(base, "/"), key: key,
		hc: &http.Client{Timeout: 15 * time.Second}}, nil
}

func (c *adminClient) do(method, path string, body interface{}) ([]byte, int, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+"/apisix/admin"+path, rdr)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("X-API-KEY", c.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return b, resp.StatusCode, nil
}

// listManaged returns ids of resources tagged adc-managed=true for one kind
// ("routes" or "services"). Read failures fail closed (sync aborts).
func (c *adminClient) listManaged(kind string) (map[string]json.RawMessage, error) {
	b, code, err := c.do("GET", "/"+kind, nil)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("GET /%s -> %d: %s", kind, code, string(b))
	}
	var list struct {
		List []struct {
			Value json.RawMessage `json:"value"`
		} `json:"list"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, err
	}
	out := map[string]json.RawMessage{}
	for _, item := range list.List {
		var v struct {
			ID     string            `json:"id"`
			Labels map[string]string `json:"labels"`
		}
		if err := json.Unmarshal(item.Value, &v); err != nil {
			continue
		}
		if v.Labels["adc-managed"] == "true" {
			out[v.ID] = item.Value
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Diff + sync
// ---------------------------------------------------------------------------

// op is one planned change.
type op struct {
	Kind   string // route | service
	Verb   string // create | update | delete
	ID     string
	Detail string
}

// planDiff compares desired resources against the live managed set.
// desired is a map id -> canonical JSON of the resource body.
func planDiff(kind string, desired map[string]interface{}, live map[string]json.RawMessage, prune bool) []op {
	var ops []op
	ids := make([]string, 0, len(desired))
	for id := range desired {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		db, _ := json.Marshal(desired[id])
		lv, exists := live[id]
		if !exists {
			ops = append(ops, op{kind, "create", id, ""})
			continue
		}
		if !semanticEqual(db, lv) {
			ops = append(ops, op{kind, "update", id, ""})
		}
	}
	if prune {
		var liveIDs []string
		for id := range live {
			liveIDs = append(liveIDs, id)
		}
		sort.Strings(liveIDs)
		for _, id := range liveIDs {
			if _, ok := desired[id]; !ok {
				ops = append(ops, op{kind, "delete", id, ""})
			}
		}
	}
	return ops
}

// semanticEqual compares desired vs live JSON ignoring server-injected keys
// (create_time, update_time, status) and normalizing numbers.
func semanticEqual(a, b []byte) bool {
	var va, vb interface{}
	if json.Unmarshal(a, &va) != nil || json.Unmarshal(b, &vb) != nil {
		return false
	}
	return reflect.DeepEqual(strip(va), strip(vb))
}

func strip(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		out := map[string]interface{}{}
		for k, vv := range t {
			if k == "create_time" || k == "update_time" || k == "status" {
				continue
			}
			out[k] = strip(vv)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, vv := range t {
			out[i] = strip(vv)
		}
		return out
	default:
		return v
	}
}

// applyOps executes a plan. Services before routes (routes reference them);
// deletes in reverse (routes before services). Fail-closed: first error aborts.
func applyOps(c *adminClient, ops []op, desiredSvc, desiredRt map[string]interface{}) error {
	order := func(o op) int {
		if o.Verb == "delete" {
			if o.Kind == "route" {
				return 0
			}
			return 1
		}
		if o.Kind == "service" {
			return 2
		}
		return 3
	}
	sorted := append([]op(nil), ops...)
	sort.SliceStable(sorted, func(i, j int) bool { return order(sorted[i]) < order(sorted[j]) })
	for _, o := range sorted {
		var body interface{}
		if o.Verb != "delete" {
			if o.Kind == "service" {
				body = desiredSvc[o.ID]
			} else {
				body = desiredRt[o.ID]
			}
		}
		path := "/" + o.Kind + "s/" + o.ID
		var b []byte
		var code int
		var err error
		if o.Verb == "delete" {
			b, code, err = c.do("DELETE", path, nil)
		} else {
			b, code, err = c.do("PUT", path, body)
		}
		if err != nil {
			return fmt.Errorf("%s %s %s: %w", o.Verb, o.Kind, o.ID, err)
		}
		if code >= 300 {
			return fmt.Errorf("%s %s %s -> HTTP %d: %s", o.Verb, o.Kind, o.ID, code, string(b))
		}
		fmt.Printf("%s %-7s %s\n", strings.ToUpper(o.Verb), o.Kind, o.ID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// File loading (YAML subset parser — keeps the tool dependency-free)
// ---------------------------------------------------------------------------

// loadConfig parses the declarative file. JSON is accepted as-is; a minimal
// YAML subset (the shape this tool emits in examples) is parsed by the tiny
// reader below so CI does not need a YAML dependency pinned.
func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if json.Valid(b) {
		var c Config
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return &c, nil
	}
	return parseYAMLLite(string(b))
}

func mergeConfigs(cfgs []*Config) *Config {
	out := &Config{Version: "1"}
	for _, c := range cfgs {
		out.Services = append(out.Services, c.Services...)
		out.Routes = append(out.Routes, c.Routes...)
	}
	return out
}

func usage() {
	fmt.Fprintln(os.Stderr, `apisix-adc — GitOps declarative config for APISIX (route plane)

usage:
  apisix-adc lint -f file.yaml [-f more.yaml]
  apisix-adc diff -f file.yaml [--prune]
  apisix-adc sync -f file.yaml [--prune]

env: APISIX_ADMIN_URL, APISIX_ADMIN_KEY (required for diff/sync)`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	var files []string
	prune := false
	for i := 2; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "-f":
			if i+1 >= len(os.Args) {
				usage()
			}
			files = append(files, os.Args[i+1])
			i++
		case "--prune":
			prune = true
		default:
			usage()
		}
	}
	if len(files) == 0 {
		usage()
	}
	var cfgs []*Config
	for _, f := range files {
		c, err := loadConfig(f)
		if err != nil {
			fmt.Fprintf(os.Stderr, "load %s: %v\n", f, err)
			os.Exit(1)
		}
		cfgs = append(cfgs, c)
	}
	cfg := mergeConfigs(cfgs)

	// Resolve env: references (fail-closed) before linting plugin payloads.
	for i := range cfg.Services {
		r, err := resolveEnv(cfg.Services[i].Plugins, "service "+cfg.Services[i].ID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "lint error: %v\n", err)
			os.Exit(1)
		}
		cfg.Services[i].Plugins, _ = r.(map[string]interface{})
	}
	for i := range cfg.Routes {
		r, err := resolveEnv(cfg.Routes[i].Plugins, "route "+cfg.Routes[i].ID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "lint error: %v\n", err)
			os.Exit(1)
		}
		cfg.Routes[i].Plugins, _ = r.(map[string]interface{})
	}

	if errs := lint(cfg); len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "lint error: %v\n", e)
		}
		os.Exit(1)
	}
	fmt.Printf("lint ok: %d services, %d routes\n", len(cfg.Services), len(cfg.Routes))
	if cmd == "lint" {
		return
	}

	c, err := newAdminClient()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	desiredSvc := map[string]interface{}{}
	for _, s := range cfg.Services {
		s.Labels = withManaged(s.Labels)
		desiredSvc[s.ID] = s
	}
	desiredRt := map[string]interface{}{}
	for _, r := range cfg.Routes {
		r.Labels = withManaged(r.Labels)
		desiredRt[r.ID] = r
	}
	liveSvc, err := c.listManaged("services")
	if err != nil {
		fmt.Fprintln(os.Stderr, "list services:", err)
		os.Exit(1)
	}
	liveRt, err := c.listManaged("routes")
	if err != nil {
		fmt.Fprintln(os.Stderr, "list routes:", err)
		os.Exit(1)
	}
	ops := append(planDiff("service", desiredSvc, liveSvc, prune),
		planDiff("route", desiredRt, liveRt, prune)...)
	if len(ops) == 0 {
		fmt.Println("converged: no changes")
		return
	}
	if cmd == "diff" {
		for _, o := range ops {
			fmt.Printf("%s %-7s %s\n", strings.ToUpper(o.Verb), o.Kind, o.ID)
		}
		return
	}
	if cmd == "sync" {
		if err := applyOps(c, ops, desiredSvc, desiredRt); err != nil {
			fmt.Fprintln(os.Stderr, "sync aborted:", err)
			os.Exit(1)
		}
		fmt.Printf("sync ok: %d changes applied\n", len(ops))
		return
	}
	usage()
}

func withManaged(l map[string]string) map[string]string {
	if l == nil {
		l = map[string]string{}
	}
	l["adc-managed"] = "true"
	return l
}
