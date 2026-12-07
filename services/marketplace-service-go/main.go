package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	serviceName = "marketplace-service-go"
	version     = "1.0.0"
	startTime   = time.Now()
)

// ─── Configuration ──────────────────────────────────────────────────────────

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

// ─── Database ───────────────────────────────────────────────────────────────

var dbpool *pgxpool.Pool

func initDB(ctx context.Context) (*pgxpool.Pool, error) {
	dsn := env("DATABASE_URL", "")
	if dsn == "" {
		return nil, fmt.Errorf("DATABASE_URL not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	config.MaxConns = int32(envInt("DB_MAX_CONNS", 25))
	config.MinConns = int32(envInt("DB_MIN_CONNS", 5))
	config.MaxConnLifetime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return pool, nil
}

func ensureSchema(ctx context.Context, pool *pgxpool.Pool) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS marketplace_partners (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			tenant_id UUID NOT NULL,
			name TEXT NOT NULL,
			description TEXT,
			category TEXT NOT NULL DEFAULT 'general',
			kyc_data JSONB DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'pending',
			created_by TEXT NOT NULL,
			approved_by TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_partners_tenant ON marketplace_partners(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_partners_status ON marketplace_partners(tenant_id, status)`,

		`CREATE TABLE IF NOT EXISTS marketplace_listings (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			tenant_id UUID NOT NULL,
			partner_id UUID NOT NULL REFERENCES marketplace_partners(id),
			title TEXT NOT NULL,
			description TEXT,
			category TEXT NOT NULL DEFAULT 'general',
			price_minor BIGINT NOT NULL CHECK (price_minor >= 0),
			currency CHAR(3) NOT NULL DEFAULT 'NGN',
			status TEXT NOT NULL DEFAULT 'draft',
			created_by TEXT NOT NULL,
			approved_by TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_listings_tenant ON marketplace_listings(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_listings_status ON marketplace_listings(tenant_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_listings_category ON marketplace_listings(tenant_id, category, status)`,

		`CREATE TABLE IF NOT EXISTS marketplace_orders (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			tenant_id UUID NOT NULL,
			buyer_id TEXT NOT NULL,
			listing_id UUID NOT NULL REFERENCES marketplace_listings(id),
			quantity INTEGER NOT NULL CHECK (quantity > 0),
			total_minor BIGINT NOT NULL CHECK (total_minor >= 0),
			currency CHAR(3) NOT NULL DEFAULT 'NGN',
			status TEXT NOT NULL DEFAULT 'pending',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_orders_tenant ON marketplace_orders(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_orders_buyer ON marketplace_orders(tenant_id, buyer_id)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_orders_status ON marketplace_orders(tenant_id, status)`,

		`CREATE TABLE IF NOT EXISTS marketplace_reviews (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			tenant_id UUID NOT NULL,
			order_id UUID NOT NULL REFERENCES marketplace_orders(id) ON DELETE CASCADE,
			buyer_id TEXT NOT NULL,
			rating INTEGER NOT NULL CHECK (rating >= 1 AND rating <= 5),
			comment TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(tenant_id, order_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_reviews_order ON marketplace_reviews(tenant_id, order_id)`,

		`CREATE TABLE IF NOT EXISTS marketplace_commission_rules (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			tenant_id UUID NOT NULL,
			category TEXT,
			partner_id UUID REFERENCES marketplace_partners(id),
			rate_basis_points INTEGER NOT NULL CHECK (rate_basis_points >= 0 AND rate_basis_points <= 10000),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(tenant_id, category, partner_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_comm_rules ON marketplace_commission_rules(tenant_id, category, partner_id)`,

		`CREATE TABLE IF NOT EXISTS marketplace_settlement_instructions (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			tenant_id UUID NOT NULL,
			order_id UUID NOT NULL REFERENCES marketplace_orders(id),
			partner_id UUID NOT NULL,
			gross_minor BIGINT NOT NULL CHECK (gross_minor >= 0),
			commission_minor BIGINT NOT NULL CHECK (commission_minor >= 0),
			net_minor BIGINT NOT NULL CHECK (net_minor >= 0),
			currency CHAR(3) NOT NULL DEFAULT 'NGN',
			status TEXT NOT NULL DEFAULT 'pending',
			payment_instruction_ref TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_settlements_tenant ON marketplace_settlement_instructions(tenant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_mp_settlements_order ON marketplace_settlement_instructions(tenant_id, order_id)`,

		`CREATE TABLE IF NOT EXISTS marketplace_idempotency_keys (
			idempotency_key TEXT NOT NULL,
			tenant_id UUID NOT NULL,
			entity_type TEXT NOT NULL,
			entity_id UUID,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (idempotency_key, tenant_id)
		)`,
	}
	for _, stmt := range stmts {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("schema init failed: %w", err)
		}
	}
	// Seed a global default commission rule if none exists for this tenant
	// (handled per-tenant at runtime via upsert logic if needed)
	return nil
}

// ─── JSON helpers ───────────────────────────────────────────────────────────

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Service", serviceName)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(data)
}

func respondError(w http.ResponseWriter, code int, msg string) {
	respondJSON(w, code, map[string]string{"error": msg})
}

// ─── Tenant middleware ──────────────────────────────────────────────────────

func tenantFromRequest(r *http.Request) (string, error) {
	tenant := r.Header.Get("X-Tenant-ID")
	if tenant == "" {
		tenant = r.Header.Get("x-tenant-id")
	}
	if tenant == "" {
		return "", fmt.Errorf("missing X-Tenant-ID header")
	}
	if _, err := uuid.Parse(tenant); err != nil {
		return "", fmt.Errorf("invalid tenant UUID")
	}
	return tenant, nil
}

func tenantMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/livez" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		tenant, err := tenantFromRequest(r)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		ctx := context.WithValue(r.Context(), "tenant_id", tenant)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ─── Idempotency ────────────────────────────────────────────────────────────

func requireIdempotencyKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			respondError(w, http.StatusBadRequest, "missing Idempotency-Key header")
			return
		}
		ctx := context.WithValue(r.Context(), "idempotency_key", key)
		next.ServeHTTP(w, r.WithContext(ctx))
	}
}

func checkIdempotency(ctx context.Context, pool *pgxpool.Pool, tenantID, key, entityType string) (existingID *uuid.UUID, err error) {
	if pool == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	var entityID *uuid.UUID
	var foundID uuid.UUID
	row := pool.QueryRow(ctx,
		`SELECT entity_id FROM marketplace_idempotency_keys WHERE idempotency_key = $1 AND tenant_id = $2`,
		key, tenantID)
	if err := row.Scan(&foundID); err == nil {
		return &foundID, nil
	} else if err != pgx.ErrNoRows {
		return nil, err
	}
	// Insert new idempotency key placeholder (will be updated with entity_id after creation)
	_, err = pool.Exec(ctx,
		`INSERT INTO marketplace_idempotency_keys (idempotency_key, tenant_id, entity_type) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		key, tenantID, entityType)
	if err != nil {
		return nil, err
	}
	return entityID, nil
}

func finalizeIdempotency(ctx context.Context, pool *pgxpool.Pool, tenantID, key string, entityID uuid.UUID) error {
	if pool == nil {
		return fmt.Errorf("database unavailable")
	}
	_, err := pool.Exec(ctx,
		`UPDATE marketplace_idempotency_keys SET entity_id = $1 WHERE idempotency_key = $2 AND tenant_id = $3`,
		entityID, key, tenantID)
	return err
}

// ─── Pagination helpers ─────────────────────────────────────────────────────

func parsePagination(r *http.Request) (limit, offset int) {
	limit = 20
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 && l <= 500 {
		limit = l
	}
	if o, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && o >= 0 {
		offset = o
	}
	return
}

// ─── Commission Engine ──────────────────────────────────────────────────────

func computeCommission(ctx context.Context, pool *pgxpool.Pool, tenantID string, listingID, partnerID uuid.UUID, grossMinor int64) (commissionMinor, netMinor int64, err error) {
	if pool == nil {
		return 0, 0, fmt.Errorf("database unavailable")
	}
	// Try partner-specific override
	var rateBasisPoints int64
	err = pool.QueryRow(ctx,
		`SELECT rate_basis_points FROM marketplace_commission_rules WHERE tenant_id = $1 AND partner_id = $2`,
		tenantID, partnerID).Scan(&rateBasisPoints)
	if err != nil && err != pgx.ErrNoRows {
		return 0, 0, err
	}
	// Try category default
	if err == pgx.ErrNoRows {
		var category string
		err = pool.QueryRow(ctx,
			`SELECT category FROM marketplace_listings WHERE id = $1 AND tenant_id = $2`,
			listingID, tenantID).Scan(&category)
		if err != nil && err != pgx.ErrNoRows {
			return 0, 0, err
		}
		if err == nil {
			err = pool.QueryRow(ctx,
				`SELECT rate_basis_points FROM marketplace_commission_rules WHERE tenant_id = $1 AND category = $2 AND partner_id IS NULL`,
				tenantID, category).Scan(&rateBasisPoints)
			if err != nil && err != pgx.ErrNoRows {
				return 0, 0, err
			}
		}
	}
	// Global default: 500 basis points = 5%
	if err == pgx.ErrNoRows {
		rateBasisPoints = 500
	}
	commissionMinor = (grossMinor * rateBasisPoints) / 10000
	netMinor = grossMinor - commissionMinor
	return commissionMinor, netMinor, nil
}

// ─── Domain Handlers: Partners ──────────────────────────────────────────────

type Partner struct {
	ID          uuid.UUID       `json:"id"`
	TenantID    uuid.UUID       `json:"tenant_id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Category    string          `json:"category"`
	KYCData     json.RawMessage `json:"kyc_data,omitempty"`
	Status      string          `json:"status"`
	CreatedBy   string          `json:"created_by"`
	ApprovedBy  *string         `json:"approved_by,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

func createPartnerHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	var req struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Category    string          `json:"category"`
		KYCData     json.RawMessage `json:"kyc_data"`
		CreatedBy   string          `json:"created_by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.Name == "" || req.CreatedBy == "" {
		respondError(w, http.StatusBadRequest, "name and created_by required")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	if req.Category == "" {
		req.Category = "general"
	}
	var kycData interface{}
	if len(req.KYCData) > 0 {
		kycData = req.KYCData
	} else {
		kycData = []byte("{}")
	}
	var id uuid.UUID
	err := pool.QueryRow(ctx,
		`INSERT INTO marketplace_partners (tenant_id, name, description, category, kyc_data, status, created_by)
		 VALUES ($1, $2, $3, $4, $5, 'pending', $6) RETURNING id`,
		tenantID, req.Name, req.Description, req.Category, kycData, req.CreatedBy).Scan(&id)
	if err != nil {
		log.Printf("[%s] partner insert failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error: partner not created")
		return
	}
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "status": "pending"})
}

func listPartnersHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	limit, offset := parsePagination(r)
	status := r.URL.Query().Get("status")
	rows, err := pool.Query(ctx,
		`SELECT id, tenant_id, name, description, category, kyc_data, status, created_by, approved_by, created_at, updated_at
		 FROM marketplace_partners WHERE tenant_id = $1 AND ($2 = '' OR status = $2)
		 ORDER BY created_at DESC LIMIT $3 OFFSET $4`,
		tenantID, status, limit, offset)
	if err != nil {
		log.Printf("[%s] partner list failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var partners []Partner
	for rows.Next() {
		var p Partner
		var approvedBy *string
		if err := rows.Scan(&p.ID, &p.TenantID, &p.Name, &p.Description, &p.Category, &p.KYCData, &p.Status, &p.CreatedBy, &approvedBy, &p.CreatedAt, &p.UpdatedAt); err != nil {
			continue
		}
		p.ApprovedBy = approvedBy
		partners = append(partners, p)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"partners": partners, "count": len(partners)})
}

func approvePartnerHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid partner id")
		return
	}
	var req struct {
		ApprovedBy string `json:"approved_by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.ApprovedBy == "" {
		respondError(w, http.StatusBadRequest, "approved_by required")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	// maker-checker: approver != creator
	var createdBy string
	err = pool.QueryRow(ctx,
		`SELECT created_by FROM marketplace_partners WHERE id = $1 AND tenant_id = $2`,
		id, tenantID).Scan(&createdBy)
	if err == pgx.ErrNoRows {
		respondError(w, http.StatusNotFound, "partner not found")
		return
	}
	if err != nil {
		log.Printf("[%s] partner lookup failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if createdBy == req.ApprovedBy {
		respondError(w, http.StatusForbidden, "approver cannot be the creator")
		return
	}
	_, err = pool.Exec(ctx,
		`UPDATE marketplace_partners SET status = 'approved', approved_by = $1, updated_at = NOW() WHERE id = $2 AND tenant_id = $3`,
		req.ApprovedBy, id, tenantID)
	if err != nil {
		log.Printf("[%s] partner approve failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "status": "approved"})
}

// ─── Domain Handlers: Listings ──────────────────────────────────────────────

type Listing struct {
	ID          uuid.UUID `json:"id"`
	TenantID    uuid.UUID `json:"tenant_id"`
	PartnerID   uuid.UUID `json:"partner_id"`
	Title       string    `json:"title"`
	Description string    `json:"description,omitempty"`
	Category    string    `json:"category"`
	PriceMinor  int64     `json:"price_minor"`
	Currency    string    `json:"currency"`
	Status      string    `json:"status"`
	CreatedBy   string    `json:"created_by"`
	ApprovedBy  *string   `json:"approved_by,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func createListingHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	var req struct {
		PartnerID   string `json:"partner_id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Category    string `json:"category"`
		PriceMinor  int64  `json:"price_minor"`
		Currency    string `json:"currency"`
		CreatedBy   string `json:"created_by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.PartnerID == "" || req.Title == "" || req.CreatedBy == "" || req.PriceMinor < 0 {
		respondError(w, http.StatusBadRequest, "partner_id, title, created_by required; price_minor must be >= 0")
		return
	}
	partnerID, err := uuid.Parse(req.PartnerID)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid partner_id")
		return
	}
	if req.Currency == "" {
		req.Currency = "NGN"
	}
	if len(req.Currency) != 3 {
		respondError(w, http.StatusBadRequest, "currency must be 3 characters")
		return
	}
	if req.Category == "" {
		req.Category = "general"
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	var id uuid.UUID
	err = pool.QueryRow(ctx,
		`INSERT INTO marketplace_listings (tenant_id, partner_id, title, description, category, price_minor, currency, status, created_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, 'draft', $8) RETURNING id`,
		tenantID, partnerID, req.Title, req.Description, req.Category, req.PriceMinor, req.Currency, req.CreatedBy).Scan(&id)
	if err != nil {
		log.Printf("[%s] listing insert failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error: listing not created")
		return
	}
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "status": "draft"})
}

func listListingsHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	limit, offset := parsePagination(r)
	category := r.URL.Query().Get("category")
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "live"
	}
	rows, err := pool.Query(ctx,
		`SELECT id, tenant_id, partner_id, title, description, category, price_minor, currency, status, created_by, approved_by, created_at, updated_at
		 FROM marketplace_listings WHERE tenant_id = $1 AND status = $2 AND ($3 = '' OR category = $3)
		 ORDER BY created_at DESC LIMIT $4 OFFSET $5`,
		tenantID, status, category, limit, offset)
	if err != nil {
		log.Printf("[%s] listing list failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var listings []Listing
	for rows.Next() {
		var l Listing
		var approvedBy *string
		if err := rows.Scan(&l.ID, &l.TenantID, &l.PartnerID, &l.Title, &l.Description, &l.Category, &l.PriceMinor, &l.Currency, &l.Status, &l.CreatedBy, &approvedBy, &l.CreatedAt, &l.UpdatedAt); err != nil {
			continue
		}
		l.ApprovedBy = approvedBy
		listings = append(listings, l)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"listings": listings, "count": len(listings)})
}

func submitListingHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid listing id")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	var status string
	err = pool.QueryRow(ctx,
		`SELECT status FROM marketplace_listings WHERE id = $1 AND tenant_id = $2`,
		id, tenantID).Scan(&status)
	if err == pgx.ErrNoRows {
		respondError(w, http.StatusNotFound, "listing not found")
		return
	}
	if err != nil {
		log.Printf("[%s] listing lookup failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if status != "draft" {
		respondError(w, http.StatusConflict, "listing must be in draft status to submit")
		return
	}
	_, err = pool.Exec(ctx,
		`UPDATE marketplace_listings SET status = 'submitted', updated_at = NOW() WHERE id = $1 AND tenant_id = $2`,
		id, tenantID)
	if err != nil {
		log.Printf("[%s] listing submit failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "status": "submitted"})
}

func approveListingHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid listing id")
		return
	}
	var req struct {
		ApprovedBy string `json:"approved_by"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.ApprovedBy == "" {
		respondError(w, http.StatusBadRequest, "approved_by required")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	var createdBy, status string
	err = pool.QueryRow(ctx,
		`SELECT created_by, status FROM marketplace_listings WHERE id = $1 AND tenant_id = $2`,
		id, tenantID).Scan(&createdBy, &status)
	if err == pgx.ErrNoRows {
		respondError(w, http.StatusNotFound, "listing not found")
		return
	}
	if err != nil {
		log.Printf("[%s] listing lookup failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if createdBy == req.ApprovedBy {
		respondError(w, http.StatusForbidden, "approver cannot be the creator")
		return
	}
	if status != "submitted" {
		respondError(w, http.StatusConflict, "listing must be in submitted status to approve")
		return
	}
	_, err = pool.Exec(ctx,
		`UPDATE marketplace_listings SET status = 'live', approved_by = $1, updated_at = NOW() WHERE id = $2 AND tenant_id = $3`,
		req.ApprovedBy, id, tenantID)
	if err != nil {
		log.Printf("[%s] listing approve failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "status": "live"})
}

func suspendListingHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid listing id")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	var status string
	err = pool.QueryRow(ctx,
		`SELECT status FROM marketplace_listings WHERE id = $1 AND tenant_id = $2`,
		id, tenantID).Scan(&status)
	if err == pgx.ErrNoRows {
		respondError(w, http.StatusNotFound, "listing not found")
		return
	}
	if err != nil {
		log.Printf("[%s] listing lookup failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if status != "live" {
		respondError(w, http.StatusConflict, "listing must be live to suspend")
		return
	}
	_, err = pool.Exec(ctx,
		`UPDATE marketplace_listings SET status = 'suspended', updated_at = NOW() WHERE id = $1 AND tenant_id = $2`,
		id, tenantID)
	if err != nil {
		log.Printf("[%s] listing suspend failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "status": "suspended"})
}

// ─── Domain Handlers: Orders ────────────────────────────────────────────────

type Order struct {
	ID         uuid.UUID `json:"id"`
	TenantID   uuid.UUID `json:"tenant_id"`
	BuyerID    string    `json:"buyer_id"`
	ListingID  uuid.UUID `json:"listing_id"`
	Quantity   int       `json:"quantity"`
	TotalMinor int64     `json:"total_minor"`
	Currency   string    `json:"currency"`
	Status     string    `json:"status"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func createOrderHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	idempotencyKey := ctx.Value("idempotency_key").(string)
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)

	existingID, err := checkIdempotency(ctx, pool, tenantIDStr, idempotencyKey, "order")
	if err != nil {
		log.Printf("[%s] idempotency check failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if existingID != nil {
		// Return existing order
		var order Order
		err = pool.QueryRow(ctx,
			`SELECT id, tenant_id, buyer_id, listing_id, quantity, total_minor, currency, status, created_at, updated_at
			 FROM marketplace_orders WHERE id = $1 AND tenant_id = $2`,
			*existingID, tenantID).Scan(&order.ID, &order.TenantID, &order.BuyerID, &order.ListingID, &order.Quantity, &order.TotalMinor, &order.Currency, &order.Status, &order.CreatedAt, &order.UpdatedAt)
		if err != nil {
			log.Printf("[%s] existing order lookup failed: %v", serviceName, err)
			respondError(w, http.StatusServiceUnavailable, "database error")
			return
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"id": order.ID, "status": order.Status, "existing": true, "order": order})
		return
	}

	var req struct {
		BuyerID   string `json:"buyer_id"`
		ListingID string `json:"listing_id"`
		Quantity  int    `json:"quantity"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.BuyerID == "" || req.ListingID == "" || req.Quantity <= 0 {
		respondError(w, http.StatusBadRequest, "buyer_id, listing_id required; quantity must be > 0")
		return
	}
	listingID, err := uuid.Parse(req.ListingID)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid listing_id")
		return
	}
	// Look up listing to compute total server-side
	var priceMinor int64
	var currency, listingStatus string
	err = pool.QueryRow(ctx,
		`SELECT price_minor, currency, status FROM marketplace_listings WHERE id = $1 AND tenant_id = $2`,
		listingID, tenantID).Scan(&priceMinor, &currency, &listingStatus)
	if err == pgx.ErrNoRows {
		respondError(w, http.StatusNotFound, "listing not found")
		return
	}
	if err != nil {
		log.Printf("[%s] listing lookup failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if listingStatus != "live" {
		respondError(w, http.StatusConflict, "listing is not live")
		return
	}
	totalMinor := priceMinor * int64(req.Quantity)

	var id uuid.UUID
	err = pool.QueryRow(ctx,
		`INSERT INTO marketplace_orders (tenant_id, buyer_id, listing_id, quantity, total_minor, currency, status)
		 VALUES ($1, $2, $3, $4, $5, $6, 'pending') RETURNING id`,
		tenantID, req.BuyerID, listingID, req.Quantity, totalMinor, currency).Scan(&id)
	if err != nil {
		log.Printf("[%s] order insert failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error: order not created")
		return
	}
	if err := finalizeIdempotency(ctx, pool, tenantIDStr, idempotencyKey, id); err != nil {
		log.Printf("[%s] idempotency finalize failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "status": "pending", "total_minor": totalMinor, "currency": currency})
}

func getOrderHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid order id")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	var order Order
	err = pool.QueryRow(ctx,
		`SELECT id, tenant_id, buyer_id, listing_id, quantity, total_minor, currency, status, created_at, updated_at
		 FROM marketplace_orders WHERE id = $1 AND tenant_id = $2`,
		id, tenantID).Scan(&order.ID, &order.TenantID, &order.BuyerID, &order.ListingID, &order.Quantity, &order.TotalMinor, &order.Currency, &order.Status, &order.CreatedAt, &order.UpdatedAt)
	if err == pgx.ErrNoRows {
		respondError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		log.Printf("[%s] order get failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	respondJSON(w, http.StatusOK, order)
}

func settleOrderHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	idempotencyKey := ctx.Value("idempotency_key").(string)
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)

	idStr := chi.URLParam(r, "id")
	orderID, err := uuid.Parse(idStr)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid order id")
		return
	}

	// Check idempotency for settlement
	existingID, err := checkIdempotency(ctx, pool, tenantIDStr, idempotencyKey, "settlement")
	if err != nil {
		log.Printf("[%s] idempotency check failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if existingID != nil {
		var settlement struct {
			ID uuid.UUID `json:"id"`
		}
		err = pool.QueryRow(ctx,
			`SELECT id FROM marketplace_settlement_instructions WHERE id = $1 AND tenant_id = $2`,
			*existingID, tenantID).Scan(&settlement.ID)
		if err != nil {
			log.Printf("[%s] existing settlement lookup failed: %v", serviceName, err)
			respondError(w, http.StatusServiceUnavailable, "database error")
			return
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"id": settlement.ID, "existing": true})
		return
	}

	var order Order
	err = pool.QueryRow(ctx,
		`SELECT id, tenant_id, buyer_id, listing_id, quantity, total_minor, currency, status
		 FROM marketplace_orders WHERE id = $1 AND tenant_id = $2`,
		orderID, tenantID).Scan(&order.ID, &order.TenantID, &order.BuyerID, &order.ListingID, &order.Quantity, &order.TotalMinor, &order.Currency, &order.Status)
	if err == pgx.ErrNoRows {
		respondError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		log.Printf("[%s] order lookup failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if order.Status != "pending" {
		respondError(w, http.StatusConflict, "order must be pending to settle")
		return
	}

	// Get partner_id from listing
	var partnerID uuid.UUID
	err = pool.QueryRow(ctx,
		`SELECT partner_id FROM marketplace_listings WHERE id = $1 AND tenant_id = $2`,
		order.ListingID, tenantID).Scan(&partnerID)
	if err != nil {
		log.Printf("[%s] listing partner lookup failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}

	commissionMinor, netMinor, err := computeCommission(ctx, pool, tenantIDStr, order.ListingID, partnerID, order.TotalMinor)
	if err != nil {
		log.Printf("[%s] commission computation failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}

	// Create settlement instruction
	var settlementID uuid.UUID
	err = pool.QueryRow(ctx,
		`INSERT INTO marketplace_settlement_instructions (tenant_id, order_id, partner_id, gross_minor, commission_minor, net_minor, currency, status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending') RETURNING id`,
		tenantID, orderID, partnerID, order.TotalMinor, commissionMinor, netMinor, order.Currency).Scan(&settlementID)
	if err != nil {
		log.Printf("[%s] settlement insert failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error: settlement not created")
		return
	}

	// Update order status to settled
	_, err = pool.Exec(ctx,
		`UPDATE marketplace_orders SET status = 'settled', updated_at = NOW() WHERE id = $1 AND tenant_id = $2`,
		orderID, tenantID)
	if err != nil {
		log.Printf("[%s] order settle update failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}

	if err := finalizeIdempotency(ctx, pool, tenantIDStr, idempotencyKey, settlementID); err != nil {
		log.Printf("[%s] idempotency finalize failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"id":               settlementID,
		"order_id":         orderID,
		"gross_minor":      order.TotalMinor,
		"commission_minor": commissionMinor,
		"net_minor":        netMinor,
		"currency":         order.Currency,
		"status":           "pending",
	})
}

func cancelOrderHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	idStr := chi.URLParam(r, "id")
	orderID, err := uuid.Parse(idStr)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid order id")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	var status string
	err = pool.QueryRow(ctx,
		`SELECT status FROM marketplace_orders WHERE id = $1 AND tenant_id = $2`,
		orderID, tenantID).Scan(&status)
	if err == pgx.ErrNoRows {
		respondError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		log.Printf("[%s] order lookup failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if status != "pending" {
		respondError(w, http.StatusConflict, "order must be pending to cancel")
		return
	}
	_, err = pool.Exec(ctx,
		`UPDATE marketplace_orders SET status = 'cancelled', updated_at = NOW() WHERE id = $1 AND tenant_id = $2`,
		orderID, tenantID)
	if err != nil {
		log.Printf("[%s] order cancel failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"id": orderID, "status": "cancelled"})
}

// ─── Domain Handlers: Reviews ───────────────────────────────────────────────

type Review struct {
	ID        uuid.UUID `json:"id"`
	TenantID  uuid.UUID `json:"tenant_id"`
	OrderID   uuid.UUID `json:"order_id"`
	BuyerID   string    `json:"buyer_id"`
	Rating    int       `json:"rating"`
	Comment   string    `json:"comment,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

func createReviewHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	idStr := chi.URLParam(r, "id")
	orderID, err := uuid.Parse(idStr)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid order id")
		return
	}
	var req struct {
		BuyerID string `json:"buyer_id"`
		Rating  int    `json:"rating"`
		Comment string `json:"comment"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.BuyerID == "" {
		respondError(w, http.StatusBadRequest, "buyer_id required")
		return
	}
	if req.Rating < 1 || req.Rating > 5 {
		respondError(w, http.StatusBadRequest, "rating must be between 1 and 5")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	// Verify order exists and belongs to buyer
	var buyerID, orderStatus string
	err = pool.QueryRow(ctx,
		`SELECT buyer_id, status FROM marketplace_orders WHERE id = $1 AND tenant_id = $2`,
		orderID, tenantID).Scan(&buyerID, &orderStatus)
	if err == pgx.ErrNoRows {
		respondError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		log.Printf("[%s] order lookup failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	if buyerID != req.BuyerID {
		respondError(w, http.StatusForbidden, "buyer mismatch")
		return
	}
	if orderStatus != "settled" {
		respondError(w, http.StatusConflict, "order must be settled before review")
		return
	}
	var id uuid.UUID
	err = pool.QueryRow(ctx,
		`INSERT INTO marketplace_reviews (tenant_id, order_id, buyer_id, rating, comment)
		 VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		tenantID, orderID, req.BuyerID, req.Rating, req.Comment).Scan(&id)
	if err != nil {
		// Likely duplicate review
		if strings.Contains(err.Error(), "unique constraint") || strings.Contains(err.Error(), "duplicate key") {
			respondError(w, http.StatusConflict, "review already exists for this order")
			return
		}
		log.Printf("[%s] review insert failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error: review not created")
		return
	}
	respondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "rating": req.Rating})
}

// ─── Domain Handlers: Settlements ───────────────────────────────────────────

type SettlementInstruction struct {
	ID                    uuid.UUID `json:"id"`
	TenantID              uuid.UUID `json:"tenant_id"`
	OrderID               uuid.UUID `json:"order_id"`
	PartnerID             uuid.UUID `json:"partner_id"`
	GrossMinor            int64     `json:"gross_minor"`
	CommissionMinor       int64     `json:"commission_minor"`
	NetMinor              int64     `json:"net_minor"`
	Currency              string    `json:"currency"`
	Status                string    `json:"status"`
	PaymentInstructionRef *string   `json:"payment_instruction_ref,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

func listSettlementsHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := dbpool
	if pool == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	tenantIDStr := ctx.Value("tenant_id").(string)
	tenantID, _ := uuid.Parse(tenantIDStr)
	limit, offset := parsePagination(r)
	status := r.URL.Query().Get("status")
	rows, err := pool.Query(ctx,
		`SELECT id, tenant_id, order_id, partner_id, gross_minor, commission_minor, net_minor, currency, status, payment_instruction_ref, created_at, updated_at
		 FROM marketplace_settlement_instructions WHERE tenant_id = $1 AND ($2 = '' OR status = $2)
		 ORDER BY created_at DESC LIMIT $3 OFFSET $4`,
		tenantID, status, limit, offset)
	if err != nil {
		log.Printf("[%s] settlement list failed: %v", serviceName, err)
		respondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var settlements []SettlementInstruction
	for rows.Next() {
		var s SettlementInstruction
		var ref *string
		if err := rows.Scan(&s.ID, &s.TenantID, &s.OrderID, &s.PartnerID, &s.GrossMinor, &s.CommissionMinor, &s.NetMinor, &s.Currency, &s.Status, &ref, &s.CreatedAt, &s.UpdatedAt); err != nil {
			continue
		}
		s.PaymentInstructionRef = ref
		settlements = append(settlements, s)
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"settlements": settlements, "count": len(settlements)})
}

// ─── Health & Readiness ─────────────────────────────────────────────────────

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"service":     serviceName,
		"status":      "healthy",
		"version":     version,
		"uptime_secs": int(time.Since(startTime).Seconds()),
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	ready := true
	if dbpool != nil {
		if err := dbpool.Ping(r.Context()); err != nil {
			ready = false
		}
	}
	if ready {
		respondJSON(w, http.StatusOK, map[string]interface{}{"ready": true, "service": serviceName})
	} else {
		respondError(w, http.StatusServiceUnavailable, "not ready")
	}
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]interface{}{"alive": true})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=%q} 0\n", serviceName)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=%q} 0\n", serviceName)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=%q} %.0f\n", serviceName, time.Since(startTime).Seconds())
}

// ─── Security Headers ───────────────────────────────────────────────────────

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedOrigins := env("CORS_ALLOWED_ORIGINS", "https://dashboard.54bank.ng")
		origin := r.Header.Get("Origin")
		for _, allowed := range strings.Split(allowedOrigins, ",") {
			if strings.TrimSpace(allowed) == origin && origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Tenant-ID, X-User-ID, X-Request-ID, Idempotency-Key")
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

// ─── Main ───────────────────────────────────────────────────────────────────

func main() {
	port := env("PORT", "8150")
	ctx := context.Background()
	var err error
	dbpool, err = initDB(ctx)
	if err != nil {
		log.Printf("[%s] database initialization failed: %v — service starting without DB", serviceName, err)
	} else {
		if err := ensureSchema(ctx, dbpool); err != nil {
			log.Printf("[%s] schema initialization failed: %v", serviceName, err)
		}
	}

	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.RequestID)
	r.Use(securityHeaders)
	r.Use(tenantMiddleware)

	// Health probes (no tenant required)
	r.Get("/healthz", healthzHandler)
	r.Get("/readyz", readyzHandler)
	r.Get("/livez", livezHandler)
	r.Get("/metrics", metricsHandler)

	// Partners
	r.Post("/v1/marketplace/partners", createPartnerHandler)
	r.Get("/v1/marketplace/partners", listPartnersHandler)
	r.Post("/v1/marketplace/partners/{id}/approve", approvePartnerHandler)

	// Listings
	r.Post("/v1/marketplace/listings", createListingHandler)
	r.Get("/v1/marketplace/listings", listListingsHandler)
	r.Post("/v1/marketplace/listings/{id}/submit", submitListingHandler)
	r.Post("/v1/marketplace/listings/{id}/approve", approveListingHandler)
	r.Post("/v1/marketplace/listings/{id}/suspend", suspendListingHandler)

	// Orders
	r.Post("/v1/marketplace/orders", requireIdempotencyKey(createOrderHandler))
	r.Get("/v1/marketplace/orders/{id}", getOrderHandler)
	r.Post("/v1/marketplace/orders/{id}/settle", requireIdempotencyKey(settleOrderHandler))
	r.Post("/v1/marketplace/orders/{id}/cancel", cancelOrderHandler)
	r.Post("/v1/marketplace/orders/{id}/review", createReviewHandler)

	// Settlements
	r.Get("/v1/marketplace/settlements", listSettlementsHandler)

	server := &http.Server{
		Addr:              ":" + port,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		log.Printf("[%s] v%s starting on :%s", serviceName, version, port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[%s] server error: %v", serviceName, err)
		}
	}()
	<-quit
	log.Printf("[%s] shutdown signal received", serviceName)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	if dbpool != nil {
		dbpool.Close()
	}
	log.Printf("[%s] server stopped gracefully", serviceName)
}
