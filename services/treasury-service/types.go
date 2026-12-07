package main

import "time"

// LiquidityPosition represents the bank's liquidity position
type LiquidityPosition struct {
	PositionID       string                 `json:"positionID"`
	TenantID         string                 `json:"tenantID"`
	Date             time.Time              `json:"date"`
	Currency         string                 `json:"currency"`
	TotalAssets      int64                  `json:"totalAssets"`
	TotalLiabilities int64                  `json:"totalLiabilities"`
	NetPosition      int64                  `json:"netPosition"`
	CashReserves     int64                  `json:"cashReserves"`
	CBNBalance       int64                  `json:"cbnBalance"`
	NostroBalances   map[string]int64       `json:"nostroBalances"`
	VostroBalances   map[string]int64       `json:"vostroBalances"`
	LCR              float64                `json:"lcr"`    // Liquidity Coverage Ratio
	NSFR             float64                `json:"nsfr"`   // Net Stable Funding Ratio
	CRR              float64                `json:"crr"`    // Cash Reserve Ratio
	Status           string                 `json:"status"` // normal, warning, critical
	Metadata         map[string]interface{} `json:"metadata"`
	CreatedAt        time.Time              `json:"createdAt"`
	UpdatedAt        time.Time              `json:"updatedAt"`
}

// CashFlow represents a cash flow entry
type CashFlow struct {
	FlowID       string    `json:"flowID"`
	TenantID     string    `json:"tenantID"`
	Date         time.Time `json:"date"`
	FlowType     string    `json:"flowType"` // inflow, outflow
	Category     string    `json:"category"` // deposits, withdrawals, loans, investments, interbank
	Amount       int64     `json:"amount"`
	Currency     string    `json:"currency"`
	Description  string    `json:"description"`
	CounterParty string    `json:"counterParty"`
	Status       string    `json:"status"` // projected, confirmed, settled
	CreatedAt    time.Time `json:"createdAt"`
}

// FXPosition represents a foreign exchange position
type FXPosition struct {
	PositionID    string    `json:"positionID"`
	TenantID      string    `json:"tenantID"`
	Currency      string    `json:"currency"`
	LongPosition  int64     `json:"longPosition"`
	ShortPosition int64     `json:"shortPosition"`
	NetPosition   int64     `json:"netPosition"`
	AvgRate       float64   `json:"avgRate"`
	CurrentRate   float64   `json:"currentRate"`
	UnrealizedPnL int64     `json:"unrealizedPnL"`
	Limit         int64     `json:"limit"`
	Utilization   float64   `json:"utilization"`
	Status        string    `json:"status"` // within_limit, near_limit, breached
	UpdatedAt     time.Time `json:"updatedAt"`
}

// FXDeal represents a foreign exchange deal
type FXDeal struct {
	DealID         string                 `json:"dealID"`
	TenantID       string                 `json:"tenantID"`
	DealNumber     string                 `json:"dealNumber"`
	DealType       string                 `json:"dealType"` // spot, forward, swap
	BuyCurrency    string                 `json:"buyCurrency"`
	SellCurrency   string                 `json:"sellCurrency"`
	BuyAmount      int64                  `json:"buyAmount"`
	SellAmount     int64                  `json:"sellAmount"`
	Rate           float64                `json:"rate"`
	ValueDate      time.Time              `json:"valueDate"`
	MaturityDate   *time.Time             `json:"maturityDate"`
	CounterParty   string                 `json:"counterParty"`
	CounterPartyID string                 `json:"counterPartyID"`
	Purpose        string                 `json:"purpose"`
	Status         string                 `json:"status"` // pending, approved, executed, settled, cancelled
	DealerID       string                 `json:"dealerID"`
	DealerName     string                 `json:"dealerName"`
	ApprovedBy     string                 `json:"approvedBy"`
	ApprovedAt     *time.Time             `json:"approvedAt"`
	SettledAt      *time.Time             `json:"settledAt"`
	Metadata       map[string]interface{} `json:"metadata"`
	CreatedAt      time.Time              `json:"createdAt"`
	UpdatedAt      time.Time              `json:"updatedAt"`
}

