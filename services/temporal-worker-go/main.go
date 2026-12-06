package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

var serviceName = "temporal-worker-go"

var (
	db             *sql.DB
	temporalClient client.Client
	temporalWorker worker.Worker
	workerMu       sync.RWMutex
)

// ─── Workflow & Activity Types ───────────────────────────────────────────────

const (
	AccountOpeningWorkflowName   = "AccountOpeningWorkflow"
	PaymentTransferWorkflowName  = "PaymentTransferWorkflow"
	LoanDisbursementWorkflowName = "LoanDisbursementWorkflow"
)

const (
	ValidateCustomerActivity     = "ValidateCustomerActivity"
	KYCheckActivity              = "KYCheckActivity"
	RiskAssessmentActivity       = "RiskAssessmentActivity"
	CreateAccountLedgerActivity  = "CreateAccountLedgerActivity"
	NotifyCustomerActivity       = "NotifyCustomerActivity"
	ValidateAccountsActivity     = "ValidateAccountsActivity"
	FraudScreeningActivity       = "FraudScreeningActivity"
	DebitSourceActivity          = "DebitSourceActivity"
	CreditDestinationActivity    = "CreditDestinationActivity"
	NotifyPartiesActivity        = "NotifyPartiesActivity"
	ReconcileActivity            = "ReconcileActivity"
	ValidateLoanAgreementActivity = "ValidateLoanAgreementActivity"
	CollateralCheckActivity      = "CollateralCheckActivity"
	ApproveDisbursementActivity  = "ApproveDisbursementActivity"
	PostLedgerEntryActivity      = "PostLedgerEntryActivity"
	TransferFundsActivity        = "TransferFundsActivity"
	NotifyBorrowerActivity       = "NotifyBorrowerActivity"
	UpdateCreditBureauActivity   = "UpdateCreditBureauActivity"
)

// ─── Workflow Inputs / Results ───────────────────────────────────────────────

type AccountOpeningInput struct {
	CustomerID string `json:"customer_id"`
	TenantID   string `json:"tenant_id"`
	Product    string `json:"product"`
	Currency   string `json:"currency"`
}

type AccountOpeningResult struct {
	AccountID string `json:"account_id"`
	Status    string `json:"status"`
}

type PaymentTransferInput struct {
	SourceAccount      string  `json:"source_account"`
	DestinationAccount string  `json:"destination_account"`
	AmountKobo         int64   `json:"amount_kobo"`
	Currency           string  `json:"currency"`
	Reference          string  `json:"reference"`
	TenantID           string  `json:"tenant_id"`
}

type PaymentTransferResult struct {
	TransactionID string `json:"transaction_id"`
	Status        string `json:"status"`
}

type LoanDisbursementInput struct {
	LoanID         string `json:"loan_id"`
	BorrowerID     string `json:"borrower_id"`
	AmountKobo     int64  `json:"amount_kobo"`
	Currency       string `json:"currency"`
	CollateralID   string `json:"collateral_id"`
	TenantID       string `json:"tenant_id"`
}

type LoanDisbursementResult struct {
	DisbursementID string `json:"disbursement_id"`
	Status         string `json:"status"`
}

// ─── Activity Results ────────────────────────────────────────────────────────

type ActivityResult struct {
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
	Data    map[string]interface{} `json:"data,omitempty"`
}

// ─── Workflows ───────────────────────────────────────────────────────────────

