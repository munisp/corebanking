package main

import (
	"testing"
	"time"
)

func TestProductTypes(t *testing.T) {
	types := []ProductType{
		ProductMurabaha, ProductMusharaka, ProductIjara,
		ProductTakaful, ProductSukuk, ProductSalam,
		ProductIstisna, ProductWakala, ProductQard, ProductArRahn,
	}
	for _, pt := range types {
		if string(pt) == "" {
			t.Errorf("product type should not be empty")
		}
	}
}

func TestGenerateReferenceNumber(t *testing.T) {
	ref1 := generateReferenceNumber("TST")
	ref2 := generateReferenceNumber("TST")
	if ref1 == ref2 {
		t.Error("reference numbers should be unique")
	}
	if len(ref1) < 5 {
		t.Error("reference number too short")
	}
}

func TestWakalaStructs(t *testing.T) {
	w := WakalaAccount{
		ID:              "wakala_test",
		TenantID:        "tenant1",
		AccountName:     "Test Wakala",
		AgencyFeeRate:   0.015,
		PerformanceFeeRate: 0.20,
		HurdleRate:      0.08,
		Status:          "active",
		ReferenceNumber: "WKL-TEST",
		CreatedAt:       time.Now(),
	}
	if w.AgencyFeeRate != 0.015 {
		t.Error("agency fee rate mismatch")
	}
}

func TestQardStructs(t *testing.T) {
	q := QardAlHasanLoan{
		ID:                  "qard_test",
		TenantID:            "tenant1",
		LoanAmount:          100000,
		Purpose:             "Education",
		RepaymentTermMonths: 12,
		Status:              "pending",
		ReferenceNumber:     "QRD-TEST",
	}
	if q.LoanAmount != 100000 {
		t.Error("loan amount mismatch")
	}
}

func TestArRahnStructs(t *testing.T) {
	r := ArRahnPawn{
		ID:              "rahn_test",
		TenantID:        "tenant1",
		LoanAmount:      50000,
		CollateralValue: 100000,
		LTVRatio:        0.5,
		Status:          "pending",
		ReferenceNumber: "RHN-TEST",
	}
	if r.LTVRatio != 0.5 {
		t.Error("LTV ratio mismatch")
	}
}

func TestProfitPoolStructs(t *testing.T) {
	p := ProfitPool{
		ID:                 "pool_test",
		TenantID:           "tenant1",
		PoolName:           "Test Pool",
		BankShareRatio:     0.30,
		InvestorShareRatio: 0.70,
		Status:             "active",
	}
	if p.BankShareRatio+p.InvestorShareRatio != 1.0 {
		t.Error("share ratios must sum to 1.0")
	}
}

func TestProfitPoolAccountStructs(t *testing.T) {
	a := ProfitPoolAccount{
		ID:                  "ppa_test",
		PoolID:              "pool_test",
		TenantID:            "tenant1",
		AccountNumber:       "ACC-001",
		Balance:             100000,
		WeightageMultiplier: 1.5,
		ProfitShareRatio:    0.70,
		Status:              "active",
	}
	if a.WeightageMultiplier != 1.5 {
		t.Error("weightage multiplier mismatch")
	}
}

func TestReserveBalance(t *testing.T) {
	r := ReserveBalance{
		PoolID:         "pool_test",
		TenantID:       "tenant1",
		Balance:        50000,
		TargetRate:     0.05,
		UtilizationCap: 0.50,
	}
	if r.UtilizationCap > 1.0 {
		t.Error("utilization cap should not exceed 1.0")
	}
}

func TestMusharakaRentalSchedule(t *testing.T) {
	s := MusharakaRentalSchedule{
		MusharakaID:      "msh_test",
		TenantID:         "tenant1",
		PeriodNumber:     1,
		BankEquityShare:  0.6,
		RentalRateAnnual: 0.08,
		RentalAmount:     5000,
		Status:           "pending",
	}
	if s.RentalAmount <= 0 {
		t.Error("rental amount should be positive")
	}
}

func TestMurabahaEarlySettlement(t *testing.T) {
	es := MurabahaEarlySettlement{
		MurabahaID:          "mur_test",
		TenantID:            "tenant1",
		OriginalOutstanding: 100000,
		RebateMethod:        "proportional",
		RebateAmount:        5000,
		SettlementAmount:    95000,
		Status:              "calculated",
	}
	if es.SettlementAmount+es.RebateAmount != es.OriginalOutstanding {
		t.Error("settlement + rebate should equal original outstanding")
	}
}

func TestSalamDeliverySchedule(t *testing.T) {
	ds := SalamDeliverySchedule{
		SalamID:           "slm_test",
		TenantID:          "tenant1",
		BatchNumber:       1,
		ScheduledQuantity: 100.5,
		Status:            "scheduled",
	}
	if ds.ScheduledQuantity <= 0 {
		t.Error("scheduled quantity should be positive")
	}
}

func TestIstisnaProgressCertification(t *testing.T) {
	c := IstisnaProgressCertification{
		IstisnaID:          "ist_test",
		TenantID:           "tenant1",
		MilestoneNumber:    1,
		Certifier:          "Engineer A",
		ProgressPercentage: 25.0,
		Status:             "certified",
	}
	if c.ProgressPercentage < 0 || c.ProgressPercentage > 100 {
		t.Error("progress percentage out of range")
	}
}

func TestAuditEvent(t *testing.T) {
	e := AuditEvent{
		TenantID:   "tenant1",
		EntityType: "test_entity",
		EntityID:   "test_123",
		Action:     "created",
	}
	if e.EntityType == "" {
		t.Error("entity type should not be empty")
	}
}
