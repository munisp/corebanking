package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"github.com/IBM/sarama"
	_ "github.com/lib/pq"
	"math/big"
	"math/rand"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"

	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"card-management-go/hsm"
)

// _jitterW11 applies full jitter to retry backoff sleeps (GPT-04): returns a
// duration in [d/2, d), matching the service-framework-go Retry pattern.
func _jitterW11(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int63n(int64(d)/2))
}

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

// sharedHTTPClient is a process-wide pooled HTTP client for outbound calls
// (replaces per-call &http.Client{} construction).
var sharedHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 25,
		IdleConnTimeout:     90 * time.Second,
	},
}

var serviceName = "card-management-go"

// Inter-service URLs
var kycCardURL = func() string {
	v := os.Getenv("KYC_SERVICE_URL")
	if v == "" {
		return "http://localhost:8201"
	}
	return v
}()
var coreBankURL = func() string {
	v := os.Getenv("CORE_BANKING_URL")
	if v == "" {
		return "http://localhost:8100"
	}
	return v
}()

// --- HSM Provider (global, safe for concurrent use) ---
var (
	hsmProvider hsm.Provider
	hsmOnce     sync.Once
	hsmInitErr  error
)

// getHSM returns the singleton HSM provider, initializing it on first call.
// If initialization fails, subsequent calls return the same error (fail-closed).
func getHSM() (hsm.Provider, error) {
	hsmOnce.Do(func() {
		providerName := os.Getenv("HSM_PROVIDER")
		if providerName == "" {
			providerName = "software"
		}
		cfg := map[string]string{
			"kek_env":     os.Getenv("HSM_SOFTWARE_KEK"),
			"kek_file":    os.Getenv("HSM_SOFTWARE_KEK_FILE"),
			"kek_version": os.Getenv("HSM_KEK_VERSION"),
		}
		hsmProvider, hsmInitErr = hsm.DefaultRegistry().Create(providerName, cfg)
	})
	if hsmInitErr != nil {
		return nil, hsmInitErr
	}
	return hsmProvider, nil
}

// hsmHealthOr503 writes a 503 if the HSM provider is unavailable.
func hsmHealthOr503(w http.ResponseWriter, r *http.Request) bool {
	provider, err := getHSM()
	if err != nil {
		log.Printf("[%s] HSM unavailable: %v", serviceName, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{"error": "hsm_unavailable", "detail": err.Error()})
		return false
	}
	if err := provider.Health(r.Context()); err != nil {
		log.Printf("[%s] HSM health check failed: %v", serviceName, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]interface{}{"error": "hsm_unavailable", "detail": err.Error()})
		return false
	}
	return true
}

type CardRequest struct {
	CustomerID string `json:"customer_id"`
	CardType   string `json:"card_type"`
	Scheme     string `json:"scheme"`
	Currency   string `json:"currency"`
}

func jsonResp(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {

	jsonResp(w, 200, map[string]interface{}{"status": "healthy", "service": "card-management-go"})
}

func listHandler(w http.ResponseWriter, r *http.Request) {
	cacheKey := "card_management_list"
	if cached, ok := cacheGet(cacheKey); ok {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", "HIT")
		w.WriteHeader(200)
		w.Write([]byte(cached))
		return
	}
	if db == nil {
		jsonResp(w, 200, map[string]interface{}{"items": []interface{}{}, "total": 0, "source": dbSourceTag()})
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 {
		limit = 50
	}
	offset := (page - 1) * limit
	rows, err := db.Query("SELECT id, type, status, data, created_at FROM service_records WHERE service=$1 ORDER BY created_at DESC LIMIT $2 OFFSET $3", "card-management-go", limit, offset)
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []interface{}{}
	for rows.Next() {
		var id, typ, status, data, ts string
		if err := rows.Scan(&id, &typ, &status, &data, &ts); err != nil {
			continue
		}
		items = append(items, map[string]interface{}{"id": id, "type": typ, "status": status, "data": data, "createdAt": ts})
	}
	var total int
	db.QueryRow("SELECT COUNT(*) FROM service_records WHERE service=$1", "card-management-go").Scan(&total)
	jsonResp(w, 200, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit, "source": "database"})
}

func statsHandler(w http.ResponseWriter, r *http.Request) {
	jsonResp(w, 200, map[string]interface{}{"service": "card-management-go", "status": "operational"})
}

func getByIdHandler(w http.ResponseWriter, r *http.Request) {
	idParam := r.URL.Query().Get("id")
	if idParam == "" {
		idParam = strings.TrimPrefix(r.URL.Path, "/v1/card-management/")
	}
	cacheKey := "card_management_" + idParam
	if cached, ok := cacheGet(cacheKey); ok {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", "HIT")
		w.WriteHeader(200)
		w.Write([]byte(cached))
		return
	}
	jsonResp(w, 200, map[string]interface{}{"service": "card-management-go"})
}

func createHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-Id")
	if tenantID == "" {
		tenantID = "platform"
	}
	var body map[string]interface{}
	json.NewDecoder(r.Body).Decode(&body)
	id := fmt.Sprintf("%s-%d", "card_management_go", time.Now().UnixNano())
	dataBytes, _ := json.Marshal(body)
	dataBytes = []byte(sanitizeInput(string(dataBytes)))
	if db != nil {
		_, err := db.Exec(
			"INSERT INTO service_records (id, service, type, status, data) VALUES ($1, $2, $3, $4, $5)",
			id, "card_management_go", "default", "active", string(dataBytes))
		if err != nil {
			jsonResp(w, 500, map[string]interface{}{"error": "db_insert_failed", "detail": err.Error()})
			return
		}

		cacheSet(tenantID+":"+"card_management_list", "", 1) // invalidate list cache
		jsonResp(w, 201, map[string]interface{}{"created": true, "id": id, "source": "database"})
		return
	}
	// No DB — respond with in-memory acknowledgement
	if dbErr := dbInsert(fmt.Sprintf("card_management_go-%d", time.Now().UnixNano()), "card_management_go", "default", "active", dataBytes); dbErr != nil {
		log.Printf("[%s] dbInsert failed: %v", serviceName, dbErr)
	}
	jsonResp(w, 201, map[string]interface{}{"created": true, "id": id, "source": "in-memory"})
}

