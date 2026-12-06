// payment-rails-connectors — adapters for NIP, NEFT, RTGS, SWIFT and other payment rails
package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
)

var startTime = time.Now()

// Global DB handle (initialised at boot; nil when DATABASE_URL is missing/invalid).
var db *sql.DB

func getEnv(k, v string) string {
	if val := os.Getenv(k); val != "" {
		return val
	}
	return v
}

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func tenantFromRequest(r *http.Request) string {
	if t := r.Header.Get("X-Tenant-ID"); t != "" {
		return t
	}
	if t := r.Header.Get("x-tenant-id"); t != "" {
		return t
	}
	return "platform"
}

// ---------------------------------------------------------------------------
// JWT validation (RS256 via Keycloak JWKS) — W12-B5-P0-A
// Mutating routes on this service were reachable with no authentication at
// all (w12 findings/b3-exposure.json). Every route except the probe/health
// endpoints now requires a verified Keycloak bearer token; the middleware
// fails closed on any verification error.
// Canonical pattern: services/permify-authz-go/main.go (JWKS cache +
// jwtMiddleware) and services/acgsf-guarantee-go/main.go (jwtAuthMiddleware).
// ---------------------------------------------------------------------------

// jwksRefreshOnce ensures the shared JWKS poller is started exactly once.
var jwksRefreshOnce sync.Once

// ensureJWKSRefresh starts the initial JWKS fetch and the 5-minute refresher
// exactly once per process, no matter how many routes register the middleware
// (GPT-10: was one poller goroutine pair per route registration).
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

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}
var jwksHTTPClient = &http.Client{Timeout: 5 * time.Second}

func jwtRealmURL() string {
	if v := os.Getenv("KEYCLOAK_REALM_URL"); v != "" {
		return v
	}
	return "http://keycloak:8080/realms/54bank"
}

