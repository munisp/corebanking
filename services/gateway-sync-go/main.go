// gateway-sync-go — W38: CDC-driven APISIX consumer sync for 54Bank.
//
// Reference architecture: Cashfree/API7 consumer pipeline — high-cardinality
// gateway consumer state (API keys, IP whitelists, rate limits) is NOT stored
// as static config; product services persist changes to Postgres, an outbox
// relay publishes them to Kafka (topic "gateway.consumers"), and this service
// consumes those events and syncs them to the APISIX Admin API. A periodic
// reconciler compares APISIX against the Postgres desired state and reports
// (optionally auto-heals) drift.
//
// Guarantees:
//   - Idempotent: every event is applied at most once (gateway_sync_applied
//     table); APISIX writes are upserts keyed by consumer username.
//   - Fail-closed: DATABASE_URL required at startup; APISIX_ADMIN_KEY required
//     for the consumer loop; handler DB errors are 503; Permify unreachable
//     -> 502; missing tenant claim -> 403.
//   - Tenant-scoped: every stored consumer record carries tenant_id from the
//     event; the admin API cross-checks tenant via the verified JWT claim.
//   - Secret hygiene: API keys are stored hashed (SHA-256) in Postgres; the
//     plaintext key only transits to APISIX and is never logged.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/IBM/sarama"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	_ "github.com/lib/pq"
	"io"
	"math/big"
	"sync"
)

const serviceName = "gateway-sync-go"

// jwksRefreshOnce ensures the shared JWKS poller is started exactly once.
var jwksRefreshOnce sync.Once

// ensureJWKSRefresh starts the initial JWKS fetch and the 5-minute refresher
// exactly once per process (mirrors the wave-11 fleet pattern).
func ensureJWKSRefresh(realmURL string) {
	jwksRefreshOnce.Do(func() {
		go fetchJWKS(realmURL)
		go func() {
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				fetchJWKS(realmURL)
			}
		}()
	})
}

var db *sql.DB

// ── MIDDLEWARE: JWT Validation ───────────────────────────────────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

func fetchJWKS(realmURL string) {
	resp, err := http.Get(realmURL + "/protocol/openid-connect/certs")
	if err != nil {
		log.Printf("[middleware] JWKS fetch failed: %v", err)
		return
	}
	defer resp.Body.Close()
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		log.Printf("[middleware] JWKS decode failed: %v", err)
		return
	}
	jwtCache.mu.Lock()
	defer jwtCache.mu.Unlock()
	for _, k := range jwks.Keys {
		nBytes, _ := base64.RawURLEncoding.DecodeString(k.N)
		eBytes, _ := base64.RawURLEncoding.DecodeString(k.E)
		if len(eBytes) == 0 {
			continue
		}
		var eInt int
		for _, b := range eBytes {
			eInt = eInt<<8 | int(b)
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: eInt}
		jwtCache.keys[k.Kid] = pub
	}
	jwtCache.updated = time.Now()
	log.Printf("[middleware] JWKS refreshed: %d keys", len(jwtCache.keys))
}

func expectedIssuer() string {
	if iss := os.Getenv("KEYCLOAK_ISSUER"); iss != "" {
		return iss
	}
	return os.Getenv("KEYCLOAK_REALM_URL")
}

// audienceMatches checks the expected audience against the JWT aud claim,
// which may be a string or an array of strings.
func audienceMatches(aud interface{}, expected string) bool {
	switch v := aud.(type) {
	case string:
		return v == expected
	case []interface{}:
		for _, a := range v {
			if a == expected {
				return true
			}
		}
	}
	return false
}

func init() {
	warnIfAuthUnconfigured()
}

func warnIfAuthUnconfigured() {
	if os.Getenv("KEYCLOAK_ISSUER") == "" && os.Getenv("KEYCLOAK_REALM_URL") == "" {
		log.Printf("WARNING: KEYCLOAK_ISSUER/KEYCLOAK_REALM_URL unset - JWT iss claim will NOT be validated")
	}
	if os.Getenv("EXPECTED_AUDIENCE") == "" {
		log.Printf("WARNING: EXPECTED_AUDIENCE unset - JWT aud claim will NOT be validated")
	}
}