func AccountOpeningWorkflow(ctx workflow.Context, input AccountOpeningInput) (*AccountOpeningResult, error) {
	logger := workflow.GetLogger(ctx)
	logger.Info("Starting account-opening workflow", "customer_id", input.CustomerID)

	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)

	result := &AccountOpeningResult{Status: "processing"}

	var validateRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, ValidateCustomerActivity, input).Get(ctx, &validateRes); err != nil {
		logger.Error("validate-customer failed", "error", err)
		return nil, err
	}
	if !validateRes.Success {
		result.Status = "validation_failed"
		return result, nil
	}

	var kycRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, KYCheckActivity, input).Get(ctx, &kycRes); err != nil {
		logger.Error("kyc-check failed", "error", err)
		return nil, err
	}
	if !kycRes.Success {
		result.Status = "kyc_failed"
		return result, nil
	}

	var riskRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, RiskAssessmentActivity, input).Get(ctx, &riskRes); err != nil {
		logger.Error("risk-assessment failed", "error", err)
		return nil, err
	}
	if !riskRes.Success {
		result.Status = "risk_rejected"
		return result, nil
	}

	var ledgerRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, CreateAccountLedgerActivity, input).Get(ctx, &ledgerRes); err != nil {
		logger.Error("create-account-ledger failed", "error", err)
		return nil, err
	}
	accountID, _ := ledgerRes.Data["account_id"].(string)
	result.AccountID = accountID

	var notifyRes ActivityResult
	_ = workflow.ExecuteActivity(ctx, NotifyCustomerActivity, map[string]interface{}{
		"customer_id": input.CustomerID,
		"account_id":  accountID,
		"tenant_id":   input.TenantID,
	}).Get(ctx, &notifyRes)

	result.Status = "completed"
	logger.Info("account-opening workflow completed", "account_id", accountID)
	return result, nil
}

func PaymentTransferWorkflow(ctx workflow.Context, input PaymentTransferInput) (*PaymentTransferResult, error) {
	logger := workflow.GetLogger(ctx)
	logger.Info("Starting payment-transfer workflow", "reference", input.Reference)

	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)

	result := &PaymentTransferResult{Status: "processing"}

	var validateRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, ValidateAccountsActivity, input).Get(ctx, &validateRes); err != nil {
		logger.Error("validate-accounts failed", "error", err)
		return nil, err
	}
	if !validateRes.Success {
		result.Status = "validation_failed"
		return result, nil
	}

	var fraudRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, FraudScreeningActivity, input).Get(ctx, &fraudRes); err != nil {
		logger.Error("fraud-screening failed", "error", err)
		return nil, err
	}
	if !fraudRes.Success {
		result.Status = "blocked_fraud"
		return result, nil
	}

	var debitRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, DebitSourceActivity, input).Get(ctx, &debitRes); err != nil {
		logger.Error("debit-source failed", "error", err)
		return nil, err
	}

	var creditRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, CreditDestinationActivity, input).Get(ctx, &creditRes); err != nil {
		logger.Error("credit-destination failed", "error", err)
		// Compensate: credit source back
		_ = workflow.ExecuteActivity(ctx, DebitSourceActivity, map[string]interface{}{
			"compensate": true,
			"reference":  input.Reference,
			"tenant_id":  input.TenantID,
		}).Get(ctx, nil)
		return nil, err
	}

	var reconcileRes ActivityResult
	_ = workflow.ExecuteActivity(ctx, ReconcileActivity, input).Get(ctx, &reconcileRes)

	var notifyRes ActivityResult
	_ = workflow.ExecuteActivity(ctx, NotifyPartiesActivity, input).Get(ctx, &notifyRes)

	txID, _ := debitRes.Data["transaction_id"].(string)
	result.TransactionID = txID
	result.Status = "completed"
	logger.Info("payment-transfer workflow completed", "transaction_id", txID)
	return result, nil
}

