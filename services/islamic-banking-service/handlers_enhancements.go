package main

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// ============================================================
// ENHANCED SALAM HANDLERS
// ============================================================

func createSalamDeliveryScheduleHandler(c *gin.Context) {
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
	var req []struct {
		Quantity float64   `json:"quantity" binding:"required"`
		DueDate  time.Time `json:"due_date" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	batches := make([]struct {
		Quantity float64
		DueDate  time.Time
	}, len(req))
	for i, r := range req {
		batches[i] = struct {
			Quantity float64
			DueDate  time.Time
		}{Quantity: r.Quantity, DueDate: r.DueDate}
	}
	if err := createSalamDeliverySchedule(id, tenantID, batches); err != nil {
		SendError(c.Writer, "internal_error", "Failed to create schedule: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Delivery schedule created"})
}

func getSalamDeliveryScheduleHandler(c *gin.Context) {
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
	schedule, err := fetchSalamDeliverySchedule(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch schedule", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": schedule})
}

func recordSalamDeliveryEnhancedHandler(c *gin.Context) {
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
		BatchNumber      int       `json:"batch_number" binding:"required"`
		QuantityDelivered float64  `json:"quantity_delivered" binding:"required"`
		DeliveryDate     time.Time `json:"delivery_date" binding:"required"`
		QualityGrade     string    `json:"quality_grade"`
		Notes            string    `json:"notes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	delivery, penalty, err := recordSalamDeliveryWithPenalty(id, tenantID, req.BatchNumber, req.QuantityDelivered, req.DeliveryDate, req.QualityGrade, req.Notes)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to record delivery: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	result := gin.H{"delivery": delivery}
	if penalty != nil {
		result["penalty"] = penalty
	}
	recordAuditEvent(tenantID, "salam_delivery", delivery.ID, "recorded", &userID, map[string]interface{}{
		"salam_id": id, "quantity_delivered": req.QuantityDelivered,
	})
	c.JSON(201, gin.H{"success": true, "message": "Delivery recorded", "data": result})
}

func createSalamCollateralHandler(c *gin.Context) {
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
		CollateralType        string  `json:"collateral_type" binding:"required"`
		CollateralValue       float64 `json:"collateral_value" binding:"required"`
		CollateralDescription string  `json:"collateral_description"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	linkage := SalamCollateralLinkage{
		ID:                    fmt.Sprintf("salam_coll_%d", time.Now().UnixNano()),
		SalamID:               id,
		TenantID:              tenantID,
		CollateralType:        req.CollateralType,
		CollateralValue:       req.CollateralValue,
		CollateralDescription: req.CollateralDescription,
		Status:                "active",
		CreatedAt:             time.Now(),
	}
	if err := saveSalamCollateral(&linkage); err != nil {
		SendError(c.Writer, "internal_error", "Failed to link collateral: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Collateral linked", "data": linkage})
}

func getSalamCollateralHandler(c *gin.Context) {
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
	items, err := fetchSalamCollateral(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch collateral", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func getSalamPenaltiesHandler(c *gin.Context) {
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
	items, err := fetchSalamPenalties(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch penalties", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

// ============================================================
// ENHANCED ISTISNA HANDLERS
// ============================================================

func createIstisnaProgressCertificationHandler(c *gin.Context) {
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
	var req struct {
		MilestoneNumber    int       `json:"milestone_number" binding:"required"`
		Certifier          string    `json:"certifier" binding:"required"`
		ProgressPercentage float64   `json:"progress_percentage" binding:"required"`
		CertificationDate  time.Time `json:"certification_date" binding:"required"`
		Notes              string    `json:"notes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	cert := IstisnaProgressCertification{
		ID:                 fmt.Sprintf("ist_cert_%d", time.Now().UnixNano()),
		IstisnaID:          id,
		TenantID:           tenantID,
		MilestoneNumber:    req.MilestoneNumber,
		Certifier:          req.Certifier,
		ProgressPercentage: req.ProgressPercentage,
		CertificationDate:  req.CertificationDate,
		Notes:              req.Notes,
		Status:             "certified",
		CreatedAt:          time.Now(),
	}
	if err := saveIstisnaProgressCertification(&cert); err != nil {
		SendError(c.Writer, "internal_error", "Failed to save certification: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Progress certified", "data": cert})
}

