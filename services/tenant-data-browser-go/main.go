// tenant-data-browser-go — tenant-scoped operational data browser for 54Bank admin consoles.
//
// Serves the /api/db/* read surface used by tenant-admin and 54link admin workspaces:
//   GET /api/db/{resource}             — paginated list (newest first)
//   GET /api/db/{resource}/stats/count — row count
//   GET /api/db/{resource}/{id}        — single row by primary key
//
// House rules: PostgreSQL is the only store; fail-closed 503 on DB errors;
// X-Tenant-ID required on every route (400 if missing); resources are a strict
// allowlist mapped to real platform tables (no arbitrary SQL).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// resource -> platform table (quoted exactly as created; camelCase tables are
// drizzle-managed, snake_case are golang-migrate managed).
var resourceTables = map[string]string{
	"agent-banking-agents":  `"agent_kyc_agents"`,
	"agri-esg-impact":       `"agri_esg_impact"`,
	"aml-alerts":            `"amlAlerts"`,
	"audit-trail":           `"audit_trail"`,
	"billing-accounts":      `"accounts"`,
	"customer-approvals":    `"customerApprovals"`,
	"efass-returns":         `"efassReturns"`,
	"escrow-documents":      `"escrowDocuments"`,
	"esusu-groups":          `"esusuGroups"`,
	"fx-trades":             `"fxTrades"`,
	"gl-accounts":           `"glAccounts"`,
	"regulatory-reports":    `"regulatoryReports"`,
	"sw-cache-strategies":   `"sw_cache_strategies"`,
	"tenant-feature-flags":  `"feature_flags"`,
	"tenants":               `"tenants"`,
	"virtual-accounts":      `"virtual_accounts"`,
}

var identRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

type server struct {
	db *pgxpool.Pool
	// introspected per-table metadata, loaded at startup and refreshed on 404-column errors
	cols map[string]*tableMeta
}

type tableMeta struct {
	tenantCol string // "tenant_id" / "tenantId" / "" (table is tenant-less, e.g. tenants itself)
	idCol     string // primary key column, default "id"
	timeCol   string // created_at-ish column for ordering, "" if none
}

func main() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://banking:banking_dev_password@postgres:5432/banking54?sslmode=disable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}
	s := &server{db: pool, cols: map[string]*tableMeta{}}

	r := chi.NewRouter()
	r.Use(securityHeaders)
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	r.Get("/readyz", s.readyz)
	r.Route("/api/db", func(r chi.Router) {
		r.Use(s.tenantGuard)
		r.Get("/{resource}", s.list)
		r.Get("/{resource}/stats/count", s.count)
		r.Get("/{resource}/{id}", s.getOne)
	})
	port := os.Getenv("PORT")
	if port == "" {
		port = "8151"
	}
	log.Printf("tenant-data-browser-go listening on :%s", port)
	log.Fatal(http.ListenAndServe(":"+port, r))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func tenantFrom(r *http.Request) (string, error) {
	t := r.Header.Get("X-Tenant-ID")
	if t == "" {
		t = r.Header.Get("x-tenant-id")
	}
	if t == "" {
		return "", errors.New("missing tenant")
	}
	if !identRe.MatchString(t) {
		return "", errors.New("invalid tenant")
	}
	return t, nil
}

func (s *server) tenantGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := tenantFrom(r); err != nil {
			writeError(w, 400, "missing or invalid X-Tenant-ID")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) readyz(w http.ResponseWriter, _ *http.Request) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		writeError(w, 503, "database unavailable")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ready"})
}

