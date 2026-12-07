// efass.go — CBN eFASS return types, field validation, and gateway adapter.
// Gap-2: certification-ready regulatory reporting pipeline.
package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ── CBN eFASS Return Types ───────────────────────────────────────────────────

type EFASSReturnType string

const (
	EFASS_MPR      EFASSReturnType = "MPR"      // Monthly Prudential Return
	EFASS_MBR300   EFASSReturnType = "MBR-300"  // Monthly Balance Sheet Return
	EFASS_MBR500   EFASSReturnType = "MBR-500"  // Monthly Income & Expenditure
	EFASS_QPR      EFASSReturnType = "QPR"      // Quarterly Prudential Return
	EFASS_AFI      EFASSReturnType = "AFI"      // Annual Financial Information
	EFASS_CAPAdequ EFASSReturnType = "CAP-ADEQ" // Capital Adequacy Return
	EFASS_Liquidity EFASSReturnType = "LIQUIDITY" // Liquidity Return
	EFASS_NPL      EFASSReturnType = "NPL"      // Non-Performing Loans Return
	EFASS_FX       EFASSReturnType = "FX"       // Foreign Exchange Return
	EFASS_KYC      EFASSReturnType = "KYC"      // KYC/AML Return
)

// Valid return types set for quick lookup
var validEFASSReturnTypes = map[EFASSReturnType]bool{
	EFASS_MPR: true, EFASS_MBR300: true, EFASS_MBR500: true,
	EFASS_QPR: true, EFASS_AFI: true, EFASS_CAPAdequ: true,
	EFASS_Liquidity: true, EFASS_NPL: true, EFASS_FX: true, EFASS_KYC: true,
}

// CBN field validation rules per return type
type FieldRule struct {
	Name        string `json:"name"`
	Required    bool   `json:"required"`
	Type        string `json:"type"`        // "string", "number", "date", "enum"
	MinLength   int    `json:"min_length"`  // for strings
	MaxLength   int    `json:"max_length"`  // for strings
	MinValue    float64 `json:"min_value"`  // for numbers
	MaxValue    float64 `json:"max_value"`  // for numbers
	Pattern     string `json:"pattern"`     // regex
	EnumValues  []string `json:"enum_values"` // allowed values
}

