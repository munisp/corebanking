package main

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
)

// ============================================================
// ENHANCED SALAM: Delivery Schedule, Early/Late Handling, Collateral
// ============================================================

func initSalamEnhancedTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS salam_delivery_schedules (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			salam_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			batch_number INT NOT NULL,
			scheduled_quantity DECIMAL(15,4) NOT NULL,
			scheduled_date DATE NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'scheduled',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(salam_id, batch_number)
		)`,
		`CREATE TABLE IF NOT EXISTS salam_collateral_linkages (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			salam_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			collateral_type VARCHAR(100) NOT NULL,
			 collateral_value DECIMAL(15,2) NOT NULL,
			 collateral_description TEXT,
			status VARCHAR(50) NOT NULL DEFAULT 'active',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS salam_delivery_penalties (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			salam_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			penalty_type VARCHAR(50) NOT NULL,
			penalty_amount DECIMAL(15,2) NOT NULL DEFAULT 0,
			reason TEXT NOT NULL,
			applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating salam enhanced table: %v", err)
		}
	}
}

type SalamDeliverySchedule struct {
	ID                string    `json:"id"`
	SalamID           string    `json:"salam_id"`
	TenantID          string    `json:"tenant_id"`
	BatchNumber       int       `json:"batch_number"`
	ScheduledQuantity float64   `json:"scheduled_quantity"`
	ScheduledDate     time.Time `json:"scheduled_date"`
	Status            string    `json:"status"`
	CreatedAt         time.Time `json:"created_at"`
}

type SalamCollateralLinkage struct {
	ID                    string    `json:"id"`
	SalamID               string    `json:"salam_id"`
	TenantID              string    `json:"tenant_id"`
	CollateralType        string    `json:"collateral_type"`
	CollateralValue       float64   `json:"collateral_value"`
	CollateralDescription string    `json:"collateral_description"`
	Status                string    `json:"status"`
	CreatedAt             time.Time `json:"created_at"`
}

type SalamDeliveryPenalty struct {
	ID            string    `json:"id"`
	SalamID       string    `json:"salam_id"`
	TenantID      string    `json:"tenant_id"`
	PenaltyType   string    `json:"penalty_type"`
	PenaltyAmount float64   `json:"penalty_amount"`
	Reason        string    `json:"reason"`
	AppliedAt     time.Time `json:"applied_at"`
}

