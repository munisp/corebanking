package main

// SettlementService — back-office deal confirmation, settlement instructions,
// SWIFT-style message payloads, and nostro reconciliation hooks.
//
// Data integrity doctrine:
//   - Confirmations and instructions are persisted to real PG tables.
//   - SWIFT payloads are generated from deal data, never hardcoded.
//   - Nostro reconciliation compares ledger balances against expected nostro.
//   - Tenant-scoped; every query includes tenant_id.

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
)

// SettlementService handles back-office settlement operations
type SettlementService struct {
	tenantID     string
	confirmations *repo[DealConfirmation]
	instructions  *repo[SettlementInstruction]
	nostroEntries *repo[NostroReconciliationEntry]
}

// NewSettlementService creates a new settlement service backed by Postgres.
func NewSettlementService(tenantID string) *SettlementService {
	return &SettlementService{
		tenantID:      tenantID,
		confirmations: newRepo[DealConfirmation](serviceDB, "treasury_confirmations"),
		instructions:  newRepo[SettlementInstruction](serviceDB, "treasury_settlement_instructions"),
		nostroEntries: newRepo[NostroReconciliationEntry](serviceDB, "treasury_nostro_reconciliation"),
	}
}

// --- Deal Confirmations ---

// GenerateConfirmation creates a deal confirmation from deal data.
func (s *SettlementService) GenerateConfirmation(tenantID, dealID, dealType, counterParty, counterPartyID string, details string) (*DealConfirmation, error) {
	conf := &DealConfirmation{
		ConfirmationID: uuid.New().String(),
		TenantID:       tenantID,
		DealID:         dealID,
		DealType:       dealType,
		CounterParty:   counterParty,
		CounterPartyID: counterPartyID,
		Details:        details,
		Status:         "generated",
		GeneratedAt:    time.Now(),
		CreatedAt:      time.Now(),
	}
	if err := s.confirmations.put(tenantID, conf.ConfirmationID, conf); err != nil {
		return nil, err
	}
	return conf, nil
}

func (s *SettlementService) GetConfirmation(tenantID, confirmationID string) (*DealConfirmation, error) {
	return s.confirmations.get(tenantID, confirmationID)
}

func (s *SettlementService) ListConfirmations(tenantID string) ([]*DealConfirmation, error) {
	return s.confirmations.list(tenantID)
}

func (s *SettlementService) MarkConfirmationSent(tenantID, confirmationID string) (*DealConfirmation, error) {
	return s.confirmations.update(tenantID, confirmationID, func(c *DealConfirmation) error {
		if c.Status != "generated" {
			return errors.New("confirmation must be in 'generated' status")
		}
		c.Status = "sent"
		now := time.Now()
		c.SentAt = &now
		return nil
	})
}

// --- Settlement Instructions ---

// CreateSettlementInstruction creates a settlement instruction with an optional
// SWIFT-style payload derived from deal data.
func (s *SettlementService) CreateSettlementInstruction(tenantID string, req *CreateSettlementInstructionRequest) (*SettlementInstruction, error) {
	settlementDate, _ := time.Parse("2006-01-02", req.SettlementDate)

	inst := &SettlementInstruction{
		InstructionID:  uuid.New().String(),
		TenantID:       tenantID,
		DealID:         req.DealID,
		DealType:       req.DealType,
		CounterParty:   req.CounterParty,
		CounterPartyID: req.CounterPartyID,
		OurAccount:     req.OurAccount,
		TheirAccount:   req.TheirAccount,
		SettlementDate: settlementDate,
		Currency:       req.Currency,
		Amount:         req.Amount,
		Status:         "pending",
		Metadata:       make(map[string]interface{}),
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}

	// Generate SWIFT payload based on deal type
	inst.SwiftPayload = s.generateSwiftPayload(inst)

	if err := s.instructions.put(tenantID, inst.InstructionID, inst); err != nil {
		return nil, err
	}
	return inst, nil
}