func getIstisnaProgressCertificationsHandler(c *gin.Context) {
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
	items, err := fetchIstisnaProgressCertifications(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch certifications", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

func createIstisnaCompletionGuaranteeHandler(c *gin.Context) {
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
	var req struct {
		GuarantorName   string    `json:"guarantor_name" binding:"required"`
		GuaranteeAmount float64   `json:"guarantee_amount" binding:"required"`
		GuaranteeType   string    `json:"guarantee_type"`
		ExpiryDate      time.Time `json:"expiry_date"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	guarantee := IstisnaCompletionGuarantee{
		ID:              fmt.Sprintf("ist_guar_%d", time.Now().UnixNano()),
		IstisnaID:       id,
		TenantID:        tenantID,
		GuarantorName:   req.GuarantorName,
		GuaranteeAmount: req.GuaranteeAmount,
		GuaranteeType:   req.GuaranteeType,
		ExpiryDate:      req.ExpiryDate,
		Status:          "active",
		CreatedAt:       time.Now(),
	}
	if guarantee.GuaranteeType == "" {
		guarantee.GuaranteeType = "performance"
	}
	if err := saveIstisnaCompletionGuarantee(&guarantee); err != nil {
		SendError(c.Writer, "internal_error", "Failed to save guarantee: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Completion guarantee created", "data": guarantee})
}

func getIstisnaCompletionGuaranteesHandler(c *gin.Context) {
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
	items, err := fetchIstisnaCompletionGuarantees(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch guarantees", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}

// ============================================================
// MUSHARAKA DIMINISHING PARTNERSHIP ENHANCED HANDLERS
// ============================================================

func generateMusharakaDiminishingScheduleHandler(c *gin.Context) {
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
	var req struct {
		RentalRateAnnual float64 `json:"rental_rate_annual"`
	}
	c.ShouldBindJSON(&req)
	if req.RentalRateAnnual == 0 {
		req.RentalRateAnnual = 0.08
	}
	tenureMonths := 12
	if product.PartnershipEndDate != nil {
		m := int(product.PartnershipEndDate.Sub(product.CreatedAt).Hours() / (24 * 30))
		if m > 0 {
			tenureMonths = m
		}
	}
	if err := generateMusharakaDiminishingSchedule(id, tenantID, product.TotalCapital, product.BankContribution, product.CustomerContribution, tenureMonths, req.RentalRateAnnual); err != nil {
		SendError(c.Writer, "internal_error", "Failed to generate schedule: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(201, gin.H{"success": true, "message": "Diminishing partnership schedule generated"})
}

func getMusharakaRentalScheduleHandler(c *gin.Context) {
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
	schedule, err := fetchMusharakaRentalSchedule(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch rental schedule", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": schedule})
}

func payMusharakaRentalHandler(c *gin.Context) {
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
	periodNumber := 0
	if _, err := fmt.Sscanf(c.Param("periodId"), "%d", &periodNumber); err != nil || periodNumber == 0 {
		SendError(c.Writer, "validation_failed", "Invalid period number", http.StatusBadRequest, nil)
		return
	}
	if err := payMusharakaRental(id, tenantID, periodNumber); err != nil {
		SendError(c.Writer, "internal_error", "Failed to record rental payment: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "message": "Rental payment recorded"})
}

// ============================================================
// MURABAHA EARLY SETTLEMENT HANDLERS
// ============================================================

func calculateMurabahaEarlySettlementHandler(c *gin.Context) {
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
	var req struct {
		SettlementDate   time.Time `json:"settlement_date" binding:"required"`
		RebateMethod     string    `json:"rebate_method"`
		RebatePercentage float64   `json:"rebate_percentage"`
		IdempotencyKey   string    `json:"idempotency_key"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		SendError(c.Writer, "validation_failed", err.Error(), http.StatusBadRequest, nil)
		return
	}
	if req.RebateMethod == "" {
		req.RebateMethod = "proportional"
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = fmt.Sprintf("settle-%s-%s-%d", id, tenantID, time.Now().Unix())
	}
	settlement, err := calculateMurabahaEarlySettlement(id, tenantID, req.SettlementDate, req.RebateMethod, req.RebatePercentage, req.IdempotencyKey)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to calculate settlement: "+err.Error(), http.StatusServiceUnavailable, nil)
		return
	}
	recordAuditEvent(tenantID, "murabaha_settlement", settlement.ID, "calculated", &userID, map[string]interface{}{
		"murabaha_id": id, "settlement_amount": settlement.SettlementAmount, "rebate_amount": settlement.RebateAmount,
	})
	c.JSON(201, gin.H{"success": true, "message": "Early settlement calculated", "data": settlement})
}

func getMurabahaEarlySettlementsHandler(c *gin.Context) {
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
	items, err := fetchMurabahaEarlySettlements(id, tenantID)
	if err != nil {
		SendError(c.Writer, "internal_error", "Failed to fetch settlements", http.StatusInternalServerError, nil)
		return
	}
	c.JSON(200, gin.H{"success": true, "data": items})
}