// meta introspects information_schema once per table; fails closed on error.
func (s *server) meta(ctx context.Context, resource string) (*tableMeta, error) {
	if m, ok := s.cols[resource]; ok {
		return m, nil
	}
	table, ok := resourceTables[resource]
	if !ok {
		return nil, nil // unknown resource -> 404
	}
	unquoted := strings.Trim(table, `"`)
	rows, err := s.db.Query(ctx,
		`SELECT column_name FROM information_schema.columns WHERE table_name = $1`, unquoted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := &tableMeta{idCol: "id"}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		switch c {
		case "tenant_id", "tenantId":
			m.tenantCol = c
		case "created_at", "createdAt":
			m.timeCol = c
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.cols[resource] = m
	return m, nil
}

func clampLimit(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 50
	}
	if n > 500 {
		return 500
	}
	return n
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	resource := chi.URLParam(r, "resource")
	tenant, _ := tenantFrom(r)
	m, err := s.meta(r.Context(), resource)
	if err != nil {
		writeError(w, 503, "database error")
		return
	}
	if m == nil {
		writeError(w, 404, "unknown resource")
		return
	}
	table := resourceTables[resource]
	where, args := "", []any{}
	if m.tenantCol != "" {
		where = fmt.Sprintf(`WHERE "%s" = $1`, m.tenantCol)
		args = append(args, tenant)
	}
	order := ""
	if m.timeCol != "" {
		order = fmt.Sprintf(` ORDER BY "%s" DESC`, m.timeCol)
	}
	limit := clampLimit(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	q := fmt.Sprintf(`SELECT row_to_json(t) FROM (SELECT * FROM %s %s%s LIMIT %d OFFSET %d) t`,
		table, where, order, limit, offset)
	rows, err := s.db.Query(r.Context(), q, args...)
	if err != nil {
		writeError(w, 503, "database error")
		return
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(&raw); err != nil {
			writeError(w, 503, "database error")
			return
		}
		out = append(out, raw)
	}
	if err := rows.Err(); err != nil {
		writeError(w, 503, "database error")
		return
	}
	writeJSON(w, 200, map[string]any{"resource": resource, "count": len(out), "items": out})
}

func (s *server) count(w http.ResponseWriter, r *http.Request) {
	resource := chi.URLParam(r, "resource")
	tenant, _ := tenantFrom(r)
	m, err := s.meta(r.Context(), resource)
	if err != nil {
		writeError(w, 503, "database error")
		return
	}
	if m == nil {
		writeError(w, 404, "unknown resource")
		return
	}
	where, args := "", []any{}
	if m.tenantCol != "" {
		where = fmt.Sprintf(`WHERE "%s" = $1`, m.tenantCol)
		args = append(args, tenant)
	}
	var n int64
	err = s.db.QueryRow(r.Context(),
		fmt.Sprintf(`SELECT count(*) FROM %s %s`, resourceTables[resource], where), args...).Scan(&n)
	if err != nil {
		writeError(w, 503, "database error")
		return
	}
	writeJSON(w, 200, map[string]any{"resource": resource, "count": n})
}

func (s *server) getOne(w http.ResponseWriter, r *http.Request) {
	resource := chi.URLParam(r, "resource")
	id := chi.URLParam(r, "id")
	if !identRe.MatchString(id) {
		writeError(w, 400, "invalid id")
		return
	}
	tenant, _ := tenantFrom(r)
	m, err := s.meta(r.Context(), resource)
	if err != nil {
		writeError(w, 503, "database error")
		return
	}
	if m == nil {
		writeError(w, 404, "unknown resource")
		return
	}
	where := fmt.Sprintf(`WHERE "%s" = $1`, m.idCol)
	args := []any{id}
	if m.tenantCol != "" {
		where += fmt.Sprintf(` AND "%s" = $2`, m.tenantCol)
		args = append(args, tenant)
	}
	var raw json.RawMessage
	err = s.db.QueryRow(r.Context(),
		fmt.Sprintf(`SELECT row_to_json(t) FROM (SELECT * FROM %s %s) t`, resourceTables[resource], where),
		args...).Scan(&raw)
	if err == pgx.ErrNoRows {
		writeError(w, 404, "not found")
		return
	}
	if err != nil {
		writeError(w, 503, "database error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(raw)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