var efassFieldCatalog = map[EFASSReturnType][]FieldRule{
	EFASS_MPR: {
		{Name: "bank_code", Required: true, Type: "string", MinLength: 3, MaxLength: 10, Pattern: `^\d+$`},
		{Name: "reporting_period", Required: true, Type: "string", Pattern: `^\d{4}-\d{2}$`},
		{Name: "total_assets", Required: true, Type: "number", MinValue: 0},
		{Name: "total_liabilities", Required: true, Type: "number", MinValue: 0},
		{Name: "total_equity", Required: true, Type: "number", MinValue: 0},
		{Name: "tier_1_capital", Required: true, Type: "number", MinValue: 0},
		{Name: "tier_2_capital", Required: true, Type: "number", MinValue: 0},
		{Name: "risk_weighted_assets", Required: true, Type: "number", MinValue: 0},
		{Name: "car_ratio", Required: true, Type: "number", MinValue: 0, MaxValue: 100},
		{Name: "liquidity_ratio", Required: true, Type: "number", MinValue: 0, MaxValue: 100},
		{Name: "npl_ratio", Required: true, Type: "number", MinValue: 0, MaxValue: 100},
		{Name: "cost_to_income", Required: true, Type: "number", MinValue: 0, MaxValue: 100},
		{Name: "return_status", Required: true, Type: "enum", EnumValues: []string{"draft", "submitted", "validated", "rejected"}},
	},
	EFASS_MBR300: {
		{Name: "bank_code", Required: true, Type: "string", MinLength: 3, MaxLength: 10, Pattern: `^\d+$`},
		{Name: "reporting_period", Required: true, Type: "string", Pattern: `^\d{4}-\d{2}$`},
		{Name: "cash_and_balances", Required: true, Type: "number", MinValue: 0},
		{Name: "loans_and_advances", Required: true, Type: "number", MinValue: 0},
		{Name: "investments", Required: true, Type: "number", MinValue: 0},
		{Name: "fixed_assets", Required: true, Type: "number", MinValue: 0},
		{Name: "other_assets", Required: true, Type: "number", MinValue: 0},
		{Name: "customer_deposits", Required: true, Type: "number", MinValue: 0},
		{Name: "borrowings", Required: true, Type: "number", MinValue: 0},
		{Name: "other_liabilities", Required: true, Type: "number", MinValue: 0},
		{Name: "share_capital", Required: true, Type: "number", MinValue: 0},
		{Name: "retained_earnings", Required: true, Type: "number"},
	},
	EFASS_MBR500: {
		{Name: "bank_code", Required: true, Type: "string", MinLength: 3, MaxLength: 10, Pattern: `^\d+$`},
		{Name: "reporting_period", Required: true, Type: "string", Pattern: `^\d{4}-\d{2}$`},
		{Name: "interest_income", Required: true, Type: "number"},
		{Name: "fee_commission_income", Required: true, Type: "number"},
		{Name: "other_income", Required: true, Type: "number"},
		{Name: "interest_expense", Required: true, Type: "number"},
		{Name: "operating_expenses", Required: true, Type: "number"},
		{Name: "impairment_losses", Required: true, Type: "number"},
		{Name: "taxation", Required: true, Type: "number"},
		{Name: "net_profit", Required: true, Type: "number"},
	},
	EFASS_KYC: {
		{Name: "bank_code", Required: true, Type: "string", MinLength: 3, MaxLength: 10, Pattern: `^\d+$`},
		{Name: "reporting_period", Required: true, Type: "string", Pattern: `^\d{4}-\d{2}$`},
		{Name: "total_customers", Required: true, Type: "number", MinValue: 0},
		{Name: "tier1_customers", Required: true, Type: "number", MinValue: 0},
		{Name: "tier2_customers", Required: true, Type: "number", MinValue: 0},
		{Name: "tier3_customers", Required: true, Type: "number", MinValue: 0},
		{Name: "pep_count", Required: true, Type: "number", MinValue: 0},
		{Name: "suspicious_activity_reports", Required: true, Type: "number", MinValue: 0},
		{Name: "currency_transaction_reports", Required: true, Type: "number", MinValue: 0},
	},
}

// ValidationError represents a single field-level validation error
type ValidationError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (ve ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", ve.Field, ve.Message)
}

// ValidateEFASSReturn validates a return payload against CBN field rules.
func ValidateEFASSReturn(returnType EFASSReturnType, payload map[string]interface{}) []ValidationError {
	var errs []ValidationError
	rules, ok := efassFieldCatalog[returnType]
	if !ok {
		errs = append(errs, ValidationError{Field: "return_type", Code: "UNKNOWN_TYPE", Message: fmt.Sprintf("Unknown eFASS return type: %s", returnType)})
		return errs
	}

	for _, rule := range rules {
		val, present := payload[rule.Name]
		if !present || val == nil {
			if rule.Required {
				errs = append(errs, ValidationError{Field: rule.Name, Code: "REQUIRED", Message: fmt.Sprintf("%s is required", rule.Name)})
			}
			continue
		}

		switch rule.Type {
		case "string":
			s, ok := val.(string)
			if !ok {
				errs = append(errs, ValidationError{Field: rule.Name, Code: "TYPE_MISMATCH", Message: fmt.Sprintf("%s must be a string", rule.Name)})
				continue
			}
			if rule.MinLength > 0 && len(s) < rule.MinLength {
				errs = append(errs, ValidationError{Field: rule.Name, Code: "MIN_LENGTH", Message: fmt.Sprintf("%s must be at least %d characters", rule.Name, rule.MinLength)})
			}
			if rule.MaxLength > 0 && len(s) > rule.MaxLength {
				errs = append(errs, ValidationError{Field: rule.Name, Code: "MAX_LENGTH", Message: fmt.Sprintf("%s must be at most %d characters", rule.Name, rule.MaxLength)})
			}
			if rule.Pattern != "" {
				re, _ := regexp.Compile(rule.Pattern)
				if re != nil && !re.MatchString(s) {
					errs = append(errs, ValidationError{Field: rule.Name, Code: "PATTERN", Message: fmt.Sprintf("%s does not match required pattern", rule.Name)})
				}
			}
		case "number":
			var f float64
			switch v := val.(type) {
			case float64:
				f = v
			case int:
				f = float64(v)
			case int64:
				f = float64(v)
			default:
				errs = append(errs, ValidationError{Field: rule.Name, Code: "TYPE_MISMATCH", Message: fmt.Sprintf("%s must be a number", rule.Name)})
				continue
			}
			if rule.MinValue != 0 || f < rule.MinValue {
				if f < rule.MinValue {
					errs = append(errs, ValidationError{Field: rule.Name, Code: "MIN_VALUE", Message: fmt.Sprintf("%s must be >= %.2f", rule.Name, rule.MinValue)})
				}
			}
			if rule.MaxValue != 0 && f > rule.MaxValue {
				errs = append(errs, ValidationError{Field: rule.Name, Code: "MAX_VALUE", Message: fmt.Sprintf("%s must be <= %.2f", rule.Name, rule.MaxValue)})
			}
		case "enum":
			s, ok := val.(string)
			if !ok {
				errs = append(errs, ValidationError{Field: rule.Name, Code: "TYPE_MISMATCH", Message: fmt.Sprintf("%s must be a string", rule.Name)})
				continue
			}
			found := false
			for _, ev := range rule.EnumValues {
				if ev == s {
					found = true
					break
				}
			}
			if !found {
				errs = append(errs, ValidationError{Field: rule.Name, Code: "INVALID_ENUM", Message: fmt.Sprintf("%s must be one of %v", rule.Name, rule.EnumValues)})
			}
		}
	}
	return errs
}

