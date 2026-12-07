package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

// registerMissingRoutes registers all W23 FTA missing backend routes.
func registerMissingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/db/aml-alerts/stats/count", getAmlAlertsStatsCount)
	mux.HandleFunc("/db/audit-trail", getDbAuditTrail)
	mux.HandleFunc("/db/audit-trail/stats/count", getDbAuditTrailStatsCount)
	mux.HandleFunc("/db/agent-banking-agents", getDbAgentBankingAgents)
	mux.HandleFunc("/db/agent-banking-agents/stats/count", getDbAgentBankingAgentsStatsCount)
	mux.HandleFunc("/db/escrow-documents/stats/count", getDbEscrowDocumentsStatsCount)
	mux.HandleFunc("/db/virtual-accounts/stats/count", getDbVirtualAccountsStatsCount)
	mux.HandleFunc("/db/agri-esg-impact/stats/count", getDbAgriEsgImpactStatsCount)
	mux.HandleFunc("/db/billing-accounts", getDbBillingAccounts)
	mux.HandleFunc("/db/billing-accounts/stats/count", getDbBillingAccountsStatsCount)
	mux.HandleFunc("/db/gl-accounts/stats/count", getDbGlAccountsStatsCount)
	mux.HandleFunc("/db/customer-approvals", getDbCustomerApprovals)
	mux.HandleFunc("/db/customer-approvals/stats/count", getDbCustomerApprovalsStatsCount)
	mux.HandleFunc("/db/esusu-groups/stats/count", getDbEsusuGroupsStatsCount)
	mux.HandleFunc("/db/fx-trades/stats/count", getDbFxTradesStatsCount)
	mux.HandleFunc("/db/sw-cache-strategies", getDbSwCacheStrategies)
	mux.HandleFunc("/db/sw-cache-strategies/stats/count", getDbSwCacheStrategiesStatsCount)
	mux.HandleFunc("/db/regulatory-reports/stats/count", getDbRegulatoryReportsStatsCount)
	mux.HandleFunc("/db/efass-returns/stats/count", getDbEfassReturnsStatsCount)
	mux.HandleFunc("/db/tenant-feature-flags/", getDbTenantFeatureFlags)
	mux.HandleFunc("/v1/cards/set-pin", postV1CardsSetPin)
}

func getTenantID(r *http.Request) string {
	tenantID := r.Header.Get("x-tenant-id")
	if tenantID == "" {
		tenantID = r.Header.Get("X-Tenant-ID")
	}
	return tenantID
}

func w23RespondJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func w23RespondError(w http.ResponseWriter, status int, message string) {
	w23RespondJSON(w, status, map[string]string{"error": message})
}

func getAmlAlertsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM aml_alerts WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbAuditTrail(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, action, entity_type, entity_id, created_at FROM audit_trail WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, action, entityType, entityID string
		var createdAt time.Time
		if err := rows.Scan(&id, &action, &entityType, &entityID, &createdAt); err != nil { continue }
		items = append(items, map[string]interface{}{"id": id, "action": action, "entityType": entityType, "entityId": entityID, "createdAt": createdAt})
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM audit_trail WHERE tenant_id = $1`, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

func getDbAuditTrailStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM audit_trail WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbAgentBankingAgents(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM agent_banking_agents WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, name, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &status, &createdAt); err != nil { continue }
		items = append(items, map[string]interface{}{"id": id, "name": name, "status": status, "createdAt": createdAt})
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM agent_banking_agents WHERE tenant_id = $1`, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

func getDbAgentBankingAgentsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM agent_banking_agents WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbEscrowDocumentsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM escrow_documents WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbVirtualAccountsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM virtual_accounts WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbAgriEsgImpactStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM agri_esg_impact WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbBillingAccounts(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, status, created_at FROM billing_accounts WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, name, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &status, &createdAt); err != nil { continue }
		items = append(items, map[string]interface{}{"id": id, "name": name, "status": status, "createdAt": createdAt})
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM billing_accounts WHERE tenant_id = $1`, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

func getDbBillingAccountsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM billing_accounts WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbGlAccountsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM gl_accounts WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbCustomerApprovals(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, customer_id, status, created_at FROM customer_approvals WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, customerID, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &customerID, &status, &createdAt); err != nil { continue }
		items = append(items, map[string]interface{}{"id": id, "customerId": customerID, "status": status, "createdAt": createdAt})
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM customer_approvals WHERE tenant_id = $1`, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

func getDbCustomerApprovalsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM customer_approvals WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbEsusuGroupsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM esusu_groups WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbFxTradesStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM fx_trades WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbSwCacheStrategies(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 { page = v }
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 { limit = v }
	}
	rows, err := db.Query(`SELECT id, name, strategy, created_at FROM sw_cache_strategies WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, name, strategy string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &strategy, &createdAt); err != nil { continue }
		items = append(items, map[string]interface{}{"id": id, "name": name, "strategy": strategy, "createdAt": createdAt})
	}
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM sw_cache_strategies WHERE tenant_id = $1`, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

func getDbSwCacheStrategiesStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM sw_cache_strategies WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbRegulatoryReportsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM regulatory_reports WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbEfassReturnsStatsCount(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM efass_returns WHERE tenant_id = $1`, tenantID).Scan(&count)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]int{"count": count})
}

func getDbTenantFeatureFlags(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	flagID := r.URL.Path[len("/db/tenant-feature-flags/"):]
	var id, flagName, flagValue string
	err := db.QueryRow(`SELECT id, flag_name, flag_value FROM tenant_feature_flags WHERE id = $1 AND tenant_id = $2`, flagID, tenantID).Scan(&id, &flagName, &flagValue)
	if err == sql.ErrNoRows {
		w23RespondError(w, http.StatusNotFound, "feature flag not found")
		return
	}
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "flagName": flagName, "flagValue": flagValue})
}

func postV1CardsSetPin(w http.ResponseWriter, r *http.Request) {
	tenantID := getTenantID(r)
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	cardID, _ := body["cardId"].(string)
	pin, _ := body["pin"].(string)
	_, err := db.Exec(`UPDATE cards SET pin = $1, updated_at = NOW() WHERE id = $2 AND tenant_id = $3`, pin, cardID, tenantID)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"cardId": cardID, "pinSet": true})
}
