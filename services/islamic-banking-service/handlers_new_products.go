package main

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// ============================================================
// WAKALA BI-AL-ISTITHMAR HANDLERS
// ============================================================

func getAllWakalaHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	items, err := fetchAllWakala(tenantID, userID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch Wakala accounts", http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getWakalaByIDHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	item, err := fetchWakalaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Wakala account not found", http.StatusNotFound, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": item})
}

func createWakalaHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	var req struct {
		AccountName        string  `json:"account_name" binding:"required"`
		InvestmentMandate  string  `json:"investment_mandate" binding:"required"`
		AgencyFeeRate      float64 `json:"agency_fee_rate"`
		PerformanceFeeRate float64 `json:"performance_fee_rate"`
		HurdleRate         float64 `json:"hurdle_rate"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	now := time.Now()
	account := WakalaAccount{
		ID:                 "wakala_" + uuid.New().String()[:8],
		TenantID:           tenantID,
		UserID:             userID,
		AccountName:        req.AccountName,
		InvestmentMandate:  req.InvestmentMandate,
		AgencyFeeRate:      req.AgencyFeeRate,
		PerformanceFeeRate: req.PerformanceFeeRate,
		HurdleRate:         req.HurdleRate,
		TotalInvested:      0,
		CurrentNAV:         0,
		Status:             string(StatusPending),
		ReferenceNumber:    generateReferenceNumber("WKL"),
		CreatedAt:          now,
	}
	if account.AgencyFeeRate == 0 {
		account.AgencyFeeRate = 0.015
	}
	if account.PerformanceFeeRate == 0 {
		account.PerformanceFeeRate = 0.20
	}
	if account.HurdleRate == 0 {
		account.HurdleRate = 0.08
	}
	if err := saveWakala(&account); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create Wakala account: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	recordAuditEvent(tenantID, "wakala_account", account.ID, "created", &userID, map[string]interface{}{
		"account_name": req.AccountName, "agency_fee_rate": account.AgencyFeeRate,
	})
	c.JSON(201, gin.H{"success": true, "message": "Wakala account created", "data": account})
}

func createWakalaInvestmentHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchWakalaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Wakala account not found", http.StatusNotFound, nil)
		return
	}
	var req struct {
		AssetName        string    `json:"asset_name" binding:"required"`
		InvestmentAmount float64   `json:"investment_amount" binding:"required"`
		AcquisitionPrice float64   `json:"acquisition_price" binding:"required"`
		AcquisitionDate  time.Time `json:"acquisition_date" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	inv := WakalaInvestment{
		ID:                 uuid.New().String(),
		WakalaID:           id,
		TenantID:           tenantID,
		AssetName:          req.AssetName,
		InvestmentAmount:   req.InvestmentAmount,
		AcquisitionPrice:   req.AcquisitionPrice,
		CurrentMarketValue: req.AcquisitionPrice,
		Status:             "active",
		AcquisitionDate:    req.AcquisitionDate,
		CreatedAt:          time.Now(),
	}
	if err := saveWakalaInvestment(&inv); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create investment: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	// Update account total invested
	if db != nil {
		db.Exec(`UPDATE wakala_accounts SET total_invested = total_invested + $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`, req.InvestmentAmount, time.Now(), id, tenantID)
	}
	c.JSON(201, gin.H{"success": true, "message": "Investment created", "data": inv})
}

func getWakalaInvestmentsHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchWakalaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Wakala account not found", http.StatusNotFound, nil)
		return
	}
	items, err := fetchWakalaInvestments(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch investments", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func generateWakalaNAVHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchWakalaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Wakala account not found", http.StatusNotFound, nil)
		return
	}
	report, err := calculateWakalaPerformanceFee(id, tenantID, time.Now())
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to generate NAV: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "NAV report generated", "data": report})
}

func getWakalaNAVReportsHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchWakalaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Wakala account not found", http.StatusNotFound, nil)
		return
	}
	items, err := fetchWakalaNAVReports(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch NAV reports", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

// ============================================================
// QARD AL-HASAN HANDLERS
// ============================================================

func getAllQardHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	items, err := fetchAllQardLoans(tenantID, userID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch Qard loans", http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getQardByIDHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	item, err := fetchQardLoanByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Qard loan not found", http.StatusNotFound, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": item})
}

func createQardHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	var req struct {
		LoanAmount          float64 `json:"loan_amount" binding:"required"`
		Purpose             string  `json:"purpose" binding:"required"`
		RepaymentTermMonths int     `json:"repayment_term_months" binding:"required"`
		CharityPoolID       string  `json:"charity_pool_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	monthlyRepayment := req.LoanAmount / float64(req.RepaymentTermMonths)
	now := time.Now()
	loan := QardAlHasanLoan{
		ID:                  "qard_" + uuid.New().String()[:8],
		TenantID:            tenantID,
		UserID:              userID,
		LoanAmount:          req.LoanAmount,
		Purpose:             req.Purpose,
		RepaymentTermMonths: req.RepaymentTermMonths,
		MonthlyRepayment:    monthlyRepayment,
		Status:              string(StatusPending),
		ReferenceNumber:     generateReferenceNumber("QRD"),
		ApplicationDate:     now,
		CreatedAt:           now,
	}
	if req.CharityPoolID != "" {
		loan.CharityPoolID = &req.CharityPoolID
	}
	if err := saveQardLoan(&loan); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create Qard loan: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	recordAuditEvent(tenantID, "qard_loan", loan.ID, "created", &userID, map[string]interface{}{
		"loan_amount": req.LoanAmount, "purpose": req.Purpose,
	})
	c.JSON(201, gin.H{"success": true, "message": "Qard al-Hasan loan created", "data": loan})
}

func generateQardScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	loan, err := fetchQardLoanByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Qard loan not found", http.StatusNotFound, nil)
		return
	}
	if err := generateQardRepaymentSchedule(id, tenantID, loan.LoanAmount, loan.RepaymentTermMonths); err != nil {
		SendError(c.Writer, "internal_error", "Failed to generate schedule: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Repayment schedule generated"})
}

func getQardScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchQardLoanByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Qard loan not found", http.StatusNotFound, nil)
		return
	}
	schedule, err := fetchQardRepaymentSchedule(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch schedule", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": schedule})
}

func getAllQardCharityPoolsHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	items, err := fetchAllQardCharityPools(tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch charity pools", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func createQardCharityPoolHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	var req struct {
		PoolName   string  `json:"pool_name" binding:"required"`
		TotalFunds float64 `json:"total_funds" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	pool := QardCharityPool{
		ID:              "qard_pool_" + uuid.New().String()[:8],
		TenantID:        tenantID,
		PoolName:        req.PoolName,
		TotalFunds:      req.TotalFunds,
		DisbursedFunds:  0,
		AvailableFunds:  req.TotalFunds,
		Status:          "active",
		ReferenceNumber: generateReferenceNumber("QRD-POOL"),
		CreatedAt:       time.Now(),
	}
	if err := saveQardCharityPool(&pool); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create charity pool: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	recordAuditEvent(tenantID, "qard_charity_pool", pool.ID, "created", &userID, map[string]interface{}{
		"pool_name": req.PoolName, "total_funds": req.TotalFunds,
	})
	c.JSON(201, gin.H{"success": true, "message": "Charity pool created", "data": pool})
}

// ============================================================
// AR-RAHN HANDLERS
// ============================================================

func getAllArRahnHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	items, err := fetchAllArRahnPawns(tenantID, userID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch Ar-Rahn pawns", http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getArRahnByIDHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	item, err := fetchArRahnPawnByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Ar-Rahn pawn not found", http.StatusNotFound, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": item})
}

func createArRahnHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	var req struct {
		LoanAmount        float64    `json:"loan_amount" binding:"required"`
		CollateralValue   float64    `json:"collateral_value" binding:"required"`
		CustodyFeeRate    float64    `json:"custody_fee_rate"`
		MaturityDate      *time.Time `json:"maturity_date"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	ltvRatio := 0.0
	if req.CollateralValue > 0 {
		ltvRatio = req.LoanAmount / req.CollateralValue
	}
	if ltvRatio > 0.70 {
		SendError(c.Writer, "validation_failed", "LTV ratio exceeds 70% maximum", http.StatusBadRequest, nil)
		return
	}
	custodyFeeRate := req.CustodyFeeRate
	if custodyFeeRate == 0 {
		custodyFeeRate = 0.01
	}
	custodyFeeMonthly := req.CollateralValue * custodyFeeRate
	now := time.Now()
	pawn := ArRahnPawn{
		ID:                "rahn_" + uuid.New().String()[:8],
		TenantID:          tenantID,
		UserID:            userID,
		LoanAmount:        req.LoanAmount,
		CollateralValue:   req.CollateralValue,
		LTVRatio:          ltvRatio,
		CustodyFeeRate:    custodyFeeRate,
		CustodyFeeMonthly: custodyFeeMonthly,
		Status:            string(StatusPending),
		ReferenceNumber:   generateReferenceNumber("RHN"),
		ApplicationDate:   now,
		MaturityDate:      req.MaturityDate,
		CreatedAt:         now,
	}
	if err := saveArRahnPawn(&pawn); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create Ar-Rahn pawn: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	recordAuditEvent(tenantID, "ar_rahn_pawn", pawn.ID, "created", &userID, map[string]interface{}{
		"loan_amount": pawn.LoanAmount, "collateral_value": pawn.CollateralValue, "ltv_ratio": ltvRatio,
	})
	c.JSON(201, gin.H{"success": true, "message": "Ar-Rahn pawn created", "data": pawn})
}

func createArRahnCollateralHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchArRahnPawnByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Ar-Rahn pawn not found", http.StatusNotFound, nil)
		return
	}
	var req struct {
		AssetType         string    `json:"asset_type" binding:"required"`
		AssetDescription  string    `json:"asset_description" binding:"required"`
		ValuationAmount   float64   `json:"valuation_amount" binding:"required"`
		ValuationDate     time.Time `json:"valuation_date" binding:"required"`
		CustodyLocation   string    `json:"custody_location"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	asset := ArRahnCollateralAsset{
		ID:               uuid.New().String(),
		PawnID:           id,
		TenantID:         tenantID,
		AssetType:        req.AssetType,
		AssetDescription: req.AssetDescription,
		ValuationAmount:  req.ValuationAmount,
		ValuationDate:    req.ValuationDate,
		CustodyLocation:  req.CustodyLocation,
		Status:           "held",
		CreatedAt:        time.Now(),
	}
	if err := saveArRahnCollateralAsset(&asset); err != nil {
		SendError(c.Writer, "internal_error", "Failed to register collateral: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Collateral registered", "data": asset})
}

func getArRahnCollateralHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchArRahnPawnByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Ar-Rahn pawn not found", http.StatusNotFound, nil)
		return
	}
	items, err := fetchArRahnCollateralAssets(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch collateral", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func initiateArRahnAuctionHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	pawn, err := fetchArRahnPawnByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Ar-Rahn pawn not found", http.StatusNotFound, nil)
		return
	}
	var req struct {
		AuctionDate   time.Time `json:"auction_date" binding:"required"`
		ReservePrice  float64   `json:"reserve_price"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	reservePrice := req.ReservePrice
	if reservePrice == 0 && pawn.CollateralValue > 0 {
		reservePrice = pawn.CollateralValue * 0.8
	}
	auction, err := initiateArRahnAuction(id, tenantID, req.AuctionDate, reservePrice)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to initiate auction: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	recordAuditEvent(tenantID, "ar_rahn_auction", auction.ID, "initiated", &userID, map[string]interface{}{
		"pawn_id": id, "reserve_price": reservePrice,
	})
	c.JSON(201, gin.H{"success": true, "message": "Auction initiated", "data": auction})
}

func completeArRahnAuctionHandler(c *gin.Context) {
	auctionID := c.Param("auctionId")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_ = userID
	var req struct {
		SalePrice    float64 `json:"sale_price" binding:"required"`
		AuctionFees  float64 `json:"auction_fees"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	auction, err := completeArRahnAuction(auctionID, tenantID, req.SalePrice, req.AuctionFees)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to complete auction: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "message": "Auction completed", "data": auction})
}

func getArRahnAuctionsHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchArRahnPawnByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Ar-Rahn pawn not found", http.StatusNotFound, nil)
		return
	}
	items, err := fetchArRahnAuctions(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch auctions", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}