func createSalamDeliverySchedule(salamID, tenantID string, batches []struct {
	Quantity float64
	DueDate  time.Time
}) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`DELETE FROM salam_delivery_schedules WHERE salam_id = $1`, salamID)
	if err != nil {
		return err
	}
	for i, b := range batches {
		_, err := tx.Exec(
			`INSERT INTO salam_delivery_schedules (salam_id, tenant_id, batch_number, scheduled_quantity, scheduled_date, status) VALUES ($1,$2,$3,$4,$5,$6)`,
			salamID, tenantID, i+1, b.Quantity, b.DueDate, "scheduled",
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func fetchSalamDeliverySchedule(salamID, tenantID string) ([]SalamDeliverySchedule, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, salam_id, tenant_id, batch_number, scheduled_quantity, scheduled_date, status, created_at FROM salam_delivery_schedules WHERE salam_id = $1 AND tenant_id = $2 ORDER BY batch_number`, salamID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []SalamDeliverySchedule
	for rows.Next() {
		var s SalamDeliverySchedule
		err := rows.Scan(&s.ID, &s.SalamID, &s.TenantID, &s.BatchNumber, &s.ScheduledQuantity, &s.ScheduledDate, &s.Status, &s.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, s)
	}
	return items, nil
}

func recordSalamDeliveryWithPenalty(salamID, tenantID string, batchNumber int, qtyDelivered float64, deliveryDate time.Time, qualityGrade, notes string) (*SalamDelivery, *SalamDeliveryPenalty, error) {
	if db == nil {
		return nil, nil, fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	// Record the delivery
	var maxBatch int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(delivery_batch), 0) FROM salam_delivery_tracking WHERE salam_id = $1`, salamID).Scan(&maxBatch); err != nil {
		return nil, nil, err
	}
	d := &SalamDelivery{
		ID: uuid.New().String(), SalamID: salamID, TenantID: tenantID,
		DeliveryBatch: maxBatch + 1, QuantityDelivered: qtyDelivered,
		DeliveryDate: deliveryDate, QualityGrade: qualityGrade, Notes: notes,
		Status: "partial", CreatedAt: time.Now(),
	}
	_, err = tx.Exec(`INSERT INTO salam_delivery_tracking (id, salam_id, tenant_id, delivery_batch, quantity_delivered, delivery_date, quality_grade, status, notes, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		d.ID, d.SalamID, d.TenantID, d.DeliveryBatch, d.QuantityDelivered, d.DeliveryDate, d.QualityGrade, d.Status, d.Notes, d.CreatedAt)
	if err != nil {
		return nil, nil, err
	}

	// Check schedule and apply penalties
	var scheduledDate time.Time
	var scheduledQty float64
	err = tx.QueryRow(`SELECT scheduled_date, scheduled_quantity FROM salam_delivery_schedules WHERE salam_id = $1 AND batch_number = $2 AND tenant_id = $3`, salamID, batchNumber, tenantID).Scan(&scheduledDate, &scheduledQty)

	var penalty *SalamDeliveryPenalty
	if err == nil {
		penaltyAmount := 0.0
		penaltyType := ""
		reason := ""

		if deliveryDate.After(scheduledDate) {
			penaltyType = "late_delivery"
			daysLate := int(deliveryDate.Sub(scheduledDate).Hours() / 24)
			penaltyAmount = float64(daysLate) * 100.0 // simplified: N100 per day late
			reason = fmt.Sprintf("Late delivery: %d days after scheduled date %s", daysLate, scheduledDate.Format("2006-01-02"))
		} else if qtyDelivered < scheduledQty {
			penaltyType = "short_delivery"
			shortfall := scheduledQty - qtyDelivered
			penaltyAmount = shortfall * 50.0 // simplified: N50 per unit short
			reason = fmt.Sprintf("Short delivery: expected %.4f, delivered %.4f", scheduledQty, qtyDelivered)
		}

		if penaltyAmount > 0 {
			penalty = &SalamDeliveryPenalty{
				ID:            uuid.New().String(),
				SalamID:       salamID,
				TenantID:      tenantID,
				PenaltyType:   penaltyType,
				PenaltyAmount: penaltyAmount,
				Reason:        reason,
				AppliedAt:     time.Now(),
			}
			_, err = tx.Exec(`INSERT INTO salam_delivery_penalties (id, salam_id, tenant_id, penalty_type, penalty_amount, reason, applied_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
				penalty.ID, penalty.SalamID, penalty.TenantID, penalty.PenaltyType, penalty.PenaltyAmount, penalty.Reason, penalty.AppliedAt)
			if err != nil {
				return nil, nil, err
			}
		}

		// Update schedule status
		_, err = tx.Exec(`UPDATE salam_delivery_schedules SET status = 'delivered' WHERE salam_id = $1 AND batch_number = $2 AND tenant_id = $3`, salamID, batchNumber, tenantID)
		if err != nil {
			return nil, nil, err
		}
	}

	// Update contract status
	var totalDelivered float64
	if err := tx.QueryRow(`SELECT COALESCE(SUM(quantity_delivered), 0) FROM salam_delivery_tracking WHERE salam_id = $1`, salamID).Scan(&totalDelivered); err != nil {
		return nil, nil, err
	}
	var contractQty float64
	if err := tx.QueryRow(`SELECT quantity FROM salam_contracts WHERE id = $1 AND tenant_id = $2`, salamID, tenantID).Scan(&contractQty); err != nil {
		return nil, nil, err
	}
	if totalDelivered >= contractQty {
		if _, err := tx.Exec(`UPDATE salam_contracts SET status = 'delivered', updated_at = $1 WHERE id = $2 AND tenant_id = $3`, time.Now(), salamID, tenantID); err != nil {
			return nil, nil, err
		}
		d.Status = "completed"
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return d, penalty, nil
}

func saveSalamCollateral(linkage *SalamCollateralLinkage) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO salam_collateral_linkages (id, salam_id, tenant_id, collateral_type, collateral_value, collateral_description, status, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		linkage.ID, linkage.SalamID, linkage.TenantID, linkage.CollateralType, linkage.CollateralValue, linkage.CollateralDescription, linkage.Status, linkage.CreatedAt,
	)
	return err
}