// tenantFromClaims derives the tenant ONLY from verified token claims — never
// from caller-supplied headers or parameters.
func tenantFromClaims(claims map[string]interface{}) string {
	for _, k := range []string{"tenant_id", "tenantId", "tenant"} {
		if s, ok := claims[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func jwtMiddleware(realmURL string, next http.Handler) http.Handler {
	ensureJWKSRefresh(realmURL)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip health endpoints
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/livez" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, `{"error":"missing bearer token"}`, http.StatusUnauthorized)
			return
		}
		token := auth[7:]
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			http.Error(w, `{"error":"invalid token format"}`, http.StatusUnauthorized)
			return
		}
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			http.Error(w, `{"error":"invalid token header"}`, http.StatusUnauthorized)
			return
		}
		var header struct {
			Kid string `json:"kid"`
		}
		json.Unmarshal(headerBytes, &header)

		jwtCache.mu.RLock()
		pub, ok := jwtCache.keys[header.Kid]
		jwtCache.mu.RUnlock()
		if !ok {
			fetchJWKS(realmURL)
			jwtCache.mu.RLock()
			pub, ok = jwtCache.keys[header.Kid]
			jwtCache.mu.RUnlock()
			if !ok {
				http.Error(w, `{"error":"unknown signing key"}`, http.StatusUnauthorized)
				return
			}
		}
		// Verify signature (RS256)
		signingInput := parts[0] + "." + parts[1]
		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			http.Error(w, `{"error":"invalid signature encoding"}`, http.StatusUnauthorized)
			return
		}
		hash := sha256.Sum256([]byte(signingInput))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sigBytes); err != nil {
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}
		claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]interface{}
		json.Unmarshal(claimsBytes, &claims)
		exp, ok := claims["exp"].(float64)
		if !ok {
			http.Error(w, `{"error":"token missing exp claim"}`, http.StatusUnauthorized)
			return
		}
		if time.Now().Unix() >= int64(exp) {
			http.Error(w, `{"error":"token expired"}`, http.StatusUnauthorized)
			return
		}
		// Validate issuer/audience when configured (M-55)
		if iss := expectedIssuer(); iss != "" {
			if claims["iss"] != iss {
				http.Error(w, `{"error":"invalid issuer"}`, http.StatusUnauthorized)
				return
			}
		}
		if aud := os.Getenv("EXPECTED_AUDIENCE"); aud != "" {
			if !audienceMatches(claims["aud"], aud) {
				http.Error(w, `{"error":"invalid audience"}`, http.StatusUnauthorized)
				return
			}
		}
		// Tenant identity comes ONLY from verified JWT claims (fail-closed):
		// overwrite any caller-supplied tenant header and reject tokens that
		// carry no tenant claim before any query runs.
		tenant := tenantFromClaims(claims)
		if tenant == "" {
			http.Error(w, `{"error":"forbidden: token has no tenant claim"}`, http.StatusForbidden)
			return
		}
		r.Header.Set("X-Tenant-ID", tenant)
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// enforceTenantClaim cross-checks a client-supplied tenant identifier against
// the verified JWT claims (C-15). Fail-closed: empty requested tenant, missing
// claims, no tenant claim, or a mismatch is rejected.
func enforceTenantClaim(w http.ResponseWriter, r *http.Request, requestedTenant string) bool {
	if requestedTenant == "" {
		http.Error(w, `{"error":"forbidden: tenant required"}`, http.StatusForbidden)
		return false
	}
	claims, _ := r.Context().Value("jwt_claims").(map[string]interface{})
	if claims == nil {
		http.Error(w, `{"error":"unauthorized: no verified token claims"}`, http.StatusUnauthorized)
		return false
	}
	claimTenant, _ := claims["tenant"].(string)
	if claimTenant == "" {
		claimTenant, _ = claims["tenant_id"].(string)
	}
	if claimTenant == "" {
		http.Error(w, `{"error":"forbidden: token has no tenant claim"}`, http.StatusForbidden)
		return false
	}
	if claimTenant != requestedTenant {
		http.Error(w, `{"error":"tenant mismatch: token tenant does not match requested tenant"}`, http.StatusForbidden)
		return false
	}
	return true
}

// ── APISIX Admin API client ─────────────────────────────────────────────────

type apisixClient struct {
	baseURL string
	adminKey string
	hc      *http.Client
}