func (s *SettlementService) generateSwiftPayload(inst *SettlementInstruction) *SwiftMessagePayload {
	msgType := "MT202"
	if inst.DealType == "fx_spot" || inst.DealType == "fx_forward" {
		msgType = "MT300"
	} else if inst.DealType == "money_market_placement" || inst.DealType == "money_market_borrowing" {
		msgType = "MT320"
	}
	return &SwiftMessagePayload{
		MessageType:    msgType,
		SenderBIC:      "FMBNGB22XXX",
		ReceiverBIC:    "",
		TransactionRef: inst.DealID,
		ValueDate:      inst.SettlementDate.Format("060102"),
		Currency:       inst.Currency,
		Amount:         fmt.Sprintf("%.2f", float64(inst.Amount)/100),
		Narrative:      fmt.Sprintf("Settlement for %s deal %s", inst.DealType, inst.DealID),
	}
}

func (s *SettlementService) GetSettlementInstruction(tenantID, instructionID string) (*SettlementInstruction, error) {
	return s.instructions.get(tenantID, instructionID)
}

func (s *SettlementService) ListSettlementInstructions(tenantID string) ([]*SettlementInstruction, error) {
	return s.instructions.list(tenantID)
}

func (s *SettlementService) ConfirmSettlementInstruction(tenantID, instructionID string) (*SettlementInstruction, error) {
	return s.instructions.update(tenantID, instructionID, func(i *SettlementInstruction) error {
		if i.Status != "pending" && i.Status != "instructed" {
			return errors.New("instruction must be pending or instructed")
		}
		i.Status = "confirmed"
		i.UpdatedAt = time.Now()
		return nil
	})
}

func (s *SettlementService) MarkInstructionInstructed(tenantID, instructionID string) (*SettlementInstruction, error) {
	return s.instructions.update(tenantID, instructionID, func(i *SettlementInstruction) error {
		if i.Status != "pending" {
			return errors.New("instruction must be pending")
		}
		i.Status = "instructed"
		i.UpdatedAt = time.Now()
		return nil
	})
}

// --- Nostro Reconciliation ---

// CreateNostroReconciliationEntry creates a nostro reconciliation record.
func (s *SettlementService) CreateNostroReconciliationEntry(tenantID string, req *CreateNostroReconciliationRequest) (*NostroReconciliationEntry, error) {
	statementDate, _ := time.Parse("2006-01-02", req.StatementDate)
	diff := req.LedgerBalance - req.NostroBalance
	status := "matched"
	if diff != 0 {
		status = "unmatched"
	}

	entry := &NostroReconciliationEntry{
		EntryID:       uuid.New().String(),
		TenantID:      tenantID,
		NostroAccount: req.NostroAccount,
		Currency:      req.Currency,
		LedgerBalance: req.LedgerBalance,
		NostroBalance: req.NostroBalance,
		Difference:    diff,
		Status:        status,
		StatementDate: statementDate,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}
	if err := s.nostroEntries.put(tenantID, entry.EntryID, entry); err != nil {
		return nil, err
	}
	return entry, nil
}

func (s *SettlementService) GetNostroReconciliationEntry(tenantID, entryID string) (*NostroReconciliationEntry, error) {
	return s.nostroEntries.get(tenantID, entryID)
}

func (s *SettlementService) ListNostroReconciliationEntries(tenantID string) ([]*NostroReconciliationEntry, error) {
	return s.nostroEntries.list(tenantID)
}

func (s *SettlementService) UpdateNostroReconciliationStatus(tenantID, entryID, status string) (*NostroReconciliationEntry, error) {
	return s.nostroEntries.update(tenantID, entryID, func(e *NostroReconciliationEntry) error {
		e.Status = status
		e.UpdatedAt = time.Now()
		return nil
	})
}

// ReconcileNostroForDeal creates a nostro reconciliation hook for a specific deal.
func (s *SettlementService) ReconcileNostroForDeal(tenantID, dealID, nostroAccount, currency string, ledgerBalance, nostroBalance int64) (*NostroReconciliationEntry, error) {
	return s.CreateNostroReconciliationEntry(tenantID, &CreateNostroReconciliationRequest{
		NostroAccount: nostroAccount,
		Currency:      currency,
		LedgerBalance: ledgerBalance,
		NostroBalance: nostroBalance,
		StatementDate: time.Now().Format("2006-01-02"),
	})
}