func fetchSalamCollateral(salamID, tenantID string) ([]SalamCollateralLinkage, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, salam_id, tenant_id, collateral_type, collateral_value, collateral_description, status, created_at FROM salam_collateral_linkages WHERE salam_id = $1 AND tenant_id = $2 ORDER BY created_at DESC`, salamID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []SalamCollateralLinkage
	for rows.Next() {
		var l SalamCollateralLinkage
		err := rows.Scan(&l.ID, &l.SalamID, &l.TenantID, &l.CollateralType, &l.CollateralValue, &l.CollateralDescription, &l.Status, &l.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, l)
	}
	return items, nil
}

func fetchSalamPenalties(salamID, tenantID string) ([]SalamDeliveryPenalty, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, salam_id, tenant_id, penalty_type, penalty_amount, reason, applied_at FROM salam_delivery_penalties WHERE salam_id = $1 AND tenant_id = $2 ORDER BY applied_at DESC`, salamID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []SalamDeliveryPenalty
	for rows.Next() {
		var p SalamDeliveryPenalty
		err := rows.Scan(&p.ID, &p.SalamID, &p.TenantID, &p.PenaltyType, &p.PenaltyAmount, &p.Reason, &p.AppliedAt)
		if err != nil {
			continue
		}
		items = append(items, p)
	}
	return items, nil
}

// ============================================================
// ENHANCED ISTISNA: Progress Certification, Completion Guarantee
// ============================================================

func initIstisnaEnhancedTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS istisna_progress_certifications (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			istisna_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			milestone_number INT NOT NULL,
			certifier VARCHAR(255) NOT NULL,
			progress_percentage DECIMAL(5,2) NOT NULL,
			certification_date DATE NOT NULL,
			notes TEXT,
			status VARCHAR(50) NOT NULL DEFAULT 'certified',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS istisna_completion_guarantees (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			istisna_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			 guarantor_name VARCHAR(255) NOT NULL,
			 guarantee_amount DECIMAL(15,2) NOT NULL,
			 guarantee_type VARCHAR(50) NOT NULL DEFAULT 'performance',
			 expiry_date DATE,
			status VARCHAR(50) NOT NULL DEFAULT 'active',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating istisna enhanced table: %v", err)
		}
	}
}

type IstisnaProgressCertification struct {
	ID                 string    `json:"id"`
	IstisnaID          string    `json:"istisna_id"`
	TenantID           string    `json:"tenant_id"`
	MilestoneNumber    int       `json:"milestone_number"`
	Certifier          string    `json:"certifier"`
	ProgressPercentage float64   `json:"progress_percentage"`
	CertificationDate  time.Time `json:"certification_date"`
	Notes              string    `json:"notes"`
	Status             string    `json:"status"`
	CreatedAt          time.Time `json:"created_at"`
}

