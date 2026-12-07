package main

// Wave 35i: project-finance origination + route aliases for frontend callers
// (GET /api/v1/loans/application/:id, GET /api/v1/loans/loans/:id/schedule,
// POST /api/v1/project-finance).

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// ensureW35iProjectFinanceSchema adds idempotency support to loan_applications.
func ensureW35iProjectFinanceSchema() {
	if db == nil {
		return
	}
	_, _ = db.Exec(`ALTER TABLE loan_applications ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(128)`)
	_, _ = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS ux_loan_applications_idem
		ON loan_applications (tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL`)
	_, _ = db.Exec(`ALTER TABLE loan_applications ADD COLUMN IF NOT EXISTS project_name VARCHAR(255)`)
	_, _ = db.Exec(`ALTER TABLE loan_applications ADD COLUMN IF NOT EXISTS project_duration_months INT`)
}

type projectFinanceRequest struct {
	ProjectName           string   `json:"project_name"`
	LoanAmount            float64  `json:"loan_amount"`
	LoanPurpose           string   `json:"loan_purpose"`
	RequestedTerm         int      `json:"requested_term"`
	ProjectDurationMonths int      `json:"project_duration_months"`
	CollateralValue       *float64 `json:"collateral_value"`
	SponsorID             string   `json:"sponsor_id"`
}

// createProjectFinanceApplication originates a project-finance facility.
// Money path: idempotent via Idempotency-Key, fail-closed on DB errors.
func createProjectFinanceApplication(c *gin.Context) {
	tenantID := c.GetHeader("X-Tenant-ID")
	if tenantID == "" {
		SendErrorGin(c, "tenant_required", "X-Tenant-ID header is required", 400)
		return
	}
	var req projectFinanceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		SendErrorGin(c, "validation_failed", err.Error(), 400)
		return
	}
	if req.LoanAmount <= 0 {
		SendErrorGin(c, "validation_failed", "loan_amount must be positive", 422)
		return
	}
	if req.RequestedTerm <= 0 {
		SendErrorGin(c, "validation_failed", "requested_term must be positive", 422)
		return
	}
	if req.LoanPurpose == "" {
		req.LoanPurpose = "project finance"
	}

	applicantID := c.GetHeader("X-Keycloak-ID")
	if applicantID == "" {
		applicantID = req.SponsorID
	}
	if applicantID == "" {
		SendErrorGin(c, "validation_failed", "sponsor identity is required", 422)
		return
	}

	idemKey := c.GetHeader("Idempotency-Key")
	if idemKey != "" {
		var existingID, existingStatus string
		var existingAmount float64
		var existingCreated time.Time
		err := db.QueryRowContext(c.Request.Context(), `
			SELECT loan_application_id, status, loan_amount, created_at
			FROM loan_applications
			WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, idemKey).
			Scan(&existingID, &existingStatus, &existingAmount, &existingCreated)
		if err == nil {
			c.JSON(http.StatusOK, gin.H{
				"loan_application_id": existingID,
				"status":              existingStatus,
				"loan_amount":         existingAmount,
				"loan_type":           "project_finance",
				"created_at":          existingCreated,
				"idempotent_replay":   true,
			})
			return
		}
		if err != sql.ErrNoRows {
			SendErrorGin(c, "service_unavailable", "store unavailable", 503)
			return
		}
	}

	loanAppID := generateID("PF")
	rate := CalculateInterestRate(req.LoanAmount)
	var collateral interface{}
	if req.CollateralValue != nil {
		collateral = *req.CollateralValue
	}
	_, err := db.ExecContext(c.Request.Context(), `
		INSERT INTO loan_applications (
			loan_application_id, tenant_id, applicant_id, loan_amount, loan_purpose,
			loan_type, requested_term, monthly_income, collateral_value,
			interest_rate_percent, status, idempotency_key, project_name,
			project_duration_months, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,'project_finance',$6,0,$7,$8,'pending',$9,$10,$11,$12,$12)`,
		loanAppID, tenantID, applicantID, req.LoanAmount, req.LoanPurpose,
		req.RequestedTerm, collateral, rate, nullableString(idemKey),
		nullableString(req.ProjectName), nullableInt(req.ProjectDurationMonths), time.Now())
	if err != nil {
		SendErrorGin(c, "service_unavailable", "store unavailable: failed to persist application", 503)
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"loan_application_id":  loanAppID,
		"status":               "pending",
		"loan_type":            "project_finance",
		"loan_amount":          req.LoanAmount,
		"interest_rate_percent": rate,
		"requested_term":       req.RequestedTerm,
	})
}

func nullableString(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func nullableInt(i int) interface{} {
	if i == 0 {
		return nil
	}
	return i
}

// W35i aliases: keep frontend contract paths working without gateway rewrites.
func registerW35iLoanAliases(api *gin.RouterGroup, router *gin.Engine) {
	api.GET("/application/:id", getLoanApplication)
	api.GET("/loans/:id/schedule", getRepaymentSchedule)
	router.POST("/api/v1/project-finance", createProjectFinanceApplication)
}

var _ = json.Marshal