func LoanDisbursementWorkflow(ctx workflow.Context, input LoanDisbursementInput) (*LoanDisbursementResult, error) {
	logger := workflow.GetLogger(ctx)
	logger.Info("Starting loan-disbursement workflow", "loan_id", input.LoanID)

	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 3 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)

	result := &LoanDisbursementResult{Status: "processing"}

	var validateRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, ValidateLoanAgreementActivity, input).Get(ctx, &validateRes); err != nil {
		logger.Error("validate-loan-agreement failed", "error", err)
		return nil, err
	}
	if !validateRes.Success {
		result.Status = "validation_failed"
		return result, nil
	}

	var collateralRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, CollateralCheckActivity, input).Get(ctx, &collateralRes); err != nil {
		logger.Error("collateral-check failed", "error", err)
		return nil, err
	}
	if !collateralRes.Success {
		result.Status = "collateral_failed"
		return result, nil
	}

	var approveRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, ApproveDisbursementActivity, input).Get(ctx, &approveRes); err != nil {
		logger.Error("approve-disbursement failed", "error", err)
		return nil, err
	}
	if !approveRes.Success {
		result.Status = "approval_denied"
		return result, nil
	}

	var ledgerRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, PostLedgerEntryActivity, input).Get(ctx, &ledgerRes); err != nil {
		logger.Error("post-ledger-entry failed", "error", err)
		return nil, err
	}

	var transferRes ActivityResult
	if err := workflow.ExecuteActivity(ctx, TransferFundsActivity, input).Get(ctx, &transferRes); err != nil {
		logger.Error("transfer-funds failed", "error", err)
		// Compensate ledger
		_ = workflow.ExecuteActivity(ctx, PostLedgerEntryActivity, map[string]interface{}{
			"compensate": true,
			"loan_id":    input.LoanID,
			"tenant_id":  input.TenantID,
		}).Get(ctx, nil)
		return nil, err
	}

	var notifyRes ActivityResult
	_ = workflow.ExecuteActivity(ctx, NotifyBorrowerActivity, input).Get(ctx, &notifyRes)

	var bureauRes ActivityResult
	_ = workflow.ExecuteActivity(ctx, UpdateCreditBureauActivity, input).Get(ctx, &bureauRes)

	disbID, _ := transferRes.Data["disbursement_id"].(string)
	result.DisbursementID = disbID
	result.Status = "completed"
	logger.Info("loan-disbursement workflow completed", "disbursement_id", disbID)
	return result, nil
}

// ─── Activities ──────────────────────────────────────────────────────────────

type Activities struct{}

func (a *Activities) ValidateCustomerActivity(ctx context.Context, input AccountOpeningInput) (*ActivityResult, error) {
	log.Printf("[%s] ValidateCustomerActivity customer_id=%s", serviceName, input.CustomerID)
	persistActivity(ctx, "validate-customer", input.TenantID, map[string]interface{}{"customer_id": input.CustomerID}, nil)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"customer_id": input.CustomerID}}, nil
}

func (a *Activities) KYCheckActivity(ctx context.Context, input AccountOpeningInput) (*ActivityResult, error) {
	log.Printf("[%s] KYCheckActivity customer_id=%s", serviceName, input.CustomerID)
	persistActivity(ctx, "kyc-check", input.TenantID, map[string]interface{}{"customer_id": input.CustomerID}, nil)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"kyc_passed": true}}, nil
}

func (a *Activities) RiskAssessmentActivity(ctx context.Context, input AccountOpeningInput) (*ActivityResult, error) {
	log.Printf("[%s] RiskAssessmentActivity customer_id=%s", serviceName, input.CustomerID)
	persistActivity(ctx, "risk-assessment", input.TenantID, map[string]interface{}{"customer_id": input.CustomerID}, nil)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"risk_score": 42}}, nil
}

func (a *Activities) CreateAccountLedgerActivity(ctx context.Context, input AccountOpeningInput) (*ActivityResult, error) {
	accountID := fmt.Sprintf("ACC-%d-%s", time.Now().UnixNano(), input.CustomerID[:min(8, len(input.CustomerID))])
	log.Printf("[%s] CreateAccountLedgerActivity account_id=%s", serviceName, accountID)
	persistActivity(ctx, "create-account-ledger", input.TenantID, map[string]interface{}{"customer_id": input.CustomerID}, map[string]interface{}{"account_id": accountID})
	return &ActivityResult{Success: true, Data: map[string]interface{}{"account_id": accountID}}, nil
}

func (a *Activities) NotifyCustomerActivity(ctx context.Context, payload map[string]interface{}) (*ActivityResult, error) {
	log.Printf("[%s] NotifyCustomerActivity payload=%v", serviceName, payload)
	return &ActivityResult{Success: true}, nil
}

func (a *Activities) ValidateAccountsActivity(ctx context.Context, input PaymentTransferInput) (*ActivityResult, error) {
	log.Printf("[%s] ValidateAccountsActivity ref=%s", serviceName, input.Reference)
	persistActivity(ctx, "validate-accounts", input.TenantID, map[string]interface{}{"reference": input.Reference}, nil)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"source_valid": true, "dest_valid": true}}, nil
}