type IstisnaCompletionGuarantee struct {
	ID              string    `json:"id"`
	IstisnaID       string    `json:"istisna_id"`
	TenantID        string    `json:"tenant_id"`
	GuarantorName   string    `json:"guarantor_name"`
	GuaranteeAmount float64   `json:"guarantee_amount"`
	GuaranteeType   string    `json:"guarantee_type"`
	ExpiryDate      time.Time `json:"expiry_date"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
}

func saveIstisnaProgressCertification(c *IstisnaProgressCertification) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO istisna_progress_certifications (id, istisna_id, tenant_id, milestone_number, certifier, progress_percentage, certification_date, notes, status, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		c.ID, c.IstisnaID, c.TenantID, c.MilestoneNumber, c.Certifier, c.ProgressPercentage, c.CertificationDate, c.Notes, c.Status, c.CreatedAt,
	)
	return err
}

func fetchIstisnaProgressCertifications(istisnaID, tenantID string) ([]IstisnaProgressCertification, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, istisna_id, tenant_id, milestone_number, certifier, progress_percentage, certification_date, notes, status, created_at FROM istisna_progress_certifications WHERE istisna_id = $1 AND tenant_id = $2 ORDER BY milestone_number`, istisnaID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []IstisnaProgressCertification
	for rows.Next() {
		var c IstisnaProgressCertification
		err := rows.Scan(&c.ID, &c.IstisnaID, &c.TenantID, &c.MilestoneNumber, &c.Certifier, &c.ProgressPercentage, &c.CertificationDate, &c.Notes, &c.Status, &c.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, c)
	}
	return items, nil
}

func saveIstisnaCompletionGuarantee(g *IstisnaCompletionGuarantee) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO istisna_completion_guarantees (id, istisna_id, tenant_id, guarantor_name, guarantee_amount, guarantee_type, expiry_date, status, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		g.ID, g.IstisnaID, g.TenantID, g.GuarantorName, g.GuaranteeAmount, g.GuaranteeType, g.ExpiryDate, g.Status, g.CreatedAt,
	)
	return err
}