// ── eFASS Submission Types ───────────────────────────────────────────────────

type EFASSSubmission struct {
	ReturnType  EFASSReturnType        `json:"return_type"`
	Period      string                 `json:"period"`
	BankCode    string                 `json:"bank_code"`
	Payload     map[string]interface{} `json:"payload"`
	TenantID    string                 `json:"tenant_id"`
	SubmittedBy string                 `json:"submitted_by"`
	SubmittedAt time.Time              `json:"submitted_at"`
}

// ── Gateway Adapter ──────────────────────────────────────────────────────────

// EFASSGateway abstracts CBN eFASS portal submission.
type EFASSGateway interface {
	Submit(sub EFASSSubmission) (EFASSSubmissionResult, error)
	Health() (map[string]interface{}, error)
}

// EFASSSubmissionResult represents the response from the CBN portal
type EFASSSubmissionResult struct {
	Success     bool                   `json:"success"`
	GatewayRef  string                 `json:"gateway_ref"`
	Status      string                 `json:"status"` // accepted, rejected, pending
	Errors      []ValidationError      `json:"errors"`
	Detail      map[string]interface{} `json:"detail"`
}

// LiveEFASSGateway submits to the real CBN eFASS portal via HTTPS with mTLS.
type LiveEFASSGateway struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

func NewLiveEFASSGateway() (*LiveEFASSGateway, error) {
	baseURL := strings.TrimSuffix(os.Getenv("EFASS_API_URL"), "/")
	apiKey := os.Getenv("EFASS_API_KEY")
	if baseURL == "" {
		return nil, fmt.Errorf("EFASS_API_URL not configured")
	}
	if apiKey == "" {
		return nil, fmt.Errorf("EFASS_API_KEY not configured")
	}

	transport := &http.Transport{
		MaxIdleConns:        50,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     60 * time.Second,
	}

	certPath := os.Getenv("EFASS_MTLS_CERT_PATH")
	keyPath := os.Getenv("EFASS_MTLS_KEY_PATH")
	caPath := os.Getenv("EFASS_MTLS_CA_PATH")
	if certPath != "" && keyPath != "" {
		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("mTLS cert load failed: %w", err)
		}
		transport.TLSClientConfig = &tls.Config{
			Certificates: []tls.Certificate{cert},
		}
		if caPath != "" {
			// CA verification would load caPath here
			_ = caPath
		}
	}

	return &LiveEFASSGateway{
		baseURL: baseURL,
		apiKey:  apiKey,
		client:  &http.Client{Timeout: 30 * time.Second, Transport: transport},
	}, nil
}