func (a *Activities) FraudScreeningActivity(ctx context.Context, input PaymentTransferInput) (*ActivityResult, error) {
	log.Printf("[%s] FraudScreeningActivity ref=%s amount=%d", serviceName, input.Reference, input.AmountKobo)
	persistActivity(ctx, "fraud-screening", input.TenantID, map[string]interface{}{"reference": input.Reference, "amount_kobo": input.AmountKobo}, nil)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"block": false, "score": 12}}, nil
}

func (a *Activities) DebitSourceActivity(ctx context.Context, input interface{}) (*ActivityResult, error) {
	txID := fmt.Sprintf("TX-%d", time.Now().UnixNano())
	log.Printf("[%s] DebitSourceActivity tx_id=%s", serviceName, txID)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"transaction_id": txID}}, nil
}

func (a *Activities) CreditDestinationActivity(ctx context.Context, input PaymentTransferInput) (*ActivityResult, error) {
	txID := fmt.Sprintf("TX-%d", time.Now().UnixNano())
	log.Printf("[%s] CreditDestinationActivity tx_id=%s", serviceName, txID)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"transaction_id": txID}}, nil
}

func (a *Activities) NotifyPartiesActivity(ctx context.Context, input PaymentTransferInput) (*ActivityResult, error) {
	log.Printf("[%s] NotifyPartiesActivity ref=%s", serviceName, input.Reference)
	return &ActivityResult{Success: true}, nil
}

func (a *Activities) ReconcileActivity(ctx context.Context, input PaymentTransferInput) (*ActivityResult, error) {
	log.Printf("[%s] ReconcileActivity ref=%s", serviceName, input.Reference)
	return &ActivityResult{Success: true}, nil
}

func (a *Activities) ValidateLoanAgreementActivity(ctx context.Context, input LoanDisbursementInput) (*ActivityResult, error) {
	log.Printf("[%s] ValidateLoanAgreementActivity loan_id=%s", serviceName, input.LoanID)
	persistActivity(ctx, "validate-loan-agreement", input.TenantID, map[string]interface{}{"loan_id": input.LoanID}, nil)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"agreement_valid": true}}, nil
}

func (a *Activities) CollateralCheckActivity(ctx context.Context, input LoanDisbursementInput) (*ActivityResult, error) {
	log.Printf("[%s] CollateralCheckActivity collateral_id=%s", serviceName, input.CollateralID)
	persistActivity(ctx, "collateral-check", input.TenantID, map[string]interface{}{"collateral_id": input.CollateralID}, nil)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"collateral_sufficient": true}}, nil
}

func (a *Activities) ApproveDisbursementActivity(ctx context.Context, input LoanDisbursementInput) (*ActivityResult, error) {
	log.Printf("[%s] ApproveDisbursementActivity loan_id=%s", serviceName, input.LoanID)
	persistActivity(ctx, "approve-disbursement", input.TenantID, map[string]interface{}{"loan_id": input.LoanID}, nil)
	return &ActivityResult{Success: true, Data: map[string]interface{}{"approved_by": "system"}}, nil
}

func (a *Activities) PostLedgerEntryActivity(ctx context.Context, input interface{}) (*ActivityResult, error) {
	log.Printf("[%s] PostLedgerEntryActivity", serviceName)
	return &ActivityResult{Success: true}, nil
}

func (a *Activities) TransferFundsActivity(ctx context.Context, input LoanDisbursementInput) (*ActivityResult, error) {
	disbID := fmt.Sprintf("DISB-%d", time.Now().UnixNano())
	log.Printf("[%s] TransferFundsActivity disbursement_id=%s", serviceName, disbID)
	persistActivity(ctx, "transfer-funds", input.TenantID, map[string]interface{}{"loan_id": input.LoanID}, map[string]interface{}{"disbursement_id": disbID})
	return &ActivityResult{Success: true, Data: map[string]interface{}{"disbursement_id": disbID}}, nil
}

func (a *Activities) NotifyBorrowerActivity(ctx context.Context, input LoanDisbursementInput) (*ActivityResult, error) {
	log.Printf("[%s] NotifyBorrowerActivity loan_id=%s", serviceName, input.LoanID)
	return &ActivityResult{Success: true}, nil
}

