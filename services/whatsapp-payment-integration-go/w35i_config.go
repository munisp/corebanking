package main

// Wave 35i: PUT /v1/config — tenant-scoped WhatsApp payment integration
// configuration (PG-backed upsert; gateway strips /whatsapp-payment-integration).

import (
	"encoding/json"
	"net/http"
)

type waPayConfig struct {
	DefaultCurrency string  `json:"default_currency"`
	FeePercent      float64 `json:"fee_percent"`
	Enabled         *bool   `json:"enabled"`
	WebhookURL      string  `json:"webhook_url"`
	DailyLimitKobo  int64   `json:"daily_limit_kobo"`
}

func ensureW35iWaPayConfigSchema() {
	if db == nil {
		return
	}
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS wa_pay_config (
		tenant_id TEXT PRIMARY KEY,
		default_currency TEXT NOT NULL DEFAULT 'NGN',
		fee_percent DOUBLE PRECISION NOT NULL DEFAULT 0,
		enabled BOOLEAN NOT NULL DEFAULT TRUE,
		webhook_url TEXT NOT NULL DEFAULT '',
		daily_limit_kobo BIGINT NOT NULL DEFAULT 0,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
}

func w35iWaPayConfigHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "PUT required"})
		return
	}
	if db == nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "X-Tenant-ID header is required"})
		return
	}
	var req waPayConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if req.FeePercent < 0 {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "fee_percent must be non-negative"})
		return
	}
	if req.DailyLimitKobo < 0 {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "daily_limit_kobo must be non-negative"})
		return
	}
	if req.DefaultCurrency == "" {
		req.DefaultCurrency = "NGN"
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	_, err := db.Exec(`INSERT INTO wa_pay_config
		(tenant_id, default_currency, fee_percent, enabled, webhook_url, daily_limit_kobo, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,NOW())
		ON CONFLICT (tenant_id) DO UPDATE SET
			default_currency = EXCLUDED.default_currency,
			fee_percent = EXCLUDED.fee_percent,
			enabled = EXCLUDED.enabled,
			webhook_url = EXCLUDED.webhook_url,
			daily_limit_kobo = EXCLUDED.daily_limit_kobo,
			updated_at = NOW()`,
		tenantID, req.DefaultCurrency, req.FeePercent, enabled, req.WebhookURL, req.DailyLimitKobo)
	if err != nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"tenant_id": tenantID, "default_currency": req.DefaultCurrency,
		"fee_percent": req.FeePercent, "enabled": enabled,
		"webhook_url": req.WebhookURL, "daily_limit_kobo": req.DailyLimitKobo,
		"updated": true,
	})
}