func generateMaskedPAN(scheme string) string {
	prefix := "5399"
	if scheme == "visa" {
		prefix = "4061"
	}
	return fmt.Sprintf("%s****%04d", prefix, time.Now().UnixNano()%10000)
}

func cardLimit(cardType string) float64 {
	switch cardType {
	case "platinum":
		return 10000000
	case "gold":
		return 5000000
	case "classic":
		return 1000000
	case "prepaid":
		return 500000
	default:
		return 500000
	}
}

func annualFee(cardType string) float64 {
	switch cardType {
	case "platinum":
		return 20000
	case "gold":
		return 10000
	case "classic":
		return 3000
	case "prepaid":
		return 1000
	default:
		return 1000
	}
}

func validateCardAction(action string, status string) bool {
	switch action {
	case "activate":
		return status == "inactive"
	case "block":
		return status == "active"
	case "unblock":
		return status == "blocked"
	case "replace":
		return status != "cancelled"
	default:
		return false
	}
}

func issueCardHandler(w http.ResponseWriter, r *http.Request) {
	if !hsmHealthOr503(w, r) {
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}

	var req CardRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResp(w, 400, map[string]interface{}{"error": "invalid JSON"})
		return
	}

	masked := generateMaskedPAN(req.Scheme)
	limit := cardLimit(req.CardType)
	fee := annualFee(req.CardType)

	// Generate a synthetic full PAN for storage (in production this comes from
	// a BIN range manager / card personalization bureau).
	fullPAN := fmt.Sprintf("%s%012d", func() string {
		if req.Scheme == "visa" {
			return "4061"
		}
		return "5399"
	}(), time.Now().UnixNano()%1000000000000)

	// Generate HSM-backed key for this card's PIN block
	provider, _ := getHSM()
	keyID, err := provider.GenerateKey(r.Context(), tenantID, hsm.PurposePINBlock, "AES-256")
	if err != nil {
		log.Printf("[%s] HSM key generation failed: %v", serviceName, err)
		jsonResp(w, 503, map[string]interface{}{"error": "hsm_key_generation_failed"})
		return
	}

	// Encrypt card number under the HSM (PG stores only ciphertext reference)
	encPAN, err := provider.Encrypt(r.Context(), tenantID, keyID, []byte(fullPAN))
	if err != nil {
		log.Printf("[%s] HSM encrypt failed: %v", serviceName, err)
		jsonResp(w, 503, map[string]interface{}{"error": "hsm_encrypt_failed"})
		return
	}

	var cardID string
	if db != nil {
		err = db.QueryRowContext(r.Context(),
			`INSERT INTO cards (card_number_hash, masked_pan, customer_id, account_id, card_type, scheme, status, expiry_month, expiry_year, daily_limit_kobo, monthly_limit_kobo, tenant_id, hsm_key_id, issued_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'active', $7, $8, $9, $10, $11, $12, NOW()) RETURNING id`,
			base64.StdEncoding.EncodeToString(encPAN), // encrypted PAN, not a hash
			masked,
			req.CustomerID,
			req.CustomerID, // account_id placeholder
			req.CardType,
			req.Scheme,
			int(time.Now().Month()),
			int(time.Now().Year()+3),
			int64(limit*100),      // kobo
			int64(limit*100*10),   // monthly = 10x daily
			tenantID,
			keyID,
		).Scan(&cardID)
		if err != nil {
			log.Printf("[%s] card insert failed: %v", serviceName, err)
			jsonResp(w, 500, map[string]interface{}{"error": "db_insert_failed"})
			return
		}
	}

	jsonResp(w, 200, map[string]interface{}{
		"masked_pan": masked,
		"card_type":  req.CardType,
		"limit":      limit,
		"annual_fee": fee,
		"status":     "inactive",
		"card_id":    cardID,
		"hsm_key_id": keyID,
	})
}

func cardActionHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CardID        string `json:"card_id"`
		Action        string `json:"action"`
		CurrentStatus string `json:"current_status"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	valid := validateCardAction(req.Action, req.CurrentStatus)
	if !valid {
		jsonResp(w, 400, map[string]interface{}{"error": fmt.Sprintf("Cannot %s card in %s status", req.Action, req.CurrentStatus)})
		return
	}
	jsonResp(w, 200, map[string]interface{}{"card_id": req.CardID, "action": req.Action, "status": "processed"})
}

func pinGenHandler(w http.ResponseWriter, r *http.Request) {
	if !hsmHealthOr503(w, r) {
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}

	var req struct {
		CardID string `json:"card_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResp(w, 400, map[string]interface{}{"error": "invalid JSON"})
		return
	}

	provider, _ := getHSM()

	// Fetch card details including HSM key reference and masked PAN
	var maskedPAN, keyID string
	var encPAN string
	if db != nil {
		err := db.QueryRowContext(r.Context(),
			`SELECT masked_pan, hsm_key_id, card_number_hash FROM cards WHERE id = $1 AND tenant_id::text = $2`,
			req.CardID, tenantID).Scan(&maskedPAN, &keyID, &encPAN)
		if err == sql.ErrNoRows {
			jsonResp(w, 404, map[string]interface{}{"error": "card_not_found"})
			return
		}
		if err != nil {
			log.Printf("[%s] DB query failed: %v", serviceName, err)
			jsonResp(w, 500, map[string]interface{}{"error": "db_query_failed"})
			return
		}
	} else {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}

	// Generate a random 4-digit PIN and pack into ISO 9564 Format 0 PIN block
	pin, err := hsm.SecureRandomPIN(4)
	if err != nil {
		log.Printf("[%s] PIN generation failed: %v", serviceName, err)
		jsonResp(w, 503, map[string]interface{}{"error": "pin_generation_failed"})
		return
	}

	// We need the clear PAN to build the PIN block. Decrypt it under the HSM.
	encPANBytes, err := base64.StdEncoding.DecodeString(encPAN)
	if err != nil {
		log.Printf("[%s] decode encPAN failed: %v", serviceName, err)
		jsonResp(w, 500, map[string]interface{}{"error": "decode_failed"})
		return
	}
	clearPANBytes, err := provider.Decrypt(r.Context(), tenantID, keyID, encPANBytes)
	if err != nil {
		log.Printf("[%s] HSM decrypt failed: %v", serviceName, err)
		jsonResp(w, 503, map[string]interface{}{"error": "hsm_decrypt_failed"})
		return
	}
	clearPAN := string(clearPANBytes)

	pinBlockEnc, err := hsm.FormatPINBlockForStorage(r.Context(), provider, tenantID, keyID, pin, clearPAN, 0)
	if err != nil {
		log.Printf("[%s] PIN block formatting failed: %v", serviceName, err)
		jsonResp(w, 503, map[string]interface{}{"error": "pin_block_format_failed"})
		return
	}

	// Persist encrypted PIN block in PG (never the clear PIN)
	if db != nil {
		_, err = db.ExecContext(r.Context(),
			`UPDATE cards SET pin_block_encrypted = $1, pin_retries = 0, updated_at = NOW() WHERE id = $2 AND tenant_id::text = $3`,
			base64.StdEncoding.EncodeToString(pinBlockEnc), req.CardID, tenantID)
		if err != nil {
			log.Printf("[%s] PIN persist failed: %v", serviceName, err)
			jsonResp(w, 500, map[string]interface{}{"error": "pin_persist_failed"})
			return
		}
	}

	// In production the PIN is sent via secure channel (HSM-to-HSM) to SMS/gateway.
	// We never log or return the clear PIN.
	jsonResp(w, 200, map[string]interface{}{
		"card_id":             req.CardID,
		"pin_block_generated": true,
		"delivery":            "sms",
		"masked_pan":          maskedPAN,
	})
}