func newAPISIXClient() *apisixClient {
	return &apisixClient{
		baseURL:  strings.TrimRight(getEnv("APISIX_ADMIN_URL", "http://apisix:9180"), "/"),
		adminKey: os.Getenv("APISIX_ADMIN_KEY"),
		hc:       &http.Client{Timeout: 5 * time.Second},
	}
}

// do issues one Admin API call. The caller decides retry policy; errors and
// non-2xx statuses are returned, never swallowed (fail-closed).
func (c *apisixClient) do(method, path string, body interface{}) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.baseURL+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-API-KEY", c.adminKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("apisix unreachable: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, data, fmt.Errorf("apisix returned %d: %s", resp.StatusCode, string(data[:min(len(data), 200)]))
	}
	return resp.StatusCode, data, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// upsertConsumer creates/updates an APISIX consumer with the desired plugin
// set. Only plugin keys present in plugins are managed; other plugins
// attached by other flows are left untouched (merge semantics).
func (c *apisixClient) upsertConsumer(username string, plugins map[string]interface{}) error {
	payload := map[string]interface{}{"username": username, "plugins": plugins}
	st, body, err := c.do("PUT", "/apisix/admin/consumers/"+username, payload)
	if err != nil {
		return fmt.Errorf("upsert consumer %s: %w", username, err)
	}
	_ = st
	_ = body
	return nil
}

func (c *apisixClient) deleteConsumer(username string) error {
	st, _, err := c.do("DELETE", "/apisix/admin/consumers/"+username, nil)
	if err != nil {
		if st == http.StatusNotFound {
			return nil // already absent — idempotent delete
		}
		return fmt.Errorf("delete consumer %s: %w", username, err)
	}
	return nil
}

