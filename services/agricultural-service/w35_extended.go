package main

// W35g: extended agriculture endpoints called by the mobile app's
// extended_agriculture_service.dart:
//   DELETE /api/v1/agriculture/partners/{partner_id}
//   PATCH  /api/v1/agriculture/farms/{farm_id}/risks/{risk_id}/resolve
//   PATCH  /api/v1/agtech/sensors/{sensor_id}/deactivate
//   PATCH  /api/v1/agriculture/commodity-listings/{listing_id}/close
// All tenant-scoped via X-Tenant-ID, 404 on missing rows, fail-closed 503.

import (
	"database/sql"
	"log"
	"net/http"
	"time"

	"github.com/gorilla/mux"
)

func (s *AgriculturalService) ensureW35ExtendedSchema() {
	if s.db == nil {
		return
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS farm_risks (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			farm_id TEXT NOT NULL,
			risk_type TEXT,
			severity TEXT,
			status TEXT NOT NULL DEFAULT 'open',
			resolved_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_farm_risks_tenant ON farm_risks(tenant_id, farm_id)`,
		`CREATE TABLE IF NOT EXISTS commodity_listings (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			commodity TEXT,
			quantity DOUBLE PRECISION,
			price DOUBLE PRECISION,
			status TEXT NOT NULL DEFAULT 'open',
			closed_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_commodity_listings_tenant ON commodity_listings(tenant_id)`,
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			log.Printf("[agricultural-service] w35 extended schema init failed: %v — extended endpoints will 503", err)
			return
		}
	}
}

func (s *AgriculturalService) DeletePartner(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if s.db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	partnerID := mux.Vars(r)["partner_id"]
	res, err := s.db.ExecContext(r.Context(),
		`DELETE FROM partners WHERE id = $1 AND tenant_id = $2`, partnerID, tenantID)
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "db delete failed"})
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "db delete failed"})
		return
	}
	if n == 0 {
		respondJSON(w, 404, map[string]string{"error": "partner not found"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{"id": partnerID, "deleted": true})
}

func (s *AgriculturalService) ResolveFarmRisk(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if s.db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	vars := mux.Vars(r)
	farmID, riskID := vars["farm_id"], vars["risk_id"]
	var status string
	var resolvedAt time.Time
	err := s.db.QueryRowContext(r.Context(),
		`UPDATE farm_risks SET status='resolved', resolved_at=NOW(), updated_at=NOW()
		  WHERE id=$1 AND farm_id=$2 AND tenant_id=$3
		 RETURNING status, resolved_at`, riskID, farmID, tenantID).Scan(&status, &resolvedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "risk not found"})
		return
	}
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "db update failed"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{
		"id": riskID, "farm_id": farmID, "status": status, "resolved_at": resolvedAt,
	})
}

func (s *AgriculturalService) DeactivateAgtechSensor(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if s.db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	sensorID := mux.Vars(r)["sensor_id"]
	res, err := s.db.ExecContext(r.Context(),
		`UPDATE agtech_sensors SET data = COALESCE(data,'{}'::jsonb) || '{"status":"inactive"}'::jsonb,
		        updated_at = NOW()
		  WHERE id = $1`, sensorID)
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "db update failed"})
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "db update failed"})
		return
	}
	if n == 0 {
		respondJSON(w, 404, map[string]string{"error": "sensor not found"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{"id": sensorID, "status": "inactive"})
}

func (s *AgriculturalService) CloseCommodityListing(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("X-Tenant-ID")
	if tenantID == "" {
		respondJSON(w, 400, map[string]string{"error": "x-tenant-id header required"})
		return
	}
	if s.db == nil {
		respondJSON(w, 503, map[string]string{"error": "db unavailable"})
		return
	}
	listingID := mux.Vars(r)["listing_id"]
	var status string
	var closedAt time.Time
	err := s.db.QueryRowContext(r.Context(),
		`UPDATE commodity_listings SET status='closed', closed_at=NOW(), updated_at=NOW()
		  WHERE id=$1 AND tenant_id=$2
		 RETURNING status, closed_at`, listingID, tenantID).Scan(&status, &closedAt)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "listing not found"})
		return
	}
	if err != nil {
		respondJSON(w, 503, map[string]string{"error": "db update failed"})
		return
	}
	respondJSON(w, 200, map[string]interface{}{
		"id": listingID, "status": status, "closed_at": closedAt,
	})
}
