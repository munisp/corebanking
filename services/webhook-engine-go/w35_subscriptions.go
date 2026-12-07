package main

// W35h: webhook subscription CRUD + delivery inspection/retry endpoints
// (frontend /webhook-engine/* -> /api/v1/subscriptions*,
// /api/v1/deliveries/{id}, /api/v1/deliveries/{id}/retry).
// Backed by the existing webhooks + webhook_deliveries tables.
// Tenant-scoped, fail-closed 503, retry re-queues a real delivery row.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func w35WebhookTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		t = r.Header.Get("x-tenant-id")
	}
	if t == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":"x-tenant-id header required"}`)
		return "", false
	}
	return t, true
}

// GET /api/v1/subscriptions/{id}, POST /api/v1/subscriptions,
// PUT/DELETE /api/v1/subscriptions/{id}
func w35SubscriptionsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35WebhookTenant(w, r)
	if !ok {
		return
	}
	if db == nil {
		storeUnavailable(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/subscriptions")
	subID := strings.Trim(rest, "/")

	switch r.Method {
	case http.MethodPost:
		var req struct {
			URL    string   `json:"url"`
			Events []string `json:"events"`
			Secret string   `json:"secret"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
			return
		}
		if req.URL == "" || !strings.HasPrefix(req.URL, "https://") && !strings.HasPrefix(req.URL, "http://") {
			http.Error(w, `{"error":"valid url required"}`, http.StatusUnprocessableEntity)
			return
		}
		id := fmt.Sprintf("WH-%d", time.Now().UnixNano())
		eventsJSON, _ := json.Marshal(req.Events)
		_, err := db.ExecContext(r.Context(),
			`INSERT INTO webhooks (id, tenant_id, url, events, secret, active, version, created_at)
			 VALUES ($1,$2,$3,$4,$5,TRUE,'v1',$6)`,
			id, tenantID, req.URL, string(eventsJSON), req.Secret, time.Now().UTC().Format(time.RFC3339))
		if err != nil {
			storeUnavailable(w)
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "active": true})
	case http.MethodGet:
		if subID == "" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		var e WebhookEndpoint
		var eventsRaw string
		err := db.QueryRowContext(r.Context(),
			`SELECT id, tenant_id, url, events, secret, active, version, created_at
			 FROM webhooks WHERE id=$1 AND tenant_id=$2`, subID, tenantID,
		).Scan(&e.ID, &e.TenantID, &e.URL, &eventsRaw, &e.Secret, &e.Active, &e.Version, &e.CreatedAt)
		if err == sql.ErrNoRows {
			http.Error(w, `{"error":"subscription not found"}`, http.StatusNotFound)
			return
		}
		if err != nil {
			storeUnavailable(w)
			return
		}
		json.Unmarshal([]byte(eventsRaw), &e.Events)
		json.NewEncoder(w).Encode(e)
	case http.MethodPut:
		if subID == "" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		var req struct {
			URL    *string  `json:"url"`
			Events []string `json:"events"`
			Active *bool    `json:"active"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
			return
		}
		// field-allowlist update; only keys present in the body change
		if req.URL != nil {
			if _, err := db.ExecContext(r.Context(), `UPDATE webhooks SET url=$1 WHERE id=$2 AND tenant_id=$3`, *req.URL, subID, tenantID); err != nil {
				storeUnavailable(w)
				return
			}
		}
		if req.Events != nil {
			eventsJSON, _ := json.Marshal(req.Events)
			if _, err := db.ExecContext(r.Context(), `UPDATE webhooks SET events=$1 WHERE id=$2 AND tenant_id=$3`, string(eventsJSON), subID, tenantID); err != nil {
				storeUnavailable(w)
				return
			}
		}
		if req.Active != nil {
			if _, err := db.ExecContext(r.Context(), `UPDATE webhooks SET active=$1 WHERE id=$2 AND tenant_id=$3`, *req.Active, subID, tenantID); err != nil {
				storeUnavailable(w)
				return
			}
		}
		var exists string
		err := db.QueryRowContext(r.Context(), `SELECT id FROM webhooks WHERE id=$1 AND tenant_id=$2`, subID, tenantID).Scan(&exists)
		if err == sql.ErrNoRows {
			http.Error(w, `{"error":"subscription not found"}`, http.StatusNotFound)
			return
		}
		if err != nil {
			storeUnavailable(w)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"id": subID, "updated": true})
	case http.MethodDelete:
		if subID == "" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		res, err := db.ExecContext(r.Context(), `DELETE FROM webhooks WHERE id=$1 AND tenant_id=$2`, subID, tenantID)
		if err != nil {
			storeUnavailable(w)
			return
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			http.Error(w, `{"error":"subscription not found"}`, http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

// GET /api/v1/deliveries/{id}, POST /api/v1/deliveries/{id}/retry
func w35DeliverySubHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35WebhookTenant(w, r)
	if !ok {
		return
	}
	if db == nil {
		storeUnavailable(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/deliveries/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	id := parts[0]

	if len(parts) == 2 && parts[1] == "retry" {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		// re-queue: reset status/attempts on the real delivery row, scoped to
		// the tenant via the owning webhook endpoint
		var status string
		err := db.QueryRowContext(r.Context(),
			`UPDATE webhook_deliveries d SET status='pending', attempts=0
			  FROM webhooks wh
			 WHERE d.id=$1 AND d.endpoint_id=wh.id AND wh.tenant_id=$2
			 RETURNING d.status`, id, tenantID).Scan(&status)
		if err == sql.ErrNoRows {
			http.Error(w, `{"error":"delivery not found"}`, http.StatusNotFound)
			return
		}
		if err != nil {
			storeUnavailable(w)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "status": status, "requeued": true})
		return
	}

	if len(parts) == 1 && r.Method == http.MethodGet {
		var d WebhookDelivery
		err := db.QueryRowContext(r.Context(),
			`SELECT d.id, d.endpoint_id, d.event_type, d.status, d.http_status, d.attempts, d.response_time_ms, d.delivered_at
			 FROM webhook_deliveries d JOIN webhooks wh ON d.endpoint_id = wh.id
			 WHERE d.id=$1 AND wh.tenant_id=$2`, id, tenantID,
		).Scan(&d.ID, &d.EndpointID, &d.EventType, &d.Status, &d.HTTPStatus, &d.Attempts, &d.ResponseTime, &d.DeliveredAt)
		if err == sql.ErrNoRows {
			http.Error(w, `{"error":"delivery not found"}`, http.StatusNotFound)
			return
		}
		if err != nil {
			storeUnavailable(w)
			return
		}
		json.NewEncoder(w).Encode(d)
		return
	}
	http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
}