// pinVerifyHandler validates a PIN entered by the cardholder.
func pinVerifyHandler(w http.ResponseWriter, r *http.Request) {
	if !hsmHealthOr503(w, r) {
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}

	var req struct {
		CardID string `json:"card_id"`
		PIN    string `json:"pin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResp(w, 400, map[string]interface{}{"error": "invalid JSON"})
		return
	}

	provider, _ := getHSM()

	var keyID string
	var encPINBlock string
	var pinRetries int
	var encPAN string
	if db != nil {
		err := db.QueryRowContext(r.Context(),
			`SELECT hsm_key_id, pin_block_encrypted, pin_retries, card_number_hash FROM cards WHERE id = $1 AND tenant_id::text = $2`,
			req.CardID, tenantID).Scan(&keyID, &encPINBlock, &pinRetries, &encPAN)
		if err == sql.ErrNoRows {
			jsonResp(w, 404, map[string]interface{}{"error": "card_not_found"})
			return
		}
		if err != nil {
			jsonResp(w, 500, map[string]interface{}{"error": "db_query_failed"})
			return
		}
	} else {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}

	if pinRetries >= 3 {
		jsonResp(w, 403, map[string]interface{}{"error": "card_blocked", "reason": "too_many_pin_attempts"})
		return
	}

	// Validate PIN policy
	if err := hsm.ValidatePINPolicy(req.PIN); err != nil {
		jsonResp(w, 400, map[string]interface{}{"error": "invalid_pin_policy"})
		return
	}

	// Decrypt PAN for PIN block construction
	encPANBytes, _ := base64.StdEncoding.DecodeString(encPAN)
	clearPANBytes, err := provider.Decrypt(r.Context(), tenantID, keyID, encPANBytes)
	if err != nil {
		jsonResp(w, 503, map[string]interface{}{"error": "hsm_decrypt_failed"})
		return
	}

	storedBlock, _ := base64.StdEncoding.DecodeString(encPINBlock)
	if err := hsm.VerifyClearPIN(r.Context(), provider, tenantID, keyID, req.PIN, string(clearPANBytes), 0, storedBlock); err != nil {
		// Increment retry counter
		if db != nil {
			db.ExecContext(r.Context(),
				`UPDATE cards SET pin_retries = pin_retries + 1, updated_at = NOW() WHERE id = $1`,
				req.CardID)
		}
		jsonResp(w, 401, map[string]interface{}{"error": "pin_verification_failed", "retries_remaining": 2 - pinRetries})
		return
	}

	// Success: reset retries
	if db != nil {
		db.ExecContext(r.Context(),
			`UPDATE cards SET pin_retries = 0, last_used_at = NOW(), updated_at = NOW() WHERE id = $1`,
			req.CardID)
	}

	jsonResp(w, 200, map[string]interface{}{"verified": true, "card_id": req.CardID})
}

// --- Key Ceremony Admin Endpoints ---

func keyCeremonyHandler(w http.ResponseWriter, r *http.Request) {
	if !hsmHealthOr503(w, r) {
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}

	var req hsm.CeremonyConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResp(w, 400, map[string]interface{}{"error": "invalid JSON"})
		return
	}
	req.TenantID = tenantID

	ceremony := hsm.NewKeyCeremony(db, hsmProvider)
	result, err := ceremony.PerformCeremony(r.Context(), req)
	if err != nil {
		log.Printf("[%s] Key ceremony failed: %v", serviceName, err)
		jsonResp(w, 500, map[string]interface{}{"error": "ceremony_failed", "detail": err.Error()})
		return
	}

	jsonResp(w, 200, map[string]interface{}{
		"ceremony_id": result.CeremonyID,
		"key_id":      result.KeyID,
		"components":  len(result.Components),
		"created_at":  result.CreatedAt,
	})
}

func keyListHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}
	ceremony := hsm.NewKeyCeremony(db, hsmProvider)
	keys, err := ceremony.ListActiveKeys(r.Context(), tenantID)
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": "list_failed", "detail": err.Error()})
		return
	}
	jsonResp(w, 200, map[string]interface{}{"keys": keys})
}

func keyAuditHandler(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	if db == nil {
		jsonResp(w, 503, map[string]interface{}{"error": "database_unavailable"})
		return
	}
	ceremonyID := r.URL.Query().Get("ceremony_id")
	if ceremonyID == "" {
		jsonResp(w, 400, map[string]interface{}{"error": "ceremony_id required"})
		return
	}
	ceremony := hsm.NewKeyCeremony(db, hsmProvider)
	log, err := ceremony.AuditLog(r.Context(), ceremonyID)
	if err != nil {
		jsonResp(w, 500, map[string]interface{}{"error": "audit_failed", "detail": err.Error()})
		return
	}
	jsonResp(w, 200, map[string]interface{}{"ceremony_id": ceremonyID, "log": log})
}

// --- Production Hardening ---
var (
	_reqCount uint64
	_errCount uint64
	_bootTime = time.Now()
)

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"ready":true,"service":"card-management-go"}`)
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fmt.Fprintf(w, `{"alive":true}`)
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	reqs := atomic.LoadUint64(&_reqCount)
	errs := atomic.LoadUint64(&_errCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"card-management-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"card-management-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"card-management-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

// --- Inter-Service HTTP Client with Retry & Circuit Breaker ---
type circuitBreaker struct {
	failures    int
	lastFailure time.Time
	threshold   int
	resetAfter  time.Duration
	mu          sync.Mutex
}

func (cb *circuitBreaker) allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.failures >= cb.threshold {
		if time.Since(cb.lastFailure) > cb.resetAfter {
			cb.failures = cb.threshold / 2 // half-open
			return true
		}
		return false
	}
	return true
}

func (cb *circuitBreaker) recordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.failures > 0 {
		cb.failures--
	}
}

func (cb *circuitBreaker) recordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures++
	cb.lastFailure = time.Now()
}

var _cb = &circuitBreaker{threshold: 5, resetAfter: 30 * time.Second}

func callService(method, url string, body interface{}) (map[string]interface{}, error) {
	if !_cb.allow() {
		return nil, fmt.Errorf("circuit breaker open for %s", url)
	}

	var lastErr error

	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(_jitterW11(time.Duration(1<<uint(attempt)) * 100 * time.Millisecond))
		}

		var req *http.Request
		if body != nil {
			jsonData, _ := json.Marshal(body)
			req, _ = http.NewRequest(method, url, bytes.NewBuffer(jsonData))
		} else {
			req, _ = http.NewRequest(method, url, nil)
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := sharedHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			_cb.recordFailure()
			log.Printf("[inter-service] %s %s attempt %d failed: %v", method, url, attempt+1, err)
			continue
		}

		if resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream %s returned %d", url, resp.StatusCode)
			_cb.recordFailure()
			continue
		}

		var result map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		_cb.recordSuccess()
		return result, nil
	}
	return nil, fmt.Errorf("all retries exhausted for %s: %w", url, lastErr)
}