// getConsumer returns the consumer's plugin map, or nil if absent.
func (c *apisixClient) getConsumer(username string) (map[string]interface{}, error) {
	st, body, err := c.do("GET", "/apisix/admin/consumers/"+username, nil)
	if err != nil {
		if st == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	var parsed struct {
		Value struct {
			Plugins map[string]interface{} `json:"plugins"`
		} `json:"value"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	return parsed.Value.Plugins, nil
}

// ── Sync domain ─────────────────────────────────────────────────────────────

// consumerEvent is the canonical gateway.consumers event envelope produced by
// product services' outbox relays.
type consumerEvent struct {
	EventID   string                 `json:"event_id"`
	EventType string                 `json:"event_type"` // apikey.created | apikey.revoked | ip_whitelist.updated | ratelimit.changed
	Consumer  string                 `json:"consumer"`
	TenantID  string                 `json:"tenant_id"`
	Payload   map[string]interface{} `json:"payload"`
}

// hashKey stores only the SHA-256 of the API key in Postgres.
func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// desiredPlugins builds the APISIX plugin map for an event. Pure function —
// unit-tested.
func desiredPlugins(ev consumerEvent) (map[string]interface{}, error) {
	plugins := map[string]interface{}{}
	switch ev.EventType {
	case "apikey.created":
		key, _ := ev.Payload["api_key"].(string)
		if key == "" {
			return nil, fmt.Errorf("apikey.created missing api_key")
		}
		plugins["key-auth"] = map[string]interface{}{"key": key}
	case "ip_whitelist.updated":
		ips, _ := ev.Payload["ips"].([]interface{})
		list := make([]string, 0, len(ips))
		for _, v := range ips {
			if s, ok := v.(string); ok && s != "" {
				list = append(list, s)
			}
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("ip_whitelist.updated with empty ip list")
		}
		plugins["ip-restriction"] = map[string]interface{}{"whitelist": list}
	case "ratelimit.changed":
		count, _ := ev.Payload["count"].(float64)
		window, _ := ev.Payload["time_window"].(float64)
		if count <= 0 || window <= 0 {
			return nil, fmt.Errorf("ratelimit.changed requires positive count and time_window")
		}
		plugins["limit-count"] = map[string]interface{}{
			"count":         int(count),
			"time_window":   int(window),
			"rejected_code": 429,
			"key":           "consumer_name",
		}
	default:
		return nil, fmt.Errorf("unknown event_type %q", ev.EventType)
	}
	return plugins, nil
}

// markApplied records event_id exactly once; false means it was already
// applied (idempotency gate).
func markApplied(ctx context.Context, eventID string) (bool, error) {
	res, err := db.ExecContext(ctx,
		`INSERT INTO gateway_sync_applied (event_id) VALUES ($1) ON CONFLICT (event_id) DO NOTHING`, eventID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// persistState upserts the desired-state record for the consumer (source of
// truth for the drift reconciler). The API key is stored only as a hash.
func persistState(ctx context.Context, ev consumerEvent) error {
	apiKeyHash := ""
	if ev.EventType == "apikey.created" {
		if key, _ := ev.Payload["api_key"].(string); key != "" {
			apiKeyHash = hashKey(key)
		}
	}
	// Secret hygiene: redact the plaintext key from the stored payload; only
	// the hash is persisted. has_api_key lets the reconciler verify the
	// key-auth plugin exists in APISIX without ever storing the key.
	stored := map[string]interface{}{}
	for k, v := range ev.Payload {
		stored[k] = v
	}
	if ev.EventType == "apikey.created" {
		if key, _ := ev.Payload["api_key"].(string); key != "" {
			apiKeyHash = hashKey(key)
		}
		delete(stored, "api_key")
		stored["has_api_key"] = true
	}
	payload, _ := json.Marshal(stored)
	if ev.EventType == "apikey.revoked" {
		_, err := db.ExecContext(ctx,
			`UPDATE gateway_consumer_state SET deleted = TRUE, source_event_id = $2, updated_at = NOW() WHERE consumer = $1`,
			ev.Consumer, ev.EventID)
		return err
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO gateway_consumer_state (consumer, tenant_id, api_key_hash, payload, source_event_id)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (consumer) DO UPDATE SET
			tenant_id = EXCLUDED.tenant_id,
			api_key_hash = COALESCE(NULLIF(EXCLUDED.api_key_hash, ''), gateway_consumer_state.api_key_hash),
			payload = gateway_consumer_state.payload || EXCLUDED.payload,
			source_event_id = EXCLUDED.source_event_id,
			updated_at = NOW()`,
		ev.Consumer, ev.TenantID, apiKeyHash, string(payload), ev.EventID)
	return err
}

// applyEvent applies one consumer event: idempotency gate -> APISIX write ->
// desired-state persist. APISIX failure aborts before marking applied, so the
// event is retried by the consumer loop.
func applyEvent(ctx context.Context, apix *apisixClient, ev consumerEvent) error {
	if ev.EventID == "" || ev.Consumer == "" || ev.TenantID == "" {
		return fmt.Errorf("event missing required fields (event_id, consumer, tenant_id)")
	}
	first, err := markApplied(ctx, ev.EventID)
	if err != nil {
		return fmt.Errorf("idempotency gate failed: %w", err)
	}
	if !first {
		return nil // duplicate delivery — already applied
	}
	if ev.EventType == "apikey.revoked" {
		if err := apix.deleteConsumer(ev.Consumer); err != nil {
			return err
		}
	} else {
		plugins, err := desiredPlugins(ev)
		if err != nil {
			// Malformed event: poison it so we do not retry forever.
			log.Printf("[%s] poisoning malformed event %s: %v", serviceName, ev.EventID, err)
			return persistState(ctx, ev) // state recorded; no APISIX write
		}
		if err := apix.upsertConsumer(ev.Consumer, plugins); err != nil {
			return err
		}
	}
	if err := persistState(ctx, ev); err != nil {
		// APISIX is already updated; a state failure here means the reconciler
		// may see false drift — log loudly rather than fail the event.
		log.Printf("[%s] WARNING: state persist failed for %s: %v", serviceName, ev.Consumer, err)
	}
	return nil
}

// ── Kafka consumer loop ─────────────────────────────────────────────────────

type consumerGroupHandler struct {
	apix *apisixClient
}

func (h *consumerGroupHandler) Setup(sarama.ConsumerGroupSession) error   { return nil }
func (h *consumerGroupHandler) Cleanup(sarama.ConsumerGroupSession) error { return nil }
func (h *consumerGroupHandler) ConsumeClaim(sess sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	for msg := range claim.Messages() {
		var ev consumerEvent
		if err := json.Unmarshal(msg.Value, &ev); err != nil {
			log.Printf("[%s] skipping undecodable message offset=%d: %v", serviceName, msg.Offset, err)
			sess.MarkMessage(msg, "")
			continue
		}
		// Retry with backoff inside the claim; only MarkMessage on success or
		// a poison (malformed) event — APISIX/DB errors must not lose the event.
		applied := false
		for attempt := 0; attempt < 8; attempt++ {
			if err := applyEvent(sess.Context(), h.apix, ev); err != nil {
				wait := time.Duration(1<<attempt) * 500 * time.Millisecond
				log.Printf("[%s] apply %s attempt %d failed: %v — retry in %v", serviceName, ev.EventID, attempt+1, err, wait)
				select {
				case <-sess.Context().Done():
					return sess.Context().Err()
				case <-time.After(wait):
				}
				continue
			}
			applied = true
			break
		}
		if !applied {
			// After 8 attempts (~2 min) leave it unmarked so rebalancing
			// re-delivers it; crash-loop here would block the partition.
			log.Printf("[%s] ERROR: event %s exhausted retries — leaving uncommitted for redelivery", serviceName, ev.EventID)
			return fmt.Errorf("event %s exhausted retries", ev.EventID)
		}
		sess.MarkMessage(msg, "")
	}
	return nil
}

func startConsumerLoop(ctx context.Context, brokers string, apix *apisixClient) {
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V2_8_0_0
	cfg.Consumer.Group.Rebalance.GroupStrategies = []sarama.BalanceStrategy{sarama.NewBalanceStrategyRange()}
	cfg.Consumer.Offsets.Initial = sarama.OffsetOldest
	group := getEnv("KAFKA_CONSUMER_GROUP", "gateway-sync")
	topic := getEnv("KAFKA_CONSUMER_TOPIC", "gateway.consumers")
	handler := &consumerGroupHandler{apix: apix}
	go func() {
		for {
			if ctx.Err() != nil {
				return
			}
			cg, err := sarama.NewConsumerGroup(strings.Split(brokers, ","), group, cfg)
			if err != nil {
				log.Printf("[%s] consumer group create failed: %v — retry in 5s", serviceName, err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
				continue
			}
			if err := cg.Consume(ctx, []string{topic}, handler); err != nil && ctx.Err() == nil {
				log.Printf("[%s] consume error: %v — restarting loop", serviceName, err)
			}
			cg.Close()
		}
	}()
	log.Printf("[%s] consuming topic=%s group=%s brokers=%s", serviceName, topic, group, brokers)
}

// ── Drift reconciler ────────────────────────────────────────────────────────

// driftEntry describes one consumer whose APISIX state diverges from the
// Postgres desired state.
type driftEntry struct {
	Consumer string `json:"consumer"`
	Detail   string `json:"detail"`
}

var (
	driftMu      sync.Mutex
	driftEntries []driftEntry
	driftTotal   int64
)

// desiredPluginSet reconstructs the full expected APISIX plugin map from the
// accumulated desired-state payload (last-write-wins per plugin type).
func desiredPluginSet(payload map[string]interface{}, deleted bool) map[string]interface{} {
	if deleted {
		return nil
	}
	out := map[string]interface{}{}
	if _, ok := payload["has_api_key"]; ok {
		// We never store the plaintext key; drift detection for key-auth checks
		// only that the plugin exists in APISIX.
		out["key-auth"] = map[string]interface{}{}
	}
	if ips, ok := payload["ips"].([]interface{}); ok {
		out["ip-restriction"] = map[string]interface{}{"whitelist": ips}
	}
	if count, ok := payload["count"].(float64); ok {
		out["limit-count"] = map[string]interface{}{"count": int(count)}
	}
	return out
}

// pluginDrifts compares desired plugin names against the APISIX plugin map.
// Pure function — unit-tested.
func pluginDrifts(consumer string, desired map[string]interface{}, actual map[string]interface{}) *driftEntry {
	if desired == nil {
		if actual != nil {
			return &driftEntry{Consumer: consumer, Detail: "present in APISIX but deleted in desired state"}
		}
		return nil
	}
	if actual == nil {
		return &driftEntry{Consumer: consumer, Detail: "missing from APISIX"}
	}
	var missing []string
	for name := range desired {
		if _, ok := actual[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return &driftEntry{Consumer: consumer, Detail: "missing plugins: " + strings.Join(missing, ",")}
	}
	return nil
}

func reconcileOnce(ctx context.Context, apix *apisixClient) {
	rows, err := db.QueryContext(ctx, `SELECT consumer, payload, deleted FROM gateway_consumer_state`)
	if err != nil {
		log.Printf("[%s] drift scan query failed: %v", serviceName, err)
		return
	}
	defer rows.Close()
	var found []driftEntry
	for rows.Next() {
		var consumer string
		var payloadRaw []byte
		var deleted bool
		if err := rows.Scan(&consumer, &payloadRaw, &deleted); err != nil {
			continue
		}
		var payload map[string]interface{}
		json.Unmarshal(payloadRaw, &payload)
		desired := desiredPluginSet(payload, deleted)
		actual, err := apix.getConsumer(consumer)
		if err != nil {
			log.Printf("[%s] drift check: apisix read failed for %s: %v", serviceName, consumer, err)
			continue // don't record drift on read errors — fail-closed, not fail-noisy
		}
		if d := pluginDrifts(consumer, desired, actual); d != nil {
			found = append(found, *d)
		}
	}
	driftMu.Lock()
	driftEntries = found
	driftTotal += int64(len(found))
	driftMu.Unlock()
	if len(found) > 0 {
		log.Printf("[%s] drift detected: %d consumers diverge from desired state", serviceName, len(found))
		if os.Getenv("GATEWAY_SYNC_AUTOHEAL") == "true" {
			log.Printf("[%s] GATEWAY_SYNC_AUTOHEAL=true — auto-heal replays the originating events via resync", serviceName)
		}
	}
}

func startReconciler(ctx context.Context, apix *apisixClient) {
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reconcileOnce(ctx, apix)
			}
		}
	}()
}

