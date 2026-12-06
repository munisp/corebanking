package main

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// ============================================================
// FEATURE 1: MURABAHA INSTALLMENT SCHEDULE HANDLERS
// ============================================================

func generateMurabahaScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	product, err := fetchMurabahaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Murabaha product not found", http.StatusNotFound, nil)
		return
	}
	if err := generateMurabahaSchedule(id, tenantID, product.CostPrice, product.SellingPrice, product.TenureMonths); err != nil {
		SendError(c.Writer, "internal_error", "Failed to generate schedule: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Installment schedule generated"})
}

func getMurabahaScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchMurabahaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Murabaha product not found", http.StatusNotFound, nil)
		return
	}
	schedule, err := fetchMurabahaSchedule(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch schedule", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": schedule})
}

// ============================================================
// FEATURE 2: MUDARABA PROFIT-SHARING HANDLERS
// ============================================================

func getAllMudarabaHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	items, err := fetchAllMudaraba(tenantID, userID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch Mudaraba accounts", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getMudarabaByIDHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	item, err := fetchMudarabaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Mudaraba account not found", http.StatusNotFound, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": item})
}

func createMudarabaHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	var req struct {
		AccountName        string  `json:"account_name" binding:"required"`
		InvestorCapital    float64 `json:"investor_capital" binding:"required"`
		MudaribShareRatio  float64 `json:"mudarib_share_ratio" binding:"required"`
		InvestorShareRatio float64 `json:"investor_share_ratio" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	now := time.Now()
	account := MudarabaAccount{
		ID:                 "mudaraba_" + uuid.New().String()[:8],
		TenantID:           tenantID,
		UserID:             userID,
		AccountName:        req.AccountName,
		InvestorCapital:    req.InvestorCapital,
		MudaribShareRatio:  req.MudaribShareRatio,
		InvestorShareRatio: req.InvestorShareRatio,
		Status:             string(StatusPending),
		ReferenceNumber:    generateReferenceNumber("MDR"),
		CreatedAt:          now,
	}
	if err := saveMudaraba(&account); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create Mudaraba account", http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Mudaraba account created", "data": account})
}

func distributeMudarabaProfitHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchMudarabaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Mudaraba account not found", http.StatusNotFound, nil)
		return
	}
	var req struct {
		ProfitAmount float64    `json:"profit_amount" binding:"required"`
		PeriodStart  time.Time  `json:"period_start" binding:"required"`
		PeriodEnd    time.Time  `json:"period_end" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	dist, err := distributeMudarabaProfit(id, tenantID, req.ProfitAmount, req.PeriodStart, req.PeriodEnd)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to distribute profit: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Profit distributed", "data": dist})
}

func getMudarabaDistributionsHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchMudarabaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Mudaraba account not found", http.StatusNotFound, nil)
		return
	}
	dists, err := fetchMudarabaDistributions(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch distributions", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": dists})
}

// ============================================================
// FEATURE 3: MUSHARAKA EQUITY SCHEDULE HANDLERS
// ============================================================

func generateMusharakaScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	product, err := fetchMusharakaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Musharaka product not found", http.StatusNotFound, nil)
		return
	}
	// Tenure derived from partnership window; default 12 months when no end date is set.
	tenureMonths := 12
	if product.PartnershipEndDate != nil {
		m := int(product.PartnershipEndDate.Sub(product.CreatedAt).Hours() / (24 * 30))
		if m > 0 {
			tenureMonths = m
		}
	}
	if err := generateMusharakaSchedule(id, tenantID, product.TotalCapital, product.BankContribution, product.CustomerContribution, tenureMonths); err != nil {
		SendError(c.Writer, "internal_error", "Failed to generate schedule: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Equity reduction schedule generated"})
}

func getMusharakaScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchMusharakaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Musharaka product not found", http.StatusNotFound, nil)
		return
	}
	schedule, err := fetchMusharakaSchedule(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch schedule", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": schedule})
}

// ============================================================
// FEATURE 4: IJARA ASSET REGISTRY + RENTAL SCHEDULE HANDLERS
// ============================================================

func createIjaraAssetHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_ = userID
	var req struct {
		AssetName    string    `json:"asset_name" binding:"required"`
		AssetCategory string   `json:"asset_category" binding:"required"`
		AssetValue   float64   `json:"asset_value" binding:"required"`
		PurchaseDate time.Time `json:"purchase_date" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	asset := IjaraAsset{
		ID:              "ijara_asset_" + uuid.New().String()[:8],
		TenantID:        tenantID,
		AssetName:       req.AssetName,
		AssetCategory:   req.AssetCategory,
		AssetValue:      req.AssetValue,
		PurchaseDate:    req.PurchaseDate,
		Status:          "active",
		ReferenceNumber: generateReferenceNumber("IJA-AST"),
		CreatedAt:       time.Now(),
	}
	if err := saveIjaraAsset(&asset); err != nil {
		SendError(c.Writer, "internal_error", "Failed to register asset", http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Asset registered", "data": asset})
}

func getAllIjaraAssetsHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	items, err := fetchAllIjaraAssets(tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch assets", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func generateIjaraRentalScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	product, err := fetchIjaraByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Ijara product not found", http.StatusNotFound, nil)
		return
	}
	if err := generateIjaraRentalSchedule(id, tenantID, product.AssetValue, product.TenureMonths, product.LeaseType); err != nil {
		SendError(c.Writer, "internal_error", "Failed to generate rental schedule: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Rental schedule generated"})
}

func getIjaraRentalScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchIjaraByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Ijara product not found", http.StatusNotFound, nil)
		return
	}
	schedule, err := fetchIjaraRentalSchedule(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch rental schedule", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": schedule})
}

// ============================================================
// FEATURE 5: SALAM FORWARD CONTRACT HANDLERS
// ============================================================

func getAllSalamHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	items, err := fetchAllSalam(tenantID, userID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch Salam contracts", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getSalamByIDHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	item, err := fetchSalamByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Salam contract not found", http.StatusNotFound, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": item})
}

func createSalamHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	var req struct {
		Commodity     string    `json:"commodity" binding:"required"`
		Quantity      float64   `json:"quantity" binding:"required"`
		Unit          string    `json:"unit" binding:"required"`
		ContractPrice float64   `json:"contract_price" binding:"required"`
		AdvanceRatio  float64   `json:"advance_ratio" binding:"required"`
		DeliveryDate  time.Time `json:"delivery_date" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	contract := SalamContract{
		ID:              "salam_" + uuid.New().String()[:8],
		TenantID:        tenantID,
		UserID:          userID,
		Commodity:       req.Commodity,
		Quantity:        req.Quantity,
		Unit:            req.Unit,
		ContractPrice:   req.ContractPrice,
		AdvanceRatio:    req.AdvanceRatio,
		DeliveryDate:    req.DeliveryDate,
		Status:          "pending",
		ReferenceNumber: generateReferenceNumber("SLM"),
		CreatedAt:       time.Now(),
	}
	if err := saveSalam(&contract); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create Salam contract", http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Salam contract created", "data": contract})
}

func recordSalamDeliveryHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchSalamByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Salam contract not found", http.StatusNotFound, nil)
		return
	}
	var req struct {
		QuantityDelivered float64   `json:"quantity_delivered" binding:"required"`
		DeliveryDate      time.Time `json:"delivery_date" binding:"required"`
		QualityGrade      string    `json:"quality_grade"`
		Notes             string    `json:"notes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	delivery, err := recordSalamDelivery(id, tenantID, req.QuantityDelivered, req.DeliveryDate, req.QualityGrade, req.Notes)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to record delivery: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Delivery recorded", "data": delivery})
}

func getSalamDeliveriesHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchSalamByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Salam contract not found", http.StatusNotFound, nil)
		return
	}
	deliveries, err := fetchSalamDeliveries(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch deliveries", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": deliveries})
}

// ============================================================
// FEATURE 6: ISTISNA MILESTONE HANDLERS
// ============================================================

func getAllIstisnaHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	items, err := fetchAllIstisna(tenantID, userID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch Istisna contracts", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getIstisnaByIDHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	item, err := fetchIstisnaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Istisna contract not found", http.StatusNotFound, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": item})
}

func createIstisnaHandler(c *gin.Context) {
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	var req struct {
		ProjectName        string    `json:"project_name" binding:"required"`
		Manufacturer       string    `json:"manufacturer" binding:"required"`
		TotalContractValue float64   `json:"total_contract_value" binding:"required"`
		DeliveryDate       time.Time `json:"delivery_date" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	contract := IstisnaContract{
		ID:                 "istisna_" + uuid.New().String()[:8],
		TenantID:           tenantID,
		UserID:             userID,
		ProjectName:        req.ProjectName,
		Manufacturer:       req.Manufacturer,
		TotalContractValue: req.TotalContractValue,
		DeliveryDate:       req.DeliveryDate,
		Status:             "pending",
		ReferenceNumber:    generateReferenceNumber("IST"),
		CreatedAt:          time.Now(),
	}
	if err := saveIstisna(&contract); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create Istisna contract", http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Istisna contract created", "data": contract})
}

func createIstisnaMilestonesHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	contract, err := fetchIstisnaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Istisna contract not found", http.StatusNotFound, nil)
		return
	}
	var req []struct {
		Description string    `json:"description" binding:"required"`
		Percentage  float64   `json:"percentage" binding:"required"`
		DueDate     time.Time `json:"due_date" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	milestones := make([]struct {
		Description string
		Percentage  float64
		DueDate     time.Time
	}, len(req))
	for i, r := range req {
		milestones[i] = struct {
			Description string
			Percentage  float64
			DueDate     time.Time
		}{Description: r.Description, Percentage: r.Percentage, DueDate: r.DueDate}
	}
	if err := createIstisnaMilestones(id, tenantID, contract.TotalContractValue, milestones); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create milestones: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Milestones created"})
}

func payIstisnaMilestoneHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchIstisnaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Istisna contract not found", http.StatusNotFound, nil)
		return
	}
	milestoneNumber := 0
	if _, err := fmt.Sscanf(c.Param("milestoneId"), "%d", &milestoneNumber); err != nil || milestoneNumber == 0 {
		SendError(c.Writer, "validation_failed", "Invalid milestone number", http.StatusBadRequest, nil)
		return
	}
	if err := payIstisnaMilestone(id, tenantID, milestoneNumber); err != nil {
		SendError(c.Writer, "internal_error", "Failed to pay milestone: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "message": "Milestone paid"})
}

func getIstisnaMilestonesHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchIstisnaByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Istisna contract not found", http.StatusNotFound, nil)
		return
	}
	milestones, err := fetchIstisnaMilestones(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch milestones", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": milestones})
}

// ============================================================
// FEATURE 10: SUKUK TRANCHE + COUPON SCHEDULE HANDLERS
// ============================================================

func createSukukTrancheHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchSukukByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Sukuk product not found", http.StatusNotFound, nil)
		return
	}
	var req struct {
		TrancheName     string  `json:"tranche_name" binding:"required"`
		TrancheSize     float64 `json:"tranche_size" binding:"required"`
		ProfitRate      float64 `json:"profit_rate" binding:"required"`
		MinSubscription float64 `json:"min_subscription" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	tranche := SukukTranche{
		ID:              uuid.New().String(),
		SukukID:         id,
		TenantID:        tenantID,
		TrancheName:     req.TrancheName,
		TrancheSize:     req.TrancheSize,
		ProfitRate:      req.ProfitRate,
		MinSubscription: req.MinSubscription,
		Status:          "open",
		CreatedAt:       time.Now(),
	}
	if err := saveSukukTranche(&tranche); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create tranche", http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Tranche created", "data": tranche})
}

func getSukukTranchesHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchSukukByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Sukuk product not found", http.StatusNotFound, nil)
		return
	}
	tranches, err := fetchSukukTranches(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch tranches", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": tranches})
}

func generateSukukCouponScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	product, err := fetchSukukByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Sukuk product not found", http.StatusNotFound, nil)
		return
	}
	if err := generateSukukCouponSchedule(id, tenantID, product.InvestmentAmount, product.ExpectedReturn, product.TenureMonths); err != nil {
		SendError(c.Writer, "internal_error", "Failed to generate coupon schedule: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Coupon schedule generated"})
}

func getSukukCouponScheduleHandler(c *gin.Context) {
	id := c.Param("id")
	tenantID := c.GetString("tenant_id")
	userID, idOK := getUserID(c)
	if !idOK {
		return
	}
	_, err := fetchSukukByID(id, tenantID, userID)
	if err != nil {
		SendError(c.Writer, "not_found", "Sukuk product not found", http.StatusNotFound, nil)
		return
	}
	schedule, err := fetchSukukCouponSchedule(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch coupon schedule", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": schedule})
}
