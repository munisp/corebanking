package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"github.com/lib/pq"
)

// RegisterMissingRoutes registers all W23 FTA missing backend routes.
func (s *AgriculturalService) RegisterMissingRoutes(r *mux.Router) {
	// AgTech devices (v1 prefix)
	r.HandleFunc("/v1/agtech/devices", s.ListAgTechDevicesV1).Methods("GET")
	r.HandleFunc("/v1/analytics", s.GetAgricultureAnalyticsV1).Methods("GET")
	r.HandleFunc("/v1/esg-impact", s.GetESGImpactV1).Methods("GET")
	r.HandleFunc("/v1/geospatial", s.GetGeospatialDataV1).Methods("GET")
	r.HandleFunc("/v1/health-alerts", s.GetHealthAlertsV1).Methods("GET")
	r.HandleFunc("/v1/members", s.ListMembersV1).Methods("GET")
	r.HandleFunc("/v1/members/{member_id}", s.GetMemberByIdV1).Methods("GET")
	r.HandleFunc("/v1/members", s.RegisterMemberV1).Methods("POST")
	r.HandleFunc("/v1/livestock/{livestock_id}/health", s.UpdateLivestockHealthV1).Methods("PATCH")

	// Cooperative management (api/v1 prefix)
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}", s.UpdateCooperative).Methods("PUT")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/members", s.AddCooperativeMember).Methods("POST")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/members/{member_id}/remove", s.RemoveCooperativeMember).Methods("POST")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/financials", s.GetCooperativeFinancials).Methods("GET")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/income-statement", s.GetCooperativeIncomeStatement).Methods("GET")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/balance-sheet", s.GetCooperativeBalanceSheet).Methods("GET")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/dividends/calculate", s.CalculateDividends).Methods("POST")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/dividends/approve", s.ApproveDividends).Methods("POST")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/share-ledger", s.GetShareLedger).Methods("GET")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/meetings", s.ListCooperativeMeetings).Methods("GET")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/meetings/{meeting_id}", s.GetCooperativeMeeting).Methods("GET")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/meetings", s.ScheduleCooperativeMeeting).Methods("POST")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/meetings/{meeting_id}/minutes", s.UploadMeetingMinutes).Methods("POST")
	r.HandleFunc("/api/v1/agriculture/cooperatives/{coop_id}/meetings/{meeting_id}/attendance", s.RecordMeetingAttendance).Methods("POST")

	// Insurance guarantees
	r.HandleFunc("/api/v1/agriculture/insurance/guarantees", s.CreateInsuranceGuarantee).Methods("POST")

	// Equipment leasing
	r.HandleFunc("/api/v1/agriculture/equipment-leasing", s.CreateEquipmentLeasing).Methods("POST")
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

