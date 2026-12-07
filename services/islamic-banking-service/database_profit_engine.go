package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
)

// ============================================================
// PROFIT DISTRIBUTION ENGINE
// Mudaraba profit-sharing pool with:
// - Daily accrual of pool income
// - Weightage-based allocation across investment account holders
// - Configurable profit-sharing ratios per product tier
// - Smoothing reserves (PER / IRR with utilization rules)
// - Month-end distribution run with full posting detail
// - Per-account profit statements
// ============================================================

func initProfitDistributionTables(db *sql.DB) {
	tables := []string{
		// Profit pools (mudaraba investment pools)
		`CREATE TABLE IF NOT EXISTS profit_pools (
			id VARCHAR(50) PRIMARY KEY,
			tenant_id VARCHAR(50) NOT NULL,
			pool_name VARCHAR(255) NOT NULL,
			pool_type VARCHAR(50) NOT NULL DEFAULT 'mudaraba',
			total_capital DECIMAL(15,2) NOT NULL DEFAULT 0,
			bank_share_ratio DECIMAL(5,4) NOT NULL DEFAULT 0.3000,
			investor_share_ratio DECIMAL(5,4) NOT NULL DEFAULT 0.7000,
			status VARCHAR(50) NOT NULL DEFAULT 'active',
			reference_number VARCHAR(100) UNIQUE NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		// Investment accounts in a pool
		`CREATE TABLE IF NOT EXISTS profit_pool_accounts (
			id VARCHAR(50) PRIMARY KEY,
			pool_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			user_id VARCHAR(50) NOT NULL,
			account_number VARCHAR(100) UNIQUE NOT NULL,
			balance DECIMAL(15,2) NOT NULL DEFAULT 0,
			product_tier VARCHAR(50) NOT NULL DEFAULT 'standard',
			weightage_multiplier DECIMAL(5,4) NOT NULL DEFAULT 1.0000,
			profit_share_ratio DECIMAL(5,4) NOT NULL DEFAULT 0.7000,
			status VARCHAR(50) NOT NULL DEFAULT 'active',
			opened_at TIMESTAMP NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		// Daily accrual of pool income
		`CREATE TABLE IF NOT EXISTS profit_pool_daily_accruals (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			pool_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			accrual_date DATE NOT NULL,
			income_amount DECIMAL(15,2) NOT NULL,
			expense_amount DECIMAL(15,2) NOT NULL DEFAULT 0,
			net_income DECIMAL(15,2) NOT NULL,
			bank_share DECIMAL(15,2) NOT NULL,
			investor_pool_share DECIMAL(15,2) NOT NULL,
			weighted_balance_total DECIMAL(15,2) NOT NULL DEFAULT 0,
			status VARCHAR(50) NOT NULL DEFAULT 'accrual',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(pool_id, accrual_date)
		)`,
		// Month-end distribution runs
		`CREATE TABLE IF NOT EXISTS profit_distribution_runs (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			pool_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			period_year INT NOT NULL,
			period_month INT NOT NULL,
			period_start DATE NOT NULL,
			period_end DATE NOT NULL,
			total_net_income DECIMAL(15,2) NOT NULL,
			per_utilized DECIMAL(15,2) NOT NULL DEFAULT 0,
			irr_utilized DECIMAL(15,2) NOT NULL DEFAULT 0,
			bank_share DECIMAL(15,2) NOT NULL,
			investor_share DECIMAL(15,2) NOT NULL,
			distribution_rate DECIMAL(8,6) NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			run_at TIMESTAMP,
			posting_ref VARCHAR(100),
			idempotency_key VARCHAR(64) UNIQUE,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		// Per-account distribution postings
		`CREATE TABLE IF NOT EXISTS profit_distribution_postings (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			distribution_run_id UUID NOT NULL,
			pool_id VARCHAR(50) NOT NULL,
			account_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			opening_balance DECIMAL(15,2) NOT NULL,
			weighted_balance DECIMAL(15,2) NOT NULL,
			days_in_pool INT NOT NULL,
			distribution_rate DECIMAL(8,6) NOT NULL,
			profit_amount DECIMAL(15,2) NOT NULL,
			per_allocation DECIMAL(15,2) NOT NULL DEFAULT 0,
			irr_allocation DECIMAL(15,2) NOT NULL DEFAULT 0,
			net_profit DECIMAL(15,2) NOT NULL,
			posting_status VARCHAR(50) NOT NULL DEFAULT 'pending',
			posted_at TIMESTAMP,
			journal_ref VARCHAR(100),
			idempotency_key VARCHAR(64) UNIQUE,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		// Per-account profit statements
		`CREATE TABLE IF NOT EXISTS profit_statements (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			account_id VARCHAR(50) NOT NULL,
			pool_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			statement_period VARCHAR(7) NOT NULL,
			period_start DATE NOT NULL,
			period_end DATE NOT NULL,
			opening_balance DECIMAL(15,2) NOT NULL,
			closing_balance DECIMAL(15,2) NOT NULL,
			total_profit DECIMAL(15,2) NOT NULL,
			per_allocated DECIMAL(15,2) NOT NULL DEFAULT 0,
			irr_allocated DECIMAL(15,2) NOT NULL DEFAULT 0,
			net_profit DECIMAL(15,2) NOT NULL,
			bank_share DECIMAL(15,2) NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		// Profit Equalization Reserve (PER)
		`CREATE TABLE IF NOT EXISTS profit_equalization_reserve (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			pool_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			balance DECIMAL(15,2) NOT NULL DEFAULT 0,
			target_rate DECIMAL(5,4) NOT NULL DEFAULT 0.0500,
			utilization_cap DECIMAL(5,4) NOT NULL DEFAULT 0.5000,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		// Investment Risk Reserve (IRR)
		`CREATE TABLE IF NOT EXISTS investment_risk_reserve (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			pool_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			balance DECIMAL(15,2) NOT NULL DEFAULT 0,
			target_rate DECIMAL(5,4) NOT NULL DEFAULT 0.0200,
			utilization_cap DECIMAL(5,4) NOT NULL DEFAULT 0.3000,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		// Reserve transactions (audit trail)
		`CREATE TABLE IF NOT EXISTS reserve_transactions (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			pool_id VARCHAR(50) NOT NULL,
			tenant_id VARCHAR(50) NOT NULL,
			reserve_type VARCHAR(20) NOT NULL,
			transaction_type VARCHAR(20) NOT NULL,
			amount DECIMAL(15,2) NOT NULL,
			balance_after DECIMAL(15,2) NOT NULL,
			reason TEXT NOT NULL,
			distribution_run_id UUID,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		// Audit events table
		`CREATE TABLE IF NOT EXISTS islamic_banking_audit_events (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			tenant_id VARCHAR(50) NOT NULL,
			entity_type VARCHAR(100) NOT NULL,
			entity_id VARCHAR(100) NOT NULL,
			action VARCHAR(100) NOT NULL,
			user_id VARCHAR(50),
			amount DECIMAL(15,2),
			metadata JSONB,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, q := range tables {
		if _, err := db.Exec(q); err != nil {
			log.Printf("Error creating profit distribution table: %v", err)
		}
	}
}

// --- Structs ---

type ProfitPool struct {
	ID                 string     `json:"id"`
	TenantID           string     `json:"tenant_id"`
	PoolName           string     `json:"pool_name"`
	PoolType           string     `json:"pool_type"`
	TotalCapital       float64    `json:"total_capital"`
	BankShareRatio     float64    `json:"bank_share_ratio"`
	InvestorShareRatio float64    `json:"investor_share_ratio"`
	Status             string     `json:"status"`
	ReferenceNumber    string     `json:"reference_number"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          *time.Time `json:"updated_at,omitempty"`
}

type ProfitPoolAccount struct {
	ID                  string     `json:"id"`
	PoolID              string     `json:"pool_id"`
	TenantID            string     `json:"tenant_id"`
	UserID              string     `json:"user_id"`
	AccountNumber       string     `json:"account_number"`
	Balance             float64    `json:"balance"`
	ProductTier         string     `json:"product_tier"`
	WeightageMultiplier float64    `json:"weightage_multiplier"`
	ProfitShareRatio    float64    `json:"profit_share_ratio"`
	Status              string     `json:"status"`
	OpenedAt            time.Time  `json:"opened_at"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           *time.Time `json:"updated_at,omitempty"`
}

type ProfitPoolDailyAccrual struct {
	ID                  string    `json:"id"`
	PoolID              string    `json:"pool_id"`
	TenantID            string    `json:"tenant_id"`
	AccrualDate         time.Time `json:"accrual_date"`
	IncomeAmount        float64   `json:"income_amount"`
	ExpenseAmount       float64   `json:"expense_amount"`
	NetIncome           float64   `json:"net_income"`
	BankShare           float64   `json:"bank_share"`
	InvestorPoolShare   float64   `json:"investor_pool_share"`
	WeightedBalanceTotal float64  `json:"weighted_balance_total"`
	Status              string    `json:"status"`
	CreatedAt           time.Time `json:"created_at"`
}

type ProfitDistributionRun struct {
	ID               string     `json:"id"`
	PoolID           string     `json:"pool_id"`
	TenantID         string     `json:"tenant_id"`
	PeriodYear       int        `json:"period_year"`
	PeriodMonth      int        `json:"period_month"`
	PeriodStart      time.Time  `json:"period_start"`
	PeriodEnd        time.Time  `json:"period_end"`
	TotalNetIncome   float64    `json:"total_net_income"`
	PERUtilized      float64    `json:"per_utilized"`
	IRRUtilized      float64    `json:"irr_utilized"`
	BankShare        float64    `json:"bank_share"`
	InvestorShare    float64    `json:"investor_share"`
	DistributionRate float64    `json:"distribution_rate"`
	Status           string     `json:"status"`
	RunAt            *time.Time `json:"run_at,omitempty"`
	PostingRef       *string    `json:"posting_ref,omitempty"`
	IdempotencyKey   *string    `json:"idempotency_key,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

type ProfitDistributionPosting struct {
	ID                 string     `json:"id"`
	DistributionRunID  string     `json:"distribution_run_id"`
	PoolID             string     `json:"pool_id"`
	AccountID          string     `json:"account_id"`
	TenantID           string     `json:"tenant_id"`
	OpeningBalance     float64    `json:"opening_balance"`
	WeightedBalance    float64    `json:"weighted_balance"`
	DaysInPool         int        `json:"days_in_pool"`
	DistributionRate   float64    `json:"distribution_rate"`
	ProfitAmount       float64    `json:"profit_amount"`
	PERAllocation      float64    `json:"per_allocation"`
	IRRAllocation      float64    `json:"irr_allocation"`
	NetProfit          float64    `json:"net_profit"`
	PostingStatus      string     `json:"posting_status"`
	PostedAt           *time.Time `json:"posted_at,omitempty"`
	JournalRef         *string    `json:"journal_ref,omitempty"`
	IdempotencyKey     *string    `json:"idempotency_key,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
}

type ProfitStatement struct {
	ID              string    `json:"id"`
	AccountID       string    `json:"account_id"`
	PoolID          string    `json:"pool_id"`
	TenantID        string    `json:"tenant_id"`
	StatementPeriod string    `json:"statement_period"`
	PeriodStart     time.Time `json:"period_start"`
	PeriodEnd       time.Time `json:"period_end"`
	OpeningBalance  float64   `json:"opening_balance"`
	ClosingBalance  float64   `json:"closing_balance"`
	TotalProfit     float64   `json:"total_profit"`
	PERAllocated    float64   `json:"per_allocated"`
	IRRAllocated    float64   `json:"irr_allocated"`
	NetProfit       float64   `json:"net_profit"`
	BankShare       float64   `json:"bank_share"`
	CreatedAt       time.Time `json:"created_at"`
}

type ReserveBalance struct {
	ID             string     `json:"id"`
	PoolID         string     `json:"pool_id"`
	TenantID       string     `json:"tenant_id"`
	Balance        float64    `json:"balance"`
	TargetRate     float64    `json:"target_rate"`
	UtilizationCap float64    `json:"utilization_cap"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      *time.Time `json:"updated_at,omitempty"`
}

type ReserveTransaction struct {
	ID                 string    `json:"id"`
	PoolID             string    `json:"pool_id"`
	TenantID           string    `json:"tenant_id"`
	ReserveType        string    `json:"reserve_type"`
	TransactionType    string    `json:"transaction_type"`
	Amount             float64   `json:"amount"`
	BalanceAfter       float64   `json:"balance_after"`
	Reason             string    `json:"reason"`
	DistributionRunID  *string   `json:"distribution_run_id,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

type AuditEvent struct {
	ID         string                 `json:"id"`
	TenantID   string                 `json:"tenant_id"`
	EntityType string                 `json:"entity_type"`
	EntityID   string                 `json:"entity_id"`
	Action     string                 `json:"action"`
	UserID     *string                `json:"user_id,omitempty"`
	Amount     *float64               `json:"amount,omitempty"`
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
	CreatedAt  time.Time              `json:"created_at"`
}

// --- Database Operations ---

func saveProfitPool(p *ProfitPool) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO profit_pools (id, tenant_id, pool_name, pool_type, total_capital, bank_share_ratio, investor_share_ratio, status, reference_number, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		p.ID, p.TenantID, p.PoolName, p.PoolType, p.TotalCapital, p.BankShareRatio, p.InvestorShareRatio, p.Status, p.ReferenceNumber, p.CreatedAt,
	)
	return err
}

func fetchAllProfitPools(tenantID string) ([]ProfitPool, error) {
	if db == nil {
		return []ProfitPool{}, nil
	}
	rows, err := db.Query(`SELECT id, tenant_id, pool_name, pool_type, total_capital, bank_share_ratio, investor_share_ratio, status, reference_number, created_at, updated_at FROM profit_pools WHERE tenant_id = $1 ORDER BY created_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ProfitPool
	for rows.Next() {
		var p ProfitPool
		err := rows.Scan(&p.ID, &p.TenantID, &p.PoolName, &p.PoolType, &p.TotalCapital, &p.BankShareRatio, &p.InvestorShareRatio, &p.Status, &p.ReferenceNumber, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			continue
		}
		items = append(items, p)
	}
	return items, nil
}

func fetchProfitPoolByID(id, tenantID string) (*ProfitPool, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var p ProfitPool
	err := db.QueryRow(`SELECT id, tenant_id, pool_name, pool_type, total_capital, bank_share_ratio, investor_share_ratio, status, reference_number, created_at, updated_at FROM profit_pools WHERE id = $1 AND tenant_id = $2`, id, tenantID).Scan(&p.ID, &p.TenantID, &p.PoolName, &p.PoolType, &p.TotalCapital, &p.BankShareRatio, &p.InvestorShareRatio, &p.Status, &p.ReferenceNumber, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func saveProfitPoolAccount(a *ProfitPoolAccount) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := db.Exec(
		`INSERT INTO profit_pool_accounts (id, pool_id, tenant_id, user_id, account_number, balance, product_tier, weightage_multiplier, profit_share_ratio, status, opened_at, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		a.ID, a.PoolID, a.TenantID, a.UserID, a.AccountNumber, a.Balance, a.ProductTier, a.WeightageMultiplier, a.ProfitShareRatio, a.Status, a.OpenedAt, a.CreatedAt,
	)
	return err
}

func fetchProfitPoolAccounts(poolID, tenantID string) ([]ProfitPoolAccount, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, pool_id, tenant_id, user_id, account_number, balance, product_tier, weightage_multiplier, profit_share_ratio, status, opened_at, created_at, updated_at FROM profit_pool_accounts WHERE pool_id = $1 AND tenant_id = $2 AND status = 'active' ORDER BY created_at DESC`, poolID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ProfitPoolAccount
	for rows.Next() {
		var a ProfitPoolAccount
		err := rows.Scan(&a.ID, &a.PoolID, &a.TenantID, &a.UserID, &a.AccountNumber, &a.Balance, &a.ProductTier, &a.WeightageMultiplier, &a.ProfitShareRatio, &a.Status, &a.OpenedAt, &a.CreatedAt, &a.UpdatedAt)
		if err != nil {
			continue
		}
		items = append(items, a)
	}
	return items, nil
}

func fetchProfitPoolAccountByID(accountID, tenantID string) (*ProfitPoolAccount, error) {
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var a ProfitPoolAccount
	err := db.QueryRow(`SELECT id, pool_id, tenant_id, user_id, account_number, balance, product_tier, weightage_multiplier, profit_share_ratio, status, opened_at, created_at, updated_at FROM profit_pool_accounts WHERE id = $1 AND tenant_id = $2`, accountID, tenantID).Scan(&a.ID, &a.PoolID, &a.TenantID, &a.UserID, &a.AccountNumber, &a.Balance, &a.ProductTier, &a.WeightageMultiplier, &a.ProfitShareRatio, &a.Status, &a.OpenedAt, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// --- Daily Accrual ---

func recordDailyAccrual(poolID, tenantID string, accrualDate time.Time, incomeAmount, expenseAmount float64) (*ProfitPoolDailyAccrual, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	pool, err := fetchProfitPoolByID(poolID, tenantID)
	if err != nil {
		return nil, err
	}
	netIncomeKobo := int64((incomeAmount - expenseAmount) * 100)
	if netIncomeKobo < 0 {
		netIncomeKobo = 0
	}
	bankShareKobo := netIncomeKobo * int64(pool.BankShareRatio*10000) / 10000
	investorShareKobo := netIncomeKobo - bankShareKobo

	// Calculate weighted balance total
	accounts, err := fetchProfitPoolAccounts(poolID, tenantID)
	if err != nil {
		return nil, err
	}
	weightedTotal := 0.0
	for _, a := range accounts {
		weightedTotal += a.Balance * a.WeightageMultiplier
	}

	accrual := &ProfitPoolDailyAccrual{
		ID:                   uuid.New().String(),
		PoolID:               poolID,
		TenantID:             tenantID,
		AccrualDate:          accrualDate,
		IncomeAmount:         incomeAmount,
		ExpenseAmount:        expenseAmount,
		NetIncome:            float64(netIncomeKobo) / 100.0,
		BankShare:            float64(bankShareKobo) / 100.0,
		InvestorPoolShare:    float64(investorShareKobo) / 100.0,
		WeightedBalanceTotal: weightedTotal,
		Status:               "accrual",
		CreatedAt:            time.Now(),
	}
	_, err = db.Exec(
		`INSERT INTO profit_pool_daily_accruals (id, pool_id, tenant_id, accrual_date, income_amount, expense_amount, net_income, bank_share, investor_pool_share, weighted_balance_total, status, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		 ON CONFLICT (pool_id, accrual_date) DO UPDATE SET
			income_amount = EXCLUDED.income_amount,
			expense_amount = EXCLUDED.expense_amount,
			net_income = EXCLUDED.net_income,
			bank_share = EXCLUDED.bank_share,
			investor_pool_share = EXCLUDED.investor_pool_share,
			weighted_balance_total = EXCLUDED.weighted_balance_total`,
		accrual.ID, accrual.PoolID, accrual.TenantID, accrual.AccrualDate, accrual.IncomeAmount, accrual.ExpenseAmount, accrual.NetIncome, accrual.BankShare, accrual.InvestorPoolShare, accrual.WeightedBalanceTotal, accrual.Status, accrual.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return accrual, nil
}

func fetchDailyAccruals(poolID, tenantID string, startDate, endDate time.Time) ([]ProfitPoolDailyAccrual, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, pool_id, tenant_id, accrual_date, income_amount, expense_amount, net_income, bank_share, investor_pool_share, weighted_balance_total, status, created_at FROM profit_pool_daily_accruals WHERE pool_id = $1 AND tenant_id = $2 AND accrual_date BETWEEN $3 AND $4 ORDER BY accrual_date`, poolID, tenantID, startDate, endDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ProfitPoolDailyAccrual
	for rows.Next() {
		var a ProfitPoolDailyAccrual
		err := rows.Scan(&a.ID, &a.PoolID, &a.TenantID, &a.AccrualDate, &a.IncomeAmount, &a.ExpenseAmount, &a.NetIncome, &a.BankShare, &a.InvestorPoolShare, &a.WeightedBalanceTotal, &a.Status, &a.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, a)
	}
	return items, nil
}

// --- Reserves ---

func getOrCreatePER(poolID, tenantID string) (*ReserveBalance, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	var r ReserveBalance
	err := db.QueryRow(`SELECT id, pool_id, tenant_id, balance, target_rate, utilization_cap, created_at, updated_at FROM profit_equalization_reserve WHERE pool_id = $1 AND tenant_id = $2`, poolID, tenantID).Scan(&r.ID, &r.PoolID, &r.TenantID, &r.Balance, &r.TargetRate, &r.UtilizationCap, &r.CreatedAt, &r.UpdatedAt)
	if err == sql.ErrNoRows {
		_, err = db.Exec(`INSERT INTO profit_equalization_reserve (pool_id, tenant_id, balance, target_rate, utilization_cap) VALUES ($1,$2,$3,$4,$5)`, poolID, tenantID, 0, 0.05, 0.50)
		if err != nil {
			return nil, err
		}
		return getOrCreatePER(poolID, tenantID)
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func getOrCreateIRR(poolID, tenantID string) (*ReserveBalance, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	var r ReserveBalance
	err := db.QueryRow(`SELECT id, pool_id, tenant_id, balance, target_rate, utilization_cap, created_at, updated_at FROM investment_risk_reserve WHERE pool_id = $1 AND tenant_id = $2`, poolID, tenantID).Scan(&r.ID, &r.PoolID, &r.TenantID, &r.Balance, &r.TargetRate, &r.UtilizationCap, &r.CreatedAt, &r.UpdatedAt)
	if err == sql.ErrNoRows {
		_, err = db.Exec(`INSERT INTO investment_risk_reserve (pool_id, tenant_id, balance, target_rate, utilization_cap) VALUES ($1,$2,$3,$4,$5)`, poolID, tenantID, 0, 0.02, 0.30)
		if err != nil {
			return nil, err
		}
		return getOrCreateIRR(poolID, tenantID)
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func recordReserveTransaction(poolID, tenantID, reserveType, transactionType string, amount float64, reason string, distributionRunID *string) error {
	if db == nil {
		return fmt.Errorf("database not available")
	}
	var table string
	if reserveType == "PER" {
		table = "profit_equalization_reserve"
	} else {
		table = "investment_risk_reserve"
	}
	var currentBalance float64
	err := db.QueryRow(fmt.Sprintf(`SELECT balance FROM %s WHERE pool_id = $1 AND tenant_id = $2`, table), poolID, tenantID).Scan(&currentBalance)
	if err != nil {
		return err
	}
	newBalance := currentBalance
	if transactionType == "credit" {
		newBalance += amount
	} else {
		newBalance -= amount
	}
	_, err = db.Exec(fmt.Sprintf(`UPDATE %s SET balance = $1, updated_at = $2 WHERE pool_id = $3 AND tenant_id = $4`, table), newBalance, time.Now(), poolID, tenantID)
	if err != nil {
		return err
	}
	_, err = db.Exec(
		`INSERT INTO reserve_transactions (pool_id, tenant_id, reserve_type, transaction_type, amount, balance_after, reason, distribution_run_id, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		poolID, tenantID, reserveType, transactionType, amount, newBalance, reason, distributionRunID, time.Now(),
	)
	return err
}

func fetchReserveTransactions(poolID, tenantID string) ([]ReserveTransaction, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, pool_id, tenant_id, reserve_type, transaction_type, amount, balance_after, reason, distribution_run_id, created_at FROM reserve_transactions WHERE pool_id = $1 AND tenant_id = $2 ORDER BY created_at DESC`, poolID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ReserveTransaction
	for rows.Next() {
		var t ReserveTransaction
		var drID sql.NullString
		err := rows.Scan(&t.ID, &t.PoolID, &t.TenantID, &t.ReserveType, &t.TransactionType, &t.Amount, &t.BalanceAfter, &t.Reason, &drID, &t.CreatedAt)
		if err != nil {
			continue
		}
		if drID.Valid {
			t.DistributionRunID = &drID.String
		}
		items = append(items, t)
	}
	return items, nil
}

// --- Month-End Distribution Run ---

func runProfitDistribution(poolID, tenantID string, year, month int, idempotencyKey string) (*ProfitDistributionRun, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}

	// Check idempotency
	if idempotencyKey != "" {
		var existingID string
		err := db.QueryRow(`SELECT id FROM profit_distribution_runs WHERE idempotency_key = $1`, idempotencyKey).Scan(&existingID)
		if err == nil {
			return nil, fmt.Errorf("distribution already processed: %s", existingID)
		}
	}

	pool, err := fetchProfitPoolByID(poolID, tenantID)
	if err != nil {
		return nil, err
	}

	// Period boundaries
	periodStart := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
	periodEnd := periodStart.AddDate(0, 1, -1)

	// Sum daily accruals
	var totalNetIncome float64
	err = db.QueryRow(
		`SELECT COALESCE(SUM(net_income), 0) FROM profit_pool_daily_accruals WHERE pool_id = $1 AND tenant_id = $2 AND accrual_date BETWEEN $3 AND $4`,
		poolID, tenantID, periodStart, periodEnd,
	).Scan(&totalNetIncome)
	if err != nil {
		return nil, err
	}

	// Get reserves
	per, err := getOrCreatePER(poolID, tenantID)
	if err != nil {
		return nil, err
	}
	irr, err := getOrCreateIRR(poolID, tenantID)
	if err != nil {
		return nil, err
	}

	// Reserve utilization rules
	perTarget := totalNetIncome * per.TargetRate
	perUtilized := 0.0
	if per.Balance > 0 && totalNetIncome < perTarget {
		needed := perTarget - totalNetIncome
		maxUtil := per.Balance * per.UtilizationCap
		if needed > maxUtil {
			needed = maxUtil
		}
		if needed > per.Balance {
			needed = per.Balance
		}
		perUtilized = needed
	}

	irrTarget := totalNetIncome * irr.TargetRate
	irrUtilized := 0.0
	if irr.Balance > 0 && totalNetIncome < irrTarget {
		needed := irrTarget - totalNetIncome
		maxUtil := irr.Balance * irr.UtilizationCap
		if needed > maxUtil {
			needed = maxUtil
		}
		if needed > irr.Balance {
			needed = irr.Balance
		}
		irrUtilized = needed
	}

	adjustedIncome := totalNetIncome + perUtilized + irrUtilized
	bankShareKobo := int64(adjustedIncome*100) * int64(pool.BankShareRatio*10000) / 10000
	investorShareKobo := int64(adjustedIncome*100) - bankShareKobo

	// Calculate distribution rate based on weighted balances
	accounts, err := fetchProfitPoolAccounts(poolID, tenantID)
	if err != nil {
		return nil, err
	}
	totalWeighted := 0.0
	for _, a := range accounts {
		totalWeighted += a.Balance * a.WeightageMultiplier
	}

	distributionRate := 0.0
	if totalWeighted > 0 {
		distributionRate = float64(investorShareKobo) / 100.0 / totalWeighted
	}

	now := time.Now()
	run := &ProfitDistributionRun{
		ID:               uuid.New().String(),
		PoolID:           poolID,
		TenantID:         tenantID,
		PeriodYear:       year,
		PeriodMonth:      month,
		PeriodStart:      periodStart,
		PeriodEnd:        periodEnd,
		TotalNetIncome:   totalNetIncome,
		PERUtilized:      perUtilized,
		IRRUtilized:      irrUtilized,
		BankShare:        float64(bankShareKobo) / 100.0,
		InvestorShare:    float64(investorShareKobo) / 100.0,
		DistributionRate: distributionRate,
		Status:           "completed",
		RunAt:            &now,
		IdempotencyKey:   &idempotencyKey,
		CreatedAt:        now,
	}

	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	_, err = tx.Exec(
		`INSERT INTO profit_distribution_runs (id, pool_id, tenant_id, period_year, period_month, period_start, period_end, total_net_income, per_utilized, irr_utilized, bank_share, investor_share, distribution_rate, status, run_at, idempotency_key, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
		run.ID, run.PoolID, run.TenantID, run.PeriodYear, run.PeriodMonth, run.PeriodStart, run.PeriodEnd, run.TotalNetIncome, run.PERUtilized, run.IRRUtilized, run.BankShare, run.InvestorShare, run.DistributionRate, run.Status, run.RunAt, run.IdempotencyKey, run.CreatedAt,
	)
	if err != nil {
		return nil, err
	}

	// Generate per-account postings
	for _, account := range accounts {
		weightedBalance := account.Balance * account.WeightageMultiplier
		daysInPool := periodEnd.Day() // simplified
		profitAmount := weightedBalance * distributionRate
		perAlloc := 0.0
		irrAlloc := 0.0
		if totalWeighted > 0 {
			perAlloc = perUtilized * weightedBalance / totalWeighted
			irrAlloc = irrUtilized * weightedBalance / totalWeighted
		}
		netProfit := profitAmount + perAlloc + irrAlloc

		postingID := uuid.New().String()
		postingKey := fmt.Sprintf("%s|%s|%s|%d-%02d", poolID, account.ID, tenantID, year, month)
		keySum := sha256.Sum256([]byte(postingKey))
		idempKey := fmt.Sprintf("%x", keySum[:16])

		_, err = tx.Exec(
			`INSERT INTO profit_distribution_postings (id, distribution_run_id, pool_id, account_id, tenant_id, opening_balance, weighted_balance, days_in_pool, distribution_rate, profit_amount, per_allocation, irr_allocation, net_profit, posting_status, idempotency_key, created_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
			 ON CONFLICT (idempotency_key) DO NOTHING`,
			postingID, run.ID, poolID, account.ID, tenantID, account.Balance, weightedBalance, daysInPool, distributionRate, profitAmount, perAlloc, irrAlloc, netProfit, "posted", idempKey, now,
		)
		if err != nil {
			return nil, err
		}

		// Update account balance
		_, err = tx.Exec(`UPDATE profit_pool_accounts SET balance = balance + $1, updated_at = $2 WHERE id = $3 AND tenant_id = $4`, netProfit, now, account.ID, tenantID)
		if err != nil {
			return nil, err
		}

		// Create profit statement
		_, err = tx.Exec(
			`INSERT INTO profit_statements (account_id, pool_id, tenant_id, statement_period, period_start, period_end, opening_balance, closing_balance, total_profit, per_allocated, irr_allocated, net_profit, bank_share, created_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			 ON CONFLICT DO NOTHING`,
			account.ID, poolID, tenantID, fmt.Sprintf("%d-%02d", year, month), periodStart, periodEnd, account.Balance, account.Balance+netProfit, profitAmount, perAlloc, irrAlloc, netProfit, float64(bankShareKobo)/100.0/float64(len(accounts)), now,
		)
		if err != nil {
			return nil, err
		}
	}

	// Debit reserves if utilized
	if perUtilized > 0 {
		if err := recordReserveTransaction(poolID, tenantID, "PER", "debit", perUtilized, fmt.Sprintf("Distribution %s", run.ID), &run.ID); err != nil {
			return nil, err
		}
	}
	if irrUtilized > 0 {
		if err := recordReserveTransaction(poolID, tenantID, "IRR", "debit", irrUtilized, fmt.Sprintf("Distribution %s", run.ID), &run.ID); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	// Record audit event
	recordAuditEvent(tenantID, "profit_distribution_run", run.ID, "run", nil, map[string]interface{}{
		"pool_id": poolID, "period": fmt.Sprintf("%d-%02d", year, month), "total_net_income": totalNetIncome,
		"per_utilized": perUtilized, "irr_utilized": irrUtilized, "investor_share": run.InvestorShare,
	})

	return run, nil
}

func fetchDistributionRuns(poolID, tenantID string) ([]ProfitDistributionRun, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, pool_id, tenant_id, period_year, period_month, period_start, period_end, total_net_income, per_utilized, irr_utilized, bank_share, investor_share, distribution_rate, status, run_at, posting_ref, idempotency_key, created_at FROM profit_distribution_runs WHERE pool_id = $1 AND tenant_id = $2 ORDER BY period_year DESC, period_month DESC`, poolID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ProfitDistributionRun
	for rows.Next() {
		var r ProfitDistributionRun
		var postingRef, idempKey sql.NullString
		err := rows.Scan(&r.ID, &r.PoolID, &r.TenantID, &r.PeriodYear, &r.PeriodMonth, &r.PeriodStart, &r.PeriodEnd, &r.TotalNetIncome, &r.PERUtilized, &r.IRRUtilized, &r.BankShare, &r.InvestorShare, &r.DistributionRate, &r.Status, &r.RunAt, &postingRef, &idempKey, &r.CreatedAt)
		if err != nil {
			continue
		}
		if postingRef.Valid {
			r.PostingRef = &postingRef.String
		}
		if idempKey.Valid {
			r.IdempotencyKey = &idempKey.String
		}
		items = append(items, r)
	}
	return items, nil
}

func fetchDistributionPostings(runID, tenantID string) ([]ProfitDistributionPosting, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, distribution_run_id, pool_id, account_id, tenant_id, opening_balance, weighted_balance, days_in_pool, distribution_rate, profit_amount, per_allocation, irr_allocation, net_profit, posting_status, posted_at, journal_ref, idempotency_key, created_at FROM profit_distribution_postings WHERE distribution_run_id = $1 AND tenant_id = $2 ORDER BY created_at`, runID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ProfitDistributionPosting
	for rows.Next() {
		var p ProfitDistributionPosting
		var postedAt, journalRef, idempKey sql.NullString
		err := rows.Scan(&p.ID, &p.DistributionRunID, &p.PoolID, &p.AccountID, &p.TenantID, &p.OpeningBalance, &p.WeightedBalance, &p.DaysInPool, &p.DistributionRate, &p.ProfitAmount, &p.PERAllocation, &p.IRRAllocation, &p.NetProfit, &p.PostingStatus, &postedAt, &journalRef, &idempKey, &p.CreatedAt)
		if err != nil {
			continue
		}
		if postedAt.Valid {
			t, _ := time.Parse(time.RFC3339, postedAt.String)
			p.PostedAt = &t
		}
		if journalRef.Valid {
			p.JournalRef = &journalRef.String
		}
		if idempKey.Valid {
			p.IdempotencyKey = &idempKey.String
		}
		items = append(items, p)
	}
	return items, nil
}

func fetchProfitStatements(accountID, tenantID string) ([]ProfitStatement, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	rows, err := db.Query(`SELECT id, account_id, pool_id, tenant_id, statement_period, period_start, period_end, opening_balance, closing_balance, total_profit, per_allocated, irr_allocated, net_profit, bank_share, created_at FROM profit_statements WHERE account_id = $1 AND tenant_id = $2 ORDER BY period_end DESC`, accountID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ProfitStatement
	for rows.Next() {
		var s ProfitStatement
		err := rows.Scan(&s.ID, &s.AccountID, &s.PoolID, &s.TenantID, &s.StatementPeriod, &s.PeriodStart, &s.PeriodEnd, &s.OpeningBalance, &s.ClosingBalance, &s.TotalProfit, &s.PERAllocated, &s.IRRAllocated, &s.NetProfit, &s.BankShare, &s.CreatedAt)
		if err != nil {
			continue
		}
		items = append(items, s)
	}
	return items, nil
}

// --- Audit Events ---

func recordAuditEvent(tenantID, entityType, entityID, action string, userID *string, metadata map[string]interface{}) {
	if db == nil {
		return
	}
	metaJSON, _ := json.Marshal(metadata)
	uid := ""
	if userID != nil {
		uid = *userID
	}
	var amount *float64
	if v, ok := metadata["amount"].(float64); ok {
		amount = &v
	}
	_, err := db.Exec(
		`INSERT INTO islamic_banking_audit_events (tenant_id, entity_type, entity_id, action, user_id, amount, metadata, created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		tenantID, entityType, entityID, action, uid, amount, string(metaJSON), time.Now(),
	)
	if err != nil {
		log.Printf("[audit] failed to record event: %v", err)
	}
}

func fetchAuditEvents(tenantID string, entityType, entityID *string) ([]AuditEvent, error) {
	if db == nil {
		return nil, fmt.Errorf("database not available")
	}
	query := `SELECT id, tenant_id, entity_type, entity_id, action, user_id, amount, metadata, created_at FROM islamic_banking_audit_events WHERE tenant_id = $1`
	args := []interface{}{tenantID}
	if entityType != nil {
		query += ` AND entity_type = $2`
		args = append(args, *entityType)
		if entityID != nil {
			query += ` AND entity_id = $3`
			args = append(args, *entityID)
		}
	}
	query += ` ORDER BY created_at DESC LIMIT 500`
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []AuditEvent
	for rows.Next() {
		var e AuditEvent
		var uid sql.NullString
		var amt sql.NullFloat64
		var meta []byte
		err := rows.Scan(&e.ID, &e.TenantID, &e.EntityType, &e.EntityID, &e.Action, &uid, &amt, &meta, &e.CreatedAt)
		if err != nil {
			continue
		}
		if uid.Valid {
			e.UserID = &uid.String
		}
		if amt.Valid {
			e.Amount = &amt.Float64
		}
		if len(meta) > 0 {
			json.Unmarshal(meta, &e.Metadata)
		}
		items = append(items, e)
	}
	return items, nil
}