func callCardKYCCheck(customerID string, cardType string) (map[string]interface{}, error) {
	level := "basic"
	if cardType == "credit" {
		level = "enhanced"
	}
	return callService("POST", kycCardURL+"/v1/verify", map[string]interface{}{
		"customer_id": customerID, "tier": level,
	})
}

func callDebitAccount(accountID string, amount float64, reference string) (map[string]interface{}, error) {
	return callService("POST", coreBankURL+"/v1/transfers", map[string]interface{}{
		"from_account": accountID, "amount": amount, "reference": reference, "type": "card_debit",
	})
}

// --- Counting Middleware ---
func countingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddUint64(&_reqCount, 1)
		rw := &responseWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(rw, r)
		if rw.status >= 400 {
			atomic.AddUint64(&_errCount, 1)
		}
	})
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

// --- Database Layer ---
var db *sql.DB

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Printf("[%s] DATABASE_URL not set — in-memory mode", serviceName)
		return
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[%s] DB open failed: %v — in-memory fallback", serviceName, err)
		db = nil
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err = db.Ping(); err != nil {
		log.Printf("[%s] DB ping failed: %v — in-memory fallback", serviceName, err)
		db = nil
		return
	}
	log.Printf("[%s] Postgres connected (pool: 25/5)", serviceName)
}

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

// expectedIssuer returns the expected JWT issuer: KEYCLOAK_ISSUER when set,
// otherwise KEYCLOAK_REALM_URL. Empty means issuer validation is skipped
// (a startup warning is logged by warnIfAuthUnconfigured).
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
		// Pass claims in context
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
// the verified JWT claims (C-15). When the token carries a tenant (or
// tenant_id) claim and it does not match the requested tenant, the request is
// rejected with 403 and false is returned. Fail-closed (wave-7.5): an empty
// requested tenant, missing verified claims, or a token without a tenant claim
// is rejected instead of being allowed.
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