func (a *Activities) UpdateCreditBureauActivity(ctx context.Context, input LoanDisbursementInput) (*ActivityResult, error) {
	log.Printf("[%s] UpdateCreditBureauActivity loan_id=%s", serviceName, input.LoanID)
	return &ActivityResult{Success: true}, nil
}

func persistActivity(ctx context.Context, activityName, tenantID string, input, output map[string]interface{}) {
	if db == nil {
		return
	}
	inBytes, _ := json.Marshal(input)
	outBytes, _ := json.Marshal(output)
	_, err := db.ExecContext(ctx,
		`INSERT INTO activity_executions (activity_name, tenant_id, input_payload, output_payload, executed_at)
		 VALUES ($1, $2, $3, $4, NOW())`,
		activityName, tenantID, inBytes, outBytes,
	)
	if err != nil {
		log.Printf("[%s] persistActivity failed: %v", serviceName, err)
	}
}

// ─── Database ────────────────────────────────────────────────────────────────

func initSchema() {
	if db == nil {
		return
	}
	schema := `
CREATE TABLE IF NOT EXISTS activity_executions (
    id BIGSERIAL PRIMARY KEY,
    activity_name TEXT NOT NULL,
    tenant_id TEXT NOT NULL DEFAULT 'default',
    input_payload JSONB DEFAULT NULL,
    output_payload JSONB DEFAULT NULL,
    executed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_activity_executions_name ON activity_executions(activity_name);
CREATE INDEX IF NOT EXISTS idx_activity_executions_tenant ON activity_executions(tenant_id);
CREATE INDEX IF NOT EXISTS idx_activity_executions_at ON activity_executions(executed_at DESC);
`
	if _, err := db.Exec(schema); err != nil {
		log.Printf("[%s] schema init failed: %v", serviceName, err)
	} else {
		log.Printf("[%s] schema initialized", serviceName)
	}
}

func initDB() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@localhost:5432/temporal_worker_go?sslmode=disable"
	}
	var err error
	db, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("[%s] DB open failed: %v", serviceName, err)
		return
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		log.Printf("[%s] DB ping failed: %v", serviceName, err)
		db.Close()
		db = nil
		return
	}
	log.Printf("[%s] PostgreSQL connected", serviceName)
	initSchema()
}

// ─── HTTP Handlers ───────────────────────────────────────────────────────────

func respondJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "healthy",
		"service": serviceName,
		"version": "1.0.0",
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "reason": "database not connected"})
		return
	}
	if err := db.PingContext(r.Context()); err != nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "reason": err.Error()})
		return
	}
	workerMu.RLock()
	wkr := temporalWorker
	workerMu.RUnlock()
	if wkr == nil {
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready", "reason": "temporal worker not started"})
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]string{"status": "alive"})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	if db != nil {
		var total int
		db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM activity_executions`).Scan(&total)
		fmt.Fprintf(w, "# TYPE activity_executions_total gauge\nactivity_executions_total{service=%q} %d\n", serviceName, total)
	}
	workerMu.RLock()
	wkr := temporalWorker
	workerMu.RUnlock()
	if wkr != nil {
		fmt.Fprintf(w, "# TYPE temporal_worker_up gauge\ntemporal_worker_up{service=%q} 1\n", serviceName)
	} else {
		fmt.Fprintf(w, "# TYPE temporal_worker_up gauge\ntemporal_worker_up{service=%q} 0\n", serviceName)
	}
}

func listActivitiesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"workflows": []string{
			AccountOpeningWorkflowName,
			PaymentTransferWorkflowName,
			LoanDisbursementWorkflowName,
		},
		"activities": []string{
			ValidateCustomerActivity, KYCheckActivity, RiskAssessmentActivity,
			CreateAccountLedgerActivity, NotifyCustomerActivity,
			ValidateAccountsActivity, FraudScreeningActivity,
			DebitSourceActivity, CreditDestinationActivity,
			NotifyPartiesActivity, ReconcileActivity,
			ValidateLoanAgreementActivity, CollateralCheckActivity,
			ApproveDisbursementActivity, PostLedgerEntryActivity,
			TransferFundsActivity, NotifyBorrowerActivity,
			UpdateCreditBureauActivity,
		},
	})
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/healthz") && !strings.HasPrefix(r.URL.Path, "/livez") && !strings.HasPrefix(r.URL.Path, "/readyz") {
			log.Printf("[%s] %s %s %v", serviceName, r.Method, r.URL.Path, time.Since(start))
		}
	})
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ─── Main ────────────────────────────────────────────────────────────────────

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	initDB()

	// Initialize Temporal client
	temporalAddr := getEnv("TEMPORAL_ADDRESS", getEnv("TEMPORAL_HOST_PORT", "localhost:7233"))
	temporalNamespace := getEnv("TEMPORAL_NAMESPACE", "default")
	temporalTaskQueue := getEnv("TEMPORAL_TASK_QUEUE", "corebanking-tasks")

	var tc client.Client
	var err error
	if temporalAddr != "" {
		tc, err = client.Dial(client.Options{
			HostPort:  temporalAddr,
			Namespace: temporalNamespace,
		})
		if err != nil {
			log.Printf("[%s] Temporal client dial failed: %v — continuing without Temporal", serviceName, err)
		} else {
			log.Printf("[%s] Temporal client connected to %s namespace=%s", serviceName, temporalAddr, temporalNamespace)
		}
	}

	if tc != nil {
		w := worker.New(tc, temporalTaskQueue, worker.Options{})
		acts := &Activities{}

		// Register workflows
		w.RegisterWorkflow(AccountOpeningWorkflow)
		w.RegisterWorkflow(PaymentTransferWorkflow)
		w.RegisterWorkflow(LoanDisbursementWorkflow)

		// Register activities
		w.RegisterActivity(acts.ValidateCustomerActivity)
		w.RegisterActivity(acts.KYCheckActivity)
		w.RegisterActivity(acts.RiskAssessmentActivity)
		w.RegisterActivity(acts.CreateAccountLedgerActivity)
		w.RegisterActivity(acts.NotifyCustomerActivity)
		w.RegisterActivity(acts.ValidateAccountsActivity)
		w.RegisterActivity(acts.FraudScreeningActivity)
		w.RegisterActivity(acts.DebitSourceActivity)
		w.RegisterActivity(acts.CreditDestinationActivity)
		w.RegisterActivity(acts.NotifyPartiesActivity)
		w.RegisterActivity(acts.ReconcileActivity)
		w.RegisterActivity(acts.ValidateLoanAgreementActivity)
		w.RegisterActivity(acts.CollateralCheckActivity)
		w.RegisterActivity(acts.ApproveDisbursementActivity)
		w.RegisterActivity(acts.PostLedgerEntryActivity)
		w.RegisterActivity(acts.TransferFundsActivity)
		w.RegisterActivity(acts.NotifyBorrowerActivity)
		w.RegisterActivity(acts.UpdateCreditBureauActivity)

		workerMu.Lock()
		temporalClient = tc
		temporalWorker = w
		workerMu.Unlock()

		go func() {
			log.Printf("[%s] Temporal worker starting on task queue=%s", serviceName, temporalTaskQueue)
			if err := w.Run(worker.InterruptCh()); err != nil {
				log.Printf("[%s] Temporal worker error: %v", serviceName, err)
			}
		}()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", livezHandler)
	mux.HandleFunc("/metrics", metricsHandler)
	mux.HandleFunc("/workflows", listActivitiesHandler)

	port := getEnv("PORT", "9445")
	server := &http.Server{
		Addr:         ":" + port,
		Handler:      loggingMiddleware(mux),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Printf("[%s] HTTP server starting on :%s", serviceName, port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[%s] server error: %v", serviceName, err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Printf("[%s] shutting down...", serviceName)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("[%s] HTTP shutdown error: %v", serviceName, err)
	}

	workerMu.RLock()
	wkr := temporalWorker
	cl := temporalClient
	workerMu.RUnlock()

	if wkr != nil {
		wkr.Stop()
		log.Printf("[%s] Temporal worker stopped", serviceName)
	}
	if cl != nil {
		cl.Close()
		log.Printf("[%s] Temporal client closed", serviceName)
	}
	if db != nil {
		db.Close()
	}
	log.Printf("[%s] stopped", serviceName)
}