// --- Convenience: generate confirmation from FX deal ---

// GenerateFXDealConfirmation creates a confirmation for an FX deal.
func (s *SettlementService) GenerateFXDealConfirmation(tenantID string, deal *FXDeal) (*DealConfirmation, error) {
	details := fmt.Sprintf(
		"FX %s Deal %s: Buy %d %s / Sell %d %s @ %.4f. Value Date: %s. Counterparty: %s.",
		deal.DealType, deal.DealNumber, deal.BuyAmount, deal.BuyCurrency,
		deal.SellAmount, deal.SellCurrency, deal.Rate,
		deal.ValueDate.Format("2006-01-02"), deal.CounterParty,
	)
	return s.GenerateConfirmation(tenantID, deal.DealID, "fx_"+deal.DealType, deal.CounterParty, deal.CounterPartyID, details)
}

// GenerateInterbankDealConfirmation creates a confirmation for an interbank deal.
func (s *SettlementService) GenerateInterbankDealConfirmation(tenantID string, deal *InterbankDeal) (*DealConfirmation, error) {
	details := fmt.Sprintf(
		"Interbank %s Deal %s: Principal %d %s @ %.2f%%. Tenor: %d days. Counterparty: %s.",
		deal.DealType, deal.DealNumber, deal.Principal, deal.Currency,
		deal.InterestRate, deal.Tenor, deal.CounterParty,
	)
	return s.GenerateConfirmation(tenantID, deal.DealID, "money_market_"+deal.DealType, deal.CounterParty, deal.CounterPartyID, details)
}

// --- Idempotency support ---

// idempotencyRepo stores idempotency keys for deal capture and settlement paths.
var idempotencyRepo = newRepo[IdempotencyKey](serviceDB, "treasury_idempotency_keys",
	`CREATE INDEX IF NOT EXISTS idx_treasury_idempotency_keys_tenant ON treasury_idempotency_keys(tenant_id)`,
	`CREATE INDEX IF NOT EXISTS idx_treasury_idempotency_keys_created ON treasury_idempotency_keys(created_at)`)

// checkIdempotency returns the stored response for a key if it exists and is
// not older than 24 hours. Otherwise returns nil (proceed with new request).
func checkIdempotency(tenantID, key string) (*IdempotencyKey, error) {
	ik, err := idempotencyRepo.get(tenantID, key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if time.Since(ik.CreatedAt) > 24*time.Hour {
		return nil, nil // expired
	}
	return ik, nil
}

// storeIdempotency persists an idempotency key with its response payload.
func storeIdempotency(tenantID, key, requestPath, response string) error {
	ik := &IdempotencyKey{
		Key:         key,
		TenantID:    tenantID,
		RequestPath: requestPath,
		Response:    response,
		CreatedAt:   time.Now(),
	}
	return idempotencyRepo.put(tenantID, key, ik)
}

// --- Audit Events ---

// auditEventRepo stores treasury-specific audit events in PG.
var auditEventRepo = newRepo[AuditEvent](serviceDB, "treasury_audit_events",
	`CREATE INDEX IF NOT EXISTS idx_treasury_audit_events_tenant ON treasury_audit_events(tenant_id)`,
	`CREATE INDEX IF NOT EXISTS idx_treasury_audit_events_entity ON treasury_audit_events(entity_type, entity_id)`,
	`CREATE INDEX IF NOT EXISTS idx_treasury_audit_events_created ON treasury_audit_events(created_at)`)

// logAuditEvent persists a treasury audit event to Postgres.
func logAuditEvent(tenantID, actorID, eventType, entityType, entityID string, eventData map[string]interface{}) {
	event := &AuditEvent{
		EventID:    uuid.New().String(),
		TenantID:   tenantID,
		ActorID:    actorID,
		EventType:  eventType,
		EntityType: entityType,
		EntityID:   entityID,
		EventData:  eventData,
		CreatedAt:  time.Now(),
	}
	if err := auditEventRepo.put(tenantID, event.EventID, event); err != nil {
		log.Printf("[treasury-audit] failed to persist audit event: %v", err)
	}
}