// Investment represents an investment holding
type Investment struct {
	InvestmentID    string                 `json:"investmentID"`
	TenantID        string                 `json:"tenantID"`
	InvestmentType  string                 `json:"investmentType"` // treasury_bill, bond, commercial_paper, fixed_deposit
	Issuer          string                 `json:"issuer"`
	IssuerID        string                 `json:"issuerID"`
	FaceValue       int64                  `json:"faceValue"`
	PurchasePrice   int64                  `json:"purchasePrice"`
	CurrentValue    int64                  `json:"currentValue"`
	Currency        string                 `json:"currency"`
	CouponRate      float64                `json:"couponRate"`
	YieldRate       float64                `json:"yieldRate"`
	PurchaseDate    time.Time              `json:"purchaseDate"`
	MaturityDate    time.Time              `json:"maturityDate"`
	NextCouponDate  *time.Time             `json:"nextCouponDate"`
	Status          string                 `json:"status"`    // active, matured, sold
	Portfolio       string                 `json:"portfolio"` // trading, held_to_maturity, available_for_sale
	UnrealizedPnL   int64                  `json:"unrealizedPnL"`
	AccruedInterest int64                  `json:"accruedInterest"`
	Metadata        map[string]interface{} `json:"metadata"`
	CreatedAt       time.Time              `json:"createdAt"`
	UpdatedAt       time.Time              `json:"updatedAt"`
}

// InterbankDeal represents an interbank money market deal
type InterbankDeal struct {
	DealID         string                 `json:"dealID"`
	TenantID       string                 `json:"tenantID"`
	DealNumber     string                 `json:"dealNumber"`
	DealType       string                 `json:"dealType"` // placement, takings, call_money
	CounterParty   string                 `json:"counterParty"`
	CounterPartyID string                 `json:"counterPartyID"`
	Principal      int64                  `json:"principal"`
	Currency       string                 `json:"currency"`
	InterestRate   float64                `json:"interestRate"`
	StartDate      time.Time              `json:"startDate"`
	MaturityDate   time.Time              `json:"maturityDate"`
	Tenor          int                    `json:"tenor"` // days
	Interest       int64                  `json:"interest"`
	TotalAmount    int64                  `json:"totalAmount"`
	Status         string                 `json:"status"` // pending, active, matured, rolled_over
	DealerID       string                 `json:"dealerID"`
	ApprovedBy     string                 `json:"approvedBy"`
	ApprovedAt     *time.Time             `json:"approvedAt"`
	Metadata       map[string]interface{} `json:"metadata"`
	CreatedAt      time.Time              `json:"createdAt"`
	UpdatedAt      time.Time              `json:"updatedAt"`
}

// ALMGap represents Asset-Liability Management gap analysis
type ALMGap struct {
	GapID            string          `json:"gapID"`
	TenantID         string          `json:"tenantID"`
	Date             time.Time       `json:"date"`
	Currency         string          `json:"currency"`
	TimeBuckets      []ALMTimeBucket `json:"timeBuckets"`
	TotalAssets      int64           `json:"totalAssets"`
	TotalLiabilities int64           `json:"totalLiabilities"`
	CumulativeGap    int64           `json:"cumulativeGap"`
	GapRatio         float64         `json:"gapRatio"`
	Status           string          `json:"status"` // balanced, asset_sensitive, liability_sensitive
	CreatedAt        time.Time       `json:"createdAt"`
}

