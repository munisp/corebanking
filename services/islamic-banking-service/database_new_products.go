package main

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
)

// ============================================================
// WAKALA BI-AL-ISTITHMAR (Investment Agency)
// ============================================================

func initWakalaTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS wakala_accounts (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			account_name VARCHAR(255) NOT NULL,
			investment_mandate TEXT NOT NULL,
			agency_fee_rate DECIMAL(5,4) NOT NULL DEFAULT 0.0150,
			performance_fee_rate DECIMAL(5,4) NOT NULL DEFAULT 0.2000,
			hurdle_rate DECIMAL(5,4) NOT NULL DEFAULT 0.0800,
			total_invested DECIMAL(15,2) NOT NULL DEFAULT 0,
			current_nav DECIMAL(15,2) NOT NULL DEFAULT 0,
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS wakala_investments (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			wakala_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			asset_name VARCHAR(255) NOT NULL,
			investment_amount DECIMAL(15,2) NOT NULL,
			acquisition_price DECIMAL(15,2) NOT NULL,
			current_market_value DECIMAL(15,2) NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'active',
			acquisition_date DATE NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS wakala_nav_reports (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			wakala_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			report_date DATE NOT NULL,
			total_assets DECIMAL(15,2) NOT NULL,
			total_liabilities DECIMAL(15,2) NOT NULL DEFAULT 0,
			net_asset_value DECIMAL(15,2) NOT NULL,
			units_outstanding DECIMAL(15,4) NOT NULL DEFAULT 1,
			nav_per_unit DECIMAL(15,4) NOT NULL,
			performance_fee_accrued DECIMAL(15,2) NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating wakala table: %v", err)
		}
	}
}

type WakalaAccount struct {
	ID                   string     `json:"id"`
	TenantID             string     `json:"tenant_id"`
	UserID               string     `json:"user_id"`
	AccountName          string     `json:"account_name"`
	InvestmentMandate    string     `json:"investment_mandate"`
	AgencyFeeRate        float64    `json:"agency_fee_rate"`
	PerformanceFeeRate   float64    `json:"performance_fee_rate"`
	HurdleRate           float64    `json:"hurdle_rate"`
	TotalInvested        float64    `json:"total_invested"`
	CurrentNAV           float64    `json:"current_nav"`
	Status               string     `json:"status"`
	ReferenceNumber      string     `json:"reference_number"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            *time.Time `json:"updated_at,omitempty"`
}

type WakalaInvestment struct {
	ID                 string    `json:"id"`
	WakalaID           string    `json:"wakala_id"`
	TenantID           string    `json:"tenant_id"`
	AssetName          string    `json:"asset_name"`
	InvestmentAmount   float64   `json:"investment_amount"`
	AcquisitionPrice   float64   `json:"acquisition_price"`
	CurrentMarketValue float64   `json:"current_market_value"`
	Status             string    `json:"status"`
	AcquisitionDate    time.Time `json:"acquisition_date"`
	CreatedAt          time.Time `json:"created_at"`
}

type WakalaNAVReport struct {
	ID                   string    `json:"id"`
	WakalaID             string    `json:"wakala_id"`
	TenantID             string    `json:"tenant_id"`
	ReportDate           time.Time `json:"report_date"`
	TotalAssets          float64   `json:"total_assets"`
	TotalLiabilities     float64   `json:"total_liabilities"`
	NetAssetValue        float64   `json:"net_asset_value"`
	UnitsOutstanding     float64   `json:"units_outstanding"`
	NAVPerUnit           float64   `json:"nav_per_unit"`
	PerformanceFeeAccrued float64  `json:"performance_fee_accrued"`
	CreatedAt            time.Time `json:"created_at"`
}

func saveWakala(a *WakalaAccount) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO wakala_accounts (id, tenant_id, user_id, account_name, investment_mandate, agency_fee_rate, performance_fee_rate, hurdle_rate, total_invested, current_nav, status, reference_number, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		a.ID, a.TenantID, a.UserID, a.AccountName, a.InvestmentMandate, a.AgencyFeeRate, a.PerformanceFeeRate, a.HurdleRate, a.TotalInvested, a.CurrentNAV, a.Status, a.ReferenceNumber, a.CreatedAt,
	)
	return err
}

func fetchAllWakala(tenantID, userID string) ([]WakalaAccount, error) {
	if db == nil {
		return []WakalaAccount{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, account_name, investment_mandate, agency_fee_rate, performance_fee_rate, hurdle_rate, total_invested, current_nav, status, reference_number, created_at, updated_at FROM wakala_accounts WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []WakalaAccount
	for rows.Next() {
		var a WakalaAccount
		err := rows.Scan(&a.ID, &a.TenantID, &a.UserID, &a.AccountName, &a.InvestmentMandate, &a.AgencyFeeRate, &a.PerformanceFeeRate, &a.HurdleRate, &a.TotalInvested, &a.CurrentNAV, &a.Status, &a.ReferenceNumber, &a.CreatedAt, &a.UpdatedAt)
		if err != nil {
			continue
		}
		items = append(items, a)
	}
	return items, nil
}

func fetchWakalaByID(id, tenantID, userID string) (*WakalaAccount, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var a WakalaAccount
	err := db.QueryRow(`SELECT id, tenant_id, user_id, account_name, investment_mandate, agency_fee_rate, performance_fee_rate, hurdle_rate, total_invested, current_nav, status, reference_number, created_at, updated_at FROM wakala_accounts WHERE id = $1 AND tenant_id = $2 AND user_id = $3`, id, tenantID, userID).Scan(&a.ID, &a.TenantID, &a.UserID, &a.AccountName, &a.InvestmentMandate, &a.AgencyFeeRate, &a.PerformanceFeeRate, &a.HurdleRate, &a.TotalInvested, &a.CurrentNAV, &a.Status, &a.ReferenceNumber, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func saveWakalaInvestment(inv *WakalaInvestment) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO wakala_investments (id, wakala_id, tenant_id, asset_name, investment_amount, acquisition_price, current_market_value, status, acquisition_date, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		inv.ID, inv.WakalaID, inv.TenantID, inv.AssetName, inv.InvestmentAmount, inv.AcquisitionPrice, inv.CurrentMarketValue, inv.Status, inv.AcquisitionDate, inv.CreatedAt,
	)
	return err
}

func fetchWakalaInvestments(wakalaID, tenantID string) ([]WakalaInvestment, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, wakala_id, tenant_id, asset_name, investment_amount, acquisition_price, current_market_value, status, acquisition_date, created_at FROM wakala_investments WHERE wakala_id = $1 AND tenant_id = $2 ORDER BY created_at DESC`, wakalaID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []WakalaInvestment
	for rows.Next() {
		var inv WakalaInvestment
		err := rows.Scan(&inv.ID, &inv.WakalaID, &inv.TenantID, &inv.AssetName, &inv.InvestmentAmount, &inv.AcquisitionPrice, &inv.CurrentMarketValue, &inv.Status, &inv.AcquisitionDate, &inv.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, inv)
	}
	return items, nil
}

