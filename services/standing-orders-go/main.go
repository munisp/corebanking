package main

// DEPRECATED: This service is a template-clone scaffold with no real business logic.
// It was identified as part of the W15 template-clone remediation sweep.
// Health endpoint reports deprecated:true. Do not deploy for production use.

// Standing Orders Service — scheduled payments, recurring transfers, direct
// debit mandates. Port: 8115
//
// Doctrine: orders/mandates/scheduled payments live in Postgres (not just
// memory). A real scheduler loop executes due orders through the payments
// rail (PAYMENTS_RAIL_URL) and records every execution. An execution is
// marked executed ONLY on a confirmed rail response; failures are recorded
// as failed with the rail's error. Fake middleware connectivity claims and
// never-firing "active" orders are removed.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
	"golang.org/x/sync/errgroup"

	"shared/otel/go/otelkit"
)

// sharedHTTPClient is a process-wide pooled HTTP client for outbound calls
// (replaces per-call &http.Client{} construction).
var sharedHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 25,
		IdleConnTimeout:     90 * time.Second,
	},
}

var db *sql.DB

type StandingOrder struct {
	ID              string    `json:"id"`
	AccountID       string    `json:"accountId"`
	BeneficiaryID   string    `json:"beneficiaryId"`
	BeneficiaryName string    `json:"beneficiaryName"`
	Amount          float64   `json:"amount"`
	Currency        string    `json:"currency"`
	Frequency       string    `json:"frequency"` // daily, weekly, biweekly, monthly, quarterly, annually
	NextExecutionAt string    `json:"nextExecutionAt"`
	LastExecutedAt  string    `json:"lastExecutedAt,omitempty"`
	StartDate       string    `json:"startDate"`
	EndDate         string    `json:"endDate,omitempty"`
	ExecutionCount  int       `json:"executionCount"`
	MaxExecutions   int       `json:"maxExecutions,omitempty"` // 0 = unlimited
	Narration       string    `json:"narration"`
	Status          string    `json:"status"` // active, paused, completed, cancelled, failed
	FailureReason   string    `json:"failureReason,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

type DirectDebitMandate struct {
	ID            string    `json:"id"`
	MerchantID    string    `json:"merchantId"`
	MerchantName  string    `json:"merchantName"`
	CustomerID    string    `json:"customerId"`
	AccountID     string    `json:"accountId"`
	MaxAmount     float64   `json:"maxAmount"`
	Frequency     string    `json:"frequency"`
	Status        string    `json:"status"` // pending_consent, active, suspended, revoked, expired
	ConsentRef    string    `json:"consentRef"`
	MandateRef    string    `json:"mandateRef"`
	ExpiryDate    string    `json:"expiryDate"`
	LastDebitDate string    `json:"lastDebitDate,omitempty"`
	TotalDebited  float64   `json:"totalDebited"`
	CreatedAt     time.Time `json:"createdAt"`
}

type ScheduledPayment struct {
	ID          string            `json:"id"`
	AccountID   string            `json:"accountId"`
	PaymentType string            `json:"paymentType"` // transfer, bill_payment, loan_repayment
	Amount      float64           `json:"amount"`
	ScheduledAt string            `json:"scheduledAt"`
	Status      string            `json:"status"` // scheduled, executed, failed, cancelled
	Reference   string            `json:"reference"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	CreatedAt   time.Time         `json:"createdAt"`
}

var soCounter int64