// ALMTimeBucket represents a time bucket in ALM gap analysis
type ALMTimeBucket struct {
	Bucket        string  `json:"bucket"` // 0-30d, 31-90d, 91-180d, 181-365d, >1y
	Assets        int64   `json:"assets"`
	Liabilities   int64   `json:"liabilities"`
	Gap           int64   `json:"gap"`
	CumulativeGap int64   `json:"cumulativeGap"`
	GapRatio      float64 `json:"gapRatio"`
}

// InterestRateRisk represents interest rate risk metrics
type InterestRateRisk struct {
	RiskID           string    `json:"riskID"`
	TenantID         string    `json:"tenantID"`
	Date             time.Time `json:"date"`
	Currency         string    `json:"currency"`
	DurationGap      float64   `json:"durationGap"`
	ModifiedDuration float64   `json:"modifiedDuration"`
	BPVAssets        int64     `json:"bpvAssets"` // Basis Point Value
	BPVLiabilities   int64     `json:"bpvLiabilities"`
	NetBPV           int64     `json:"netBPV"`
	EaR              int64     `json:"ear"` // Earnings at Risk
	EVE              int64     `json:"eve"` // Economic Value of Equity
	Status           string    `json:"status"`
	CreatedAt        time.Time `json:"createdAt"`
}

