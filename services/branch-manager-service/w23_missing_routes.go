package main
import (
	"database/sql"
	"encoding/json"
	"net/http"

	"github.com/gorilla/mux"
	"strconv"
	"time"
)
var db *sql.DB

// registerMissingRoutes registers all W23 FTA missing backend routes.
func registerMissingRoutes(mux *mux.Router) {
	mux.HandleFunc("/v1/performance-map", getV1Performance_Map)
}

func getV1Performance_Map(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM v1_performance_map WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, name, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &status, &createdAt); err != nil { continue }
		items = append(items, map[string]interface{}{ "id": id, "name": name, "status": status, "createdAt": createdAt })
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM v1_performance_map WHERE tenant_id = $1`, tenantID).Scan(&total)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "items": items, "total": total, "page": page, "limit": limit })
}