func nextID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, atomic.AddInt64(&soCounter, 1)+time.Now().UnixNano()%1000000)
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func writeJSONSO(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func nextExecutionAfter(freq string, from time.Time) time.Time {
	switch freq {
	case "daily":
		return from.Add(24 * time.Hour)
	case "weekly":
		return from.AddDate(0, 0, 7)
	case "biweekly":
		return from.AddDate(0, 0, 14)
	case "monthly":
		return from.AddDate(0, 1, 0)
	case "quarterly":
		return from.AddDate(0, 3, 0)
	case "annually":
		return from.AddDate(1, 0, 0)
	}
	return from.AddDate(0, 1, 0)
}

// ─── Payments rail client ───────────────────────────────────────────────────

var railHTTPClient = &http.Client{Timeout: 20 * time.Second}

// MN-20: default to the REAL payment-hub. In-cluster it is deployed by the
// core-payments chart as service core-payments:9336 (namespace 54link-dev —
// see infrastructure/charts/core-payments/values.yaml and
// infrastructure/apisix-resources/routes/payment-hub.yaml). PAYMENTS_RAIL_URL
// (or legacy PAYMENTS_HUB_URL) overrides the base URL.
func paymentsRailURL() string {
	if v := strings.TrimSpace(os.Getenv("PAYMENTS_RAIL_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(os.Getenv("PAYMENTS_HUB_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://core-payments:9336"
}

// executeTransfer posts a real transfer to the payments rail. Only a
// confirmed rail response counts as executed.
//
// MN-20: previously POSTed to base+"/v1/transfers" — a route that exists on
// NEITHER payment-hub (real: POST /api/v1/transfers/initiate, verified in
// services/payment-hub/src/routes/v1/transfers.ts) NOR payments-hub-go. With
// an empty default base URL this meant every standing order failed forever.
// The payload now matches payment-hub's InitiateTransferSchema (VFD variant)
// and the mandatory extract_custom_headers headers are sent.
func executeTransfer(accountID, beneficiaryID string, amount float64, narration, reference string) error {
	base := paymentsRailURL()
	switchName := getEnv("PAYMENTS_SWITCH_NAME", "vfd")
	payload, _ := json.Marshal(map[string]interface{}{
		"switch_name":   switchName,
		"fromAccountId": accountID,
		"toAccount": map[string]string{
			"number": beneficiaryID,
			"id":     beneficiaryID,
			"name":   "standing-order-beneficiary",
			"status": "active",
		},
		"toBank": getEnv("PAYMENTS_DEFAULT_TO_BANK", "999999"), // 999999 = intra-bank
		"amount": strconv.FormatFloat(amount, 'f', 2, 64),
		"remark": narration,
		"tag":    reference,
	})
	req, err := http.NewRequest("POST", base+"/api/v1/transfers/initiate", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("payments rail request build failed: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// payment-hub's extract_custom_headers middleware REQUIRES these headers
	// (HeaderSchema: x-switch-name, x-tenant-name, x-ams-name).
	req.Header.Set("x-switch-name", switchName)
	req.Header.Set("x-ams-name", getEnv("PAYMENTS_AMS_NAME", "core_banking"))
	req.Header.Set("x-tenant-name", getEnv("TENANT_NAME", "54bank"))
	req.Header.Set("x-tenant-id", getEnv("TENANT_ID", "tenant-lagos-main"))

	resp, err := railHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("payments rail call failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("payments rail returned status %d: %s", resp.StatusCode, string(body))
	}
	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err == nil {
		if success, ok := result["success"].(bool); ok && !success {
			return fmt.Errorf("payments rail rejected transfer: %s", string(body))
		}
		if st, ok := result["status"].(string); ok && st == "failed" {
			return fmt.Errorf("payments rail transfer failed: %s", string(body))
		}
	}
	return nil
}

// ─── Failure notification (MN-20) ───────────────────────────────────────────

// publishFailureEvent publishes a standing_orders.failed event via Dapr
// pub/sub so notification-service can alert the customer with the rail's
// error. Best-effort by design: event loss never blocks the scheduler — the
// durable failure record in Postgres (standing_order_executions +
// standing_orders.failure_reason) remains the source of truth.
func publishFailureEvent(payload map[string]interface{}) {
	daprURL := getEnv("DAPR_URL", "http://localhost:3500")
	pubsub := getEnv("DAPR_PUBSUB", "pubsub")
	url := fmt.Sprintf("%s/v1.0/publish/%s/standing_orders.failed", daprURL, pubsub)
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		log.Printf("[scheduler] WARN build standing_orders.failed event: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		log.Printf("[scheduler] WARN publish standing_orders.failed: %v", err)
		return
	}
	resp.Body.Close()
}

// maxConsecutiveFailures is the auto-pause threshold for standing orders
// (MN-20): after this many consecutive rail failures the order is paused
// instead of retried forever. Default 3.
func maxConsecutiveFailures() int {
	if v := strings.TrimSpace(os.Getenv("STANDING_ORDER_MAX_CONSECUTIVE_FAILURES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 3
}

// ─── Scheduler: real execution engine ───────────────────────────────────────

func startScheduler(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				executeDueStandingOrders()
				executeDueScheduledPayments()
			}
		}
	}()
}

// executeDueStandingOrders atomically CLAIMS each due order (UPDATE ... SET
// status='running' WHERE status='active' ... RETURNING) before executing it.
// Concurrent scheduler instances can never execute the same order twice: the
// claim only succeeds for the instance that flips the row first. Orders left
// in 'running' by a crashed scheduler are reclaimed after a grace period.
// The schedule (next_execution_at) advances ONLY after a confirmed rail
// execution; failures are recorded and retried on the next poll.
type dueOrder struct {
	id, accountID, beneficiaryID, narration, frequency string
	amount                                             float64
	execCount, maxExec                                 int
	endDate                                            sql.NullString
}

func executeDueStandingOrders() {
	if db == nil {
		return
	}
	// Recover orders stuck in 'running' by a crashed/killed scheduler.
	if _, err := db.Exec(`UPDATE standing_orders SET status = 'active', updated_at = NOW()
		WHERE status = 'running' AND updated_at < NOW() - interval '10 minutes'`); err != nil {
		log.Printf("[scheduler] stale-claim recovery failed: %v", err)
	}

	// Atomic claim: only rows still 'active' and due are flipped to 'running'
	// by THIS statement; a concurrent scheduler re-evaluates the predicate
	// after lock wait and skips rows we claimed.
	rows, err := db.Query(`UPDATE standing_orders SET status = 'running', updated_at = NOW()
		WHERE id IN (SELECT id FROM standing_orders
			WHERE status = 'active' AND next_execution_at IS NOT NULL AND next_execution_at <= NOW()
			LIMIT 50)
		RETURNING id, account_id, beneficiary_id, amount, narration, frequency, execution_count, max_executions, end_date`)
	if err != nil {
		log.Printf("[scheduler] due orders claim failed: %v", err)
		return
	}
	var due []dueOrder
	for rows.Next() {
		var o dueOrder
		if err := rows.Scan(&o.id, &o.accountID, &o.beneficiaryID, &o.amount, &o.narration, &o.frequency, &o.execCount, &o.maxExec, &o.endDate); err == nil {
			due = append(due, o)
		}
	}
	rows.Close()

	// GCM-074 (AP-09): execute due orders concurrently (bounded at 8) — 50
	// sequential executions x 20s rail timeout could take ~16min vs the 30s
	// tick. Per-order idempotency refs are unchanged (unique per execution).
	g := new(errgroup.Group)
	g.SetLimit(8)
	for _, o := range due {
		o := o
		g.Go(func() error {
			processDueStandingOrder(o)
			return nil
		})
	}
	_ = g.Wait()
}

// processDueStandingOrder executes one claimed standing order and records the
// outcome. Errors are handled internally (recorded + notified); the schedule
// is advanced only on confirmed execution.
func processDueStandingOrder(o dueOrder) {
	{
		ref := "SO-EXEC-" + o.id + "-" + fmt.Sprint(time.Now().UnixNano())
		execErr := executeTransfer(o.accountID, o.beneficiaryID, o.amount, o.narration, ref)

		execStatus := "executed"
		errText := ""
		if execErr != nil {
			execStatus = "failed"
			errText = execErr.Error()
		}
		if _, err := db.Exec(`INSERT INTO standing_order_executions (order_id, reference, amount, status, error)
			VALUES ($1,$2,$3,$4,$5)`, o.id, ref, o.amount, execStatus, errText); err != nil {
			log.Printf("[scheduler] execution record insert failed for %s: %v", o.id, err)
		}

		if execErr != nil {
			// Failure: release the claim WITHOUT advancing the schedule — the
			// order stays due and is retried on the next poll. The failure is
			// recorded above and on the order row.
			// MN-20: consecutive-failure counter; auto-pause after N failures.
			consec := 0
			if err := db.QueryRow(`UPDATE standing_orders SET
				consecutive_failures = consecutive_failures + 1,
				failure_reason = $2, updated_at = NOW()
				WHERE id = $1 AND status = 'running'
				RETURNING consecutive_failures`,
				o.id, errText).Scan(&consec); err != nil {
				log.Printf("[scheduler] order %s failure counter update failed: %v", o.id, err)
			}
			autoPaused := consec >= maxConsecutiveFailures()
			finalStatus := "active"
			if autoPaused {
				finalStatus = "paused"
			}
			if _, err := db.Exec(`UPDATE standing_orders SET status = $2, updated_at = NOW()
				WHERE id = $1 AND status = 'running'`, o.id, finalStatus); err != nil {
				log.Printf("[scheduler] order %s claim release after failure failed: %v", o.id, err)
			}
			// MN-20: notify via standing_orders.failed (Dapr pub/sub) including
			// the rail's error — failures are no longer invisible.
			publishFailureEvent(map[string]interface{}{
				"orderType":           "standing_order",
				"orderId":             o.id,
				"accountId":           o.accountID,
				"amount":              o.amount,
				"reference":           ref,
				"error":               errText,
				"consecutiveFailures": consec,
				"autoPaused":          autoPaused,
				"failedAt":            time.Now().UTC().Format(time.RFC3339),
			})
			log.Printf("[scheduler] order %s execution FAILED (recorded, schedule NOT advanced, consec=%d, autoPaused=%v): %v",
				o.id, consec, autoPaused, execErr)
			return
		}

		// Confirmed execution: advance the schedule exactly once.
		next := nextExecutionAfter(o.frequency, time.Now())
		o.execCount++
		newStatus := "active"
		if o.maxExec > 0 && o.execCount >= o.maxExec {
			newStatus = "completed"
		}
		if o.endDate.Valid && o.endDate.String != "" {
			if t, err := time.Parse("2006-01-02", o.endDate.String); err == nil && next.After(t) {
				newStatus = "completed"
			}
		}
		if _, err := db.Exec(`UPDATE standing_orders SET
			status = $2, execution_count = $3, last_executed_at = NOW(),
			next_execution_at = $4, failure_reason = '', consecutive_failures = 0,
			updated_at = NOW()
			WHERE id = $1 AND status = 'running'`,
			o.id, newStatus, o.execCount, next); err != nil {
			log.Printf("[scheduler] order update failed for %s (execution DID succeed at rail, ref=%s): %v", o.id, ref, err)
		}
	}
}

// executeDueScheduledPayments atomically claims each due scheduled payment
// (UPDATE ... SET status='running' WHERE status='scheduled' ... RETURNING)
// before executing it, so concurrent schedulers never double-debit. The final
// status is written only after the rail confirms (executed) or rejects
// (failed) the transfer.
type due struct {
	id, accountID, paymentType, reference string
	amount                                float64
}

func executeDueScheduledPayments() {
	if db == nil {
		return
	}
	// Recover payments stuck in 'running' by a crashed/killed scheduler back
	// to 'scheduled' so they are retried.
	if _, err := db.Exec(`UPDATE scheduled_payments SET status = 'scheduled', updated_at = NOW()
		WHERE status = 'running' AND updated_at < NOW() - interval '10 minutes'`); err != nil {
		log.Printf("[scheduler] stale-claim recovery (scheduled payments) failed: %v", err)
	}
	rows, err := db.Query(`UPDATE scheduled_payments SET status = 'running', updated_at = NOW()
		WHERE id IN (SELECT id FROM scheduled_payments
			WHERE status = 'scheduled' AND scheduled_at <= NOW()
			LIMIT 50)
		RETURNING id, account_id, amount, payment_type, reference`)
	if err != nil {
		log.Printf("[scheduler] scheduled payment claim failed: %v", err)
		return
	}
	var payments []due
	for rows.Next() {
		var p due
		if err := rows.Scan(&p.id, &p.accountID, &p.amount, &p.paymentType, &p.reference); err == nil {
			payments = append(payments, p)
		}
	}
	rows.Close()

	// GCM-074 (AP-09): bounded concurrency (8) for due scheduled payments.
	g := new(errgroup.Group)
	g.SetLimit(8)
	for _, p := range payments {
		p := p
		g.Go(func() error {
			processDueScheduledPayment(p)
			return nil
		})
	}
	_ = g.Wait()
}

// processDueScheduledPayment executes one claimed scheduled payment.
func processDueScheduledPayment(p due) {
	{
		err := executeTransfer(p.accountID, "", p.amount, "scheduled payment "+p.id, p.reference)
		status := "executed"
		if err != nil {
			status = "failed"
			log.Printf("[scheduler] scheduled payment %s failed: %v", p.id, err)
			// MN-20: scheduled-payment failures are notified on the same topic.
			publishFailureEvent(map[string]interface{}{
				"orderType":  "scheduled_payment",
				"orderId":    p.id,
				"accountId":  p.accountID,
				"amount":     p.amount,
				"reference":  p.reference,
				"error":      err.Error(),
				"autoPaused": false,
				"failedAt":   time.Now().UTC().Format(time.RFC3339),
			})
		}
		if _, uerr := db.Exec(`UPDATE scheduled_payments SET status = $2, updated_at = NOW() WHERE id = $1 AND status = 'running'`, p.id, status); uerr != nil {
			log.Printf("[scheduler] scheduled payment update failed for %s: %v", p.id, uerr)
		}
	}
}

// ─── Handlers (Postgres-backed) ─────────────────────────────────────────────

func dbUnavailable(w http.ResponseWriter) bool {
	if db != nil {
		return false
	}
	writeJSONSO(w, 503, map[string]string{"error": "database unavailable"})
	return true
}

func handleStandingOrders(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == "GET" {
		if dbUnavailable(w) {
			return
		}
		rows, err := db.QueryContext(r.Context(), `SELECT payload FROM standing_orders ORDER BY created_at DESC LIMIT 200`)
		if err != nil {
			writeJSONSO(w, 500, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()
		var items []json.RawMessage
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err == nil {
				items = append(items, json.RawMessage(p))
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"items": items, "total": len(items)})
		return
	}
	if r.Method == "POST" {
		var so StandingOrder
		json.NewDecoder(r.Body).Decode(&so)
		if so.AccountID == "" {
			writeJSONSO(w, 400, map[string]string{"error": "accountId is required"})
			return
		}
		if so.Amount <= 0 {
			writeJSONSO(w, 400, map[string]string{"error": "amount must be greater than 0"})
			return
		}
		validFreq := map[string]bool{"daily": true, "weekly": true, "biweekly": true, "monthly": true, "quarterly": true, "annually": true}
		if !validFreq[so.Frequency] {
			writeJSONSO(w, 400, map[string]string{"error": "frequency must be: daily, weekly, biweekly, monthly, quarterly, annually"})
			return
		}
		if dbUnavailable(w) {
			return
		}

		so.ID = nextID("SO")
		so.Status = "active"
		so.Currency = "NGN"
		if so.StartDate == "" {
			so.StartDate = time.Now().Format("2006-01-02")
		}
		so.CreatedAt = time.Now()
		so.NextExecutionAt = nextExecutionAfter(so.Frequency, time.Now()).Format(time.RFC3339)

		payload, _ := json.Marshal(so)
		if _, err := db.Exec(`INSERT INTO standing_orders
			(id, account_id, beneficiary_id, amount, narration, frequency, status, execution_count, max_executions, end_date, next_execution_at, payload)
			VALUES ($1,$2,$3,$4,$5,$6,$7,0,$8,NULLIF($9,''),$10,$11)`,
			so.ID, so.AccountID, so.BeneficiaryID, so.Amount, so.Narration, so.Frequency,
			so.Status, so.MaxExecutions, so.EndDate, so.NextExecutionAt, string(payload)); err != nil {
			writeJSONSO(w, 500, map[string]string{"error": "order persist failed: " + err.Error()})
			return
		}
		writeJSONSO(w, 201, so)
		return
	}
	w.WriteHeader(405)
}

// W12-A4B: item-level GET/PUT/DELETE for a single standing order (?id=SO-...).
// Mirrors handleStandingOrders storage patterns (payload JSON column); soft
// DELETE sets status='cancelled' exactly like handlePauseOrder sets 'paused'.
func handleOrderItem(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if dbUnavailable(w) {
		return
	}
	switch r.Method {
	case "GET":
		id := r.URL.Query().Get("id")
		if id == "" {
			writeJSONSO(w, 400, map[string]string{"error": "id query parameter is required"})
			return
		}
		var payload string
		err := db.QueryRowContext(r.Context(), `SELECT payload FROM standing_orders WHERE id = $1`, id).Scan(&payload)
		if err == sql.ErrNoRows {
			writeJSONSO(w, 404, map[string]string{"error": "order not found"})
			return
		}
		if err != nil {
			writeJSONSO(w, 500, map[string]string{"error": err.Error()})
			return
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(payload))
	case "PUT":
		var body struct {
			ID            string  `json:"id"`
			Amount        float64 `json:"amount"`
			Frequency     string  `json:"frequency"`
			EndDate       string  `json:"endDate"`
			Narration     string  `json:"narration"`
			MaxExecutions int     `json:"maxExecutions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
			writeJSONSO(w, 400, map[string]string{"error": "id is required"})
			return
		}
		var payload string
		err := db.QueryRowContext(r.Context(), `SELECT payload FROM standing_orders WHERE id = $1`, body.ID).Scan(&payload)
		if err == sql.ErrNoRows {
			writeJSONSO(w, 404, map[string]string{"error": "order not found"})
			return
		}
		if err != nil {
			writeJSONSO(w, 500, map[string]string{"error": err.Error()})
			return
		}
		var so StandingOrder
		if err := json.Unmarshal([]byte(payload), &so); err != nil {
			writeJSONSO(w, 500, map[string]string{"error": "stored order payload corrupt: " + err.Error()})
			return
		}
		if body.Amount > 0 {
			so.Amount = body.Amount
		}
		if body.Frequency != "" {
			validFreq := map[string]bool{"daily": true, "weekly": true, "biweekly": true, "monthly": true, "quarterly": true, "annually": true}
			if !validFreq[body.Frequency] {
				writeJSONSO(w, 400, map[string]string{"error": "frequency must be: daily, weekly, biweekly, monthly, quarterly, annually"})
				return
			}
			so.Frequency = body.Frequency
			so.NextExecutionAt = nextExecutionAfter(so.Frequency, time.Now()).Format(time.RFC3339)
		}
		if body.EndDate != "" {
			so.EndDate = body.EndDate
		}
		if body.Narration != "" {
			so.Narration = body.Narration
		}
		if body.MaxExecutions > 0 {
			so.MaxExecutions = body.MaxExecutions
		}
		newPayload, _ := json.Marshal(so)
		if _, err := db.ExecContext(r.Context(), `UPDATE standing_orders
			SET amount=$2, frequency=$3, narration=$4, max_executions=$5, end_date=NULLIF($6,''), next_execution_at=$7, payload=$8, updated_at=NOW()
			WHERE id=$1`,
			body.ID, so.Amount, so.Frequency, so.Narration, so.MaxExecutions, so.EndDate, so.NextExecutionAt, string(newPayload)); err != nil {
			writeJSONSO(w, 500, map[string]string{"error": "order update failed: " + err.Error()})
			return
		}
		writeJSONSO(w, 200, so)
	case "DELETE":
		id := r.URL.Query().Get("id")
		if id == "" {
			writeJSONSO(w, 400, map[string]string{"error": "id query parameter is required"})
			return
		}
		res, err := db.ExecContext(r.Context(), `UPDATE standing_orders SET status='cancelled', updated_at=NOW() WHERE id=$1 AND status <> 'cancelled'`, id)
		if err != nil {
			writeJSONSO(w, 500, map[string]string{"error": err.Error()})
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeJSONSO(w, 404, map[string]string{"error": "order not found or already cancelled"})
			return
		}
		writeJSONSO(w, 200, map[string]string{"id": id, "status": "cancelled"})
	default:
		w.WriteHeader(405)
	}
}

func handlePauseOrder(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var body struct {
		OrderID string `json:"orderId"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if dbUnavailable(w) {
		return
	}
	res, err := db.Exec(`UPDATE standing_orders SET status = 'paused', updated_at = NOW() WHERE id = $1 AND status = 'active'`, body.OrderID)
	if err != nil {
		writeJSONSO(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSONSO(w, 400, map[string]string{"error": "order not found or not active"})
		return
	}
	writeJSONSO(w, 200, map[string]string{"id": body.OrderID, "status": "paused"})
}

func handleResumeOrder(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var body struct {
		OrderID string `json:"orderId"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if dbUnavailable(w) {
		return
	}
	res, err := db.Exec(`UPDATE standing_orders SET status = 'active', updated_at = NOW(),
		next_execution_at = COALESCE(next_execution_at, NOW() + interval '1 day') WHERE id = $1 AND status = 'paused'`, body.OrderID)
	if err != nil {
		writeJSONSO(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSONSO(w, 400, map[string]string{"error": "order not found or not paused"})
		return
	}
	writeJSONSO(w, 200, map[string]string{"id": body.OrderID, "status": "active"})
}

func handleMandates(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == "GET" {
		if dbUnavailable(w) {
			return
		}
		rows, err := db.QueryContext(r.Context(), `SELECT payload FROM direct_debit_mandates ORDER BY created_at DESC LIMIT 200`)
		if err != nil {
			writeJSONSO(w, 500, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()
		var items []json.RawMessage
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err == nil {
				items = append(items, json.RawMessage(p))
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"items": items, "total": len(items)})
		return
	}
	if r.Method == "POST" {
		var m DirectDebitMandate
		json.NewDecoder(r.Body).Decode(&m)
		if m.MerchantID == "" || m.CustomerID == "" {
			writeJSONSO(w, 400, map[string]string{"error": "merchantId and customerId are required"})
			return
		}
		if m.MaxAmount <= 0 {
			writeJSONSO(w, 400, map[string]string{"error": "maxAmount must be greater than 0"})
			return
		}
		if dbUnavailable(w) {
			return
		}

		m.ID = nextID("DDM")
		m.Status = "pending_consent"
		m.ConsentRef = nextID("CNS")
		m.MandateRef = nextID("MND")
		m.CreatedAt = time.Now()

		payload, _ := json.Marshal(m)
		if _, err := db.Exec(`INSERT INTO direct_debit_mandates (id, merchant_id, customer_id, account_id, max_amount, status, payload)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			m.ID, m.MerchantID, m.CustomerID, m.AccountID, m.MaxAmount, m.Status, string(payload)); err != nil {
			writeJSONSO(w, 500, map[string]string{"error": "mandate persist failed: " + err.Error()})
			return
		}
		writeJSONSO(w, 201, m)
		return
	}
	w.WriteHeader(405)
}

func handleRevokeMandate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var body struct {
		MandateID string `json:"mandateId"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if dbUnavailable(w) {
		return
	}
	res, err := db.Exec(`UPDATE direct_debit_mandates SET status = 'revoked', updated_at = NOW() WHERE id = $1 AND status <> 'revoked'`, body.MandateID)
	if err != nil {
		writeJSONSO(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSONSO(w, 404, map[string]string{"error": "mandate not found"})
		return
	}
	writeJSONSO(w, 200, map[string]string{"id": body.MandateID, "status": "revoked"})
}

func handleScheduledPayments(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == "GET" {
		if dbUnavailable(w) {
			return
		}
		rows, err := db.QueryContext(r.Context(), `SELECT payload FROM scheduled_payments ORDER BY created_at DESC LIMIT 200`)
		if err != nil {
			writeJSONSO(w, 500, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()
		var items []json.RawMessage
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err == nil {
				items = append(items, json.RawMessage(p))
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"scheduledPayments": items, "total": len(items)})
		return
	}
	if r.Method == "POST" {
		var sp ScheduledPayment
		json.NewDecoder(r.Body).Decode(&sp)
		if sp.AccountID == "" || sp.Amount <= 0 {
			writeJSONSO(w, 400, map[string]string{"error": "accountId and amount > 0 required"})
			return
		}
		if sp.ScheduledAt == "" {
			writeJSONSO(w, 400, map[string]string{"error": "scheduledAt is required (ISO 8601 format)"})
			return
		}
		if _, err := time.Parse(time.RFC3339, sp.ScheduledAt); err != nil {
			writeJSONSO(w, 400, map[string]string{"error": "scheduledAt must be RFC3339"})
			return
		}
		if dbUnavailable(w) {
			return
		}

		sp.ID = nextID("SP")
		sp.Status = "scheduled"
		sp.Reference = nextID("REF")
		sp.CreatedAt = time.Now()

		payload, _ := json.Marshal(sp)
		if _, err := db.Exec(`INSERT INTO scheduled_payments (id, account_id, payment_type, amount, scheduled_at, status, reference, payload)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			sp.ID, sp.AccountID, sp.PaymentType, sp.Amount, sp.ScheduledAt, sp.Status, sp.Reference, string(payload)); err != nil {
			writeJSONSO(w, 500, map[string]string{"error": "scheduled payment persist failed: " + err.Error()})
			return
		}
		writeJSONSO(w, 201, sp)
		return
	}
	w.WriteHeader(405)
}

// listHandler returns real execution records from Postgres.
func listHandler(w http.ResponseWriter, r *http.Request) {
	if dbUnavailable(w) {
		return
	}
	rows, err := db.QueryContext(r.Context(),
		`SELECT order_id, reference, amount, status, error, executed_at FROM standing_order_executions ORDER BY executed_at DESC LIMIT 100`)
	if err != nil {
		writeJSONSO(w, 500, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var orderID, ref, status, errText string
		var amount float64
		var at time.Time
		if err := rows.Scan(&orderID, &ref, &amount, &status, &errText, &at); err == nil {
			items = append(items, map[string]interface{}{
				"orderId": orderID, "reference": ref, "amount": amount,
				"status": status, "error": errText, "executedAt": at,
			})
		}
	}
	writeJSONSO(w, 200, map[string]interface{}{"executions": items, "total": len(items)})
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	pg := "unavailable"
	if db != nil && db.Ping() == nil {
		pg = "connected"
	}
	writeJSONSO(w, 200, map[string]interface{}{
		"service": "standing-orders-go", "status": "healthy",
		"scaffold":   false,
		"deprecated": true,
		"postgres":      pg,
		"payments_rail": map[string]string{"configured": fmt.Sprint(paymentsRailURL() != "")},
		"scheduler":     "real: executes due orders via payments rail every 30s, records executions",
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if db == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "not ready", "error": "database not initialized"})
		return
	}
	if err := db.Ping(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "not ready", "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ready"})
}

var (
	_reqCount uint64
	_errCount uint64
	_bootTime = time.Now()
)

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	reqs := atomic.LoadUint64(&_reqCount)
	errs := atomic.LoadUint64(&_errCount)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# TYPE requests_total counter\nrequests_total{service=\"standing-orders-go\"} %d\n", reqs)
	fmt.Fprintf(w, "# TYPE errors_total counter\nerrors_total{service=\"standing-orders-go\"} %d\n", errs)
	fmt.Fprintf(w, "# TYPE uptime_seconds gauge\nuptime_seconds{service=\"standing-orders-go\"} %.0f\n", time.Since(_bootTime).Seconds())
}

// --- Rate Limiting ---
var _rlTokens int64 = 100
var _rlLastRefill int64 = 0

func rlAllow() bool {
	nowr := time.Now().UnixMilli()
	if nowr-atomic.LoadInt64(&_rlLastRefill) >= 1000 {
		atomic.StoreInt64(&_rlTokens, 100)
		atomic.StoreInt64(&_rlLastRefill, nowr)
	}
	if atomic.AddInt64(&_rlTokens, -1) < 0 {
		atomic.AddInt64(&_rlTokens, 1)
		return false
	}
	return true
}

func rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rlAllow() {
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"rate_limit_exceeded"}`, 429)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ── MIDDLEWARE: JWT Validation (JWKS / RS256) ───────────────────────────────

type jwksCache struct {
	mu      sync.RWMutex
	keys    map[string]*rsa.PublicKey
	updated time.Time
}

var jwtCache = &jwksCache{keys: make(map[string]*rsa.PublicKey)}

func jwtRealmURL() string {
	return getEnv("KEYCLOAK_REALM_URL", "http://keycloak:8080/realms/54bank")
}

func fetchJWKS(realmURL string) {
	resp, err := sharedHTTPClient.Get(realmURL + "/protocol/openid-connect/certs")
	if err != nil {
		log.Printf("[middleware] JWKS fetch failed: %v", err)
		return
	}
	defer resp.Body.Close()
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		log.Printf("[middleware] JWKS decode failed: %v", err)
		return
	}
	jwtCache.mu.Lock()
	defer jwtCache.mu.Unlock()
	for _, k := range jwks.Keys {
		nBytes, _ := base64.RawURLEncoding.DecodeString(k.N)
		eBytes, _ := base64.RawURLEncoding.DecodeString(k.E)
		if len(eBytes) == 0 {
			continue
		}
		var eInt int
		for _, b := range eBytes {
			eInt = eInt<<8 | int(b)
		}
		jwtCache.keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: eInt}
	}
	jwtCache.updated = time.Now()
	log.Printf("[middleware] JWKS refreshed: %d keys", len(jwtCache.keys))
}

func startJWKSRefresh() {
	go fetchJWKS(jwtRealmURL())
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			fetchJWKS(jwtRealmURL())
		}
	}()
}

// jwtAuthMiddleware validates Bearer tokens against the Keycloak JWKS endpoint
// (RS256 signature + expiry). Fail-closed: no token accepted on structure alone.
func jwtAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" || p == "/readyz" || p == "/livez" || p == "/metrics" || p == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"unauthorized","service":"standing-orders-go"}`)
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":"malformed token","service":"standing-orders-go"}`)
			return
		}
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			http.Error(w, `{"error":"invalid token header"}`, http.StatusUnauthorized)
			return
		}
		var header struct {
			Kid string `json:"kid"`
			Alg string `json:"alg"`
		}
		json.Unmarshal(headerBytes, &header)
		if header.Alg != "RS256" {
			http.Error(w, `{"error":"unsupported token algorithm"}`, http.StatusUnauthorized)
			return
		}

		jwtCache.mu.RLock()
		pub, ok := jwtCache.keys[header.Kid]
		jwtCache.mu.RUnlock()
		if !ok {
			fetchJWKS(jwtRealmURL())
			jwtCache.mu.RLock()
			pub, ok = jwtCache.keys[header.Kid]
			jwtCache.mu.RUnlock()
			if !ok {
				http.Error(w, `{"error":"unknown signing key"}`, http.StatusUnauthorized)
				return
			}
		}

		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			http.Error(w, `{"error":"invalid signature encoding"}`, http.StatusUnauthorized)
			return
		}
		hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sigBytes); err != nil {
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}

		claimsBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]interface{}
		json.Unmarshal(claimsBytes, &claims)
		exp, ok := claims["exp"].(float64)
		if !ok {
			http.Error(w, `{"error":"token missing exp claim"}`, http.StatusUnauthorized)
			return
		}
		if time.Now().Unix() >= int64(exp) {
			http.Error(w, `{"error":"token expired"}`, http.StatusUnauthorized)
			return
		}
		if sub, ok := claims["sub"].(string); ok {
			r.Header.Set("X-User-Id", sub)
		}
		if tenant := tenantFromClaims(claims); tenant != "" {
			r.Header.Set("X-Tenant-ID", tenant)
		} else {
			r.Header.Del("X-Tenant-ID")
		}
		ctx := context.WithValue(r.Context(), "jwt_claims", claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// R3-NEW-6: no wildcard origin — echo the request Origin only when it is
		// on the CORS_ALLOWED_ORIGINS allowlist (comma-separated; restrictive default).
		allowedOrigins := os.Getenv("CORS_ALLOWED_ORIGINS")
		if allowedOrigins == "" {
			allowedOrigins = "https://dashboard.54bank.ng"
		}
		origin := r.Header.Get("Origin")
		for _, allowed := range strings.Split(allowedOrigins, ",") {
			if strings.TrimSpace(allowed) == origin && origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// CORS is handled by APISIX gateway

func initSchema() {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS standing_orders (
			id VARCHAR(64) PRIMARY KEY,
			account_id VARCHAR(64) NOT NULL,
			beneficiary_id VARCHAR(64),
			amount NUMERIC(18,2) NOT NULL,
			narration VARCHAR(500),
			frequency VARCHAR(16) NOT NULL,
			status VARCHAR(16) NOT NULL DEFAULT 'active',
			execution_count INT NOT NULL DEFAULT 0,
			max_executions INT NOT NULL DEFAULT 0,
			end_date VARCHAR(16),
			next_execution_at TIMESTAMPTZ,
			last_executed_at TIMESTAMPTZ,
			failure_reason TEXT,
			payload JSONB,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		// MN-20: consecutive-failure counter for auto-pause (expand-migrate;
		// existing rows default to 0).
		`ALTER TABLE standing_orders ADD COLUMN IF NOT EXISTS consecutive_failures INT NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS standing_order_executions (
			id BIGSERIAL PRIMARY KEY,
			order_id VARCHAR(64) NOT NULL,
			reference VARCHAR(96),
			amount NUMERIC(18,2),
			status VARCHAR(16) NOT NULL,
			error TEXT,
			executed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS direct_debit_mandates (
			id VARCHAR(64) PRIMARY KEY,
			merchant_id VARCHAR(64),
			customer_id VARCHAR(64),
			account_id VARCHAR(64),
			max_amount NUMERIC(18,2),
			status VARCHAR(24) NOT NULL,
			payload JSONB,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS scheduled_payments (
			id VARCHAR(64) PRIMARY KEY,
			account_id VARCHAR(64) NOT NULL,
			payment_type VARCHAR(32),
			amount NUMERIC(18,2) NOT NULL,
			scheduled_at TIMESTAMPTZ NOT NULL,
			status VARCHAR(16) NOT NULL DEFAULT 'scheduled',
			reference VARCHAR(96),
			payload JSONB,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_standing_orders_due ON standing_orders(status, next_execution_at)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			log.Fatalf("schema init failed: %v", err)
		}
	}
}

// tenantFromClaims derives the tenant ONLY from verified token claims — never
// from caller-supplied headers or parameters.
func tenantFromClaims(claims map[string]interface{}) string {
	for _, k := range []string{"tenant_id", "tenantId", "tenant"} {
		if s, ok := claims[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8115"
	}

	shutdown, oerr := otelkit.Init(context.Background(), "standing-orders-go")
	if oerr != nil {
		log.Fatalf("otelkit init: %v", oerr)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := shutdown(sctx); serr != nil {
			log.Printf("otelkit shutdown: %v", serr)
		}
	}()
	// DATABASE_URL is REQUIRED — no credential-bearing default. Fail fast at startup.
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatalf("[standing-orders-go] DATABASE_URL env var is required; refusing to start with default database credentials")
	}
	var err error
	db, err = otelkit.OpenSQLDB("postgres", dsn)
	if err != nil {
		log.Fatalf("database connection failed: %v", err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		log.Fatalf("database ping failed: %v — refusing to run standing orders without durable storage", err)
	}
	initSchema()

	startJWKSRefresh()
	schedCtx, stopSched := context.WithCancel(context.Background())
	defer stopSched()
	startScheduler(schedCtx)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"status": "alive"})
	})
	mux.HandleFunc("/metrics", metricsHandler)
	mux.HandleFunc("/v1/standing-orders", permifyAuthzGuard("standing_orders", "manage", handleStandingOrders))
	mux.HandleFunc("/v1/standing-orders/pause", permifyAuthzGuard("standing_orders", "pause", handlePauseOrder))
	mux.HandleFunc("/v1/standing-orders/resume", permifyAuthzGuard("standing_orders", "resume", handleResumeOrder))
	mux.HandleFunc("/v1/standing-orders/executions", permifyAuthzGuard("standing_orders", "manage", listHandler))
	mux.HandleFunc("/v1/mandates", permifyAuthzGuard("standing_orders", "manage", handleMandates))
	mux.HandleFunc("/v1/mandates/revoke", permifyAuthzGuard("standing_orders", "revoke", handleRevokeMandate))
	mux.HandleFunc("/v1/scheduled-payments", permifyAuthzGuard("standing_orders", "manage", handleScheduledPayments))
	// W12-A4B: item-level operations for UI scheduled-payment screens
	// (GET/PUT/DELETE /payment-processing/scheduled-payments/{id} had no
	// backend anywhere; collection + pause/resume already existed here).
	mux.HandleFunc("/v1/standing-orders/order", handleOrderItem)
	registerMissingRoutes(mux)

	handler := corsMiddleware(jwtAuthMiddleware(rateLimitMiddleware(mux))) // CORS is handled by APISIX gateway
	log.Printf("Standing Orders Service starting on :%s", port)
	log.Fatal((&http.Server{Addr: ":" + port, Handler: otelkit.HTTPMiddleware(handler), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}).ListenAndServe())
}