// TreasuryLimit represents a treasury limit
type TreasuryLimit struct {
	LimitID      string    `json:"limitID"`
	TenantID     string    `json:"tenantID"`
	LimitType    string    `json:"limitType"` // fx_position, interbank, investment, counterparty
	Currency     string    `json:"currency"`
	LimitValue   int64     `json:"limitValue"`
	CurrentUsage int64     `json:"currentUsage"`
	Utilization  float64   `json:"utilization"`
	WarningLevel float64   `json:"warningLevel"` // percentage
	Status       string    `json:"status"`       // within_limit, warning, breached
	ApprovedBy   string    `json:"approvedBy"`
	ValidFrom    time.Time `json:"validFrom"`
	ValidTo      time.Time `json:"validTo"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// TreasuryOfficer represents a treasury officer
type TreasuryOfficer struct {
	OfficerID    string    `json:"officerID"`
	TenantID     string    `json:"tenantID"`
	EmployeeID   string    `json:"employeeID"`
	FirstName    string    `json:"firstName"`
	LastName     string    `json:"lastName"`
	Email        string    `json:"email"`
	Phone        string    `json:"phone"`
	Role         string    `json:"role"` // dealer, senior_dealer, head_treasury, alm_officer
	Desk         string    `json:"desk"` // fx, money_market, investments, alm
	DealingLimit int64     `json:"dealingLimit"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// TreasuryDashboard represents the treasury dashboard
type TreasuryDashboard struct {
	Date time.Time `json:"date"`

	// Liquidity
	TotalLiquidity  int64   `json:"totalLiquidity"`
	LCR             float64 `json:"lcr"`
	NSFR            float64 `json:"nsfr"`
	CRR             float64 `json:"crr"`
	LiquidityStatus string  `json:"liquidityStatus"`

	// FX
	TotalFXPosition int64 `json:"totalFXPosition"`
	FXPnL           int64 `json:"fxPnL"`
	OpenFXDeals     int   `json:"openFXDeals"`

	// Investments
	TotalInvestments int64   `json:"totalInvestments"`
	InvestmentYield  float64 `json:"investmentYield"`
	MaturingThisWeek int     `json:"maturingThisWeek"`

	// Interbank
	NetInterbankPosition int64 `json:"netInterbankPosition"`
	Placements           int64 `json:"placements"`
	Takings              int64 `json:"takings"`

	// ALM
	GapRatio    float64 `json:"gapRatio"`
	DurationGap float64 `json:"durationGap"`
	ALMStatus   string  `json:"almStatus"`

	// Limits
	LimitsBreached int `json:"limitsBreached"`
	LimitsWarning  int `json:"limitsWarning"`
}

// Request/Response types
type CreateFXDealRequest struct {
	DealType       string  `json:"dealType"`
	BuyCurrency    string  `json:"buyCurrency"`
	SellCurrency   string  `json:"sellCurrency"`
	BuyAmount      int64   `json:"buyAmount"`
	SellAmount     int64   `json:"sellAmount"`
	Rate           float64 `json:"rate"`
	ValueDate      string  `json:"valueDate"`
	MaturityDate   string  `json:"maturityDate"`
	CounterParty   string  `json:"counterParty"`
	CounterPartyID string  `json:"counterPartyID"`
	Purpose        string  `json:"purpose"`
}

type CreateInvestmentRequest struct {
	InvestmentType string  `json:"investmentType"`
	Issuer         string  `json:"issuer"`
	IssuerID       string  `json:"issuerID"`
	FaceValue      int64   `json:"faceValue"`
	PurchasePrice  int64   `json:"purchasePrice"`
	Currency       string  `json:"currency"`
	CouponRate     float64 `json:"couponRate"`
	YieldRate      float64 `json:"yieldRate"`
	PurchaseDate   string  `json:"purchaseDate"`
	MaturityDate   string  `json:"maturityDate"`
	Portfolio      string  `json:"portfolio"`
}

type CreateInterbankDealRequest struct {
	DealType       string  `json:"dealType"`
	CounterParty   string  `json:"counterParty"`
	CounterPartyID string  `json:"counterPartyID"`
	Principal      int64   `json:"principal"`
	Currency       string  `json:"currency"`
	InterestRate   float64 `json:"interestRate"`
	StartDate      string  `json:"startDate"`
	MaturityDate   string  `json:"maturityDate"`
}

type CreateLimitRequest struct {
	LimitType    string  `json:"limitType"`
	Currency     string  `json:"currency"`
	LimitValue   int64   `json:"limitValue"`
	WarningLevel float64 `json:"warningLevel"`
	ValidFrom    string  `json:"validFrom"`
	ValidTo      string  `json:"validTo"`
}

type CashFlowProjection struct {
	Date     string `json:"date"`
	Inflows  int64  `json:"inflows"`
	Outflows int64  `json:"outflows"`
	NetFlow  int64  `json:"netFlow"`
	Balance  int64  `json:"balance"`
}

// Counterparty represents a treasury counterparty with limit information
type Counterparty struct {
	CounterpartyID  string                 `json:"counterpartyID"`
	TenantID        string                 `json:"tenantID"`
	Name            string                 `json:"name"`
	Type            string                 `json:"type"` // bank, corporate, sovereign
	Currency        string                 `json:"currency"`
	LimitValue      int64                  `json:"limitValue"`
	CurrentExposure int64                  `json:"currentExposure"`
	Utilization     float64                `json:"utilization"`
	Status          string                 `json:"status"` // active, suspended, blacklisted
	CountryCode     string                 `json:"countryCode"`
	Rating          string                 `json:"rating"`
	Metadata        map[string]interface{} `json:"metadata"`
	CreatedAt       time.Time              `json:"createdAt"`
	UpdatedAt       time.Time              `json:"updatedAt"`
}

// CounterpartyLimitCheckResult is returned when checking a deal against limits
type CounterpartyLimitCheckResult struct {
	Allowed         bool   `json:"allowed"`
	CounterpartyID  string `json:"counterpartyID"`
	DealAmount      int64  `json:"dealAmount"`
	LimitValue      int64  `json:"limitValue"`
	CurrentExposure int64  `json:"currentExposure"`
	RemainingLimit  int64  `json:"remainingLimit"`
	Reason          string `json:"reason,omitempty"`
}

// DealBlotterEntry represents a unified view across all deal types
type DealBlotterEntry struct {
	DealID         string     `json:"dealID"`
	DealNumber     string     `json:"dealNumber"`
	DealType       string     `json:"dealType"` // fx_spot, fx_forward, fx_swap, money_market_placement, money_market_borrowing, fixed_income
	AssetClass     string     `json:"assetClass"` // fx, money_market, fixed_income
	TenantID       string     `json:"tenantID"`
	CounterParty   string     `json:"counterParty"`
	CounterPartyID string     `json:"counterPartyID"`
	Currency       string     `json:"currency"`
	Amount         int64      `json:"amount"`
	Rate           float64    `json:"rate,omitempty"`
	ValueDate      time.Time  `json:"valueDate"`
	MaturityDate   *time.Time `json:"maturityDate,omitempty"`
	Status         string     `json:"status"` // pending, approved, executed, settled, cancelled
	DealerID       string     `json:"dealerID"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

// MarkToMarketConfig drives the rate source for revaluation
type MarkToMarketConfig struct {
	ConfigID        string    `json:"configID"`
	TenantID        string    `json:"tenantID"`
	RateSourceURL   string    `json:"rateSourceURL"`
	AssetClass      string    `json:"assetClass"` // fx, fixed_income
	Enabled         bool      `json:"enabled"`
	RefreshInterval int       `json:"refreshInterval"` // minutes
	LastRefreshed   time.Time `json:"lastRefreshed"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// MarkToMarketValuation holds revalued positions
type MarkToMarketValuation struct {
	ValuationID   string    `json:"valuationID"`
	TenantID      string    `json:"tenantID"`
	AssetClass    string    `json:"assetClass"`
	Currency      string    `json:"currency"`
	BookValue     int64     `json:"bookValue"`
	MarketValue   int64     `json:"marketValue"`
	UnrealizedPnL int64     `json:"unrealizedPnL"`
	RateUsed      float64   `json:"rateUsed"`
	RateSource    string    `json:"rateSource"`
	ValuationDate time.Time `json:"valuationDate"`
	CreatedAt     time.Time `json:"createdAt"`
}

// ExposureSummary provides VaR-style exposure metrics
type ExposureSummary struct {
	SummaryID                 string            `json:"summaryID"`
	TenantID                  string            `json:"tenantID"`
	Date                      time.Time         `json:"date"`
	TotalExposure             int64             `json:"totalExposure"`
	FXExposure                int64             `json:"fxExposure"`
	MMAExposure               int64             `json:"mmExposure"` // money market
	FixedIncomeExposure       int64             `json:"fixedIncomeExposure"`
	CounterpartyConcentration map[string]int64  `json:"counterpartyConcentration"`
	CurrencyBreakdown         map[string]int64  `json:"currencyBreakdown"`
	Var95                     int64             `json:"var95"` // simplified VaR at 95%
	Var99                     int64             `json:"var99"` // simplified VaR at 99%
	Status                    string            `json:"status"` // within_limit, warning, breached
	CreatedAt                 time.Time         `json:"createdAt"`
}

// DealConfirmation represents a generated deal confirmation document
type DealConfirmation struct {
	ConfirmationID string     `json:"confirmationID"`
	TenantID       string     `json:"tenantID"`
	DealID         string     `json:"dealID"`
	DealType       string     `json:"dealType"`
	CounterParty   string     `json:"counterParty"`
	CounterPartyID string     `json:"counterPartyID"`
	Details        string     `json:"details"`
	Status         string     `json:"status"` // generated, sent, acknowledged, disputed
	GeneratedAt    time.Time  `json:"generatedAt"`
	SentAt         *time.Time `json:"sentAt,omitempty"`
	AcknowledgedAt *time.Time `json:"acknowledgedAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
}

// SettlementInstruction represents a back-office settlement instruction
type SettlementInstruction struct {
	InstructionID  string                 `json:"instructionID"`
	TenantID       string                 `json:"tenantID"`
	DealID         string                 `json:"dealID"`
	DealType       string                 `json:"dealType"`
	CounterParty   string                 `json:"counterParty"`
	CounterPartyID string                 `json:"counterPartyID"`
	OurAccount     string                 `json:"ourAccount"`
	TheirAccount   string                 `json:"theirAccount"`
	SettlementDate time.Time              `json:"settlementDate"`
	Currency       string                 `json:"currency"`
	Amount         int64                  `json:"amount"`
	Status         string                 `json:"status"` // pending, instructed, confirmed, failed
	SwiftPayload   *SwiftMessagePayload   `json:"swiftPayload,omitempty"`
	Metadata       map[string]interface{} `json:"metadata"`
	CreatedAt      time.Time              `json:"createdAt"`
	UpdatedAt      time.Time              `json:"updatedAt"`
}

// SwiftMessagePayload holds SWIFT MT300/320-style message data
type SwiftMessagePayload struct {
	MessageType    string `json:"messageType"` // MT300, MT320, MT202, MT103
	SenderBIC      string `json:"senderBIC"`
	ReceiverBIC    string `json:"receiverBIC"`
	TransactionRef string `json:"transactionRef"`
	ValueDate      string `json:"valueDate"` // YYMMDD
	Currency       string `json:"currency"`
	Amount         string `json:"amount"`
	Rate           string `json:"rate,omitempty"`
	Narrative      string `json:"narrative"`
}

// NostroReconciliationEntry represents a nostro reconciliation item
type NostroReconciliationEntry struct {
	EntryID       string    `json:"entryID"`
	TenantID      string    `json:"tenantID"`
	NostroAccount string    `json:"nostroAccount"`
	Currency      string    `json:"currency"`
	LedgerBalance int64     `json:"ledgerBalance"`
	NostroBalance int64     `json:"nostroBalance"`
	Difference    int64     `json:"difference"`
	Status        string    `json:"status"` // matched, unmatched, investigating
	DealID        string    `json:"dealID,omitempty"`
	StatementDate time.Time `json:"statementDate"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// IdempotencyKey tracks idempotent requests
type IdempotencyKey struct {
	Key         string    `json:"key"`
	TenantID    string    `json:"tenantID"`
	RequestPath string    `json:"requestPath"`
	Response    string    `json:"response"`
	CreatedAt   time.Time `json:"createdAt"`
}

// AuditEvent represents a treasury audit event persisted to PG
type AuditEvent struct {
	EventID    string                 `json:"eventID"`
	TenantID   string                 `json:"tenantID"`
	ActorID    string                 `json:"actorID"`
	EventType  string                 `json:"eventType"`
	EntityType string                 `json:"entityType"`
	EntityID   string                 `json:"entityID"`
	EventData  map[string]interface{} `json:"eventData"`
	CreatedAt  time.Time              `json:"createdAt"`
}

// Request types for new endpoints
type CreateCounterpartyRequest struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Currency    string `json:"currency"`
	LimitValue  int64  `json:"limitValue"`
	CountryCode string `json:"countryCode"`
	Rating      string `json:"rating"`
}

type CreateSettlementInstructionRequest struct {
	DealID         string `json:"dealID"`
	DealType       string `json:"dealType"`
	CounterParty   string `json:"counterParty"`
	CounterPartyID string `json:"counterPartyID"`
	OurAccount     string `json:"ourAccount"`
	TheirAccount   string `json:"theirAccount"`
	SettlementDate string `json:"settlementDate"`
	Currency       string `json:"currency"`
	Amount         int64  `json:"amount"`
}

type CreateNostroReconciliationRequest struct {
	NostroAccount string `json:"nostroAccount"`
	Currency      string `json:"currency"`
	LedgerBalance int64  `json:"ledgerBalance"`
	NostroBalance int64  `json:"nostroBalance"`
	StatementDate string `json:"statementDate"`
}

type CheckCounterpartyLimitRequest struct {
	CounterpartyID string `json:"counterpartyID"`
	DealAmount     int64  `json:"dealAmount"`
	Currency       string `json:"currency"`
	DealType       string `json:"dealType"`
}
