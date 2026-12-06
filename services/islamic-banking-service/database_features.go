package main

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
)

// ============================================================
// FEATURE 1: MURABAHA INSTALLMENT SCHEDULE
// ============================================================

func initMurabahaInstallmentTable(db *sql.DB) {
	query := `CREATE TABLE IF NOT EXISTS murabaha_installments (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		murabaha_id VARCHAR(50) NOT NULL,
		tenant_id VARCHAR(50) NOT NULL,
		installment_number INT NOT NULL,
		due_date DATE NOT NULL,
		principal_amount DECIMAL(15,2) NOT NULL,
		profit_amount DECIMAL(15,2) NOT NULL,
		total_amount DECIMAL(15,2) NOT NULL,
		remaining_balance DECIMAL(15,2) NOT NULL,
		status VARCHAR(50) NOT NULL DEFAULT 'pending',
		paid_at TIMESTAMP,
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(murabaha_id, installment_number)
	)`
	if _, err := db.Exec(query); err != nil {
		log.Printf("Error creating murabaha_installments table: %v", err)
	}
}

type MurabahaInstallment struct {
	ID                string     `json:"id"`
	MurabahaID        string     `json:"murabaha_id"`
	TenantID          string     `json:"tenant_id"`
	InstallmentNumber int        `json:"installment_number"`
	DueDate           time.Time  `json:"due_date"`
	PrincipalAmount   float64    `json:"principal_amount"`
	ProfitAmount      float64    `json:"profit_amount"`
	TotalAmount       float64    `json:"total_amount"`
	RemainingBalance  float64    `json:"remaining_balance"`
	Status            string     `json:"status"`
	PaidAt            *time.Time `json:"paid_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

func generateMurabahaSchedule(murabahaID, tenantID string, costPrice, sellingPrice float64, tenureMonths int) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM murabaha_installments WHERE murabaha_id = $1`, murabahaID); err != nil {
		return err
	}
	costKobo := int64(costPrice * 100)
	profitKobo := int64(sellingPrice*100) - costKobo
	principalPerMonth := costKobo / int64(tenureMonths)
	profitPerMonth := profitKobo / int64(tenureMonths)
	principalRemainder := costKobo % int64(tenureMonths)
	profitRemainder := profitKobo % int64(tenureMonths)

	now := time.Now()
	remaining := sellingPrice
	for i := 1; i <= tenureMonths; i++ {
		principal := float64(principalPerMonth) / 100.0
		profit := float64(profitPerMonth) / 100.0
		if i == tenureMonths {
			principal += float64(principalRemainder) / 100.0
			profit += float64(profitRemainder) / 100.0
		}
		total := principal + profit
		remaining -= total
		if i == tenureMonths {
			remaining = 0
		}
		dueDate := now.AddDate(0, i, 0)
		_, err := tx.Exec(
			`INSERT INTO murabaha_installments (murabaha_id, tenant_id, installment_number, due_date, principal_amount, profit_amount, total_amount, remaining_balance, status) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			murabahaID, tenantID, i, dueDate, principal, profit, total, remaining, "pending",
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func fetchMurabahaSchedule(murabahaID, tenantID string) ([]MurabahaInstallment, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(
		`SELECT id, murabaha_id, tenant_id, installment_number, due_date, principal_amount, profit_amount, total_amount, remaining_balance, status, paid_at, created_at FROM murabaha_installments WHERE murabaha_id = $1 AND tenant_id = $2 ORDER BY installment_number`,
		murabahaID, tenantID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MurabahaInstallment
	for rows.Next() {
		var m MurabahaInstallment
		err := rows.Scan(&m.ID, &m.MurabahaID, &m.TenantID, &m.InstallmentNumber, &m.DueDate, &m.PrincipalAmount, &m.ProfitAmount, &m.TotalAmount, &m.RemainingBalance, &m.Status, &m.PaidAt, &m.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, m)
	}
	return items, nil
}

// ============================================================
// FEATURE 2: MUDARABA PROFIT-SHARING ACCOUNTS
// ============================================================

func initMudarabaTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS mudaraba_accounts (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			account_name VARCHAR(255) NOT NULL,
			investor_capital DECIMAL(15,2) NOT NULL,
			mudarib_share_ratio DECIMAL(5,4) NOT NULL,
			investor_share_ratio DECIMAL(5,4) NOT NULL,
			status VARCHAR(50) NOT NULL,
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS mudaraba_profit_distributions (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			mudaraba_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			period_start DATE NOT NULL,
			period_end DATE NOT NULL,
			profit_amount DECIMAL(15,2) NOT NULL,
			mudarib_share DECIMAL(15,2) NOT NULL,
			investor_share DECIMAL(15,2) NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			distributed_at TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating mudaraba table: %v", err)
		}
	}
}

type MudarabaAccount struct {
	ID                 string     `json:"id"`
	TenantID           string     `json:"tenant_id"`
	UserID             string     `json:"user_id"`
	AccountName        string     `json:"account_name"`
	InvestorCapital    float64    `json:"investor_capital"`
	MudaribShareRatio  float64    `json:"mudarib_share_ratio"`
	InvestorShareRatio float64    `json:"investor_share_ratio"`
	Status             string     `json:"status"`
	ReferenceNumber    string     `json:"reference_number"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          *time.Time `json:"updated_at,omitempty"`
}

type MudarabaDistribution struct {
	ID            string     `json:"id"`
	MudarabaID    string     `json:"mudaraba_id"`
	TenantID      string     `json:"tenant_id"`
	PeriodStart   time.Time  `json:"period_start"`
	PeriodEnd     time.Time  `json:"period_end"`
	ProfitAmount  float64    `json:"profit_amount"`
	MudaribShare  float64    `json:"mudarib_share"`
	InvestorShare float64    `json:"investor_share"`
	Status        string     `json:"status"`
	DistributedAt *time.Time `json:"distributed_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

func saveMudaraba(a *MudarabaAccount) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO mudaraba_accounts (id, tenant_id, user_id, account_name, investor_capital, mudarib_share_ratio, investor_share_ratio, status, reference_number, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		a.ID, a.TenantID, a.UserID, a.AccountName, a.InvestorCapital, a.MudaribShareRatio, a.InvestorShareRatio, a.Status, a.ReferenceNumber, a.CreatedAt,
	)
	return err
}

func fetchAllMudaraba(tenantID, userID string) ([]MudarabaAccount, error) {
	if db == nil {
		return []MudarabaAccount{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, account_name, investor_capital, mudarib_share_ratio, investor_share_ratio, status, reference_number, created_at, updated_at FROM mudaraba_accounts WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MudarabaAccount
	for rows.Next() {
		var a MudarabaAccount
		err := rows.Scan(&a.ID, &a.TenantID, &a.UserID, &a.AccountName, &a.InvestorCapital, &a.MudaribShareRatio, &a.InvestorShareRatio, &a.Status, &a.ReferenceNumber, &a.CreatedAt, &a.UpdatedAt)
		if err != nil {
			continue
		}
		items = append(items, a)
	}
	return items, nil
}

func fetchMudarabaByID(id, tenantID, userID string) (*MudarabaAccount, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var a MudarabaAccount
	err := db.QueryRow(`SELECT id, tenant_id, user_id, account_name, investor_capital, mudarib_share_ratio, investor_share_ratio, status, reference_number, created_at, updated_at FROM mudaraba_accounts WHERE id = $1 AND tenant_id = $2 AND user_id = $3`, id, tenantID, userID).Scan(&a.ID, &a.TenantID, &a.UserID, &a.AccountName, &a.InvestorCapital, &a.MudaribShareRatio, &a.InvestorShareRatio, &a.Status, &a.ReferenceNumber, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func distributeMudarabaProfit(mudarabaID, tenantID string, profitAmount float64, periodStart, periodEnd time.Time) (*MudarabaDistribution, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	var mudaribRatio, investorRatio float64
	err := db.QueryRow(`SELECT mudarib_share_ratio, investor_share_ratio FROM mudaraba_accounts WHERE id = $1 AND tenant_id = $2`, mudarabaID, tenantID).Scan(&mudaribRatio, &investorRatio)
	if err != nil {
		return nil, err
	}
	profitKobo := int64(profitAmount * 100)
	mudaribKobo := profitKobo * int64(mudaribRatio*10000) / 10000
	investorKobo := profitKobo - mudaribKobo
	now := time.Now()
	dist := &MudarabaDistribution{
		ID: uuid.New().String(), MudarabaID: mudarabaID, TenantID: tenantID,
		PeriodStart: periodStart, PeriodEnd: periodEnd,
		ProfitAmount: profitAmount, MudaribShare: float64(mudaribKobo) / 100.0, InvestorShare: float64(investorKobo) / 100.0,
		Status: "distributed", DistributedAt: &now,
		CreatedAt: now,
	}
	_, err = db.Exec(
		`INSERT INTO mudaraba_profit_distributions (id, mudaraba_id, tenant_id, period_start, period_end, profit_amount, mudarib_share, investor_share, status, distributed_at, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		dist.ID, dist.MudarabaID, dist.TenantID, dist.PeriodStart, dist.PeriodEnd, dist.ProfitAmount, dist.MudaribShare, dist.InvestorShare, dist.Status, dist.DistributedAt, dist.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return dist, nil
}

func fetchMudarabaDistributions(mudarabaID, tenantID string) ([]MudarabaDistribution, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, mudaraba_id, tenant_id, period_start, period_end, profit_amount, mudarib_share, investor_share, status, distributed_at, created_at FROM mudaraba_profit_distributions WHERE mudaraba_id = $1 AND tenant_id = $2 ORDER BY period_end DESC`, mudarabaID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MudarabaDistribution
	for rows.Next() {
		var d MudarabaDistribution
		err := rows.Scan(&d.ID, &d.MudarabaID, &d.TenantID, &d.PeriodStart, &d.PeriodEnd, &d.ProfitAmount, &d.MudaribShare, &d.InvestorShare, &d.Status, &d.DistributedAt, &d.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, d)
	}
	return items, nil
}

// ============================================================
// FEATURE 3: MUSHARAKA DIMINISHING PARTNERSHIP SCHEDULE
// ============================================================

func initMusharakaScheduleTable(db *sql.DB) {
	query := `CREATE TABLE IF NOT EXISTS musharaka_equity_schedules (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		musharaka_id VARCHAR(50) NOT NULL,
		tenant_id VARCHAR(50) NOT NULL,
		period_number INT NOT NULL,
		period_start DATE NOT NULL,
		period_end DATE NOT NULL,
		bank_equity_before DECIMAL(15,2) NOT NULL,
		customer_equity_before DECIMAL(15,2) NOT NULL,
		bank_buyback_amount DECIMAL(15,2) NOT NULL,
		bank_equity_after DECIMAL(15,2) NOT NULL,
		customer_equity_after DECIMAL(15,2) NOT NULL,
		status VARCHAR(50) NOT NULL DEFAULT 'pending',
		paid_at TIMESTAMP,
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(musharaka_id, period_number)
	)`
	if _, err := db.Exec(query); err != nil {
		log.Printf("Error creating musharaka_equity_schedules table: %v", err)
	}
}

type MusharakaEquitySchedule struct {
	ID                   string     `json:"id"`
	MusharakaID          string     `json:"musharaka_id"`
	TenantID             string     `json:"tenant_id"`
	PeriodNumber         int        `json:"period_number"`
	PeriodStart          time.Time  `json:"period_start"`
	PeriodEnd            time.Time  `json:"period_end"`
	BankEquityBefore     float64    `json:"bank_equity_before"`
	CustomerEquityBefore float64    `json:"customer_equity_before"`
	BankBuybackAmount    float64    `json:"bank_buyback_amount"`
	BankEquityAfter      float64    `json:"bank_equity_after"`
	CustomerEquityAfter  float64    `json:"customer_equity_after"`
	Status               string     `json:"status"`
	PaidAt               *time.Time `json:"paid_at,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
}

func generateMusharakaSchedule(musharakaID, tenantID string, totalCapital, bankContribution, customerContribution float64, tenureMonths int) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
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
		_, err := tx.Exec(
			`INSERT INTO musharaka_equity_schedules (musharaka_id, tenant_id, period_number, period_start, period_end, bank_equity_before, customer_equity_before, bank_buyback_amount, bank_equity_after, customer_equity_after, status) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			musharakaID, tenantID, i, start, end,
			float64(beforeBank)/100.0, float64(beforeCustomer)/100.0, float64(bb)/100.0,
			float64(currentBank)/100.0, float64(currentCustomer)/100.0, "pending",
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func fetchMusharakaSchedule(musharakaID, tenantID string) ([]MusharakaEquitySchedule, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, musharaka_id, tenant_id, period_number, period_start, period_end, bank_equity_before, customer_equity_before, bank_buyback_amount, bank_equity_after, customer_equity_after, status, paid_at, created_at FROM musharaka_equity_schedules WHERE musharaka_id = $1 AND tenant_id = $2 ORDER BY period_number`, musharakaID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MusharakaEquitySchedule
	for rows.Next() {
		var s MusharakaEquitySchedule
		err := rows.Scan(&s.ID, &s.MusharakaID, &s.TenantID, &s.PeriodNumber, &s.PeriodStart, &s.PeriodEnd, &s.BankEquityBefore, &s.CustomerEquityBefore, &s.BankBuybackAmount, &s.BankEquityAfter, &s.CustomerEquityAfter, &s.Status, &s.PaidAt, &s.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, s)
	}
	return items, nil
}

// ============================================================
// FEATURE 4: IJARA ASSET REGISTRY + RENTAL SCHEDULE
// ============================================================

func initIjaraAssetAndScheduleTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS ijara_assets (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			asset_name VARCHAR(255) NOT NULL,
			asset_category VARCHAR(100) NOT NULL,
			asset_value DECIMAL(15,2) NOT NULL,
			purchase_date DATE NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'active',
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS ijara_rental_schedules (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			ijara_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			period_number INT NOT NULL,
			period_start DATE NOT NULL,
			period_end DATE NOT NULL,
			rental_amount DECIMAL(15,2) NOT NULL,
			maintenance_reserve DECIMAL(15,2) NOT NULL DEFAULT 0,
			total_due DECIMAL(15,2) NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			paid_at TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(ijara_id, period_number)
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating ijara asset/schedule table: %v", err)
		}
	}
}

type IjaraAsset struct {
	ID              string    `json:"id"`
	TenantID        string    `json:"tenant_id"`
	AssetName       string    `json:"asset_name"`
	AssetCategory   string    `json:"asset_category"`
	AssetValue      float64   `json:"asset_value"`
	PurchaseDate    time.Time `json:"purchase_date"`
	Status          string    `json:"status"`
	ReferenceNumber string    `json:"reference_number"`
	CreatedAt       time.Time `json:"created_at"`
}

type IjaraRentalSchedule struct {
	ID                 string     `json:"id"`
	IjaraID            string     `json:"ijara_id"`
	TenantID           string     `json:"tenant_id"`
	PeriodNumber       int        `json:"period_number"`
	PeriodStart        time.Time  `json:"period_start"`
	PeriodEnd          time.Time  `json:"period_end"`
	RentalAmount       float64    `json:"rental_amount"`
	MaintenanceReserve float64    `json:"maintenance_reserve"`
	TotalDue           float64    `json:"total_due"`
	Status             string     `json:"status"`
	PaidAt             *time.Time `json:"paid_at,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
}

func saveIjaraAsset(a *IjaraAsset) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(`INSERT INTO ijara_assets (id, tenant_id, asset_name, asset_category, asset_value, purchase_date, status, reference_number, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		a.ID, a.TenantID, a.AssetName, a.AssetCategory, a.AssetValue, a.PurchaseDate, a.Status, a.ReferenceNumber, a.CreatedAt)
	return err
}

func fetchAllIjaraAssets(tenantID string) ([]IjaraAsset, error) {
	if db == nil {
		return []IjaraAsset{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, asset_name, asset_category, asset_value, purchase_date, status, reference_number, created_at FROM ijara_assets WHERE tenant_id = $1 ORDER BY created_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []IjaraAsset
	for rows.Next() {
		var a IjaraAsset
		err := rows.Scan(&a.ID, &a.TenantID, &a.AssetName, &a.AssetCategory, &a.AssetValue, &a.PurchaseDate, &a.Status, &a.ReferenceNumber, &a.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, a)
	}
	return items, nil
}

func generateIjaraRentalSchedule(ijaraID, tenantID string, assetValue float64, tenureMonths int, leaseType LeaseType) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`DELETE FROM ijara_rental_schedules WHERE ijara_id = $1`, ijaraID)
	if err != nil {
		return err
	}
	annualRate := 0.08
	if leaseType == LeaseTypeFinance {
		annualRate = 0.10
	}
	monthlyRental := (assetValue * annualRate) / 12.0
	maintenance := monthlyRental * 0.02
	monthlyRentalKobo := int64(monthlyRental * 100)
	maintenanceKobo := int64(maintenance * 100)
	now := time.Now()
	for i := 1; i <= tenureMonths; i++ {
		start := now.AddDate(0, i-1, 0)
		end := now.AddDate(0, i, 0)
		totalDueKobo := monthlyRentalKobo + maintenanceKobo
		_, err := tx.Exec(
			`INSERT INTO ijara_rental_schedules (ijara_id, tenant_id, period_number, period_start, period_end, rental_amount, maintenance_reserve, total_due, status) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			ijaraID, tenantID, i, start, end, float64(monthlyRentalKobo)/100.0, float64(maintenanceKobo)/100.0, float64(totalDueKobo)/100.0, "pending",
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func fetchIjaraRentalSchedule(ijaraID, tenantID string) ([]IjaraRentalSchedule, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, ijara_id, tenant_id, period_number, period_start, period_end, rental_amount, maintenance_reserve, total_due, status, paid_at, created_at FROM ijara_rental_schedules WHERE ijara_id = $1 AND tenant_id = $2 ORDER BY period_number`, ijaraID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []IjaraRentalSchedule
	for rows.Next() {
		var s IjaraRentalSchedule
		err := rows.Scan(&s.ID, &s.IjaraID, &s.TenantID, &s.PeriodNumber, &s.PeriodStart, &s.PeriodEnd, &s.RentalAmount, &s.MaintenanceReserve, &s.TotalDue, &s.Status, &s.PaidAt, &s.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, s)
	}
	return items, nil
}

// ============================================================
// FEATURE 5: SALAM FORWARD CONTRACT REGISTRY
// ============================================================

func initSalamTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS salam_contracts (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			commodity VARCHAR(255) NOT NULL,
			quantity DECIMAL(15,4) NOT NULL,
			unit VARCHAR(50) NOT NULL,
			contract_price DECIMAL(15,2) NOT NULL,
			advance_ratio DECIMAL(5,4) NOT NULL,
			delivery_date DATE NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS salam_delivery_tracking (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			salam_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			delivery_batch INT NOT NULL,
			quantity_delivered DECIMAL(15,4) NOT NULL,
			delivery_date DATE NOT NULL,
			quality_grade VARCHAR(50),
			status VARCHAR(50) NOT NULL DEFAULT 'partial',
			notes TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating salam table: %v", err)
		}
	}
}

type SalamContract struct {
	ID              string     `json:"id"`
	TenantID        string     `json:"tenant_id"`
	UserID          string     `json:"user_id"`
	Commodity       string     `json:"commodity"`
	Quantity        float64    `json:"quantity"`
	Unit            string     `json:"unit"`
	ContractPrice   float64    `json:"contract_price"`
	AdvanceRatio    float64    `json:"advance_ratio"`
	DeliveryDate    time.Time  `json:"delivery_date"`
	Status          string     `json:"status"`
	ReferenceNumber string     `json:"reference_number"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       *time.Time `json:"updated_at,omitempty"`
}

type SalamDelivery struct {
	ID                string    `json:"id"`
	SalamID           string    `json:"salam_id"`
	TenantID          string    `json:"tenant_id"`
	DeliveryBatch     int       `json:"delivery_batch"`
	QuantityDelivered float64   `json:"quantity_delivered"`
	DeliveryDate      time.Time `json:"delivery_date"`
	QualityGrade      string    `json:"quality_grade"`
	Status            string    `json:"status"`
	Notes             string    `json:"notes"`
	CreatedAt         time.Time `json:"created_at"`
}

func saveSalam(c *SalamContract) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(`INSERT INTO salam_contracts (id, tenant_id, user_id, commodity, quantity, unit, contract_price, advance_ratio, delivery_date, status, reference_number, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		c.ID, c.TenantID, c.UserID, c.Commodity, c.Quantity, c.Unit, c.ContractPrice, c.AdvanceRatio, c.DeliveryDate, c.Status, c.ReferenceNumber, c.CreatedAt)
	return err
}

func fetchAllSalam(tenantID, userID string) ([]SalamContract, error) {
	if db == nil {
		return []SalamContract{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, commodity, quantity, unit, contract_price, advance_ratio, delivery_date, status, reference_number, created_at, updated_at FROM salam_contracts WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []SalamContract
	for rows.Next() {
		var c SalamContract
		err := rows.Scan(&c.ID, &c.TenantID, &c.UserID, &c.Commodity, &c.Quantity, &c.Unit, &c.ContractPrice, &c.AdvanceRatio, &c.DeliveryDate, &c.Status, &c.ReferenceNumber, &c.CreatedAt, &c.UpdatedAt)
		if err != nil {
			continue
		}
		items = append(items, c)
	}
	return items, nil
}

func fetchSalamByID(id, tenantID, userID string) (*SalamContract, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var c SalamContract
	err := db.QueryRow(`SELECT id, tenant_id, user_id, commodity, quantity, unit, contract_price, advance_ratio, delivery_date, status, reference_number, created_at, updated_at FROM salam_contracts WHERE id = $1 AND tenant_id = $2 AND user_id = $3`, id, tenantID, userID).Scan(&c.ID, &c.TenantID, &c.UserID, &c.Commodity, &c.Quantity, &c.Unit, &c.ContractPrice, &c.AdvanceRatio, &c.DeliveryDate, &c.Status, &c.ReferenceNumber, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func recordSalamDelivery(salamID, tenantID string, qtyDelivered float64, deliveryDate time.Time, qualityGrade, notes string) (*SalamDelivery, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var maxBatch int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(delivery_batch), 0) FROM salam_delivery_tracking WHERE salam_id = $1`, salamID).Scan(&maxBatch); err != nil {
		return nil, err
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
		return nil, err
	}
	var totalDelivered float64
	if err := tx.QueryRow(`SELECT COALESCE(SUM(quantity_delivered), 0) FROM salam_delivery_tracking WHERE salam_id = $1`, salamID).Scan(&totalDelivered); err != nil {
		return nil, err
	}
	var contractQty float64
	if err := tx.QueryRow(`SELECT quantity FROM salam_contracts WHERE id = $1 AND tenant_id = $2`, salamID, tenantID).Scan(&contractQty); err != nil {
		return nil, err
	}
	if totalDelivered >= contractQty {
		if _, err := tx.Exec(`UPDATE salam_contracts SET status = 'delivered', updated_at = $1 WHERE id = $2 AND tenant_id = $3`, time.Now(), salamID, tenantID); err != nil {
			return nil, err
		}
		d.Status = "completed"
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return d, nil
}

func fetchSalamDeliveries(salamID, tenantID string) ([]SalamDelivery, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, salam_id, tenant_id, delivery_batch, quantity_delivered, delivery_date, quality_grade, status, notes, created_at FROM salam_delivery_tracking WHERE salam_id = $1 AND tenant_id = $2 ORDER BY delivery_batch`, salamID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []SalamDelivery
	for rows.Next() {
		var d SalamDelivery
		err := rows.Scan(&d.ID, &d.SalamID, &d.TenantID, &d.DeliveryBatch, &d.QuantityDelivered, &d.DeliveryDate, &d.QualityGrade, &d.Status, &d.Notes, &d.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, d)
	}
	return items, nil
}

// ============================================================
// FEATURE 6: ISTISNA MANUFACTURING MILESTONE ENGINE
// ============================================================

func initIstisnaTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS istisna_contracts (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			project_name VARCHAR(255) NOT NULL,
			manufacturer VARCHAR(255) NOT NULL,
			total_contract_value DECIMAL(15,2) NOT NULL,
			delivery_date DATE NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS istisna_milestones (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			istisna_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			milestone_number INT NOT NULL,
			description TEXT NOT NULL,
			payment_percentage DECIMAL(5,2) NOT NULL,
			payment_amount DECIMAL(15,2) NOT NULL,
			due_date DATE NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			paid_at TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(istisna_id, milestone_number)
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating istisna table: %v", err)
		}
	}
}

type IstisnaContract struct {
	ID                 string     `json:"id"`
	TenantID           string     `json:"tenant_id"`
	UserID             string     `json:"user_id"`
	ProjectName        string     `json:"project_name"`
	Manufacturer       string     `json:"manufacturer"`
	TotalContractValue float64    `json:"total_contract_value"`
	DeliveryDate       time.Time  `json:"delivery_date"`
	Status             string     `json:"status"`
	ReferenceNumber    string     `json:"reference_number"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          *time.Time `json:"updated_at,omitempty"`
}

type IstisnaMilestone struct {
	ID                string     `json:"id"`
	IstisnaID         string     `json:"istisna_id"`
	TenantID          string     `json:"tenant_id"`
	MilestoneNumber   int        `json:"milestone_number"`
	Description       string     `json:"description"`
	PaymentPercentage float64    `json:"payment_percentage"`
	PaymentAmount     float64    `json:"payment_amount"`
	DueDate           time.Time  `json:"due_date"`
	Status            string     `json:"status"`
	PaidAt            *time.Time `json:"paid_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

func saveIstisna(c *IstisnaContract) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(`INSERT INTO istisna_contracts (id, tenant_id, user_id, project_name, manufacturer, total_contract_value, delivery_date, status, reference_number, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		c.ID, c.TenantID, c.UserID, c.ProjectName, c.Manufacturer, c.TotalContractValue, c.DeliveryDate, c.Status, c.ReferenceNumber, c.CreatedAt)
	return err
}

func fetchAllIstisna(tenantID, userID string) ([]IstisnaContract, error) {
	if db == nil {
		return []IstisnaContract{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, project_name, manufacturer, total_contract_value, delivery_date, status, reference_number, created_at, updated_at FROM istisna_contracts WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []IstisnaContract
	for rows.Next() {
		var c IstisnaContract
		err := rows.Scan(&c.ID, &c.TenantID, &c.UserID, &c.ProjectName, &c.Manufacturer, &c.TotalContractValue, &c.DeliveryDate, &c.Status, &c.ReferenceNumber, &c.CreatedAt, &c.UpdatedAt)
		if err != nil {
			continue
		}
		items = append(items, c)
	}
	return items, nil
}

func fetchIstisnaByID(id, tenantID, userID string) (*IstisnaContract, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var c IstisnaContract
	err := db.QueryRow(`SELECT id, tenant_id, user_id, project_name, manufacturer, total_contract_value, delivery_date, status, reference_number, created_at, updated_at FROM istisna_contracts WHERE id = $1 AND tenant_id = $2 AND user_id = $3`, id, tenantID, userID).Scan(&c.ID, &c.TenantID, &c.UserID, &c.ProjectName, &c.Manufacturer, &c.TotalContractValue, &c.DeliveryDate, &c.Status, &c.ReferenceNumber, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func createIstisnaMilestones(istisnaID, tenantID string, totalValue float64, milestones []struct {
	Description string
	Percentage  float64
	DueDate     time.Time
}) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`DELETE FROM istisna_milestones WHERE istisna_id = $1`, istisnaID)
	if err != nil {
		return err
	}
	totalKobo := int64(totalValue * 100)
	for i, m := range milestones {
		paymentKobo := totalKobo * int64(m.Percentage*100) / 10000
		_, err := tx.Exec(
			`INSERT INTO istisna_milestones (istisna_id, tenant_id, milestone_number, description, payment_percentage, payment_amount, due_date, status) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			istisnaID, tenantID, i+1, m.Description, m.Percentage, float64(paymentKobo)/100.0, m.DueDate, "pending",
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func payIstisnaMilestone(istisnaID, tenantID string, milestoneNumber int) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(`UPDATE istisna_milestones SET status = 'paid', paid_at = $1 WHERE istisna_id = $2 AND tenant_id = $3 AND milestone_number = $4`, time.Now(), istisnaID, tenantID, milestoneNumber)
	return err
}

func fetchIstisnaMilestones(istisnaID, tenantID string) ([]IstisnaMilestone, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, istisna_id, tenant_id, milestone_number, description, payment_percentage, payment_amount, due_date, status, paid_at, created_at FROM istisna_milestones WHERE istisna_id = $1 AND tenant_id = $2 ORDER BY milestone_number`, istisnaID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []IstisnaMilestone
	for rows.Next() {
		var m IstisnaMilestone
		err := rows.Scan(&m.ID, &m.IstisnaID, &m.TenantID, &m.MilestoneNumber, &m.Description, &m.PaymentPercentage, &m.PaymentAmount, &m.DueDate, &m.Status, &m.PaidAt, &m.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, m)
	}
	return items, nil
}

// ============================================================
// FEATURE 10: SUKUK TRANCHE + COUPON SCHEDULE
// ============================================================

func initSukukTrancheAndCouponTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS sukuk_tranches (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			sukuk_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			tranche_name VARCHAR(255) NOT NULL,
			tranche_size DECIMAL(15,2) NOT NULL,
			profit_rate DECIMAL(5,4) NOT NULL,
			min_subscription DECIMAL(15,2) NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'open',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS sukuk_coupon_schedules (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			sukuk_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			coupon_number INT NOT NULL,
			coupon_date DATE NOT NULL,
			profit_rate DECIMAL(5,4) NOT NULL,
			profit_per_unit DECIMAL(15,4) NOT NULL,
			total_payout DECIMAL(15,2) NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'scheduled',
			paid_at TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(sukuk_id, coupon_number)
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating sukuk tranche/coupon table: %v", err)
		}
	}
}

type SukukTranche struct {
	ID              string    `json:"id"`
	SukukID         string    `json:"sukuk_id"`
	TenantID        string    `json:"tenant_id"`
	TrancheName     string    `json:"tranche_name"`
	TrancheSize     float64   `json:"tranche_size"`
	ProfitRate      float64   `json:"profit_rate"`
	MinSubscription float64   `json:"min_subscription"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
}

type SukukCouponSchedule struct {
	ID            string     `json:"id"`
	SukukID       string     `json:"sukuk_id"`
	TenantID      string     `json:"tenant_id"`
	CouponNumber  int        `json:"coupon_number"`
	CouponDate    time.Time  `json:"coupon_date"`
	ProfitRate    float64    `json:"profit_rate"`
	ProfitPerUnit float64    `json:"profit_per_unit"`
	TotalPayout   float64    `json:"total_payout"`
	Status        string     `json:"status"`
	PaidAt        *time.Time `json:"paid_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

func saveSukukTranche(t *SukukTranche) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(`INSERT INTO sukuk_tranches (id, sukuk_id, tenant_id, tranche_name, tranche_size, profit_rate, min_subscription, status, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		t.ID, t.SukukID, t.TenantID, t.TrancheName, t.TrancheSize, t.ProfitRate, t.MinSubscription, t.Status, t.CreatedAt)
	return err
}

func fetchSukukTranches(sukukID, tenantID string) ([]SukukTranche, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, sukuk_id, tenant_id, tranche_name, tranche_size, profit_rate, min_subscription, status, created_at FROM sukuk_tranches WHERE sukuk_id = $1 AND tenant_id = $2 ORDER BY created_at`, sukukID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []SukukTranche
	for rows.Next() {
		var t SukukTranche
		err := rows.Scan(&t.ID, &t.SukukID, &t.TenantID, &t.TrancheName, &t.TrancheSize, &t.ProfitRate, &t.MinSubscription, &t.Status, &t.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, t)
	}
	return items, nil
}

func generateSukukCouponSchedule(sukukID, tenantID string, investmentAmount, profitRate float64, tenureMonths int) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`DELETE FROM sukuk_coupon_schedules WHERE sukuk_id = $1`, sukukID)
	if err != nil {
		return err
	}
	couponCount := tenureMonths / 6
	if tenureMonths%6 != 0 {
		couponCount++
	}
	investmentKobo := int64(investmentAmount * 100)
	profitRateScaled := int64(profitRate * 10000)
	periodProfitKobo := investmentKobo * profitRateScaled * 6 / 10000 / 12
	now := time.Now()
	for i := 1; i <= couponCount; i++ {
		couponDate := now.AddDate(0, i*6, 0)
		payoutKobo := periodProfitKobo
		if i == couponCount && tenureMonths%6 != 0 {
			payoutKobo = investmentKobo * profitRateScaled * int64(tenureMonths%6) / 10000 / 12
		}
		ppu := float64(0)
		if investmentAmount > 0 {
			ppu = float64(payoutKobo) / 100.0 / investmentAmount
		}
		_, err := tx.Exec(
			`INSERT INTO sukuk_coupon_schedules (sukuk_id, tenant_id, coupon_number, coupon_date, profit_rate, profit_per_unit, total_payout, status) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			sukukID, tenantID, i, couponDate, profitRate, ppu, float64(payoutKobo)/100.0, "scheduled",
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func fetchSukukCouponSchedule(sukukID, tenantID string) ([]SukukCouponSchedule, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, sukuk_id, tenant_id, coupon_number, coupon_date, profit_rate, profit_per_unit, total_payout, status, paid_at, created_at FROM sukuk_coupon_schedules WHERE sukuk_id = $1 AND tenant_id = $2 ORDER BY coupon_number`, sukukID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []SukukCouponSchedule
	for rows.Next() {
		var c SukukCouponSchedule
		err := rows.Scan(&c.ID, &c.SukukID, &c.TenantID, &c.CouponNumber, &c.CouponDate, &c.ProfitRate, &c.ProfitPerUnit, &c.TotalPayout, &c.Status, &c.PaidAt, &c.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, c)
	}
	return items, nil
}