// --- JWT Auth Middleware ---
func jwtAuthMiddleware(next http.Handler) http.Handler {
	// Chain-level guard delegates to the canonical RS256/JWKS verifier
	// (jwtMiddleware): every non-probe request gets real Keycloak signature
	// verification with exp/iss/aud enforcement; probe/health paths stay exempt.
	inner := jwtMiddleware(jwtRealmURL(), next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" || p == "/readyz" || p == "/livez" || p == "/metrics" || p == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// --- CORS + Security Headers Middleware ---
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedOrigins := os.Getenv("CORS_ALLOWED_ORIGINS")
		if allowedOrigins == "" {
			allowedOrigins = "https://dashboard.54bank.ng"
		}
		origin := r.Header.Get("Origin")
		for _, allowed := range strings.Split(allowedOrigins, ",") {
			if strings.TrimSpace(allowed) == origin {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Trace-Id")
		w.Header().Set("Access-Control-Max-Age", "86400")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sanitizeLogValue strips CR/LF and other control characters from
// client-supplied values (e.g. trace headers) before they reach log
// statements, preventing log injection/forgery (L-18). Output length is
// bounded to keep log lines small.
func sanitizeLogValue(s string) string {
	const maxLen = 128
	if len(s) > maxLen {
		s = s[:maxLen]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// --- Distributed Tracing ---
func traceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceID := sanitizeLogValue(r.Header.Get("X-Trace-Id"))
		if traceID == "" {
			traceID = sanitizeLogValue(r.Header.Get("traceparent"))
		}
		if traceID == "" {
			traceID = fmt.Sprintf("%x-%x", time.Now().UnixNano(), os.Getpid())
		}
		w.Header().Set("X-Trace-Id", traceID)
		r.Header.Set("X-Trace-Id", traceID)
		log.Printf("[%s] %s %s trace=%s", serviceName, r.Method, r.URL.Path, traceID)
		next.ServeHTTP(w, r)
	})
}

// --- Redis Caching Layer ---
var redisAddr string

func init() {
	redisAddr = os.Getenv("REDIS_URL")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
}

// W11 GPT-01: pooled go-redis client shared per service (replaces per-op TCP dial).
// Lazy init so REDIS_URL env override in init() is honored; DialTimeout kept as dial fallback.
var (
	redisClientOnce sync.Once
	redisClient     *redis.Client
	redisCtx        = context.Background()
)

func getRedisClient() *redis.Client {
	redisClientOnce.Do(func() {
		redisClient = redis.NewClient(&redis.Options{
			Addr:         redisAddr,
			DialTimeout:  2 * time.Second,
			ReadTimeout:  3 * time.Second,
			WriteTimeout: 3 * time.Second,
			PoolSize:     50,
		})
	})
	return redisClient
}

func cacheGet(key string) (string, bool) {
	s, err := getRedisClient().Get(redisCtx, key).Result()
	if err != nil {
		return "", false
	}
	return s, true
}
func cacheSet(key, value string, ttlSeconds int) {
	if err := getRedisClient().Set(redisCtx, key, value, time.Duration(ttlSeconds)*time.Second).Err(); err != nil {
		log.Printf("[%s] cacheSet(%s) failed: %v", serviceName, key, err)
	}
}

// --- mTLS Configuration ---
func getTLSConfig() (bool, string, string) {
	if os.Getenv("TLS_ENABLED") != "true" {
		return false, "", ""
	}
	cert := os.Getenv("TLS_CERT_PATH")
	key := os.Getenv("TLS_KEY_PATH")
	if cert == "" {
		cert = "/etc/54bank/certs/service.crt"
	}
	if key == "" {
		key = "/etc/54bank/certs/service.key"
	}
	return true, cert, key
}

func dbSourceTag() string {
	if os.Getenv("DATABASE_URL") != "" {
		return "database"
	}
	return "in-memory"
}

// --- Rate Limiter (token bucket) ---
type tokenBucket struct {
	mu       sync.Mutex
	tokens   float64
	max      float64
	refill   float64
	lastTime int64
}

var _rl = &tokenBucket{max: 100, refill: 100, tokens: 100, lastTime: time.Now().UnixNano()}

func (tb *tokenBucket) allow() bool {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	now := time.Now().UnixNano()
	elapsed := float64(now-tb.lastTime) / float64(time.Second)
	tb.lastTime = now
	tb.tokens = min64f(tb.max, tb.tokens+elapsed*tb.refill)
	if tb.tokens < 1 {
		return false
	}
	tb.tokens--
	return true
}

func min64f(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !_rl.allow() {
			w.Header().Set("Retry-After", "1")
			jsonResp(w, 429, map[string]interface{}{"error": "rate limit exceeded", "retry_after": 1})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ── MIDDLEWARE: Outbox Relay (Kafka) ────────────────────────────────────────

func startOutboxRelay(ctx context.Context, brokers string, topic string) {
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				relayOutbox(brokers, topic)
			}
		}
	}()
}

func relayOutbox(brokers string, topic string) {
	if db == nil {
		return
	}

	// Events are marked published ONLY after a confirmed Kafka produce.
	producer, err := getKafkaProducer(brokers)
	if err != nil {
		log.Printf("[outbox-relay] kafka unavailable: %v — events remain unpublished for retry", err)
		return
	}

	rows, err := db.Query(`SELECT id, event_type, aggregate_id, payload FROM outbox WHERE published = FALSE ORDER BY created_at LIMIT 100`)
	if err != nil {
		return
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id, eventType, aggID string
		var payload []byte
		if err := rows.Scan(&id, &eventType, &aggID, &payload); err != nil {
			continue
		}
		_, _, err := producer.SendMessage(&sarama.ProducerMessage{
			Topic: topic,
			Key:   sarama.StringEncoder(aggID),
			Value: sarama.ByteEncoder(payload),
		})
		if err != nil {
			log.Printf("[outbox-relay] publish failed for event %s: %v — leaving unpublished for retry", id, err)
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return
	}
	for _, id := range ids {
		if _, err := db.Exec(`UPDATE outbox SET published = TRUE WHERE id = $1`, id); err != nil {
			log.Printf("[outbox-relay] failed to mark event %s published: %v", id, err)
		}
	}
	if len(ids) > 0 {
		log.Printf("[outbox-relay] published %d events to kafka topic=%s", len(ids), topic)
	}
}

// getKafkaProducer lazily creates a shared sarama SyncProducer.
var kafkaProducer sarama.SyncProducer
var kafkaProducerMu sync.Mutex

func getKafkaProducer(brokers string) (sarama.SyncProducer, error) {
	kafkaProducerMu.Lock()
	defer kafkaProducerMu.Unlock()
	if kafkaProducer != nil {
		return kafkaProducer, nil
	}
	cfg := sarama.NewConfig()
	cfg.Producer.Return.Successes = true
	cfg.Producer.RequiredAcks = sarama.WaitForAll
	cfg.Producer.Retry.Max = 3
	p, err := sarama.NewSyncProducer(strings.Split(brokers, ","), cfg)
	if err != nil {
		return nil, err
	}
	kafkaProducer = p
	return kafkaProducer, nil
}

func initSchema() {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS cards (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    card_number_hash VARCHAR(64) NOT NULL,
    masked_pan VARCHAR(19) NOT NULL,
    customer_id UUID NOT NULL,
    account_id UUID NOT NULL,
    card_type VARCHAR(20) NOT NULL,
    scheme VARCHAR(20) NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'active',
    expiry_month INT NOT NULL,
    expiry_year INT NOT NULL,
    daily_limit_kobo BIGINT NOT NULL DEFAULT 50000000,
    monthly_limit_kobo BIGINT NOT NULL DEFAULT 500000000,
    pin_retries INT DEFAULT 0,
    last_used_at TIMESTAMPTZ,
    blocked_reason VARCHAR(100),
    tenant_id UUID NOT NULL,
    hsm_key_id VARCHAR(128),
    pin_block_encrypted TEXT,
    issued_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ
	)`)
	if err != nil {
		log.Fatalf("schema init failed: %v", err)
	}

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS hsm_key_metadata (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		tenant_id UUID NOT NULL,
		purpose VARCHAR(32) NOT NULL,
		algorithm VARCHAR(32) NOT NULL,
		key_type VARCHAR(32) NOT NULL DEFAULT 'ZONE',
		status VARCHAR(16) NOT NULL DEFAULT 'active',
		hsm_key_handle VARCHAR(128) NOT NULL,
		parent_key_id UUID,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		rotated_at TIMESTAMPTZ,
		destroyed_at TIMESTAMPTZ
	)`)
	if err != nil {
		log.Fatalf("hsm_key_metadata init failed: %v", err)
	}

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS key_ceremony_log (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		ceremony_id VARCHAR(64) NOT NULL,
		tenant_id UUID NOT NULL,
		step VARCHAR(64) NOT NULL,
		actor VARCHAR(128) NOT NULL,
		details JSONB,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	if err != nil {
		log.Fatalf("key_ceremony_log init failed: %v", err)
	}

	// Outbox for event sourcing
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS outbox (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		event_type VARCHAR(64) NOT NULL,
		aggregate_id VARCHAR(128) NOT NULL,
		payload JSONB NOT NULL,
		published BOOLEAN DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	if err != nil {
		log.Printf("outbox table creation (may already exist): %v", err)
	}

	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_cards_tenant ON cards(tenant_id)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_cards_status ON cards(status)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_cards_created ON cards(created_at DESC)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_key_meta_tenant ON hsm_key_metadata(tenant_id)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_key_meta_status ON hsm_key_metadata(status)`)
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_ceremony_log_ceremony ON key_ceremony_log(ceremony_id)`)
}

func domainHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		listRecords(w, r)
	case "POST":
		createRecord(w, r)
	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

func domainDetailHandler(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/cards/"), "/")
	id := parts[0]
	if id == "" {
		http.Error(w, `{"error":"id required"}`, http.StatusBadRequest)
		return
	}

	switch r.Method {
	case "GET":
		getRecord(w, r, id)
	case "PUT", "PATCH":
		updateRecord(w, r, id)
	case "DELETE":
		deleteRecord(w, r, id)
	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

func listRecords(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	limit := 50
	offset := 0

	query := `SELECT id, status, created_at FROM cards WHERE tenant_id::text = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`
	rows, err := db.QueryContext(r.Context(), query, tenantID, limit, offset)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var records []map[string]interface{}
	for rows.Next() {
		var id, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &status, &createdAt); err != nil {
			continue
		}
		records = append(records, map[string]interface{}{"id": id, "status": status, "created_at": createdAt})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"data": records, "count": len(records)})
}

func createRecord(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	tenantID := r.Header.Get("X-Tenant-ID")
	if !enforceTenantClaim(w, r, tenantID) {
		return
	}
	if tenantID == "" {
		http.Error(w, `{"error":"forbidden: tenant required"}`, http.StatusForbidden)
		return
	}
	body["tenant_id"] = tenantID

	payload, _ := json.Marshal(body)

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	var id string
	err = tx.QueryRowContext(r.Context(),
		`INSERT INTO cards (tenant_id, status) VALUES ($1, 'active') RETURNING id`,
		tenantID).Scan(&id)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	// Write to outbox in the SAME transaction as the domain write; an
	// outbox error aborts the transaction (fail closed), so the domain
	// row and its event can never diverge.
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"cards.created", id, string(payload)); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": "created"})
}

func getRecord(w http.ResponseWriter, r *http.Request, id string) {
	var status string
	var createdAt time.Time
	err := db.QueryRowContext(r.Context(),
		`SELECT status, created_at FROM cards WHERE id = $1`, id).Scan(&status, &createdAt)
	if err == sql.ErrNoRows {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": status, "created_at": createdAt})
}

func updateRecord(w http.ResponseWriter, r *http.Request, id string) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	status, _ := body["status"].(string)
	if status == "" {
		status = "updated"
	}

	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(r.Context(),
		`UPDATE cards SET status = $1, updated_at = NOW() WHERE id = $2`, status, id)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	payload, _ := json.Marshal(body)
	// Write to outbox in the SAME transaction as the domain write; an
	// outbox error aborts the transaction (fail closed), so the domain
	// row and its event can never diverge.
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"cards.updated", id, string(payload)); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": status})
}

func deleteRecord(w http.ResponseWriter, r *http.Request, id string) {
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(r.Context(),
		`UPDATE cards SET status = 'deleted', updated_at = NOW() WHERE id = $1`, id)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	// Write to outbox in the SAME transaction as the domain write; an
	// outbox error aborts the transaction (fail closed), so the domain
	// row and its event can never diverge.
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)`,
		"cards.deleted", id, `{"id":"`+id+`"}`); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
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
		// R3-NEW-6: no wildcard origin — echo the request Origin only when it is
		// on the CORS_ALLOWED_ORIGINS allowlist (comma-separated; restrictive default).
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

func validateCardTransaction(amount float64, cardStatus, txnType string, posEntryMode string) (bool, string) {
	if cardStatus != "active" {
		return false, "Card is not active: " + cardStatus
	}
	if amount <= 0 {
		return false, "Amount must be positive"
	}
	if txnType == "pos" && amount > 5000000 {
		return false, "POS limit is ₦5M per transaction"
	}
	if txnType == "web" && amount > 2000000 {
		return false, "Web limit is ₦2M per transaction"
	}
	return true, "Transaction approved"
}
func computeCardFee(txnType string, amount float64, isForeign bool) float64 {
	fee := 0.0
	if txnType == "pos" {
		fee = amount * 0.005
	} // 0.5% POS fee
	if isForeign {
		fee += amount * 0.035
	} // 3.5% forex markup
	return fee
}

// --- Alerting ---
type alertManager struct {
	rules []alertRule
	mu    sync.RWMutex
}

type alertRule struct {
	Name      string
	Metric    string
	Threshold float64
	Severity  string
}

var _alertMgr = &alertManager{
	rules: []alertRule{
		{"high_error_rate", "error_rate", 0.05, "critical"},
		{"high_latency", "p99_latency_ms", 5000, "warning"},
		{"db_connection_failures", "db_failures", 3, "critical"},
	},
}

func (am *alertManager) check() []map[string]interface{} {
	var fired []map[string]interface{}
	errRate := float64(atomic.LoadUint64(&_errCount)) / float64(max64(atomic.LoadUint64(&_reqCount), 1))
	if errRate > 0.05 {
		fired = append(fired, map[string]interface{}{"rule": "high_error_rate", "value": errRate, "severity": "critical"})
	}
	return fired
}

func max64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

func alertsHandler(w http.ResponseWriter, r *http.Request) {
	jsonResp(w, 200, map[string]interface{}{"alerts": _alertMgr.check(), "rules": len(_alertMgr.rules)})
}

// --- Graceful Degradation ---
type degradationState struct {
	dbAvailable    bool
	cacheAvailable bool
	upstreamOK     map[string]bool
	mu             sync.RWMutex
}

var _degrade = &degradationState{
	dbAvailable:    true,
	cacheAvailable: true,
	upstreamOK:     make(map[string]bool),
}

func (d *degradationState) setDB(ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dbAvailable = ok
}

func (d *degradationState) isDBAvailable() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.dbAvailable
}

func (d *degradationState) setUpstream(name string, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.upstreamOK[name] = ok
}

func degradationStatusHandler(w http.ResponseWriter, r *http.Request) {
	_degrade.mu.RLock()
	defer _degrade.mu.RUnlock()
	jsonResp(w, 200, map[string]interface{}{
		"service":         serviceName,
		"db_available":    _degrade.dbAvailable,
		"cache_available": _degrade.cacheAvailable,
		"upstreams":       _degrade.upstreamOK,
		"mode": func() string {
			if _degrade.dbAvailable {
				return "normal"
			}
			return "degraded"
		}(),
	})
}

// --- Integration Tests ---
func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func main() {
	port := os.Getenv("PORT")

	if port == "" {
		port = "8080"
	}
	initDB()
	if db != nil {
		initSchema()
	}

	// Initialize HSM provider eagerly so that misconfiguration fails fast.
	if _, err := getHSM(); err != nil {
		log.Printf("[%s] WARNING: HSM provider not available: %v", serviceName, err)
	} else {
		log.Printf("[%s] HSM provider initialized: %s", serviceName, hsmProvider.Name())
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", readyzHandler)

	mux.HandleFunc("/livez", livezHandler)

	mux.HandleFunc("/metrics", metricsHandler)

	mux.Handle("/v1/alerts", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(alertsHandler)))
	mux.Handle("/v1/degradation", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(degradationStatusHandler)))
	mux.HandleFunc("/healthz", healthHandler)
	mux.Handle("/api/list", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(listHandler)))
	mux.Handle("/api/stats", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(statsHandler)))
	mux.Handle("/api/get", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(getByIdHandler)))
	mux.Handle("/api/create", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(createHandler)))

	mux.Handle("/v1/cards/issue", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(issueCardHandler)))
	mux.Handle("/v1/cards/action", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(cardActionHandler)))
	mux.Handle("/v1/cards/pin-gen", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(pinGenHandler)))
	mux.Handle("/v1/cards/pin-verify", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(pinVerifyHandler)))

	// Key ceremony admin endpoints
	mux.Handle("/v1/admin/keys/ceremony", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(keyCeremonyHandler)))
	mux.Handle("/v1/admin/keys/list", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(keyListHandler)))
	mux.Handle("/v1/admin/keys/audit", jwtMiddleware(jwtRealmURL(), http.HandlerFunc(keyAuditHandler)))

	log.Printf("card-management-go listening on port %s", port)
	tlsEnabled, tlsCert, tlsKey := getTLSConfig()
	_ = tlsCert
	_ = tlsKey
	_ = tlsEnabled
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           rateLimitMiddleware(securityHeadersMiddleware(traceMiddleware(jwtAuthMiddleware(countingMiddleware(mux))))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()
	<-quit
	log.Println("[card-management-go] Shutdown signal received")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	if hsmProvider != nil {
		_ = hsmProvider.Close()
	}
	log.Println("[card-management-go] Server stopped gracefully")
}

// jwtRealmURL resolves the Keycloak realm URL for jwtMiddleware (added by
// scripts/fix-go-wire-jwt.py).
func jwtRealmURL() string {
	if v := os.Getenv("KEYCLOAK_REALM_URL"); v != "" {
		return v
	}
	return "http://keycloak:8080/realms/54bank"
}

func sanitizeInput(s string) string {
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "'", "&#39;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	s = strings.ReplaceAll(s, "\\", "")
	if len(s) > 10000 {
		s = s[:10000]
	}
	return s
}

func dbInsert(id, service, typ, status string, data []byte) error {
	if db == nil {
		return fmt.Errorf("no db")
	}
	_, err := db.Exec("INSERT INTO service_records (id, service, type, status, data) VALUES ($1,$2,$3,$4,$5)", id, service, typ, status, string(data))
	return err
}