func saveWakalaNAVReport(r *WakalaNAVReport) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO wakala_nav_reports (id, wakala_id, tenant_id, report_date, total_assets, total_liabilities, net_asset_value, units_outstanding, nav_per_unit, performance_fee_accrued, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		r.ID, r.WakalaID, r.TenantID, r.ReportDate, r.TotalAssets, r.TotalLiabilities, r.NetAssetValue, r.UnitsOutstanding, r.NAVPerUnit, r.PerformanceFeeAccrued, r.CreatedAt,
	)
	return err
}

func fetchWakalaNAVReports(wakalaID, tenantID string) ([]WakalaNAVReport, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, wakala_id, tenant_id, report_date, total_assets, total_liabilities, net_asset_value, units_outstanding, nav_per_unit, performance_fee_accrued, created_at FROM wakala_nav_reports WHERE wakala_id = $1 AND tenant_id = $2 ORDER BY report_date DESC`, wakalaID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []WakalaNAVReport
	for rows.Next() {
		var r WakalaNAVReport
		err := rows.Scan(&r.ID, &r.WakalaID, &r.TenantID, &r.ReportDate, &r.TotalAssets, &r.TotalLiabilities, &r.NetAssetValue, &r.UnitsOutstanding, &r.NAVPerUnit, &r.PerformanceFeeAccrued, &r.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, r)
	}
	return items, nil
}

func calculateWakalaPerformanceFee(wakalaID, tenantID string, reportDate time.Time) (*WakalaNAVReport, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	// Fetch previous NAV report
	var prevNAV float64
	_ = db.QueryRow(`SELECT net_asset_value FROM wakala_nav_reports WHERE wakala_id = $1 AND tenant_id = $2 ORDER BY report_date DESC LIMIT 1`, wakalaID, tenantID).Scan(&prevNAV)
	if prevNAV == 0 {
		prevNAV = 0
	}

	// Sum current investments
	var totalAssets float64
	err := db.QueryRow(`SELECT COALESCE(SUM(current_market_value), 0) FROM wakala_investments WHERE wakala_id = $1 AND tenant_id = $2 AND status = 'active'`, wakalaID, tenantID).Scan(&totalAssets)
	if err != nil {
		return nil, err
	}

	// Fetch hurdle rate
	var hurdleRate float64
	err = db.QueryRow(`SELECT hurdle_rate FROM wakala_accounts WHERE id = $1 AND tenant_id = $2`, wakalaID, tenantID).Scan(&hurdleRate)
	if err != nil {
		return nil, err
	}

	netAssetValue := totalAssets
	performanceFee := 0.0
	if prevNAV > 0 && netAssetValue > prevNAV*(1+hurdleRate) {
		excessReturn := netAssetValue - prevNAV*(1+hurdleRate)
		var perfRate float64
		db.QueryRow(`SELECT performance_fee_rate FROM wakala_accounts WHERE id = $1 AND tenant_id = $2`, wakalaID, tenantID).Scan(&perfRate)
		performanceFee = excessReturn * perfRate
	}

	navPerUnit := netAssetValue
	if navPerUnit == 0 {
		navPerUnit = 0
	}

	r := &WakalaNAVReport{
		ID:                    uuid.New().String(),
		WakalaID:              wakalaID,
		TenantID:              tenantID,
		ReportDate:            reportDate,
		TotalAssets:           totalAssets,
		TotalLiabilities:      0,
		NetAssetValue:         netAssetValue,
		UnitsOutstanding:      1,
		NAVPerUnit:            navPerUnit,
		PerformanceFeeAccrued: performanceFee,
		CreatedAt:             time.Now(),
	}
	return r, saveWakalaNAVReport(r)
}

// ============================================================
// QARD AL-HASAN (Benevolent Loan)
// ============================================================

func initQardTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS qard_al_hasan_loans (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			loan_amount DECIMAL(15,2) NOT NULL,
			purpose TEXT NOT NULL,
			repayment_term_months INT NOT NULL,
			monthly_repayment DECIMAL(15,2) NOT NULL DEFAULT 0,
			charity_pool_id VARCHAR(50),
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			application_date TIMESTAMP NOT NULL,
			approval_date TIMESTAMP,
			completion_date TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS qard_repayment_schedules (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			qard_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			installment_number INT NOT NULL,
			due_date DATE NOT NULL,
			principal_amount DECIMAL(15,2) NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			paid_at TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(qard_id, installment_number)
		)`,
		`CREATE TABLE IF NOT EXISTS qard_charity_pools (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			pool_name VARCHAR(255) NOT NULL,
			total_funds DECIMAL(15,2) NOT NULL DEFAULT 0,
			disbursed_funds DECIMAL(15,2) NOT NULL DEFAULT 0,
			available_funds DECIMAL(15,2) NOT NULL DEFAULT 0,
			status VARCHAR(50) NOT NULL DEFAULT 'active',
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating qard table: %v", err)
		}
	}
}

type QardAlHasanLoan struct {
	ID                   string     `json:"id"`
	TenantID             string     `json:"tenant_id"`
	UserID               string     `json:"user_id"`
	LoanAmount           float64    `json:"loan_amount"`
	Purpose              string     `json:"purpose"`
	RepaymentTermMonths  int        `json:"repayment_term_months"`
	MonthlyRepayment     float64    `json:"monthly_repayment"`
	CharityPoolID        *string    `json:"charity_pool_id,omitempty"`
	Status               string     `json:"status"`
	ReferenceNumber      string     `json:"reference_number"`
	ApplicationDate      time.Time  `json:"application_date"`
	ApprovalDate         *time.Time `json:"approval_date,omitempty"`
	CompletionDate       *time.Time `json:"completion_date,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            *time.Time `json:"updated_at,omitempty"`
}