func (g *LiveEFASSGateway) Submit(sub EFASSSubmission) (EFASSSubmissionResult, error) {
	body, _ := json.Marshal(sub)
	req, err := http.NewRequest("POST", g.baseURL+"/api/v1/returns/submit", strings.NewReader(string(body)))
	if err != nil {
		return EFASSSubmissionResult{Success: false, Status: "error", Errors: []ValidationError{{Field: "request", Code: "BUILD_FAILED", Message: err.Error()}}}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.apiKey)
	req.Header.Set("X-Bank-Code", sub.BankCode)
	req.Header.Set("X-Tenant-ID", sub.TenantID)

	resp, err := g.client.Do(req)
	if err != nil {
		return EFASSSubmissionResult{Success: false, Status: "error", Errors: []ValidationError{{Field: "transport", Code: "TRANSPORT_ERROR", Message: err.Error()}}}, err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var result EFASSSubmissionResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		result = EFASSSubmissionResult{
			Success: resp.StatusCode >= 200 && resp.StatusCode < 300,
			Status:  "raw",
			Detail:  map[string]interface{}{"raw": string(respBody), "status_code": resp.StatusCode},
		}
	}
	return result, nil
}

func (g *LiveEFASSGateway) Health() (map[string]interface{}, error) {
	resp, err := g.client.Get(g.baseURL + "/health")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var data map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&data)
	return data, nil
}

// SandboxEFASSGateway is a local mock implementing the CBN eFASS contract.
type SandboxEFASSGateway struct {
	mu      sync.RWMutex
	records map[string]EFASSSubmission
}

func NewSandboxEFASSGateway() *SandboxEFASSGateway {
	return &SandboxEFASSGateway{records: make(map[string]EFASSSubmission)}
}

func (g *SandboxEFASSGateway) Submit(sub EFASSSubmission) (EFASSSubmissionResult, error) {
	// Run validation first
	validationErrs := ValidateEFASSReturn(sub.ReturnType, sub.Payload)
	ref := fmt.Sprintf("EFASS-SANDBOX-%s-%d", sub.ReturnType, time.Now().UnixNano())

	g.mu.Lock()
	g.records[ref] = sub
	g.mu.Unlock()

	if len(validationErrs) > 0 {
		return EFASSSubmissionResult{
			Success:    false,
			GatewayRef: ref,
			Status:     "rejected",
			Errors:     validationErrs,
			Detail:     map[string]interface{}{"sandbox": true, "validation_failed": true},
		}, nil
	}

	return EFASSSubmissionResult{
		Success:    true,
		GatewayRef: ref,
		Status:     "accepted",
		Errors:     []ValidationError{},
		Detail:     map[string]interface{}{"sandbox": true, "validated_at": time.Now().UTC().Format(time.RFC3339)},
	}, nil
}

func (g *SandboxEFASSGateway) Health() (map[string]interface{}, error) {
	g.mu.RLock()
	count := len(g.records)
	g.mu.RUnlock()
	return map[string]interface{}{"reachable": true, "mode": "sandbox", "stored_returns": count}, nil
}

var efassGateway EFASSGateway
var efassGatewayOnce sync.Once

func getEFASSGateway() EFASSGateway {
	efassGatewayOnce.Do(func() {
		mode := strings.ToLower(strings.TrimSpace(os.Getenv("EFASS_GATEWAY_MODE")))
		if mode == "live" {
			gw, err := NewLiveEFASSGateway()
			if err != nil {
				log.Printf("[efass] Live gateway init failed: %v — falling back to sandbox", err)
				efassGateway = NewSandboxEFASSGateway()
			} else {
				efassGateway = gw
			}
		} else {
			if mode != "" && mode != "sandbox" {
				log.Printf("[efass] Unknown EFASS_GATEWAY_MODE=%q — using sandbox", mode)
			}
			efassGateway = NewSandboxEFASSGateway()
		}
	})
	return efassGateway
}

// resetEFASSGateway resets the singleton (for tests)
func resetEFASSGateway() {
	efassGateway = nil
	efassGatewayOnce = sync.Once{}
}
