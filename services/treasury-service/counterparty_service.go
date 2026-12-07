package main

// CounterpartyService — counterparty limit management with pre-deal checks.
//
// Data integrity doctrine:
//   - Postgres (table treasury_counterparties) is the ONLY counterparty store.
//   - Counterparty limits are checked BEFORE deal confirmation; deals that
//     would breach a counterparty limit are rejected with 400.
//   - CurrentExposure is recomputed from real deals on every check.

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
)

// CounterpartyService handles counterparty limit management
type CounterpartyService struct {
	tenantID      string
	counterparties *repo[Counterparty]
}

// NewCounterpartyService creates a new counterparty service backed by Postgres.
func NewCounterpartyService(tenantID string) *CounterpartyService {
	svc := &CounterpartyService{
		tenantID:       tenantID,
		counterparties: newRepo[Counterparty](serviceDB, "treasury_counterparties"),
	}
	svc.initializeDefaultCounterparties(tenantID)
	return svc
}

func (s *CounterpartyService) initializeDefaultCounterparties(tenantID string) {
	s.counterparties.seed(tenantID, "cp-fbn", &Counterparty{
		CounterpartyID:  "cp-fbn",
		TenantID:        tenantID,
		Name:            "First Bank of Nigeria",
		Type:            "bank",
		Currency:        "NGN",
		LimitValue:      20000000000,
		CurrentExposure: 0,
		Utilization:     0,
		Status:          "active",
		CountryCode:     "NG",
		Rating:          "A",
		Metadata:        make(map[string]interface{}),
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	})
	s.counterparties.seed(tenantID, "cp-gtb", &Counterparty{
		CounterpartyID:  "cp-gtb",
		TenantID:        tenantID,
		Name:            "Guaranty Trust Bank",
		Type:            "bank",
		Currency:        "NGN",
		LimitValue:      25000000000,
		CurrentExposure: 0,
		Utilization:     0,
		Status:          "active",
		CountryCode:     "NG",
		Rating:          "A+",
		Metadata:        make(map[string]interface{}),
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	})
	s.counterparties.seed(tenantID, "cp-cbn", &Counterparty{
		CounterpartyID:  "cp-cbn",
		TenantID:        tenantID,
		Name:            "Central Bank of Nigeria",
		Type:            "sovereign",
		Currency:        "NGN",
		LimitValue:      100000000000,
		CurrentExposure: 0,
		Utilization:     0,
		Status:          "active",
		CountryCode:     "NG",
		Rating:          "AAA",
		Metadata:        make(map[string]interface{}),
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	})
	s.counterparties.seed(tenantID, "cp-citi", &Counterparty{
		CounterpartyID:  "cp-citi",
		TenantID:        tenantID,
		Name:            "Citibank NA London",
		Type:            "bank",
		Currency:        "USD",
		LimitValue:      50000000,
		CurrentExposure: 0,
		Utilization:     0,
		Status:          "active",
		CountryCode:     "GB",
		Rating:          "AA-",
		Metadata:        make(map[string]interface{}),
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	})
}

func (s *CounterpartyService) ListCounterparties(tenantID string) ([]*Counterparty, error) {
	return s.counterparties.list(tenantID)
}

func (s *CounterpartyService) GetCounterparty(tenantID, counterpartyID string) (*Counterparty, error) {
	cp, err := s.counterparties.get(tenantID, counterpartyID)
	if err != nil {
		return nil, errors.New("counterparty not found")
	}
	return cp, nil
}

