// Idempotency middleware — DB-backed idempotency-key enforcement.
// Pattern: services/payments-hub-go (wave-12 C3-P1-B2).
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net/http"
)

func initIdempotencySchema() {
	if db == nil {
		return
	}
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS billing_idempotency_keys (
		tenant_id TEXT NOT NULL,
		idempotency_key TEXT NOT NULL,
		request_hash TEXT NOT NULL,
		status_code INT NOT NULL DEFAULT 0,
		response_body BYTEA,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		expires_at TIMESTAMPTZ NOT NULL DEFAULT NOW() + interval '24 hours',
		PRIMARY KEY (tenant_id, idempotency_key)
	)`)
	if err != nil {
		log.Printf("[%s] idempotency schema init failed: %v", serviceName, err)
	}
}

type idempotencyCachedResponse struct {
	Status int
	Body   []byte
}

func idempotencyGet(ctx context.Context, tenantID, key string) (idempotencyCachedResponse, bool) {
	if db == nil {
		return idempotencyCachedResponse{}, false
	}
	var status int
	var body []byte
	err := db.QueryRowContext(ctx,
		"SELECT status_code, response_body FROM billing_idempotency_keys WHERE tenant_id = $1 AND idempotency_key = $2 AND status_code > 0 AND expires_at > NOW()",
		tenantID, key).Scan(&status, &body)
	if err == nil && status > 0 {
		return idempotencyCachedResponse{Status: status, Body: body}, true
	}
	return idempotencyCachedResponse{}, false
}

func idempotencyAcquire(ctx context.Context, tenantID, key, reqHash string) (replay *idempotencyCachedResponse, acquired bool, err error) {
	if db == nil {
		return nil, false, fmt.Errorf("idempotency store not configured")
	}
	var claimed string
	cerr := db.QueryRowContext(ctx,
		`INSERT INTO billing_idempotency_keys (tenant_id, idempotency_key, request_hash, status_code, response_body, expires_at)
		 VALUES ($1, $2, $3, 0, $4, NOW() + interval '24 hours')
		 ON CONFLICT (tenant_id, idempotency_key) DO NOTHING RETURNING idempotency_key`,
		tenantID, key, reqHash, []byte("{}")).Scan(&claimed)
	if cerr == nil {
		return nil, true, nil
	}
	if cerr != sql.ErrNoRows {
		log.Printf("[%s] idempotency claim failed: %v", serviceName, cerr)
		return nil, false, fmt.Errorf("idempotency store error")
	}
	if cached, found := idempotencyGet(ctx, tenantID, key); found {
		return &cached, false, nil
	}
	return nil, false, nil
}

func idempotencyComplete(ctx context.Context, tenantID, key string, status int, body []byte) {
	if db == nil {
		return
	}
	if _, err := db.ExecContext(ctx,
		"UPDATE billing_idempotency_keys SET status_code = $4, response_body = $5, expires_at = NOW() + interval '24 hours' WHERE tenant_id = $1 AND idempotency_key = $2 AND request_hash = $3",
		tenantID, key, "", status, body); err != nil {
		log.Printf("[%s] idempotency completion failed: %v", serviceName, err)
	}
}

func idempotencyAbandon(ctx context.Context, tenantID, key string) {
	if db == nil {
		return
	}
	if _, err := db.ExecContext(ctx,
		"DELETE FROM billing_idempotency_keys WHERE tenant_id = $1 AND idempotency_key = $2 AND status_code = 0",
		tenantID, key); err != nil {
		log.Printf("[%s] idempotency abandon failed: %v", serviceName, err)
	}
}

func idempotencyHashBody(body []byte) string {
	h := sha256.New()
	h.Write(body)
	return fmt.Sprintf("%x", h.Sum(nil))
}

type idempotencyResponseRecorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *idempotencyResponseRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *idempotencyResponseRecorder) Write(b []byte) (int, error) {
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

// idempotencyMiddleware wraps mutating handlers with idempotency protection.
// Applied to the root mux so every POST/PUT/PATCH route is protected.
func idempotencyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch {
			next.ServeHTTP(w, r)
			return
		}
		// Skip idempotency on endpoints that don't accept it
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/livez" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		ikey := r.Header.Get("Idempotency-Key")
		if ikey == "" {
			ikey = r.Header.Get("idempotency-key")
		}
		if ikey == "" {
			// No idempotency key supplied — proceed (natural-key upserts remain as second line of defense)
			next.ServeHTTP(w, r)
			return
		}
		tenantID := r.Header.Get("X-Tenant-ID")
		if tenantID == "" {
			http.Error(w, `{"error":"forbidden: X-Tenant-ID required for idempotency"}`, http.StatusForbidden)
			return
		}

		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		reqHash := idempotencyHashBody(body)

		ctx := r.Context()
		replay, acquired, err := idempotencyAcquire(ctx, tenantID, ikey, reqHash)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":"idempotency state unavailable","code":"IDEMPOTENCY_STATE_UNAVAILABLE"}`))
			return
		}
		if replay != nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Idempotency-Replay", "true")
			w.WriteHeader(replay.Status)
			w.Write(replay.Body)
			return
		}
		if !acquired {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":"idempotency key in flight"}`))
			return
		}

		rw := &idempotencyResponseRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rw, r)

		if rw.status >= 200 && rw.status < 300 {
			idempotencyComplete(ctx, tenantID, ikey, rw.status, rw.body.Bytes())
		} else {
			idempotencyAbandon(ctx, tenantID, ikey)
		}
	})
}