func fetchIstisnaCompletionGuarantees(istisnaID, tenantID string) ([]IstisnaCompletionGuarantee, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, istisna_id, tenant_id, guarantor_name, guarantee_amount, guarantee_type, expiry_date, status, created_at FROM istisna_completion_guarantees WHERE istisna_id = $1 AND tenant_id = $2 ORDER BY created_at DESC`, istisnaID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []IstisnaCompletionGuarantee
	for rows.Next() {
		var g IstisnaCompletionGuarantee
		err := rows.Scan(&g.ID, &g.IstisnaID, &g.TenantID, &g.GuarantorName, &g.GuaranteeAmount, &g.GuaranteeType, &g.ExpiryDate, &g.Status, &g.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, g)
	}
	return items, nil
}

// ============================================================
// MUSHARAKA DIMINISHING PARTNERSHIP ENHANCEMENTS
// Rental on bank's remaining share, updated accrual after buydown
// ============================================================

func initMusharakaDiminishingTables(db *sql.DB) {
	query := `CREATE TABLE IF NOT EXISTS musharaka_rental_schedules (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		musharaka_id VARCHAR(50) NOT NULL,
		tenant_id VARCHAR(50) NOT NULL,
		period_number INT NOT NULL,
		period_start DATE NOT NULL,
		period_end DATE NOT NULL,
		bank_equity_share DECIMAL(5,4) NOT NULL,
		rental_rate_annual DECIMAL(5,4) NOT NULL DEFAULT 0.0800,
		rental_amount DECIMAL(15,2) NOT NULL,
		status VARCHAR(50) NOT NULL DEFAULT 'pending',
		paid_at TIMESTAMP,
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(musharaka_id, period_number)
	)`
	if _, err := db.Exec(query); err != nil {
		log.Printf("Error creating musharaka_rental_schedules table: %v", err)
	}
}

type MusharakaRentalSchedule struct {
	ID             string     `json:"id"`
	MusharakaID    string     `json:"musharaka_id"`
	TenantID       string     `json:"tenant_id"`
	PeriodNumber   int        `json:"period_number"`
	PeriodStart    time.Time  `json:"period_start"`
	PeriodEnd      time.Time  `json:"period_end"`
	BankEquityShare float64   `json:"bank_equity_share"`
	RentalRateAnnual float64  `json:"rental_rate_annual"`
	RentalAmount   float64    `json:"rental_amount"`
	Status         string     `json:"status"`
	PaidAt         *time.Time `json:"paid_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

func generateMusharakaDiminishingSchedule(musharakaID, tenantID string, totalCapital, bankContribution, customerContribution float64, tenureMonths int, rentalRateAnnual float64) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Clear existing rental schedule
	_, err = tx.Exec(`DELETE FROM musharaka_rental_schedules WHERE musharaka_id = $1`, musharakaID)
	if err != nil {
		return err
	}

	// Also clear existing equity schedule so we regenerate it together
	_, err = tx.Exec(`DELETE FROM musharaka_equity_schedules WHERE musharaka_id = $1`, musharakaID)
	if err != nil {
		return err
	}

	totalKobo := int64(totalCapital * 100)
	bankKobo := int64(bankContribution * 100)
	customerKobo := int64(customerContribution * 100)
	buybackPerMonth := bankKobo / int64(tenureMonths)
	remainder := bankKobo % int64(tenureMonths)
	now := time.Now()
	currentBank := bankKobo
	currentCustomer := customerKobo

	for i := 1; i <= tenureMonths; i++ {
		bb := buybackPerMonth
		if i == tenureMonths {
			bb += remainder
		}
		beforeBank := currentBank
		beforeCustomer := currentCustomer
		currentBank -= bb
		currentCustomer += bb
		if currentBank < 0 {
			currentBank = 0
		}
		if currentCustomer > totalKobo {
			currentCustomer = totalKobo
		}

		start := now.AddDate(0, i-1, 0)
		end := now.AddDate(0, i, 0)

		// Insert equity schedule
		_, err := tx.Exec(
			`INSERT INTO musharaka_equity_schedules (musharaka_id, tenant_id, period_number, period_start, period_end, bank_equity_before, customer_equity_before, bank_buyback_amount, bank_equity_after, customer_equity_after, status) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			musharakaID, tenantID, i, start, end,
			float64(beforeBank)/100.0, float64(beforeCustomer)/100.0, float64(bb)/100.0,
			float64(currentBank)/100.0, float64(currentCustomer)/100.0, "pending",
		)
		if err != nil {
			return err
		}

		// Calculate rental on bank's remaining share
		bankEquityShare := 0.0
		if totalKobo > 0 {
			bankEquityShare = float64(currentBank) / float64(totalKobo)
		}
		// Rental = bank_equity * rental_rate_annual / 12
		rentalKobo := int64(float64(currentBank) * rentalRateAnnual / 12.0)

		_, err = tx.Exec(
			`INSERT INTO musharaka_rental_schedules (musharaka_id, tenant_id, period_number, period_start, period_end, bank_equity_share, rental_rate_annual, rental_amount, status) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			musharakaID, tenantID, i, start, end, bankEquityShare, rentalRateAnnual, float64(rentalKobo)/100.0, "pending",
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func fetchMusharakaRentalSchedule(musharakaID, tenantID string) ([]MusharakaRentalSchedule, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, musharaka_id, tenant_id, period_number, period_start, period_end, bank_equity_share, rental_rate_annual, rental_amount, status, paid_at, created_at FROM musharaka_rental_schedules WHERE musharaka_id = $1 AND tenant_id = $2 ORDER BY period_number`, musharakaID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MusharakaRentalSchedule
	for rows.Next() {
		var s MusharakaRentalSchedule
		err := rows.Scan(&s.ID, &s.MusharakaID, &s.TenantID, &s.PeriodNumber, &s.PeriodStart, &s.PeriodEnd, &s.BankEquityShare, &s.RentalRateAnnual, &s.RentalAmount, &s.Status, &s.PaidAt, &s.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, s)
	}
	return items, nil
}

func payMusharakaRental(musharakaID, tenantID string, periodNumber int) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(`UPDATE musharaka_rental_schedules SET status = 'paid', paid_at = $1 WHERE musharaka_id = $2 AND tenant_id = $3 AND period_number = $4`, time.Now(), musharakaID, tenantID, periodNumber)
	return err
}

// ============================================================
// MURABAHA EARLY SETTLEMENT (IBRA / REBATE)
// ============================================================

func initMurabahaEarlySettlementTable(db *sql.DB) {
	query := `CREATE TABLE IF NOT EXISTS murabaha_early_settlements (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		murabaha_id VARCHAR(50) NOT NULL,
		tenant_id VARCHAR(50) NOT NULL,
		settlement_date DATE NOT NULL,
		original_outstanding DECIMAL(15,2) NOT NULL,
		rebate_method VARCHAR(50) NOT NULL DEFAULT 'proportional',
		rebate_percentage DECIMAL(5,4) NOT NULL DEFAULT 0,
		rebate_amount DECIMAL(15,2) NOT NULL,
		settlement_amount DECIMAL(15,2) NOT NULL,
		idempotency_key VARCHAR(64) UNIQUE,
		status VARCHAR(50) NOT NULL DEFAULT 'pending',
		posted_at TIMESTAMP,
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	)`
	if _, err := db.Exec(query); err != nil {
		log.Printf("Error creating murabaha_early_settlements table: %v", err)
	}
}

type MurabahaEarlySettlement struct {
	ID                string     `json:"id"`
	MurabahaID        string     `json:"murabaha_id"`
	TenantID          string     `json:"tenant_id"`
	SettlementDate    time.Time  `json:"settlement_date"`
	OriginalOutstanding float64  `json:"original_outstanding"`
	RebateMethod      string     `json:"rebate_method"`
	RebatePercentage  float64    `json:"rebate_percentage"`
	RebateAmount      float64    `json:"rebate_amount"`
	SettlementAmount  float64    `json:"settlement_amount"`
	IdempotencyKey    *string    `json:"idempotency_key,omitempty"`
	Status            string     `json:"status"`
	PostedAt          *time.Time `json:"posted_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

func calculateMurabahaEarlySettlement(murabahaID, tenantID string, settlementDate time.Time, rebateMethod string, rebatePercentage float64, idempotencyKey string) (*MurabahaEarlySettlement, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}

	// Check idempotency
	if idempotencyKey != "" {
		var existingID string
		err := db.QueryRow(`SELECT id FROM murabaha_early_settlements WHERE idempotency_key = $1`, idempotencyKey).Scan(&existingID)
		if err == nil {
			return nil, fmt.Errorf("settlement already processed: %s", existingID)
		}
	}

	// Get original product
	var costPrice, sellingPrice float64
	var tenureMonths int
	err := db.QueryRow(`SELECT cost_price, selling_price, tenure_months FROM murabaha_products WHERE id = $1 AND tenant_id = $2`, murabahaID, tenantID).Scan(&costPrice, &sellingPrice, &tenureMonths)
	if err != nil {
		return nil, err
	}

	// Calculate remaining outstanding from installments
	var totalPaid float64
	err = db.QueryRow(`SELECT COALESCE(SUM(total_amount), 0) FROM murabaha_installments WHERE murabaha_id = $1 AND status = 'paid'`, murabahaID).Scan(&totalPaid)
	if err != nil {
		totalPaid = 0
	}
	originalOutstanding := sellingPrice - totalPaid
	if originalOutstanding < 0 {
		originalOutstanding = 0
	}

	// Calculate rebate based on method
	rebateAmount := 0.0
	unearnedProfit := sellingPrice - costPrice - (totalPaid * (sellingPrice - costPrice) / sellingPrice)
	if unearnedProfit < 0 {
		unearnedProfit = 0
	}

	switch rebateMethod {
	case "proportional":
		// Rebate = remaining unearned profit * rebate_percentage
		rebateAmount = unearnedProfit * rebatePercentage
	case "ibra_full":
		// Full ibra: rebate all unearned profit
		rebateAmount = unearnedProfit
	case "fixed_percentage":
		// Fixed percentage of outstanding
		rebateAmount = originalOutstanding * rebatePercentage
	default:
		rebateAmount = unearnedProfit * rebatePercentage
	}

	if rebateAmount > originalOutstanding {
		rebateAmount = originalOutstanding
	}
	if rebateAmount < 0 {
		rebateAmount = 0
	}

	settlementAmount := originalOutstanding - rebateAmount

	settlement := &MurabahaEarlySettlement{
		ID:                  uuid.New().String(),
		MurabahaID:          murabahaID,
		TenantID:            tenantID,
		SettlementDate:      settlementDate,
		OriginalOutstanding: originalOutstanding,
		RebateMethod:        rebateMethod,
		RebatePercentage:    rebatePercentage,
		RebateAmount:        rebateAmount,
		SettlementAmount:    settlementAmount,
		IdempotencyKey:      &idempotencyKey,
		Status:              "calculated",
		CreatedAt:           time.Now(),
	}

	_, err = db.Exec(
		`INSERT INTO murabaha_early_settlements (id, murabaha_id, tenant_id, settlement_date, original_outstanding, rebate_method, rebate_percentage, rebate_amount, settlement_amount, idempotency_key, status, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		settlement.ID, settlement.MurabahaID, settlement.TenantID, settlement.SettlementDate, settlement.OriginalOutstanding,
		settlement.RebateMethod, settlement.RebatePercentage, settlement.RebateAmount, settlement.SettlementAmount,
		settlement.IdempotencyKey, settlement.Status, settlement.CreatedAt,
	)
	if err != nil {
		return nil, err
	}

	// Mark all remaining installments as settled
	_, err = db.Exec(`UPDATE murabaha_installments SET status = 'settled', paid_at = $1 WHERE murabaha_id = $2 AND status != 'paid'`, time.Now(), murabahaID)
	if err != nil {
		return nil, err
	}

	// Update product status
	_, err = db.Exec(`UPDATE murabaha_products SET status = $1, completion_date = $2, updated_at = $3 WHERE id = $4 AND tenant_id = $5`, StatusCompleted, settlementDate, time.Now(), murabahaID, tenantID)
	if err != nil {
		return nil, err
	}

	return settlement, nil
}

func fetchMurabahaEarlySettlements(murabahaID, tenantID string) ([]MurabahaEarlySettlement, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, murabaha_id, tenant_id, settlement_date, original_outstanding, rebate_method, rebate_percentage, rebate_amount, settlement_amount, idempotency_key, status, posted_at, created_at FROM murabaha_early_settlements WHERE murabaha_id = $1 AND tenant_id = $2 ORDER BY created_at DESC`, murabahaID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MurabahaEarlySettlement
	for rows.Next() {
		var s MurabahaEarlySettlement
		var idempKey sql.NullString
		var postedAt sql.NullTime
		err := rows.Scan(&s.ID, &s.MurabahaID, &s.TenantID, &s.SettlementDate, &s.OriginalOutstanding, &s.RebateMethod, &s.RebatePercentage, &s.RebateAmount, &s.SettlementAmount, &idempKey, &s.Status, &postedAt, &s.CreatedAt)
		if err != nil {
			continue
		}
		if idempKey.Valid {
			s.IdempotencyKey = &idempKey.String
		}
		if postedAt.Valid {
			s.PostedAt = &postedAt.Time
		}
		items = append(items, s)
	}
	return items, nil
}
