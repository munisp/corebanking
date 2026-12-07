package main

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"time"

	_ "github.com/lib/pq"
)

// Database initialization
func initDatabase() *sql.DB {
	connStr := os.Getenv("DATABASE_URL")
	if connStr == "" {
		connStr = ""
	}

	db, err := sql.Open("postgres", connStr)
	if err != nil {
		log.Printf("Warning: Failed to connect to database: %v", err)
		return nil
	}

	if err := db.Ping(); err != nil {
		log.Printf("Warning: Failed to ping database: %v", err)
		return nil
	}

	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	// Initialize tables
	initTables(db)

	log.Println("Database connected successfully")
	return db
}

func initTables(db *sql.DB) {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS murabaha_products (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			asset_name VARCHAR(255) NOT NULL,
			cost_price DECIMAL(15,2) NOT NULL,
			selling_price DECIMAL(15,2) NOT NULL,
			profit_margin DECIMAL(5,2) NOT NULL,
			tenure_months INT NOT NULL,
			monthly_installment DECIMAL(15,2) NOT NULL,
			status VARCHAR(50) NOT NULL,
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			application_date TIMESTAMP NOT NULL,
			approval_date TIMESTAMP,
			completion_date TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,

		`CREATE TABLE IF NOT EXISTS musharaka_products (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			business_name VARCHAR(255) NOT NULL,
			bank_contribution DECIMAL(15,2) NOT NULL,
			customer_contribution DECIMAL(15,2) NOT NULL,
			total_capital DECIMAL(15,2) NOT NULL,
			bank_profit_share DECIMAL(5,2) NOT NULL,
			customer_profit_share DECIMAL(5,2) NOT NULL,
			status VARCHAR(50) NOT NULL,
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			application_date TIMESTAMP NOT NULL,
			approval_date TIMESTAMP,
			partnership_end_date TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,

		`CREATE TABLE IF NOT EXISTS ijara_products (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			asset_name VARCHAR(255) NOT NULL,
			asset_value DECIMAL(15,2) NOT NULL,
			monthly_rental DECIMAL(15,2) NOT NULL,
			tenure_months INT NOT NULL,
			lease_type VARCHAR(50) NOT NULL,
			status VARCHAR(50) NOT NULL,
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			application_date TIMESTAMP NOT NULL,
			approval_date TIMESTAMP,
			lease_start_date TIMESTAMP,
			lease_end_date TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,

		`CREATE TABLE IF NOT EXISTS takaful_products (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			policy_type VARCHAR(50) NOT NULL,
			policy_name VARCHAR(255) NOT NULL,
			contribution_amount DECIMAL(15,2) NOT NULL,
			coverage_amount DECIMAL(15,2) NOT NULL,
			frequency VARCHAR(50) NOT NULL,
			status VARCHAR(50) NOT NULL,
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			application_date TIMESTAMP NOT NULL,
			approval_date TIMESTAMP,
			policy_start_date TIMESTAMP,
			policy_end_date TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,

		`CREATE TABLE IF NOT EXISTS sukuk_products (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			sukuk_type VARCHAR(50) NOT NULL,
			sukuk_name VARCHAR(255) NOT NULL,
			investment_amount DECIMAL(15,2) NOT NULL,
			expected_return DECIMAL(5,2) NOT NULL,
			tenure_months INT NOT NULL,
			status VARCHAR(50) NOT NULL,
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			application_date TIMESTAMP NOT NULL,
			approval_date TIMESTAMP,
			maturity_date TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
	}

	for _, query := range tables {
		if _, err := db.Exec(query); err != nil {
			log.Printf("Error creating table: %v", err)
		}
	}

	// Initialize new feature tables
	initMurabahaInstallmentTable(db)
	initMudarabaTables(db)
	initMusharakaScheduleTable(db)
	initIjaraAssetAndScheduleTables(db)
	initSalamTables(db)
	initIstisnaTables(db)
	initSukukTrancheAndCouponTables(db)
	// New product tables
	initWakalaTables(db)
	initQardTables(db)
	initArRahnTables(db)
	// Profit distribution engine tables
	initProfitDistributionTables(db)
	// Enhanced feature tables
	initSalamEnhancedTables(db)
	initIstisnaEnhancedTables(db)
	initMusharakaDiminishingTables(db)
	initMurabahaEarlySettlementTable(db)

	log.Println("Database tables initialized")
}

// ============================================================
// MURABAHA DATABASE OPERATIONS
// ============================================================

func fetchAllMurabaha(tenantID, userID string) ([]MurabahaProduct, error) {
	if db == nil {
		return []MurabahaProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, asset_name, cost_price, selling_price, profit_margin, 
			  tenure_months, monthly_installment, status, reference_number, application_date, 
			  approval_date, completion_date, created_at, updated_at 
			  FROM murabaha_products WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []MurabahaProduct
	for rows.Next() {
		var p MurabahaProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.AssetName, &p.CostPrice, &p.SellingPrice,
			&p.ProfitMargin, &p.TenureMonths, &p.MonthlyInstallment, &p.Status, &p.ReferenceNumber,
			&p.ApplicationDate, &p.ApprovalDate, &p.CompletionDate, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

func fetchMurabahaByID(id, tenantID, userID string) (*MurabahaProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, asset_name, cost_price, selling_price, profit_margin, 
			  tenure_months, monthly_installment, status, reference_number, application_date, 
			  approval_date, completion_date, created_at, updated_at 
			  FROM murabaha_products WHERE id = $1 AND tenant_id = $2 AND user_id = $3`

	var p MurabahaProduct
	err := db.QueryRow(query, id, tenantID, userID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.AssetName,
		&p.CostPrice, &p.SellingPrice, &p.ProfitMargin, &p.TenureMonths, &p.MonthlyInstallment,
		&p.Status, &p.ReferenceNumber, &p.ApplicationDate, &p.ApprovalDate, &p.CompletionDate,
		&p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func saveMurabaha(product *MurabahaProduct) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `INSERT INTO murabaha_products (id, tenant_id, user_id, asset_name, cost_price, selling_price,
			  profit_margin, tenure_months, monthly_installment, status, reference_number, application_date, 
			  created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`

	_, err := db.Exec(query, product.ID, product.TenantID, product.UserID, product.AssetName,
		product.CostPrice, product.SellingPrice, product.ProfitMargin, product.TenureMonths,
		product.MonthlyInstallment, product.Status, product.ReferenceNumber, product.ApplicationDate,
		product.CreatedAt)

	return err
}

func updateMurabahaStatusDB(id, tenantID, userID string, status ProductStatus) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `UPDATE murabaha_products SET status = $1, updated_at = $2 
			  WHERE id = $3 AND tenant_id = $4 AND user_id = $5`

	_, err := db.Exec(query, status, time.Now(), id, tenantID, userID)
	return err
}

// ============================================================
// MUSHARAKA DATABASE OPERATIONS
// ============================================================

func fetchAllMusharaka(tenantID, userID string) ([]MusharakaProduct, error) {
	if db == nil {
		return []MusharakaProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, business_name, bank_contribution, customer_contribution,
			  total_capital, bank_profit_share, customer_profit_share, status, reference_number,
			  application_date, approval_date, partnership_end_date, created_at, updated_at
			  FROM musharaka_products WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []MusharakaProduct
	for rows.Next() {
		var p MusharakaProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.BusinessName, &p.BankContribution,
			&p.CustomerContribution, &p.TotalCapital, &p.BankProfitShare, &p.CustomerProfitShare,
			&p.Status, &p.ReferenceNumber, &p.ApplicationDate, &p.ApprovalDate, &p.PartnershipEndDate,
			&p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

func fetchMusharakaByID(id, tenantID, userID string) (*MusharakaProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, business_name, bank_contribution, customer_contribution,
			  total_capital, bank_profit_share, customer_profit_share, status, reference_number,
			  application_date, approval_date, partnership_end_date, created_at, updated_at
			  FROM musharaka_products WHERE id = $1 AND tenant_id = $2 AND user_id = $3`

	var p MusharakaProduct
	err := db.QueryRow(query, id, tenantID, userID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.BusinessName,
		&p.BankContribution, &p.CustomerContribution, &p.TotalCapital, &p.BankProfitShare,
		&p.CustomerProfitShare, &p.Status, &p.ReferenceNumber, &p.ApplicationDate, &p.ApprovalDate,
		&p.PartnershipEndDate, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func saveMusharaka(product *MusharakaProduct) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `INSERT INTO musharaka_products (id, tenant_id, user_id, business_name, bank_contribution,
			  customer_contribution, total_capital, bank_profit_share, customer_profit_share, status,
			  reference_number, application_date, partnership_end_date, created_at)
			  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`

	_, err := db.Exec(query, product.ID, product.TenantID, product.UserID, product.BusinessName,
		product.BankContribution, product.CustomerContribution, product.TotalCapital,
		product.BankProfitShare, product.CustomerProfitShare, product.Status, product.ReferenceNumber,
		product.ApplicationDate, product.PartnershipEndDate, product.CreatedAt)

	return err
}

func updateMusharakaStatusDB(id, tenantID, userID string, status ProductStatus) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `UPDATE musharaka_products SET status = $1, updated_at = $2 
			  WHERE id = $3 AND tenant_id = $4 AND user_id = $5`

	_, err := db.Exec(query, status, time.Now(), id, tenantID, userID)
	return err
}

// ============================================================
// IJARA DATABASE OPERATIONS
// ============================================================

func fetchAllIjara(tenantID, userID string) ([]IjaraProduct, error) {
	if db == nil {
		return []IjaraProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, asset_name, asset_value, monthly_rental, tenure_months,
			  lease_type, status, reference_number, application_date, approval_date, lease_start_date,
			  lease_end_date, created_at, updated_at
			  FROM ijara_products WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []IjaraProduct
	for rows.Next() {
		var p IjaraProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.AssetName, &p.AssetValue, &p.MonthlyRental,
			&p.TenureMonths, &p.LeaseType, &p.Status, &p.ReferenceNumber, &p.ApplicationDate,
			&p.ApprovalDate, &p.LeaseStartDate, &p.LeaseEndDate, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

func fetchIjaraByID(id, tenantID, userID string) (*IjaraProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, asset_name, asset_value, monthly_rental, tenure_months,
			  lease_type, status, reference_number, application_date, approval_date, lease_start_date,
			  lease_end_date, created_at, updated_at
			  FROM ijara_products WHERE id = $1 AND tenant_id = $2 AND user_id = $3`

	var p IjaraProduct
	err := db.QueryRow(query, id, tenantID, userID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.AssetName,
		&p.AssetValue, &p.MonthlyRental, &p.TenureMonths, &p.LeaseType, &p.Status, &p.ReferenceNumber,
		&p.ApplicationDate, &p.ApprovalDate, &p.LeaseStartDate, &p.LeaseEndDate, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func saveIjara(product *IjaraProduct) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `INSERT INTO ijara_products (id, tenant_id, user_id, asset_name, asset_value, monthly_rental,
			  tenure_months, lease_type, status, reference_number, application_date, created_at) 
			  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`

	_, err := db.Exec(query, product.ID, product.TenantID, product.UserID, product.AssetName,
		product.AssetValue, product.MonthlyRental, product.TenureMonths, product.LeaseType,
		product.Status, product.ReferenceNumber, product.ApplicationDate, product.CreatedAt)

	return err
}

func updateIjaraStatusDB(id, tenantID, userID string, status ProductStatus) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `UPDATE ijara_products SET status = $1, updated_at = $2 
			  WHERE id = $3 AND tenant_id = $4 AND user_id = $5`

	_, err := db.Exec(query, status, time.Now(), id, tenantID, userID)
	return err
}

// ============================================================
// TAKAFUL DATABASE OPERATIONS
// ============================================================

func fetchAllTakaful(tenantID, userID string) ([]TakafulProduct, error) {
	if db == nil {
		return []TakafulProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, policy_type, policy_name, contribution_amount, coverage_amount,
			  frequency, status, reference_number, application_date, approval_date, policy_start_date,
			  policy_end_date, created_at, updated_at
			  FROM takaful_products WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []TakafulProduct
	for rows.Next() {
		var p TakafulProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.PolicyType, &p.PolicyName, &p.ContributionAmount,
			&p.CoverageAmount, &p.Frequency, &p.Status, &p.ReferenceNumber, &p.ApplicationDate,
			&p.ApprovalDate, &p.PolicyStartDate, &p.PolicyEndDate, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

func fetchTakafulByID(id, tenantID, userID string) (*TakafulProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, policy_type, policy_name, contribution_amount, coverage_amount,
			  frequency, status, reference_number, application_date, approval_date, policy_start_date,
			  policy_end_date, created_at, updated_at
			  FROM takaful_products WHERE id = $1 AND tenant_id = $2 AND user_id = $3`

	var p TakafulProduct
	err := db.QueryRow(query, id, tenantID, userID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.PolicyType,
		&p.PolicyName, &p.ContributionAmount, &p.CoverageAmount, &p.Frequency, &p.Status, &p.ReferenceNumber,
		&p.ApplicationDate, &p.ApprovalDate, &p.PolicyStartDate, &p.PolicyEndDate, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func saveTakaful(product *TakafulProduct) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `INSERT INTO takaful_products (id, tenant_id, user_id, policy_type, policy_name, contribution_amount,
			  coverage_amount, frequency, status, reference_number, application_date, created_at) 
			  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`

	_, err := db.Exec(query, product.ID, product.TenantID, product.UserID, product.PolicyType,
		product.PolicyName, product.ContributionAmount, product.CoverageAmount, product.Frequency,
		product.Status, product.ReferenceNumber, product.ApplicationDate, product.CreatedAt)

	return err
}

func updateTakafulStatusDB(id, tenantID, userID string, status ProductStatus) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `UPDATE takaful_products SET status = $1, updated_at = $2 
			  WHERE id = $3 AND tenant_id = $4 AND user_id = $5`

	_, err := db.Exec(query, status, time.Now(), id, tenantID, userID)
	return err
}

// ============================================================
// SUKUK DATABASE OPERATIONS
// ============================================================

func fetchAllSukuk(tenantID, userID string) ([]SukukProduct, error) {
	if db == nil {
		return []SukukProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, sukuk_type, sukuk_name, investment_amount, expected_return,
			  tenure_months, status, reference_number, application_date, approval_date, maturity_date,
			  created_at, updated_at
			  FROM sukuk_products WHERE tenant_id = $1 AND user_id = $2 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []SukukProduct
	for rows.Next() {
		var p SukukProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.SukukType, &p.SukukName, &p.InvestmentAmount,
			&p.ExpectedReturn, &p.TenureMonths, &p.Status, &p.ReferenceNumber, &p.ApplicationDate,
			&p.ApprovalDate, &p.MaturityDate, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

func fetchSukukByID(id, tenantID, userID string) (*SukukProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, sukuk_type, sukuk_name, investment_amount, expected_return,
			  tenure_months, status, reference_number, application_date, approval_date, maturity_date,
			  created_at, updated_at
			  FROM sukuk_products WHERE id = $1 AND tenant_id = $2 AND user_id = $3`

	var p SukukProduct
	err := db.QueryRow(query, id, tenantID, userID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.SukukType,
		&p.SukukName, &p.InvestmentAmount, &p.ExpectedReturn, &p.TenureMonths, &p.Status, &p.ReferenceNumber,
		&p.ApplicationDate, &p.ApprovalDate, &p.MaturityDate, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func saveSukuk(product *SukukProduct) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `INSERT INTO sukuk_products (id, tenant_id, user_id, sukuk_type, sukuk_name, investment_amount,
			  expected_return, tenure_months, status, reference_number, application_date, created_at) 
			  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`

	_, err := db.Exec(query, product.ID, product.TenantID, product.UserID, product.SukukType,
		product.SukukName, product.InvestmentAmount, product.ExpectedReturn, product.TenureMonths,
		product.Status, product.ReferenceNumber, product.ApplicationDate, product.CreatedAt)

	return err
}

func updateSukukStatusDB(id, tenantID, userID string, status ProductStatus) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	query := `UPDATE sukuk_products SET status = $1, updated_at = $2 
			  WHERE id = $3 AND tenant_id = $4 AND user_id = $5`

	_, err := db.Exec(query, status, time.Now(), id, tenantID, userID)
	return err
}

// ============================================================
// TENANT-SPECIFIC DATABASE OPERATIONS (All Users)
// ============================================================

func fetchAllMurabahaByTenant(tenantID string) ([]MurabahaProduct, error) {
	if db == nil {
		return []MurabahaProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, asset_name, cost_price, selling_price, profit_margin, 
			  tenure_months, monthly_installment, status, reference_number, application_date, 
			  approval_date, completion_date, created_at, updated_at 
			  FROM murabaha_products WHERE tenant_id = $1 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []MurabahaProduct
	for rows.Next() {
		var p MurabahaProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.AssetName, &p.CostPrice, &p.SellingPrice,
			&p.ProfitMargin, &p.TenureMonths, &p.MonthlyInstallment, &p.Status, &p.ReferenceNumber,
			&p.ApplicationDate, &p.ApprovalDate, &p.CompletionDate, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

func fetchAllMusharakaByTenant(tenantID string) ([]MusharakaProduct, error) {
	if db == nil {
		return []MusharakaProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, business_name, bank_contribution, customer_contribution,
			  total_capital, bank_profit_share, customer_profit_share, status, reference_number,
			  application_date, approval_date, partnership_end_date, created_at, updated_at
			  FROM musharaka_products WHERE tenant_id = $1 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []MusharakaProduct
	for rows.Next() {
		var p MusharakaProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.BusinessName, &p.BankContribution,
			&p.CustomerContribution, &p.TotalCapital, &p.BankProfitShare, &p.CustomerProfitShare,
			&p.Status, &p.ReferenceNumber, &p.ApplicationDate, &p.ApprovalDate, &p.PartnershipEndDate,
			&p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

func fetchAllIjaraByTenant(tenantID string) ([]IjaraProduct, error) {
	if db == nil {
		return []IjaraProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, asset_name, asset_value, monthly_rental, tenure_months,
			  lease_type, status, reference_number, application_date, approval_date, lease_start_date,
			  lease_end_date, created_at, updated_at
			  FROM ijara_products WHERE tenant_id = $1 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []IjaraProduct
	for rows.Next() {
		var p IjaraProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.AssetName, &p.AssetValue, &p.MonthlyRental,
			&p.TenureMonths, &p.LeaseType, &p.Status, &p.ReferenceNumber, &p.ApplicationDate,
			&p.ApprovalDate, &p.LeaseStartDate, &p.LeaseEndDate, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

func fetchAllTakafulByTenant(tenantID string) ([]TakafulProduct, error) {
	if db == nil {
		return []TakafulProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, policy_type, policy_name, contribution_amount, coverage_amount,
			  frequency, status, reference_number, application_date, approval_date, policy_start_date,
			  policy_end_date, created_at, updated_at
			  FROM takaful_products WHERE tenant_id = $1 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []TakafulProduct
	for rows.Next() {
		var p TakafulProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.PolicyType, &p.PolicyName, &p.ContributionAmount,
			&p.CoverageAmount, &p.Frequency, &p.Status, &p.ReferenceNumber, &p.ApplicationDate,
			&p.ApprovalDate, &p.PolicyStartDate, &p.PolicyEndDate, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

func fetchAllSukukByTenant(tenantID string) ([]SukukProduct, error) {
	if db == nil {
		return []SukukProduct{}, nil
	}

	query := `SELECT id, tenant_id, user_id, sukuk_type, sukuk_name, investment_amount, expected_return,
			  tenure_months, status, reference_number, application_date, approval_date, maturity_date,
			  created_at, updated_at
			  FROM sukuk_products WHERE tenant_id = $1 ORDER BY created_at DESC`

	rows, err := db.Query(query, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []SukukProduct
	for rows.Next() {
		var p SukukProduct
		err := rows.Scan(&p.ID, &p.TenantID, &p.UserID, &p.SukukType, &p.SukukName, &p.InvestmentAmount,
			&p.ExpectedReturn, &p.TenureMonths, &p.Status, &p.ReferenceNumber, &p.ApplicationDate,
			&p.ApprovalDate, &p.MaturityDate, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

// ============================================================
// GENERIC PRODUCT OPERATIONS (Cross-Type)
// ============================================================

func fetchProductByIDFromAllTypes(id, tenantID string) (interface{}, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	// Try Murabaha
	if product, err := fetchMurabahaByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	// Try Musharaka
	if product, err := fetchMusharakaByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	// Try Ijara
	if product, err := fetchIjaraByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	// Try Takaful
	if product, err := fetchTakafulByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	// Try Sukuk
	if product, err := fetchSukukByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	// Try Salam
	if product, err := fetchSalamByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	// Try Istisna
	if product, err := fetchIstisnaByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	// Try Wakala
	if product, err := fetchWakalaByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	// Try Qard
	if product, err := fetchQardByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	// Try Ar-Rahn
	if product, err := fetchArRahnByIDTenant(id, tenantID); err == nil {
		return product, nil
	}

	return nil, sql.ErrNoRows
}

func updateProductStatusInAllTypes(id, tenantID string, status ProductStatus) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}

	// Try updating in each table
	queries := []string{
		`UPDATE murabaha_products SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
		`UPDATE musharaka_products SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
		`UPDATE ijara_products SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
		`UPDATE takaful_products SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
		`UPDATE sukuk_products SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
		`UPDATE salam_contracts SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
		`UPDATE istisna_contracts SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
		`UPDATE wakala_accounts SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
		`UPDATE qard_al_hasan_loans SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
		`UPDATE ar_rahna_pawns SET status = $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`,
	}

	now := time.Now()
	for _, query := range queries {
		result, err := db.Exec(query, status, now, id, tenantID)
		if err == nil {
			if rowsAffected, _ := result.RowsAffected(); rowsAffected > 0 {
				return nil
			}
		}
	}

	return sql.ErrNoRows
}

func cancelProductInAllTypes(id, tenantID string) error {
	return updateProductStatusInAllTypes(id, tenantID, StatusCancelled)
}

func fetchMurabahaByIDTenant(id, tenantID string) (*MurabahaProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, asset_name, cost_price, selling_price, profit_margin, 
			  tenure_months, monthly_installment, status, reference_number, application_date, 
			  approval_date, completion_date, created_at, updated_at 
			  FROM murabaha_products WHERE id = $1 AND tenant_id = $2`

	var p MurabahaProduct
	err := db.QueryRow(query, id, tenantID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.AssetName,
		&p.CostPrice, &p.SellingPrice, &p.ProfitMargin, &p.TenureMonths, &p.MonthlyInstallment,
		&p.Status, &p.ReferenceNumber, &p.ApplicationDate, &p.ApprovalDate, &p.CompletionDate,
		&p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func fetchMusharakaByIDTenant(id, tenantID string) (*MusharakaProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, business_name, bank_contribution, customer_contribution,
			  total_capital, bank_profit_share, customer_profit_share, status, reference_number,
			  application_date, approval_date, partnership_end_date, created_at, updated_at
			  FROM musharaka_products WHERE id = $1 AND tenant_id = $2`

	var p MusharakaProduct
	err := db.QueryRow(query, id, tenantID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.BusinessName,
		&p.BankContribution, &p.CustomerContribution, &p.TotalCapital, &p.BankProfitShare,
		&p.CustomerProfitShare, &p.Status, &p.ReferenceNumber, &p.ApplicationDate, &p.ApprovalDate,
		&p.PartnershipEndDate, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func fetchIjaraByIDTenant(id, tenantID string) (*IjaraProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, asset_name, asset_value, monthly_rental, tenure_months,
			  lease_type, status, reference_number, application_date, approval_date, lease_start_date,
			  lease_end_date, created_at, updated_at
			  FROM ijara_products WHERE id = $1 AND tenant_id = $2`

	var p IjaraProduct
	err := db.QueryRow(query, id, tenantID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.AssetName,
		&p.AssetValue, &p.MonthlyRental, &p.TenureMonths, &p.LeaseType, &p.Status, &p.ReferenceNumber,
		&p.ApplicationDate, &p.ApprovalDate, &p.LeaseStartDate, &p.LeaseEndDate, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func fetchTakafulByIDTenant(id, tenantID string) (*TakafulProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, policy_type, policy_name, contribution_amount, coverage_amount,
			  frequency, status, reference_number, application_date, approval_date, policy_start_date,
			  policy_end_date, created_at, updated_at
			  FROM takaful_products WHERE id = $1 AND tenant_id = $2`

	var p TakafulProduct
	err := db.QueryRow(query, id, tenantID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.PolicyType,
		&p.PolicyName, &p.ContributionAmount, &p.CoverageAmount, &p.Frequency, &p.Status,
		&p.ReferenceNumber, &p.ApplicationDate, &p.ApprovalDate, &p.PolicyStartDate,
		&p.PolicyEndDate, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func fetchSukukByIDTenant(id, tenantID string) (*SukukProduct, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}

	query := `SELECT id, tenant_id, user_id, sukuk_type, sukuk_name, investment_amount, expected_return,
			  tenure_months, status, reference_number, application_date, approval_date, maturity_date,
			  created_at, updated_at
			  FROM sukuk_products WHERE id = $1 AND tenant_id = $2`

	var p SukukProduct
	err := db.QueryRow(query, id, tenantID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.SukukType,
		&p.SukukName, &p.InvestmentAmount, &p.ExpectedReturn, &p.TenureMonths, &p.Status,
		&p.ReferenceNumber, &p.ApplicationDate, &p.ApprovalDate, &p.MaturityDate, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		return nil, err
	}

	return &p, nil
}

func fetchSalamByIDTenant(id, tenantID string) (*SalamContract, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var c SalamContract
	err := db.QueryRow(`SELECT id, tenant_id, user_id, commodity, quantity, unit, contract_price, advance_ratio, delivery_date, status, reference_number, created_at, updated_at FROM salam_contracts WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&c.ID, &c.TenantID, &c.UserID, &c.Commodity, &c.Quantity, &c.Unit, &c.ContractPrice, &c.AdvanceRatio, &c.DeliveryDate, &c.Status, &c.ReferenceNumber, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func fetchIstisnaByIDTenant(id, tenantID string) (*IstisnaContract, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var c IstisnaContract
	err := db.QueryRow(`SELECT id, tenant_id, user_id, project_name, manufacturer, total_contract_value, delivery_date, status, reference_number, created_at, updated_at FROM istisna_contracts WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&c.ID, &c.TenantID, &c.UserID, &c.ProjectName, &c.Manufacturer, &c.TotalContractValue, &c.DeliveryDate, &c.Status, &c.ReferenceNumber, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func fetchWakalaByIDTenant(id, tenantID string) (*WakalaAccount, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var a WakalaAccount
	err := db.QueryRow(`SELECT id, tenant_id, user_id, account_name, investment_mandate, agency_fee_rate, performance_fee_rate, hurdle_rate, total_invested, current_nav, status, reference_number, created_at, updated_at FROM wakala_accounts WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&a.ID, &a.TenantID, &a.UserID, &a.AccountName, &a.InvestmentMandate, &a.AgencyFeeRate, &a.PerformanceFeeRate, &a.HurdleRate, &a.TotalInvested, &a.CurrentNAV, &a.Status, &a.ReferenceNumber, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func fetchQardByIDTenant(id, tenantID string) (*QardAlHasanLoan, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var l QardAlHasanLoan
	err := db.QueryRow(`SELECT id, tenant_id, user_id, loan_amount, purpose, repayment_term_months, monthly_repayment, charity_pool_id, status, reference_number, application_date, approval_date, completion_date, created_at, updated_at FROM qard_al_hasan_loans WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&l.ID, &l.TenantID, &l.UserID, &l.LoanAmount, &l.Purpose, &l.RepaymentTermMonths, &l.MonthlyRepayment, &l.CharityPoolID, &l.Status, &l.ReferenceNumber, &l.ApplicationDate, &l.ApprovalDate, &l.CompletionDate, &l.CreatedAt, &l.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &l, nil
}

func fetchArRahnByIDTenant(id, tenantID string) (*ArRahnPawn, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var p ArRahnPawn
	err := db.QueryRow(`SELECT id, tenant_id, user_id, loan_amount, collateral_value, ltv_ratio, custody_fee_rate, custody_fee_monthly, auction_reserve_price, status, reference_number, application_date, maturity_date, default_date, created_at, updated_at FROM ar_rahna_pawns WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&p.ID, &p.TenantID, &p.UserID, &p.LoanAmount, &p.CollateralValue, &p.LTVRatio, &p.CustodyFeeRate, &p.CustodyFeeMonthly, &p.AuctionReservePrice, &p.Status, &p.ReferenceNumber, &p.ApplicationDate, &p.MaturityDate, &p.DefaultDate, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// Tenant-scoped fetchAll for new products
func fetchAllSalamByTenant(tenantID string) ([]SalamContract, error) {
	if db == nil {
		return []SalamContract{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, commodity, quantity, unit, contract_price, advance_ratio, delivery_date, status, reference_number, created_at, updated_at FROM salam_contracts WHERE tenant_id = $1 ORDER BY created_at DESC`, tenantID)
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

func fetchAllIstisnaByTenant(tenantID string) ([]IstisnaContract, error) {
	if db == nil {
		return []IstisnaContract{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, project_name, manufacturer, total_contract_value, delivery_date, status, reference_number, created_at, updated_at FROM istisna_contracts WHERE tenant_id = $1 ORDER BY created_at DESC`, tenantID)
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

func fetchAllWakalaByTenant(tenantID string) ([]WakalaAccount, error) {
	if db == nil {
		return []WakalaAccount{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, account_name, investment_mandate, agency_fee_rate, performance_fee_rate, hurdle_rate, total_invested, current_nav, status, reference_number, created_at, updated_at FROM wakala_accounts WHERE tenant_id = $1 ORDER BY created_at DESC`, tenantID)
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

func fetchAllQardByTenant(tenantID string) ([]QardAlHasanLoan, error) {
	if db == nil {
		return []QardAlHasanLoan{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, loan_amount, purpose, repayment_term_months, monthly_repayment, charity_pool_id, status, reference_number, application_date, approval_date, completion_date, created_at, updated_at FROM qard_al_hasan_loans WHERE tenant_id = $1 ORDER BY created_at DESC`, tenantID)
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

func fetchAllArRahnByTenant(tenantID string) ([]ArRahnPawn, error) {
	if db == nil {
		return []ArRahnPawn{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, user_id, loan_amount, collateral_value, ltv_ratio, custody_fee_rate, custody_fee_monthly, auction_reserve_price, status, reference_number, application_date, maturity_date, default_date, created_at, updated_at FROM ar_rahna_pawns WHERE tenant_id = $1 ORDER BY created_at DESC`, tenantID)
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
