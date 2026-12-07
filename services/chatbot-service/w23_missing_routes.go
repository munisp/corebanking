package main
import (
	"database/sql"
	"encoding/json"
	"net/http"

	"github.com/gorilla/mux"
	"strings"
	"time"
)

var db *sql.DB


// registerMissingRoutes registers all W23 FTA missing backend routes.
func registerMissingRoutes(mux *mux.Router) {
	mux.HandleFunc("/api/v1/chatbot/analytics/conversations/:param", getApiV1ChatbotAnalyticsConversationsByParam)
}

func getApiV1ChatbotAnalyticsConversationsByParam(w http.ResponseWriter, r *http.Request) {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" { tenantID = r.Header.Get("X-Tenant-ID") }
	parts := strings.Split(r.URL.Path, "/")
	param := parts[len(parts)-1]
	if param == "" { param = parts[len(parts)-2] }
	var id, name, status string
	var createdAt time.Time
	err := db.QueryRow(`SELECT id, name, status, created_at FROM api WHERE id = $1 AND tenant_id = $2`, param, tenantID).Scan(&id, &name, &status, &createdAt)
	if err == sql.ErrNoRows {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "database error"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ "id": id, "name": name, "status": status, "createdAt": createdAt })
}