type QardRepaymentSchedule struct {
	ID                string     `json:"id"`
	QardID            string     `json:"qard_id"`
	TenantID          string     `json:"tenant_id"`
	InstallmentNumber int        `json:"installment_number"`
	DueDate           time.Time  `json:"due_date"`
	PrincipalAmount   float64    `json:"principal_amount"`
	Status            string     `json:"status"`
	PaidAt            *time.Time `json:"paid_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

type QardCharityPool struct {
	ID              string     `json:"id"`
	TenantID        string     `json:"tenant_id"`
	PoolName        string     `json:"pool_name"`
	TotalFunds      float64    `json:"total_funds"`
	DisbursedFunds  float64    `json:"disbursed_funds"`
	AvailableFunds  float64    `json:"available_funds"`
	Status          string     `json:"status"`
	ReferenceNumber string     `json:"reference_number"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       *time.Time `json:"updated_at,omitempty"`
}

func saveQardLoan(loan *QardAlHasanLoan) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO qard_al_hasan_loans (id, tenant_id, user_id, loan_amount, purpose, repayment_term_months, monthly_repayment, charity_pool_id, status, reference_number, application_date, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		loan.ID, loan.TenantID, loan.UserID, loan.LoanAmount, loan.Purpose, loan.RepaymentTermMonths, loan.MonthlyRepayment, loan.CharityPoolID, loan.Status, loan.ReferenceNumber, loan.ApplicationDate, loan.CreatedAt,
	)
	return err
}