// ListAgTechDevicesV1 returns a list of agtech devices.
func (s *AgriculturalService) ListAgTechDevicesV1(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	page, limit := parsePagination(r)
	rows, err := s.db.Query(`
		SELECT id, device_type, farm_id, status, created_at
		FROM agtech_devices WHERE tenant_id = $1
		ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, deviceType, farmID, status string
		var createdAt time.Time
		if err := rows.Scan(&id, &deviceType, &farmID, &status, &createdAt); err != nil {
			continue
		}
		items = append(items, map[string]interface{}{"id": id, "deviceType": deviceType, "farmId": farmID, "status": status, "createdAt": createdAt})
	}
	var total int
	s.db.QueryRow(`SELECT COUNT(*) FROM agtech_devices WHERE tenant_id = $1`, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

// GetAgricultureAnalyticsV1 returns agriculture analytics.
func (s *AgriculturalService) GetAgricultureAnalyticsV1(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	var totalFarmers, totalFarms, totalLoans, totalLivestock int
	var avgYield float64
	s.db.QueryRow(`SELECT COUNT(*) FROM farmers WHERE tenant_id = $1`, tenantID).Scan(&totalFarmers)
	s.db.QueryRow(`SELECT COUNT(*) FROM farms WHERE tenant_id = $1`, tenantID).Scan(&totalFarms)
	s.db.QueryRow(`SELECT COUNT(*) FROM agricultural_loans WHERE tenant_id = $1`, tenantID).Scan(&totalLoans)
	s.db.QueryRow(`SELECT COUNT(*) FROM livestock WHERE tenant_id = $1`, tenantID).Scan(&totalLivestock)
	s.db.QueryRow(`SELECT COALESCE(AVG(average_yield), 0) FROM farms WHERE tenant_id = $1`, tenantID).Scan(&avgYield)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{
		"totalFarmers": totalFarmers, "totalFarms": totalFarms, "totalLoans": totalLoans,
		"totalLivestock": totalLivestock, "averageYield": avgYield,
	})
}

// GetESGImpactV1 returns ESG impact metrics.
func (s *AgriculturalService) GetESGImpactV1(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	var carbonOffset, waterSaved, soilHealthScore float64
	var farmsWithSustainablePractice int
	s.db.QueryRow(`
		SELECT COALESCE(SUM(carbon_offset_tons), 0), COALESCE(SUM(water_saved_liters), 0),
		       COALESCE(AVG(soil_health_score), 0), COUNT(*) FILTER (WHERE sustainable_practice = true)
		FROM farm_esg_impact WHERE tenant_id = $1`, tenantID).Scan(&carbonOffset, &waterSaved, &soilHealthScore, &farmsWithSustainablePractice)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{
		"carbonOffsetTons": carbonOffset, "waterSavedLiters": waterSaved,
		"soilHealthScore": soilHealthScore, "farmsWithSustainablePractice": farmsWithSustainablePractice,
	})
}

// GetGeospatialDataV1 returns geospatial data.
func (s *AgriculturalService) GetGeospatialDataV1(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	state := r.URL.Query().Get("state")
	lga := r.URL.Query().Get("lga")
	query := `SELECT id, state, lga, coordinates, area_hectares FROM farm_geospatial WHERE tenant_id = $1`
	args := []interface{}{tenantID}
	if state != "" {
		query += ` AND state = $2`
		args = append(args, state)
	}
	if lga != "" {
		query += fmt.Sprintf(` AND lga = $%d`, len(args)+1)
		args = append(args, lga)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, state, lga string
		var coordinates string
		var areaHectares float64
		if err := rows.Scan(&id, &state, &lga, &coordinates, &areaHectares); err != nil {
			continue
		}
		items = append(items, map[string]interface{}{"id": id, "state": state, "lga": lga, "coordinates": coordinates, "areaHectares": areaHectares})
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items})
}

// GetHealthAlertsV1 returns livestock health alerts.
func (s *AgriculturalService) GetHealthAlertsV1(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	page, limit := parsePagination(r)
	rows, err := s.db.Query(`
		SELECT id, livestock_id, alert_type, severity, message, created_at
		FROM livestock_health_alerts WHERE tenant_id = $1
		ORDER BY created_at DESC LIMIT $2 OFFSET $3`, tenantID, limit, (page-1)*limit)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, livestockID, alertType, severity, message string
		var createdAt time.Time
		if err := rows.Scan(&id, &livestockID, &alertType, &severity, &message, &createdAt); err != nil {
			continue
		}
		items = append(items, map[string]interface{}{
			"id": id, "livestockId": livestockID, "alertType": alertType, "severity": severity, "message": message, "createdAt": createdAt,
		})
	}
	var total int
	s.db.QueryRow(`SELECT COUNT(*) FROM livestock_health_alerts WHERE tenant_id = $1`, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

// GetMemberByIdV1 returns a member by ID.
func (s *AgriculturalService) GetMemberByIdV1(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	memberID := mux.Vars(r)["member_id"]
	var id, name, memberType, status string
	var createdAt time.Time
	err := s.db.QueryRow(`
		SELECT id, name, member_type, status, created_at
		FROM agri_members WHERE id = $1 AND tenant_id = $2`, memberID, tenantID).Scan(&id, &name, &memberType, &status, &createdAt)
	if err == sql.ErrNoRows {
		w23RespondError(w, http.StatusNotFound, "member not found")
		return
	}
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"id": id, "name": name, "memberType": memberType, "status": status, "createdAt": createdAt})
}

// RegisterMemberV1 registers a new member.
func (s *AgriculturalService) RegisterMemberV1(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	id := w23GenerateID()
	name, _ := body["name"].(string)
	memberType, _ := body["memberType"].(string)
	if memberType == "" {
		memberType = "farmer"
	}
	_, err := s.db.Exec(`
		INSERT INTO agri_members (id, tenant_id, name, member_type, status, created_at)
		VALUES ($1, $2, $3, $4, 'active', NOW())`, id, tenantID, name, memberType)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "name": name, "memberType": memberType, "status": "active"})
}

// UpdateLivestockHealthV1 updates livestock health status.
func (s *AgriculturalService) UpdateLivestockHealthV1(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	livestockID := mux.Vars(r)["livestock_id"]
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	status, _ := body["status"].(string)
	notes, _ := body["notes"].(string)
	_, err := s.db.Exec(`
		UPDATE livestock SET health_status = $1, health_notes = $2, updated_at = NOW()
		WHERE id = $3 AND tenant_id = $4`, status, notes, livestockID, tenantID)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"id": livestockID, "healthStatus": status, "notes": notes})
}

// UpdateCooperative updates a cooperative.
func (s *AgriculturalService) UpdateCooperative(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	name, _ := body["name"].(string)
	status, _ := body["status"].(string)
	_, err := s.db.Exec(`
		UPDATE cooperatives SET name = COALESCE(NULLIF($1, ''), name),
		                        status = COALESCE(NULLIF($2, ''), status),
		                        updated_at = NOW()
		WHERE id = $3 AND tenant_id = $4`, name, status, coopID, tenantID)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"id": coopID, "name": name, "status": status})
}

// AddCooperativeMember adds a member to a cooperative.
func (s *AgriculturalService) AddCooperativeMember(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	customerID, _ := body["customerId"].(string)
	shareCountF, _ := body["shareCount"].(float64)
	shareCount := int(shareCountF)
	id := w23GenerateID()
	_, err := s.db.Exec(`
		INSERT INTO cooperative_members (id, tenant_id, cooperative_id, customer_id, share_count, status, created_at)
		VALUES ($1, $2, $3, $4, $5, 'active', NOW())`, id, tenantID, coopID, customerID, shareCount)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "cooperativeId": coopID, "customerId": customerID, "shareCount": shareCount})
}

// RemoveCooperativeMember removes a member from a cooperative.
func (s *AgriculturalService) RemoveCooperativeMember(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	memberID := mux.Vars(r)["member_id"]
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	reason, _ := body["reason"].(string)
	_, err := s.db.Exec(`
		UPDATE cooperative_members SET status = 'removed', removal_reason = $1, updated_at = NOW()
		WHERE id = $2 AND cooperative_id = $3 AND tenant_id = $4`, reason, memberID, coopID, tenantID)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"cooperativeId": coopID, "memberId": memberID, "status": "removed"})
}

// GetCooperativeFinancials returns cooperative financials.
func (s *AgriculturalService) GetCooperativeFinancials(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	period := r.URL.Query().Get("period")
	var totalAssets, totalLiabilities, netWorth float64
	var memberCount int
	query := `
		SELECT COALESCE(SUM(assets), 0), COALESCE(SUM(liabilities), 0),
		       COALESCE(SUM(net_worth), 0), COUNT(DISTINCT member_id)
		FROM cooperative_financials WHERE cooperative_id = $1 AND tenant_id = $2`
	args := []interface{}{coopID, tenantID}
	if period != "" {
		query += ` AND period = $3`
		args = append(args, period)
	}
	s.db.QueryRow(query, args...).Scan(&totalAssets, &totalLiabilities, &netWorth, &memberCount)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{
		"cooperativeId": coopID, "totalAssets": totalAssets, "totalLiabilities": totalLiabilities,
		"netWorth": netWorth, "memberCount": memberCount, "period": period,
	})
}

// GetCooperativeIncomeStatement returns income statement.
func (s *AgriculturalService) GetCooperativeIncomeStatement(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	fromDate := r.URL.Query().Get("from")
	toDate := r.URL.Query().Get("to")
	var revenue, expenses, netIncome float64
	query := `
		SELECT COALESCE(SUM(revenue), 0), COALESCE(SUM(expenses), 0), COALESCE(SUM(net_income), 0)
		FROM cooperative_income_statements WHERE cooperative_id = $1 AND tenant_id = $2`
	args := []interface{}{coopID, tenantID}
	if fromDate != "" && toDate != "" {
		query += ` AND date BETWEEN $3 AND $4`
		args = append(args, fromDate, toDate)
	}
	s.db.QueryRow(query, args...).Scan(&revenue, &expenses, &netIncome)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{
		"cooperativeId": coopID, "revenue": revenue, "expenses": expenses, "netIncome": netIncome,
		"from": fromDate, "to": toDate,
	})
}

// GetCooperativeBalanceSheet returns balance sheet.
func (s *AgriculturalService) GetCooperativeBalanceSheet(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	asOf := r.URL.Query().Get("asOf")
	var totalAssets, totalLiabilities, equity float64
	query := `
		SELECT COALESCE(SUM(total_assets), 0), COALESCE(SUM(total_liabilities), 0), COALESCE(SUM(equity), 0)
		FROM cooperative_balance_sheets WHERE cooperative_id = $1 AND tenant_id = $2`
	args := []interface{}{coopID, tenantID}
	if asOf != "" {
		query += ` AND as_of_date <= $3`
		args = append(args, asOf)
	}
	s.db.QueryRow(query, args...).Scan(&totalAssets, &totalLiabilities, &equity)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{
		"cooperativeId": coopID, "totalAssets": totalAssets, "totalLiabilities": totalLiabilities,
		"equity": equity, "asOf": asOf,
	})
}

// CalculateDividends calculates dividends.
func (s *AgriculturalService) CalculateDividends(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	period, _ := body["period"].(string)
	var totalProfit, dividendPerShare float64
	var totalShares int
	s.db.QueryRow(`
		SELECT COALESCE(SUM(net_income), 0), COALESCE(SUM(share_count), 0)
		FROM cooperative_income_statements ci
		JOIN cooperative_members cm ON ci.cooperative_id = cm.cooperative_id
		WHERE ci.cooperative_id = $1 AND ci.tenant_id = $2 AND ci.period = $3`,
		coopID, tenantID, period).Scan(&totalProfit, &totalShares)
	if totalShares > 0 {
		dividendPerShare = totalProfit / float64(totalShares)
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{
		"cooperativeId": coopID, "period": period, "totalProfit": totalProfit,
		"totalShares": totalShares, "dividendPerShare": dividendPerShare,
	})
}

// ApproveDividends approves dividends.
func (s *AgriculturalService) ApproveDividends(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	period, _ := body["period"].(string)
	_, err := s.db.Exec(`
		UPDATE cooperative_dividends SET status = 'approved', approved_at = NOW()
		WHERE cooperative_id = $1 AND tenant_id = $2 AND period = $3`, coopID, tenantID, period)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"cooperativeId": coopID, "period": period, "status": "approved"})
}

// GetShareLedger returns share ledger.
func (s *AgriculturalService) GetShareLedger(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	page, limit := parsePagination(r)
	rows, err := s.db.Query(`
		SELECT id, member_id, share_count, transaction_type, amount, transaction_date
		FROM share_ledger WHERE cooperative_id = $1 AND tenant_id = $2
		ORDER BY transaction_date DESC LIMIT $3 OFFSET $4`, coopID, tenantID, limit, (page-1)*limit)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, memberID, transactionType string
		var shareCount int
		var amount float64
		var transactionDate time.Time
		if err := rows.Scan(&id, &memberID, &shareCount, &transactionType, &amount, &transactionDate); err != nil {
			continue
		}
		items = append(items, map[string]interface{}{
			"id": id, "memberId": memberID, "shareCount": shareCount,
			"transactionType": transactionType, "amount": amount, "transactionDate": transactionDate,
		})
	}
	var total int
	s.db.QueryRow(`SELECT COUNT(*) FROM share_ledger WHERE cooperative_id = $1 AND tenant_id = $2`, coopID, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

// ListCooperativeMeetings lists meetings.
func (s *AgriculturalService) ListCooperativeMeetings(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	page, limit := parsePagination(r)
	meetingType := r.URL.Query().Get("meetingType")
	status := r.URL.Query().Get("status")
	query := `SELECT id, title, meeting_type, status, scheduled_date, location FROM cooperative_meetings WHERE cooperative_id = $1 AND tenant_id = $2`
	args := []interface{}{coopID, tenantID}
	if meetingType != "" {
		query += fmt.Sprintf(` AND meeting_type = $%d`, len(args)+1)
		args = append(args, meetingType)
	}
	if status != "" {
		query += fmt.Sprintf(` AND status = $%d`, len(args)+1)
		args = append(args, status)
	}
	query += fmt.Sprintf(` ORDER BY scheduled_date DESC LIMIT $%d OFFSET $%d`, len(args)+1, len(args)+2)
	args = append(args, limit, (page-1)*limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, title, mtype, status, location string
		var scheduledDate time.Time
		if err := rows.Scan(&id, &title, &mtype, &status, &scheduledDate, &location); err != nil {
			continue
		}
		items = append(items, map[string]interface{}{
			"id": id, "title": title, "meetingType": mtype, "status": status, "scheduledDate": scheduledDate, "location": location,
		})
	}
	var total int
	s.db.QueryRow(`SELECT COUNT(*) FROM cooperative_meetings WHERE cooperative_id = $1 AND tenant_id = $2`, coopID, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

// GetCooperativeMeeting returns a meeting.
func (s *AgriculturalService) GetCooperativeMeeting(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	meetingID := mux.Vars(r)["meeting_id"]
	var id, title, mtype, status, location, agenda string
	var scheduledDate time.Time
	err := s.db.QueryRow(`
		SELECT id, title, meeting_type, status, scheduled_date, location, agenda
		FROM cooperative_meetings WHERE id = $1 AND cooperative_id = $2 AND tenant_id = $3`,
		meetingID, coopID, tenantID).Scan(&id, &title, &mtype, &status, &scheduledDate, &location, &agenda)
	if err == sql.ErrNoRows {
		w23RespondError(w, http.StatusNotFound, "meeting not found")
		return
	}
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{
		"id": id, "title": title, "meetingType": mtype, "status": status,
		"scheduledDate": scheduledDate, "location": location, "agenda": agenda,
	})
}

// ScheduleCooperativeMeeting schedules a meeting.
func (s *AgriculturalService) ScheduleCooperativeMeeting(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	id := w23GenerateID()
	title, _ := body["title"].(string)
	mtype, _ := body["meetingType"].(string)
	location, _ := body["location"].(string)
	scheduledDate, _ := body["scheduledDate"].(string)
	_, err := s.db.Exec(`
		INSERT INTO cooperative_meetings (id, tenant_id, cooperative_id, title, meeting_type, location, scheduled_date, status, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'scheduled', NOW())`, id, tenantID, coopID, title, mtype, location, scheduledDate)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusCreated, map[string]interface{}{
		"id": id, "cooperativeId": coopID, "title": title, "meetingType": mtype, "status": "scheduled",
	})
}

// UploadMeetingMinutes uploads minutes.
func (s *AgriculturalService) UploadMeetingMinutes(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	meetingID := mux.Vars(r)["meeting_id"]
	// Accept multipart form data
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid form data")
		return
	}
	minutes := r.FormValue("minutes")
	_, err := s.db.Exec(`
		UPDATE cooperative_meetings SET minutes = $1, updated_at = NOW()
		WHERE id = $2 AND cooperative_id = $3 AND tenant_id = $4`, minutes, meetingID, coopID, tenantID)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{
		"cooperativeId": coopID, "meetingId": meetingID, "minutesUploaded": true,
	})
}

// RecordMeetingAttendance records attendance.
func (s *AgriculturalService) RecordMeetingAttendance(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	coopID := mux.Vars(r)["coop_id"]
	meetingID := mux.Vars(r)["meeting_id"]
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	attendeesRaw, _ := body["attendees"].([]interface{})
	var attendees []string
	for _, a := range attendeesRaw {
		if s, ok := a.(string); ok {
			attendees = append(attendees, s)
		}
	}
	_, err := s.db.Exec(`
		UPDATE cooperative_meetings SET attendees = $1, updated_at = NOW()
		WHERE id = $2 AND cooperative_id = $3 AND tenant_id = $4`,
		pq.Array(attendees), meetingID, coopID, tenantID)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{
		"cooperativeId": coopID, "meetingId": meetingID, "attendees": attendees,
	})
}

// CreateInsuranceGuarantee creates an insurance guarantee.
func (s *AgriculturalService) CreateInsuranceGuarantee(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	// Idempotency: reject duplicate submissions within 24h for same applicant+type+amount
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" {
		idempotencyKey = r.Header.Get("idempotency-key")
	}
	guaranteeType, _ := body["guaranteeType"].(string)
	amountF, _ := body["amount"].(float64)
	applicant, _ := body["applicant"].(string)
	if idempotencyKey == "" && applicant != "" && guaranteeType != "" {
		idempotencyKey = fmt.Sprintf("ins-guar-%s-%s-%s-%v", tenantID, applicant, guaranteeType, amountF)
	}
	if idempotencyKey != "" {
		var existingID string
		err := s.db.QueryRow(`
			SELECT id FROM agricultural_insurance_guarantees
			WHERE idempotency_key = $1 AND created_at > NOW() - INTERVAL '24 hours'`, idempotencyKey).Scan(&existingID)
		if err == nil {
			w23RespondJSON(w, http.StatusOK, map[string]interface{}{
				"id": existingID, "status": "pending", "message": "duplicate request",
			})
			return
		}
	}
	id := w23GenerateID()
	currency, _ := body["currency"].(string)
	if currency == "" {
		currency = "NGN"
	}
	_, err := s.db.Exec(`
		INSERT INTO agricultural_insurance_guarantees (id, tenant_id, guarantee_type, amount, currency, applicant, status, idempotency_key, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'pending', $7, NOW())`, id, tenantID, guaranteeType, amountF, currency, applicant, idempotencyKey)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusCreated, map[string]interface{}{
		"id": id, "guaranteeType": guaranteeType, "amount": amountF, "currency": currency, "applicant": applicant, "status": "pending",
	})
}

func parsePagination(r *http.Request) (int, int) {
	page := 1
	limit := 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 {
			page = v
		}
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 {
			limit = v
		}
	}
	return page, limit
}

func w23GenerateID() string {
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), time.Now().Unix())
}

// ensureW24Schemas creates the tables required by W24 residual routes.
func (s *AgriculturalService) ensureW24Schemas() {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS agtech_devices (
			id VARCHAR(64) PRIMARY KEY,
			tenant_id VARCHAR(64) NOT NULL,
			device_type VARCHAR(64) NOT NULL,
			farm_id VARCHAR(64),
			status VARCHAR(32) NOT NULL DEFAULT 'active',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS agri_members (
			id VARCHAR(64) PRIMARY KEY,
			tenant_id VARCHAR(64) NOT NULL,
			name VARCHAR(255) NOT NULL,
			member_type VARCHAR(64) NOT NULL DEFAULT 'farmer',
			status VARCHAR(32) NOT NULL DEFAULT 'active',
			state VARCHAR(64),
			lga VARCHAR(64),
			coordinates VARCHAR(255),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS farm_esg_impact (
			id VARCHAR(64) PRIMARY KEY,
			tenant_id VARCHAR(64) NOT NULL,
			farm_id VARCHAR(64),
			carbon_offset_tons NUMERIC(18,4) NOT NULL DEFAULT 0,
			water_saved_liters NUMERIC(18,2) NOT NULL DEFAULT 0,
			soil_health_score NUMERIC(5,2) NOT NULL DEFAULT 0,
			sustainable_practice BOOLEAN NOT NULL DEFAULT false,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS farm_geospatial (
			id VARCHAR(64) PRIMARY KEY,
			tenant_id VARCHAR(64) NOT NULL,
			state VARCHAR(64),
			lga VARCHAR(64),
			coordinates VARCHAR(512),
			area_hectares NUMERIC(18,4) NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS livestock_health_alerts (
			id VARCHAR(64) PRIMARY KEY,
			tenant_id VARCHAR(64) NOT NULL,
			livestock_id VARCHAR(64) NOT NULL,
			alert_type VARCHAR(64) NOT NULL,
			severity VARCHAR(32) NOT NULL,
			message TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS agricultural_insurance_guarantees (
			id VARCHAR(64) PRIMARY KEY,
			tenant_id VARCHAR(64) NOT NULL,
			guarantee_type VARCHAR(64) NOT NULL,
			amount NUMERIC(18,2) NOT NULL DEFAULT 0,
			currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
			applicant VARCHAR(255),
			status VARCHAR(32) NOT NULL DEFAULT 'pending',
			idempotency_key VARCHAR(255) UNIQUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS equipment_leasing (
			id VARCHAR(64) PRIMARY KEY,
			tenant_id VARCHAR(64) NOT NULL,
			business_id VARCHAR(64),
			business_name VARCHAR(255),
			equipment_type VARCHAR(128) NOT NULL,
			description TEXT,
			lease_amount NUMERIC(18,2) NOT NULL DEFAULT 0,
			lease_duration_months INT NOT NULL DEFAULT 0,
			status VARCHAR(32) NOT NULL DEFAULT 'pending',
			idempotency_key VARCHAR(255) UNIQUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			log.Printf("[agricultural-service] W24 schema ensure failed: %v", err)
		}
	}
}

func w23DBCheck(s *AgriculturalService, w http.ResponseWriter) bool {
	if s.db == nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database unavailable")
		return false
	}
	return true
}

// ListMembersV1 returns a paginated list of agri members.
func (s *AgriculturalService) ListMembersV1(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	page, limit := parsePagination(r)
	state := r.URL.Query().Get("state")
	status := r.URL.Query().Get("status")
	query := `SELECT id, name, member_type, status, state, lga, created_at FROM agri_members WHERE tenant_id = $1`
	args := []interface{}{tenantID}
	argIdx := 2
	if state != "" {
		query += fmt.Sprintf(` AND state = $%d`, argIdx)
		args = append(args, state)
		argIdx++
	}
	if status != "" {
		query += fmt.Sprintf(` AND status = $%d`, argIdx)
		args = append(args, status)
		argIdx++
	}
	query += fmt.Sprintf(` ORDER BY created_at DESC LIMIT $%d OFFSET $%d`, argIdx, argIdx+1)
	args = append(args, limit, (page-1)*limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var id, name, memberType, status, state, lga string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &memberType, &status, &state, &lga, &createdAt); err != nil {
			continue
		}
		items = append(items, map[string]interface{}{
			"id": id, "name": name, "memberType": memberType, "status": status,
			"state": state, "lga": lga, "createdAt": createdAt,
		})
	}
	var total int
	s.db.QueryRow(`SELECT COUNT(*) FROM agri_members WHERE tenant_id = $1`, tenantID).Scan(&total)
	w23RespondJSON(w, http.StatusOK, map[string]interface{}{"items": items, "total": total, "page": page, "limit": limit})
}

// CreateEquipmentLeasing creates an equipment-leasing application.
func (s *AgriculturalService) CreateEquipmentLeasing(w http.ResponseWriter, r *http.Request) {
	if !w23DBCheck(s, w) {
		return
	}
	tenantID := getTenantID(r)
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w23RespondError(w, http.StatusBadRequest, "invalid body")
		return
	}
	// Idempotency: reject duplicate submissions within 24h for same business+equipment
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" {
		idempotencyKey = r.Header.Get("idempotency-key")
	}
	businessID, _ := body["business_id"].(string)
	equipmentType, _ := body["equipment_type"].(string)
	if idempotencyKey == "" && businessID != "" && equipmentType != "" {
		idempotencyKey = fmt.Sprintf("eq-lease-%s-%s-%s", tenantID, businessID, equipmentType)
	}
	if idempotencyKey != "" {
		var existingID string
		err := s.db.QueryRow(`
			SELECT id FROM equipment_leasing
			WHERE idempotency_key = $1 AND created_at > NOW() - INTERVAL '24 hours'`, idempotencyKey).Scan(&existingID)
		if err == nil {
			w23RespondJSON(w, http.StatusOK, map[string]interface{}{
				"id": existingID, "status": "pending", "message": "duplicate request",
			})
			return
		}
	}
	id := w23GenerateID()
	businessName, _ := body["business_name"].(string)
	description, _ := body["description"].(string)
	leaseAmountF, _ := body["lease_amount"].(float64)
	leaseDurationF, _ := body["lease_duration_months"].(float64)
	leaseDuration := int(leaseDurationF)
	_, err := s.db.Exec(`
		INSERT INTO equipment_leasing (id, tenant_id, business_id, business_name, equipment_type, description, lease_amount, lease_duration_months, status, idempotency_key, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', $9, NOW())`,
		id, tenantID, businessID, businessName, equipmentType, description, leaseAmountF, leaseDuration, idempotencyKey)
	if err != nil {
		w23RespondError(w, http.StatusServiceUnavailable, "database error")
		return
	}
	w23RespondJSON(w, http.StatusCreated, map[string]interface{}{
		"id": id, "businessId": businessID, "equipmentType": equipmentType,
		"leaseAmount": leaseAmountF, "leaseDurationMonths": leaseDuration, "status": "pending",
	})
}