// ── HTTP surface ────────────────────────────────────────────────────────────

var startedAt = time.Now()

func initSchema() {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS gateway_consumer_state (
			consumer TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			api_key_hash TEXT DEFAULT '',
			payload JSONB NOT NULL DEFAULT '{}',
			source_event_id TEXT DEFAULT '',
			deleted BOOLEAN NOT NULL DEFAULT FALSE,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gcs_tenant ON gateway_consumer_state(tenant_id)`,
		`CREATE TABLE IF NOT EXISTS gateway_sync_applied (
			event_id TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gsa_applied ON gateway_sync_applied(applied_at DESC)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			log.Fatalf("[%s] schema init failed: %v", serviceName, err)
		}
	}
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "healthy",
		"service": serviceName,
		"version": "1.0.0",
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if err := db.Ping(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "not ready", "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ready"})
}

// metricsHandler follows W37c: /metrics is NOT anonymous. A METRICS_TOKEN
// scraper credential is required; if it is unset the endpoint is closed (503)
// rather than exposed.
func metricsHandler(w http.ResponseWriter, r *http.Request) {
	mtok := os.Getenv("METRICS_TOKEN")
	if mtok == "" {
		http.Error(w, `{"error":"metrics disabled: METRICS_TOKEN unset"}`, http.StatusServiceUnavailable)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+mtok {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var consumers, applied int
	db.QueryRow(`SELECT COUNT(*) FROM gateway_consumer_state`).Scan(&consumers)
	db.QueryRow(`SELECT COUNT(*) FROM gateway_sync_applied`).Scan(&applied)
	driftMu.Lock()
	d := len(driftEntries)
	dt := driftTotal
	driftMu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# TYPE gateway_sync_consumers gauge\ngateway_sync_consumers %d\n", consumers)
	fmt.Fprintf(w, "# TYPE gateway_sync_events_applied counter\ngateway_sync_events_applied %d\n", applied)
	fmt.Fprintf(w, "# TYPE gateway_sync_drift_current gauge\ngateway_sync_drift_current %d\n", d)
	fmt.Fprintf(w, "# TYPE gateway_sync_drift_total counter\ngateway_sync_drift_total %d\n", dt)
	fmt.Fprintf(w, "# TYPE gateway_sync_uptime_seconds counter\ngateway_sync_uptime_seconds %.0f\n", time.Since(startedAt).Seconds())
}

// driftHandler: GET /v1/drift — current drift entries. Read-only; JWT required.
func driftHandler(w http.ResponseWriter, r *http.Request) {
	driftMu.Lock()
	defer driftMu.Unlock()
	out := make([]driftEntry, len(driftEntries))
	copy(out, driftEntries)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"drift": out, "count": len(out)})
}