func fetchAllQardLoans(tenantID, userID string) ([]QardAlHasanLoan, error) {
	if db == nil {
		return []QardAlHasanLoan{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, loan_amount, purpose, repayment_term_months, monthly_repayment, charity_pool_id, status, reference_number, application_date, approval_date, completion_date, created_at, updated_at FROM qard_al_hasan_loans WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []QardAlHasanLoan
	for rows.Next() {
		var l QardAlHasanLoan
		err := rows.Scan(&l.ID, &l.TenantID, &l.UserID, &l.LoanAmount, &l.Purpose, &l.RepaymentTermMonths, &l.MonthlyRepayment, &l.CharityPoolID, &l.Status, &l.ReferenceNumber, &l.ApplicationDate, &l.ApprovalDate, &l.CompletionDate, &l.CreatedAt, &l.UpdatedAt)
		if err != nil {
			continue
		}
		items = append(items, l)
	}
	return items, nil
}

func fetchQardLoanByID(id, tenantID, userID string) (*QardAlHasanLoan, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var l QardAlHasanLoan
	err := db.QueryRow(`SELECT id, tenant_id, user_id, loan_amount, purpose, repayment_term_months, monthly_repayment, charity_pool_id, status, reference_number, application_date, approval_date, completion_date, created_at, updated_at FROM qard_al_hasan_loans WHERE id = $1 AND tenant_id = $2 AND user_id = $3`, id, tenantID, userID).Scan(&l.ID, &l.TenantID, &l.UserID, &l.LoanAmount, &l.Purpose, &l.RepaymentTermMonths, &l.MonthlyRepayment, &l.CharityPoolID, &l.Status, &l.ReferenceNumber, &l.ApplicationDate, &l.ApprovalDate, &l.CompletionDate, &l.CreatedAt, &l.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &l, nil
}

func generateQardRepaymentSchedule(qardID, tenantID string, loanAmount float64, termMonths int) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`DELETE FROM qard_repayment_schedules WHERE qard_id = $1`, qardID)
	if err != nil {
		return err
	}
	loanKobo := int64(loanAmount * 100)
	monthlyKobo := loanKobo / int64(termMonths)
	remainder := loanKobo % int64(termMonths)
	now := time.Now()
	for i := 1; i <= termMonths; i++ {
		amt := monthlyKobo
		if i == termMonths {
			amt += remainder
		}
		dueDate := now.AddDate(0, i, 0)
		_, err := tx.Exec(
			`INSERT INTO qard_repayment_schedules (qard_id, tenant_id, installment_number, due_date, principal_amount, status) VALUES ($1,$2,$3,$4,$5,$6)`,
			qardID, tenantID, i, dueDate, float64(amt)/100.0, "pending",
		)
		if err != nil {
			return err
		}
	}
	monthlyRepayment := float64(monthlyKobo) / 100.0
	if remainder > 0 {
		monthlyRepayment = float64(loanKobo)/100.0 / float64(termMonths)
	}
	_, err = tx.Exec(`UPDATE qard_al_hasan_loans SET monthly_repayment = $1 WHERE id = $2 AND tenant_id = $3`, monthlyRepayment, qardID, tenantID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func fetchQardRepaymentSchedule(qardID, tenantID string) ([]QardRepaymentSchedule, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, qard_id, tenant_id, installment_number, due_date, principal_amount, status, paid_at, created_at FROM qard_repayment_schedules WHERE qard_id = $1 AND tenant_id = $2 ORDER BY installment_number`, qardID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []QardRepaymentSchedule
	for rows.Next() {
		var s QardRepaymentSchedule
		err := rows.Scan(&s.ID, &s.QardID, &s.TenantID, &s.InstallmentNumber, &s.DueDate, &s.PrincipalAmount, &s.Status, &s.PaidAt, &s.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, s)
	}
	return items, nil
}

func saveQardCharityPool(pool *QardCharityPool) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO qard_charity_pools (id, tenant_id, pool_name, total_funds, disbursed_funds, available_funds, status, reference_number, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		pool.ID, pool.TenantID, pool.PoolName, pool.TotalFunds, pool.DisbursedFunds, pool.AvailableFunds, pool.Status, pool.ReferenceNumber, pool.CreatedAt,
	)
	return err
}

func fetchAllQardCharityPools(tenantID string) ([]QardCharityPool, error) {
	if db == nil {
		return []QardCharityPool{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, pool_name, total_funds, disbursed_funds, available_funds, status, reference_number, created_at, updated_at FROM qard_charity_pools WHERE tenant_id = $1 ORDER BY created_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []QardCharityPool
	for rows.Next() {
		var p QardCharityPool
		err := rows.Scan(&p.ID, &p.TenantID, &p.PoolName, &p.TotalFunds, &p.DisbursedFunds, &p.AvailableFunds, &p.Status, &p.ReferenceNumber, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		items = append(items, p)
	}
	return items, nil
}

func updateQardCharityPoolDisbursement(poolID, tenantID string, amount float64) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`UPDATE qard_charity_pools SET disbursed_funds = disbursed_funds + $1, available_funds = available_funds - $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4 AND available_funds >= $1`,
		amount, time.Now(), poolID, tenantID,
	)
	return err
}

// ============================================================
// AR-RAHN (Islamic Pawn / Collateral)
// ============================================================

func initArRahnTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS ar_rahna_pawns (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			loan_amount DECIMAL(15,2) NOT NULL,
			collateral_value DECIMAL(15,2) NOT NULL,
			ltv_ratio DECIMAL(5,4) NOT NULL,
			 custody_fee_rate DECIMAL(5,4) NOT NULL DEFAULT 0.0100,
			 custody_fee_monthly DECIMAL(15,2) NOT NULL DEFAULT 0,
			 auction_reserve_price DECIMAL(15,2),
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			application_date TIMESTAMP NOT NULL,
			maturity_date DATE,
			default_date TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS ar_rahna_collateral_assets (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			pawn_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			asset_type VARCHAR(100) NOT NULL,
			asset_description TEXT NOT NULL,
			valuation_amount DECIMAL(15,2) NOT NULL,
			valuation_date DATE NOT NULL,
			 custody_location VARCHAR(255),
			status VARCHAR(50) NOT NULL DEFAULT 'held',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS ar_rahna_auctions (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			pawn_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			auction_date DATE NOT NULL,
			sale_price DECIMAL(15,2),
			auction_fees DECIMAL(15,2) NOT NULL DEFAULT 0,
			net_proceeds DECIMAL(15,2),
			loan_settled DECIMAL(15,2),
			excess_returned DECIMAL(15,2),
			shortfall DECIMAL(15,2),
			status VARCHAR(50) NOT NULL DEFAULT 'scheduled',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating ar-rahn table: %v", err)
		}
	}
}

type ArRahnPawn struct {
	ID                  string     `json:"id"`
	TenantID            string     `json:"tenant_id"`
	UserID              string     `json:"user_id"`
	LoanAmount          float64    `json:"loan_amount"`
	CollateralValue     float64    `json:"collateral_value"`
	LTVRatio            float64    `json:"ltv_ratio"`
	CustodyFeeRate      float64    `json:"custody_fee_rate"`
	CustodyFeeMonthly   float64    `json:"custody_fee_monthly"`
	AuctionReservePrice *float64   `json:"auction_reserve_price,omitempty"`
	Status              string     `json:"status"`
	ReferenceNumber     string     `json:"reference_number"`
	ApplicationDate     time.Time  `json:"application_date"`
	MaturityDate        *time.Time `json:"maturity_date,omitempty"`
	DefaultDate         *time.Time `json:"default_date,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           *time.Time `json:"updated_at,omitempty"`
}

type ArRahnCollateralAsset struct {
	ID                string    `json:"id"`
	PawnID            string    `json:"pawn_id"`
	TenantID          string    `json:"tenant_id"`
	AssetType         string    `json:"asset_type"`
	AssetDescription  string    `json:"asset_description"`
	ValuationAmount   float64   `json:"valuation_amount"`
	ValuationDate     time.Time `json:"valuation_date"`
	CustodyLocation   string    `json:"custody_location"`
	Status            string    `json:"status"`
	CreatedAt         time.Time `json:"created_at"`
}

type ArRahnAuction struct {
	ID              string    `json:"id"`
	PawnID          string    `json:"pawn_id"`
	TenantID        string    `json:"tenant_id"`
	AuctionDate     time.Time `json:"auction_date"`
	SalePrice       float64   `json:"sale_price"`
	AuctionFees     float64   `json:"auction_fees"`
	NetProceeds     float64   `json:"net_proceeds"`
	LoanSettled     float64   `json:"loan_settled"`
	ExcessReturned  float64   `json:"excess_returned"`
	Shortfall       float64   `json:"shortfall"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
}

func saveArRahnPawn(p *ArRahnPawn) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO ar_rahna_pawns (id, tenant_id, user_id, loan_amount, collateral_value, ltv_ratio, custody_fee_rate, custody_fee_monthly, auction_reserve_price, status, reference_number, application_date, maturity_date, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		p.ID, p.TenantID, p.UserID, p.LoanAmount, p.CollateralValue, p.LTVRatio, p.CustodyFeeRate, p.CustodyFeeMonthly, p.AuctionReservePrice, p.Status, p.ReferenceNumber, p.ApplicationDate, p.MaturityDate, p.CreatedAt,
	)
	return err
}

func fetchAllArRahnPawns(tenantID, userID string) ([]ArRahnPawn, error) {
	if db == nil {
		return []ArRahnPawn{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, loan_amount, collateral_value, ltv_ratio, custody_fee_rate, custody_fee_monthly, auction_reserve_price, status, reference_number, application_date, maturity_date, default_date, created_at, updated_at FROM ar_rahna_pawns WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ArRahnPawn
	for rows.Next() {
		var p ArRahnPawn
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.LoanAmount, &p.CollateralValue, &p.LTVRatio, &p.CustodyFeeRate, &p.CustodyFeeMonthly, &p.AuctionReservePrice, &p.Status, &p.ReferenceNumber, &p.ApplicationDate, &p.MaturityDate, &p.DefaultDate, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		items = append(items, p)
	}
	return items, nil
}

func fetchArRahnPawnByID(id, tenantID, userID string) (*ArRahnPawn, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var p ArRahnPawn
	err := db.QueryRow(`SELECT id, tenant_id, user_id, loan_amount, collateral_value, ltv_ratio, custody_fee_rate, custody_fee_monthly, auction_reserve_price, status, reference_number, application_date, maturity_date, default_date, created_at, updated_at FROM ar_rahna_pawns WHERE id = $1 AND tenant_id = $2 AND user_id = $3`, id, tenantID, userID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.LoanAmount, &p.CollateralValue, &p.LTVRatio, &p.CustodyFeeRate, &p.CustodyFeeMonthly, &p.AuctionReservePrice, &p.Status, &p.ReferenceNumber, &p.ApplicationDate, &p.MaturityDate, &p.DefaultDate, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func saveArRahnCollateralAsset(a *ArRahnCollateralAsset) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO ar_rahna_collateral_assets (id, pawn_id, tenant_id, asset_type, asset_description, valuation_amount, valuation_date, custody_location, status, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		a.ID, a.PawnID, a.TenantID, a.AssetType, a.AssetDescription, a.ValuationAmount, a.ValuationDate, a.CustodyLocation, a.Status, a.CreatedAt,
	)
	return err
}

func fetchArRahnCollateralAssets(pawnID, tenantID string) ([]ArRahnCollateralAsset, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, pawn_id, tenant_id, asset_type, asset_description, valuation_amount, valuation_date, custody_location, status, created_at FROM ar_rahna_collateral_assets WHERE pawn_id = $1 AND tenant_id = $2 ORDER BY created_at DESC`, pawnID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ArRahnCollateralAsset
	for rows.Next() {
		var a ArRahnCollateralAsset
		err := rows.Scan(&a.ID, &a.PawnID, &a.TenantID, &a.AssetType, &a.AssetDescription, &a.ValuationAmount, &a.ValuationDate, &a.CustodyLocation, &a.Status, &a.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, a)
	}
	return items, nil
}

func initiateArRahnAuction(pawnID, tenantID string, auctionDate time.Time, reservePrice float64) (*ArRahnAuction, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var loanAmount float64
	err = tx.QueryRow(`SELECT loan_amount FROM ar_rahna_pawns WHERE id = $1 AND tenant_id = $2`, pawnID, tenantID).Scan(&loanAmount)
	if err != nil {
		return nil, err
	}

	auction := &ArRahnAuction{
		ID:          uuid.New().String(),
		PawnID:      pawnID,
		TenantID:    tenantID,
		AuctionDate: auctionDate,
		SalePrice:   0,
		AuctionFees: 0,
		LoanSettled: loanAmount,
		Status:      "scheduled",
		CreatedAt:   time.Now(),
	}

	_, err = tx.Exec(
		`INSERT INTO ar_rahna_auctions (id, pawn_id, tenant_id, auction_date, sale_price, auction_fees, net_proceeds, loan_settled, excess_returned, shortfall, status, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		auction.ID, auction.PawnID, auction.TenantID, auction.AuctionDate, auction.SalePrice, auction.AuctionFees, auction.NetProceeds, auction.LoanSettled, auction.ExcessReturned, auction.Shortfall, auction.Status, auction.CreatedAt,
	)
	if err != nil {
		return nil, err
	}

	_, err = tx.Exec(`UPDATE ar_rahna_pawns SET status = 'auction_scheduled', auction_reserve_price = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`, reservePrice, time.Now(), pawnID, tenantID)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return auction, nil
}

func completeArRahnAuction(auctionID, tenantID string, salePrice, auctionFees float64) (*ArRahnAuction, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var pawnID string
	var loanSettled float64
	err = tx.QueryRow(`SELECT pawn_id, loan_settled FROM ar_rahna_auctions WHERE id = $1 AND tenant_id = $2`, auctionID, tenantID).Scan(&pawnID, &loanSettled)
	if err != nil {
		return nil, err
	}

	netProceeds := salePrice - auctionFees
	excess := 0.0
	shortfall := 0.0
	if netProceeds > loanSettled {
		excess = netProceeds - loanSettled
	} else if netProceeds < loanSettled {
		shortfall = loanSettled - netProceeds
	}

	_, err = tx.Exec(
		`UPDATE ar_rahna_auctions SET sale_price = $1, auction_fees = $2, net_proceeds = $3, excess_returned = $4, shortfall = $5, status = 'completed', updated_at = $6 WHERE id = $7 AND tenant_id = $8`,
		salePrice, auctionFees, netProceeds, excess, shortfall, time.Now(), auctionID, tenantID,
	)
	if err != nil {
		return nil, err
	}

	_, err = tx.Exec(`UPDATE ar_rahna_pawns SET status = 'auction_completed', updated_at = $1 WHERE id = $2 AND tenant_id = $3`, time.Now(), pawnID, tenantID)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &ArRahnAuction{
		ID:             auctionID,
		PawnID:         pawnID,
		TenantID:       tenantID,
		SalePrice:      salePrice,
		AuctionFees:    auctionFees,
		NetProceeds:    netProceeds,
		LoanSettled:    loanSettled,
		ExcessReturned: excess,
		Shortfall:      shortfall,
		Status:         "completed",
	}, nil
}

func fetchArRahnAuctions(pawnID, tenantID string) ([]ArRahnAuction, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, pawn_id, tenant_id, auction_date, sale_price, auction_fees, net_proceeds, loan_settled, excess_returned, shortfall, status, created_at FROM ar_rahna_auctions WHERE pawn_id = $1 AND tenant_id = $2 ORDER BY created_at DESC`, pawnID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ArRahnAuction
	for rows.Next() {
		var a ArRahnAuction
		err := rows.Scan(&a.ID, &a.PawnID, &a.TenantID, &a.AuctionDate, &a.SalePrice, &a.AuctionFees, &a.NetProceeds, &a.LoanSettled, &a.ExcessReturned, &a.Shortfall, &a.Status, &a.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, a)
	}
	return items, nil
}
