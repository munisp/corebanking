package main

// W35h: warehouse receipts + warehouse registry endpoints
// (frontend: GET/POST /v1/receipts, GET /v1/receipts/{id},
// POST /v1/receipts/{id}/redeem, GET /v1/warehouses).
// PostgreSQL-backed, tenant-scoped (X-Tenant-ID set from verified JWT claims
// by jwtAuthMiddleware; 400 when absent), fail-closed 503 on store errors.

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/lib/pq"
)

var w35DB *sql.DB

func initW35DB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Printf("[warehouse-management-go] DATABASE_URL not set — receipts/warehouses endpoints will 503")
		return
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[warehouse-management-go] postgres open failed: %v — endpoints will 503", err)
		return
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		log.Printf("[warehouse-management-go] postgres ping failed: %v — endpoints will 503", err)
		db.Close()
		return
	}
	w35DB = db
	ensureW35WarehouseSchema()
}

func ensureW35WarehouseSchema() {
	if w35DB == nil {
		return
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS warehouses (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			name TEXT NOT NULL,
			location TEXT,
			capacity DOUBLE PRECISION NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'active',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_warehouses_tenant ON warehouses(tenant_id)`,
		`CREATE TABLE IF NOT EXISTS warehouse_receipts (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			warehouse_id TEXT,
			commodity TEXT,
			quantity DOUBLE PRECISION NOT NULL DEFAULT 0,
			unit TEXT,
			grade TEXT,
			owner TEXT,
			status TEXT NOT NULL DEFAULT 'active'
				CHECK (status IN ('active','pledged','redeemed','expired','cancelled')),
			idempotency_key TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_warehouse_receipts_tenant ON warehouse_receipts(tenant_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_warehouse_receipts_idem ON warehouse_receipts(tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL`,
	}
	for _, q := range stmts {
		if _, err := w35DB.Exec(q); err != nil {
			log.Printf("[warehouse-management-go] w35 schema init failed: %v — receipts endpoints will 503", err)
			return
		}
	}
}

func w35WarehouseTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		http.Error(w, `{"error":"x-tenant-id header required"}`, http.StatusBadRequest)
		return "", false
	}
	return t, true
}

func w35WarehouseID(prefix string) string { return prefix + strconv.FormatInt(time.Now().UnixNano(), 36) }

func w35WriteJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// GET/POST /v1/receipts
func w35ReceiptsHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35WarehouseTenant(w, r)
	if !ok {
		return
	}
	if w35DB == nil {
		w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		rows, err := w35DB.QueryContext(r.Context(),
			`SELECT id, warehouse_id, commodity, quantity, unit, grade, owner, status, created_at, updated_at
			 FROM warehouse_receipts WHERE tenant_id=$1 ORDER BY created_at DESC LIMIT 500`, tenantID)
		if err != nil {
			w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		defer rows.Close()
		items := []interface{}{}
		for rows.Next() {
			var id, status string
			var whID, commodity, unit, grade, owner *string
			var qty float64
			var created, updated time.Time
			if err := rows.Scan(&id, &whID, &commodity, &qty, &unit, &grade, &owner, &status, &created, &updated); err != nil {
				w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
				return
			}
			items = append(items, map[string]interface{}{
				"id": id, "warehouse_id": whID, "commodity": commodity, "quantity": qty,
				"unit": unit, "grade": grade, "owner": owner, "status": status,
				"created_at": created, "updated_at": updated,
			})
		}
		w35WriteJSON(w, 200, map[string]interface{}{"receipts": items, "total": len(items)})
	case http.MethodPost:
		var req struct {
			WarehouseID string  `json:"warehouse_id"`
			Commodity   string  `json:"commodity"`
			Quantity    float64 `json:"quantity"`
			Unit        string  `json:"unit"`
			Grade       string  `json:"grade"`
			Owner       string  `json:"owner"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w35WriteJSON(w, 400, map[string]string{"error": "invalid JSON body"})
			return
		}
		if req.Quantity <= 0 {
			w35WriteJSON(w, 422, map[string]string{"error": "quantity must be positive"})
			return
		}
		idem := r.Header.Get("Idempotency-Key")
		if idem == "" {
			idem = r.Header.Get("X-Idempotency-Key")
		}
		var idemPtr *string
		if idem != "" {
			idemPtr = &idem
			var existingID, existingStatus string
			err := w35DB.QueryRowContext(r.Context(),
				`SELECT id, status FROM warehouse_receipts WHERE tenant_id=$1 AND idempotency_key=$2`,
				tenantID, idem).Scan(&existingID, &existingStatus)
			if err == nil {
				w35WriteJSON(w, 200, map[string]interface{}{"id": existingID, "status": existingStatus, "idempotent_replay": true})
				return
			}
		}
		id := w35WarehouseID("WR")
		_, err := w35DB.ExecContext(r.Context(),
			`INSERT INTO warehouse_receipts (id, tenant_id, warehouse_id, commodity, quantity, unit, grade, owner, status, idempotency_key)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'active',$9)`,
			id, tenantID, req.WarehouseID, req.Commodity, req.Quantity, req.Unit, req.Grade, req.Owner, idemPtr)
		if err != nil {
			w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		w35WriteJSON(w, 201, map[string]interface{}{"id": id, "status": "active"})
	default:
		w35WriteJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// GET /v1/receipts/{id}, POST /v1/receipts/{id}/redeem
func w35ReceiptSubHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35WarehouseTenant(w, r)
	if !ok {
		return
	}
	if w35DB == nil {
		w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/receipts/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		w35WriteJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	id := parts[0]
	if len(parts) == 2 && parts[1] == "redeem" {
		if r.Method != http.MethodPost {
			w35WriteJSON(w, 405, map[string]string{"error": "method not allowed"})
			return
		}
		var status string
		var updated time.Time
		err := w35DB.QueryRowContext(r.Context(),
			`UPDATE warehouse_receipts SET status='redeemed', updated_at=NOW()
			  WHERE id=$1 AND tenant_id=$2 AND status IN ('active','pledged')
			 RETURNING status, updated_at`, id, tenantID).Scan(&status, &updated)
		if err == sql.ErrNoRows {
			w35WriteJSON(w, 404, map[string]string{"error": "receipt not found or not redeemable"})
			return
		}
		if err != nil {
			w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		w35WriteJSON(w, 200, map[string]interface{}{"id": id, "status": status, "updated_at": updated})
		return
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		var status string
		var whID, commodity, unit, grade, owner *string
		var qty float64
		var created, updated time.Time
		err := w35DB.QueryRowContext(r.Context(),
			`SELECT id, warehouse_id, commodity, quantity, unit, grade, owner, status, created_at, updated_at
			 FROM warehouse_receipts WHERE id=$1 AND tenant_id=$2`, id, tenantID,
		).Scan(&id, &whID, &commodity, &qty, &unit, &grade, &owner, &status, &created, &updated)
		if err == sql.ErrNoRows {
			w35WriteJSON(w, 404, map[string]string{"error": "receipt not found"})
			return
		}
		if err != nil {
			w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		w35WriteJSON(w, 200, map[string]interface{}{
			"id": id, "warehouse_id": whID, "commodity": commodity, "quantity": qty,
			"unit": unit, "grade": grade, "owner": owner, "status": status,
			"created_at": created, "updated_at": updated,
		})
		return
	}
	w35WriteJSON(w, 404, map[string]string{"error": "not found"})
}

// GET /v1/warehouses
func w35WarehousesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := w35WarehouseTenant(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w35WriteJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	if w35DB == nil {
		w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	rows, err := w35DB.QueryContext(r.Context(),
		`SELECT id, name, location, capacity, status, created_at FROM warehouses
		  WHERE tenant_id=$1 ORDER BY created_at ASC LIMIT 500`, tenantID)
	if err != nil {
		w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
		return
	}
	defer rows.Close()
	items := []interface{}{}
	for rows.Next() {
		var id, name, status string
		var location *string
		var capacity float64
		var created time.Time
		if err := rows.Scan(&id, &name, &location, &capacity, &status, &created); err != nil {
			w35WriteJSON(w, 503, map[string]string{"error": "database_unavailable"})
			return
		}
		items = append(items, map[string]interface{}{
			"id": id, "name": name, "location": location, "capacity": capacity, "status": status, "created_at": created,
		})
	}
	w35WriteJSON(w, 200, map[string]interface{}{"warehouses": items, "total": len(items)})
}