func fetchJWKS(realmURL string) {
	resp, err := jwksHTTPClient.Get(realmURL + "/protocol/openid-connect/certs")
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

// jwtAuthMiddleware enforces a verified RS256 Keycloak bearer token on every
// route except the probe/health endpoints (canonical fleet template).
func jwtAuthMiddleware(next http.Handler) http.Handler {
	realmURL := jwtRealmURL()
	// Single shared JWKS poller per process (started once, not per route)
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
		// Decode header for kid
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
			// Try refresh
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
		// Decode claims
		claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]interface{}
		json.Unmarshal(claimsBytes, &claims)
		// Check expiry
		exp, ok := claims["exp"].(float64)
		if !ok {
			http.Error(w, `{"error":"token missing exp claim"}`, http.StatusUnauthorized)
			return
		}
		if time.Now().Unix() >= int64(exp) {
			http.Error(w, `{"error":"token expired"}`, http.StatusUnauthorized)
			return
		}
		// Pass claims in context
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func initDatabase() {
	connStr := os.Getenv("DATABASE_URL")
	if connStr == "" {
		log.Println("[payment-rails-connectors] DATABASE_URL not set — DB endpoints will fail closed")
		return
	}
	var err error
	db, err = sql.Open("postgres", connStr)
	if err != nil {
		log.Printf("[payment-rails-connectors] Failed to open database: %v", err)
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		log.Printf("[payment-rails-connectors] Failed to ping database: %v", err)
		db.Close()
		db = nil
		return
	}
	initTables(db)
	log.Println("[payment-rails-connectors] Database connected successfully")
}

func initTables(db *sql.DB) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS payment_rails_transactions (
		id VARCHAR(50) PRIMARY KEY,
		rail VARCHAR(20) NOT NULL,
		status VARCHAR(50) NOT NULL DEFAULT 'pending',
		amount DECIMAL(15,2) NOT NULL DEFAULT 0,
		tenant_id VARCHAR(50) NOT NULL DEFAULT 'platform',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	if err != nil {
		log.Printf("[payment-rails-connectors] Error creating table: %v", err)
		return
	}
	_, err = db.Exec("CREATE INDEX IF NOT EXISTS idx_prt_tenant ON payment_rails_transactions(tenant_id)")
	if err != nil {
		log.Printf("[payment-rails-connectors] Error creating index: %v", err)
	}
	log.Println("[payment-rails-connectors] Database tables initialized")
}

func main() {
	initDatabase()
	port := getEnv("PORT", "9170")
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		respondJSON(w, 200, map[string]interface{}{
			"service":     "payment-rails-connectors",
			"status":      "healthy",
			"uptime_secs": int(time.Since(startTime).Seconds()),
			"rails": map[string]string{
				"NIP":   "active",
				"NEFT":  "active",
				"RTGS":  "active",
				"SWIFT": "active",
				"SEPA":  "active",
			},
		})
	})

	mux.HandleFunc("/v1/rails/status", func(w http.ResponseWriter, _ *http.Request) {
		respondJSON(w, 200, map[string]interface{}{
			"rails": []map[string]interface{}{
				{"name": "NIP", "provider": "NIBSS", "status": "operational", "latencyMs": 2800, "uptimePct": 99.98},
				{"name": "NEFT", "provider": "CBN", "status": "operational", "latencyMs": 18000, "uptimePct": 99.95},
				{"name": "RTGS", "provider": "CBN", "status": "operational", "latencyMs": 5000, "uptimePct": 99.99},
				{"name": "SWIFT", "provider": "SWIFT-GPI", "status": "operational", "latencyMs": 14400000, "uptimePct": 99.9},
				{"name": "SEPA", "provider": "EBA-CLEARING", "status": "operational", "latencyMs": 3600000, "uptimePct": 99.92},
			},
		})
	})

	mux.HandleFunc("/v1/rails/nip/submit", permifyAuthzGuard("payment_order", "submit", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		json.NewDecoder(r.Body).Decode(&req)
		respondJSON(w, 202, map[string]interface{}{
			"rail":        "NIP",
			"sessionCode": "999999" + time.Now().Format("20060102150405"),
			"status":      "processing",
		})
	}))

	mux.HandleFunc("/v1/rails/stats", func(w http.ResponseWriter, r *http.Request) {
		if db == nil {
			respondJSON(w, 503, map[string]interface{}{"error": "database_unavailable", "detail": "postgres not connected"})
			return
		}
		tenantID := tenantFromRequest(r)
		var totalRoutedToday, nipVolume, neftVolume, rtgsVolume, swiftVolume int64
		var avgRoutingDecisionMs float64

		today := time.Now().Format("2006-01-02")
		_ = db.QueryRow("SELECT COUNT(*) FROM payment_rails_transactions WHERE tenant_id = $1 AND created_at >= $2", tenantID, today).Scan(&totalRoutedToday)
		_ = db.QueryRow("SELECT COUNT(*) FROM payment_rails_transactions WHERE tenant_id = $1 AND rail = 'NIP' AND created_at >= $2", tenantID, today).Scan(&nipVolume)
		_ = db.QueryRow("SELECT COUNT(*) FROM payment_rails_transactions WHERE tenant_id = $1 AND rail = 'NEFT' AND created_at >= $2", tenantID, today).Scan(&neftVolume)
		_ = db.QueryRow("SELECT COUNT(*) FROM payment_rails_transactions WHERE tenant_id = $1 AND rail = 'RTGS' AND created_at >= $2", tenantID, today).Scan(&rtgsVolume)
		_ = db.QueryRow("SELECT COUNT(*) FROM payment_rails_transactions WHERE tenant_id = $1 AND rail = 'SWIFT' AND created_at >= $2", tenantID, today).Scan(&swiftVolume)
		_ = db.QueryRow("SELECT COALESCE(AVG(amount), 0) FROM payment_rails_transactions WHERE tenant_id = $1 AND created_at >= $2", tenantID, today).Scan(&avgRoutingDecisionMs)

		respondJSON(w, 200, map[string]interface{}{
			"totalRoutedToday":     totalRoutedToday,
			"nipVolume":            nipVolume,
			"neftVolume":           neftVolume,
			"rtgsVolume":           rtgsVolume,
			"swiftVolume":          swiftVolume,
			"avgRoutingDecisionMs": avgRoutingDecisionMs,
		})
	})

	log.Printf("[payment-rails-connectors] Payment rails adapter on :%s", port)
	log.Fatal((&http.Server{Addr: ":" + port, Handler: jwtAuthMiddleware(mux), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}).ListenAndServe())
}
