package main

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// ============================================================
// PROFIT DISTRIBUTION ENGINE HANDLERS
// ============================================================

func getAllProfitPoolsHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	items, err := fetchAllProfitPools(tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch profit pools", http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getProfitPoolByIDHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	item, err := fetchProfitPoolByID(id, tenantID)
	if err != nil {
		SendError(c.Writer, "not_found", "Profit pool not found", http.StatusNotFound, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": item})
}

func createProfitPoolHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	var req struct {
		PoolName           string  `json:"pool_name" binding:"required"`
		PoolType           string  `json:"pool_type"`
		TotalCapital       float64 `json:"total_capital"`
		BankShareRatio     float64 `json:"bank_share_ratio"`
		InvestorShareRatio float64 `json:"investor_share_ratio"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	now := time.Now()
	pool := ProfitPool{
		ID:                 "pool_" + uuid.New().String()[:8],
		TenantID:           tenantID,
		PoolName:           req.PoolName,
		PoolType:           req.PoolType,
		TotalCapital:       req.TotalCapital,
		BankShareRatio:     req.BankShareRatio,
		InvestorShareRatio: req.InvestorShareRatio,
		Status:             "active",
		ReferenceNumber:    generateReferenceNumber("POOL"),
		CreatedAt:          now,
	}
	if pool.PoolType == "" {
		pool.PoolType = "mudaraba"
	}
	if pool.BankShareRatio == 0 {
		pool.BankShareRatio = 0.30
	}
	if pool.InvestorShareRatio == 0 {
		pool.InvestorShareRatio = 0.70
	}
	if err := saveProfitPool(&pool); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create profit pool: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	// Initialize reserves
	getOrCreatePER(pool.ID, tenantID)
	getOrCreateIRR(pool.ID, tenantID)
	recordAuditEvent(tenantID, "profit_pool", pool.ID, "created", &userID, map[string]interface{}{
		"pool_name": req.PoolName, "bank_share_ratio": pool.BankShareRatio,
	})
	c.JSON(201, gin.H{"success": true, "message": "Profit pool created", "data": pool})
}

func createProfitPoolAccountHandler(c *gin.Context) {
	poolID := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchProfitPoolByID(poolID, tenantID)
	if err != nil {
		SendError(c.Writer, "not_found", "Profit pool not found", http.StatusNotFound, nil)
		return
	}
	var req struct {
		AccountNumber       string  `json:"account_number" binding:"required"`
		Balance             float64 `json:"balance" binding:"required"`
		ProductTier         string  `json:"product_tier"`
		WeightageMultiplier float64 `json:"weightage_multiplier"`
		ProfitShareRatio    float64 `json:"profit_share_ratio"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	account := ProfitPoolAccount{
		ID:                  "ppa_" + uuid.New().String()[:8],
		PoolID:              poolID,
		TenantID:            tenantID,
		UserID:              userID,
		AccountNumber:       req.AccountNumber,
		Balance:             req.Balance,
		ProductTier:         req.ProductTier,
		WeightageMultiplier: req.WeightageMultiplier,
		ProfitShareRatio:    req.ProfitShareRatio,
		Status:              "active",
		OpenedAt:            time.Now(),
		CreatedAt:           time.Now(),
	}
	if account.ProductTier == "" {
		account.ProductTier = "standard"
	}
	if account.WeightageMultiplier == 0 {
		account.WeightageMultiplier = 1.0
	}
	if account.ProfitShareRatio == 0 {
		account.ProfitShareRatio = 0.70
	}
	if err := saveProfitPoolAccount(&account); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create pool account: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Pool account created", "data": account})
}

func getProfitPoolAccountsHandler(c *gin.Context) {
	poolID := c.Param("id")
	tenantID := c.GetString("tenant_id")
	_, err := fetchProfitPoolByID(poolID, tenantID)
	if err != nil {
		SendError(c.Writer, "not_found", "Profit pool not found", http.StatusNotFound, nil)
		return
	}
	items, err := fetchProfitPoolAccounts(poolID, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch pool accounts", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func recordDailyAccrualHandler(c *gin.Context) {
	poolID := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchProfitPoolByID(poolID, tenantID)
	if err != nil {
		SendError(c.Writer, "not_found", "Profit pool not found", http.StatusNotFound, nil)
		return
	}
	var req struct {
		AccrualDate   time.Time `json:"accrual_date" binding:"required"`
		IncomeAmount  float64   `json:"income_amount" binding:"required"`
		ExpenseAmount float64   `json:"expense_amount"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	accrual, err := recordDailyAccrual(poolID, tenantID, req.AccrualDate, req.IncomeAmount, req.ExpenseAmount)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to record accrual: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	recordAuditEvent(tenantID, "profit_pool_accrual", accrual.ID, "recorded", &userID, map[string]interface{}{
		"pool_id": poolID, "accrual_date": req.AccrualDate.Format("2006-01-02"), "net_income": accrual.NetIncome,
	})
	c.JSON(201, gin.H{"success": true, "message": "Daily accrual recorded", "data": accrual})
}

func getDailyAccrualsHandler(c *gin.Context) {
	poolID := c.Param("id")
	tenantID := c.GetString("tenant_id")
	startDateStr := c.Query("start_date")
	endDateStr := c.Query("end_date")
	startDate, _ := time.Parse("2006-01-02", startDateStr)
	endDate, _ := time.Parse("2006-01-02", endDateStr)
	if startDate.IsZero() {
		startDate = time.Now().AddDate(0, -1, 0)
	}
	if endDate.IsZero() {
		endDate = time.Now()
	}
	items, err := fetchDailyAccruals(poolID, tenantID, startDate, endDate)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch accruals", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func runDistributionHandler(c *gin.Context) {
	poolID := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchProfitPoolByID(poolID, tenantID)
	if err != nil {
		SendError(c.Writer, "not_found", "Profit pool not found", http.StatusNotFound, nil)
		return
	}
	var req struct {
		Year           int    `json:"year" binding:"required"`
		Month          int    `json:"month" binding:"required"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = fmt.Sprintf("dist-%s-%s-%d-%02d-%s", poolID, tenantID, req.Year, req.Month, userID)
	}
	run, err := runProfitDistribution(poolID, tenantID, req.Year, req.Month, req.IdempotencyKey)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to run distribution: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	recordAuditEvent(tenantID, "profit_distribution", run.ID, "run", &userID, map[string]interface{}{
		"pool_id": poolID, "period": fmt.Sprintf("%d-%02d", req.Year, req.Month), "total_net_income": run.TotalNetIncome,
	})
	c.JSON(201, gin.H{"success": true, "message": "Distribution run completed", "data": run})
}

func getDistributionRunsHandler(c *gin.Context) {
	poolID := c.Param("id")
	tenantID := c.GetString("tenant_id")
	items, err := fetchDistributionRuns(poolID, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch distribution runs", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getDistributionPostingsHandler(c *gin.Context) {
	runID := c.Param("runId")
	tenantID := c.GetString("tenant_id")
	items, err := fetchDistributionPostings(runID, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch postings", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getProfitStatementsHandler(c *gin.Context) {
	accountID := c.Param("accountId")
	tenantID := c.GetString("tenant_id")
	items, err := fetchProfitStatements(accountID, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch profit statements", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getReserveBalancesHandler(c *gin.Context) {
	poolID := c.Param("id")
	tenantID := c.GetString("tenant_id")
	per, err := getOrCreatePER(poolID, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch PER", http.StatusInternalServerError, nil)
		return
	}
	irr, err := getOrCreateIRR(poolID, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch IRR", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": gin.H{
		"per": per,
		"irr": irr,
	}})
}

func getReserveTransactionsHandler(c *gin.Context) {
	poolID := c.Param("id")
	tenantID := c.GetString("tenant_id")
	items, err := fetchReserveTransactions(poolID, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch reserve transactions", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func creditReserveHandler(c *gin.Context) {
	poolID := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	reserveType := c.Param("reserveType")
	if reserveType != "PER" && reserveType != "IRR" {
		SendError(c.Writer, "validation_failed", "Reserve type must be PER or IRR", http.StatusBadRequest, nil)
		return
	}
	var req struct {
		Amount float64 `json:"amount" binding:"required"`
		Reason string  `json:"reason" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	if err := recordReserveTransaction(poolID, tenantID, reserveType, "credit", req.Amount, req.Reason, nil); err != nil {
		SendError(c.Writer, "internal_error", "Failed to credit reserve: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	recordAuditEvent(tenantID, "reserve", poolID, "credit", &userID, map[string]interface{}{
		"reserve_type": reserveType, "amount": req.Amount, "reason": req.Reason,
	})
	c.JSON(200, gin.H{"success": true, "message": reserveType + " credited"})
}

// ============================================================
// AUDIT EVENTS HANDLER
// ============================================================

func getAuditEventsHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	entityType := c.Query("entity_type")
	entityID := c.Query("entity_id")
	var et, eid *string
	if entityType != "" {
		et = &entityType
	}
	if entityID != "" {
		eid = &entityID
	}
	items, err := fetchAuditEvents(tenantID, et, eid)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch audit events", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}