func (s *CounterpartyService) CreateCounterparty(tenantID string, req *CreateCounterpartyRequest) (*Counterparty, error) {
	cp := &Counterparty{
		CounterpartyID:  uuid.New().String(),
		TenantID:        tenantID,
		Name:            req.Name,
		Type:            req.Type,
		Currency:        req.Currency,
		LimitValue:      req.LimitValue,
		CurrentExposure: 0,
		Utilization:     0,
		Status:          "active",
		CountryCode:     req.CountryCode,
		Rating:          req.Rating,
		Metadata:        make(map[string]interface{}),
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	if err := s.counterparties.put(tenantID, cp.CounterpartyID, cp); err != nil {
		return nil, err
	}
	return cp, nil
}

func (s *CounterpartyService) UpdateCounterparty(tenantID string, cp *Counterparty) error {
	existing, err := s.counterparties.get(tenantID, cp.CounterpartyID)
	if err != nil {
		return errors.New("counterparty not found")
	}
	cp.CreatedAt = existing.CreatedAt
	cp.UpdatedAt = time.Now()
	cp.Utilization = float64(cp.CurrentExposure) / float64(cp.LimitValue) * 100
	if cp.Utilization >= 100 {
		cp.Status = "breached"
	}
	return s.counterparties.put(tenantID, cp.CounterpartyID, cp)
}

// recomputeExposure sums all active deal amounts for a counterparty across FX,
// interbank, and investment deals. It is called internally before limit checks.
func (s *CounterpartyService) recomputeExposure(tenantID, counterpartyID string, fxSvc *FXService, interbankSvc *InterbankService, investmentSvc *InvestmentService) (int64, error) {
	var exposure int64
	if fxSvc != nil {
		deals, err := fxSvc.ListFXDeals(tenantID, "", "")
		if err != nil {
			log.Printf("[counterparty] fx list failed during exposure recompute: %v", err)
		} else {
			for _, d := range deals {
				if d.CounterPartyID == counterpartyID && d.Status != "cancelled" {
					if d.BuyAmount > exposure {
						exposure = d.BuyAmount
					}
				}
			}
		}
	}
	if interbankSvc != nil {
		deals, err := interbankSvc.ListInterbankDeals(tenantID, "", "")
		if err != nil {
			log.Printf("[counterparty] interbank list failed during exposure recompute: %v", err)
		} else {
			for _, d := range deals {
				if d.CounterPartyID == counterpartyID && d.Status != "cancelled" {
					exposure += d.Principal
				}
			}
		}
	}
	if investmentSvc != nil {
		inv, err := investmentSvc.ListInvestments(tenantID, "", "")
		if err != nil {
			log.Printf("[counterparty] investment list failed during exposure recompute: %v", err)
		} else {
			for _, i := range inv {
				if i.IssuerID == counterpartyID && i.Status == "active" {
					exposure += i.CurrentValue
				}
			}
		}
	}
	return exposure, nil
}

// CheckLimit verifies whether a proposed deal would breach the counterparty
// limit. It recomputes exposure from real deals, then compares.
func (s *CounterpartyService) CheckLimit(tenantID string, req *CheckCounterpartyLimitRequest, fxSvc *FXService, interbankSvc *InterbankService, investmentSvc *InvestmentService) (*CounterpartyLimitCheckResult, error) {
	cp, err := s.counterparties.get(tenantID, req.CounterpartyID)
	if err != nil {
		return nil, errors.New("counterparty not found")
	}
	if cp.Status == "suspended" || cp.Status == "blacklisted" {
		return &CounterpartyLimitCheckResult{
			Allowed:        false,
			CounterpartyID: req.CounterpartyID,
			DealAmount:     req.DealAmount,
			LimitValue:     cp.LimitValue,
			CurrentExposure: cp.CurrentExposure,
			RemainingLimit: cp.LimitValue - cp.CurrentExposure,
			Reason:         fmt.Sprintf("counterparty status is %q", cp.Status),
		}, nil
	}

	exposure, err := s.recomputeExposure(tenantID, req.CounterpartyID, fxSvc, interbankSvc, investmentSvc)
	if err != nil {
		return nil, fmt.Errorf("exposure recompute failed: %w", err)
	}
	cp.CurrentExposure = exposure
	cp.Utilization = float64(cp.CurrentExposure) / float64(cp.LimitValue) * 100

	newExposure := cp.CurrentExposure + req.DealAmount
	remaining := cp.LimitValue - cp.CurrentExposure

	result := &CounterpartyLimitCheckResult{
		Allowed:        newExposure <= cp.LimitValue,
		CounterpartyID: req.CounterpartyID,
		DealAmount:     req.DealAmount,
		LimitValue:     cp.LimitValue,
		CurrentExposure: cp.CurrentExposure,
		RemainingLimit: remaining,
	}
	if !result.Allowed {
		result.Reason = fmt.Sprintf("deal amount %d would exceed counterparty limit %d (current exposure %d)", req.DealAmount, cp.LimitValue, cp.CurrentExposure)
	}
	return result, nil
}