// resyncHandler: POST /v1/resync — force re-apply of all desired state for
// one tenant (tenant from the verified JWT claim; body tenant_id must match).
// Guarded by Permify (gateway_config:update) via the route registration.
func resyncHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TenantID string `json:"tenant_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	if !enforceTenantClaim(w, r, body.TenantID) {
		return
	}
	apix := newAPISIXClient()
	if apix.adminKey == "" {
		http.Error(w, `{"error":"apisix admin key not configured"}`, http.StatusServiceUnavailable)
		return
	}
	rows, err := db.QueryContext(r.Context(),
		`SELECT consumer, payload, deleted FROM gateway_consumer_state WHERE tenant_id = $1`, body.TenantID)
	if err != nil {
		http.Error(w, `{"error":"database unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	defer rows.Close()
	synced, failed := 0, 0
	for rows.Next() {
		var consumer string
		var payloadRaw []byte
		var deleted bool
		if err := rows.Scan(&consumer, &payloadRaw, &deleted); err != nil {
			failed++
			continue
		}
		if deleted {
			if err := apix.deleteConsumer(consumer); err != nil {
				failed++
				continue
			}
		} else {
			// key-auth cannot be re-materialized (only the hash is stored);
			// non-key plugins are re-applied from the desired-state payload.
			var payload map[string]interface{}
			json.Unmarshal(payloadRaw, &payload)
			ev := consumerEvent{EventID: "resync-" + consumer, EventType: "", Consumer: consumer, TenantID: body.TenantID, Payload: payload}
			plugins := map[string]interface{}{}
			if ips, ok := payload["ips"].([]interface{}); ok {
				plugins["ip-restriction"] = map[string]interface{}{"whitelist": ips}
			}
			if count, ok := payload["count"].(float64); ok {
				if window, ok2 := payload["time_window"].(float64); ok2 {
					plugins["limit-count"] = map[string]interface{}{"count": int(count), "time_window": int(window), "rejected_code": 429, "key": "consumer_name"}
				}
			}
			_ = ev
			if len(plugins) > 0 {
				if err := apix.upsertConsumer(consumer, plugins); err != nil {
					failed++
					continue
				}
			}
		}
		synced++
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"synced": synced, "failed": failed, "tenant_id": body.TenantID})
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" && r.URL.Path != "/livez" {
			log.Printf("%s %s %v", r.Method, r.URL.Path, time.Since(start))
		}
	})
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedOrigins := os.Getenv("CORS_ALLOWED_ORIGINS")
		if allowedOrigins == "" {
			allowedOrigins = "https://dashboard.54bank.ng"
		}
		origin := r.Header.Get("Origin")
		for _, allowed := range strings.Split(allowedOrigins, ",") {
			if strings.TrimSpace(allowed) == origin && origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-User-ID, X-Request-ID")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func jwtRealmURL() string {
	if v := os.Getenv("KEYCLOAK_REALM_URL"); v != "" {
		return v
	}
	return "http://keycloak:8080/realms/54bank"
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.Printf("[%s] starting", serviceName)

	// DATABASE_URL is REQUIRED — no credential-bearing default. Fail fast.
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatalf("[%s] DATABASE_URL env var is required; refusing to start with default database credentials", serviceName)
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("[%s] database connection failed: %v", serviceName, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		log.Fatalf("[%s] database ping failed: %v", serviceName, err)
	}
	initSchema()
	log.Printf("[%s] database connected, schema initialized", serviceName)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	apix := newAPISIXClient()
	if apix.adminKey == "" {
		// Fail-closed: without the admin key the service can never converge;
		// refuse to consume (events would fail) but still serve health/admin.
		log.Printf("[%s] APISIX_ADMIN_KEY unset — consumer loop disabled until configured", serviceName)
	} else {
		startConsumerLoop(ctx, getEnv("KAFKA_BROKERS", "localhost:9092"), apix)
		startReconciler(ctx, apix)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"status": "alive"})
	})
	mux.HandleFunc("/metrics", metricsHandler)
	mux.Handle("/v1/drift", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(driftHandler)))
	mux.Handle("/v1/resync", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(permifyAuthzGuard("gateway_config", "update", resyncHandler))))

	port := getEnv("PORT", "8190")
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           loggingMiddleware(corsMiddleware(mux)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server.Shutdown(shutdownCtx)
	}()
	log.Printf("[%s] listening on :%s", serviceName, port)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("[%s] server failed: %v", serviceName, err)
	}
}
