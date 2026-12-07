package main

// Wave 35i: frontend contract endpoints
//   GET  /api/v1/escrow/{id}        — escrow account detail (alias of /v1/accounts/{id})
//   POST /api/v1/escrow/{id}/cancel — cancel an open escrow account

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func handleW35iEscrow(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/escrow/"), "/")
	parts := strings.Split(rest, "/")
	if parts[0] == "" {
		respondJSON(w, 404, map[string]string{"error": "escrow id required"})
		return
	}
	accountID, err := strconv.Atoi(parts[0])
	if err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid escrow id"})
		return
	}

	if len(parts) == 2 && parts[1] == "cancel" && r.Method == http.MethodPost {
		handleW35iEscrowCancel(w, r, accountID)
		return
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		handleW35iEscrowGet(w, r, accountID)
		return
	}
	respondJSON(w, 405, map[string]string{"error": "unsupported method/path"})
}

func handleW35iEscrowGet(w http.ResponseWriter, r *http.Request, accountID int) {
	tid := tenantID(r)
	var ref, partyA, partyB, currency, status string
	var balanceKobo int64
	var createdAt time.Time
	err := db.QueryRow(`
		SELECT account_ref, party_a_id, party_b_id, balance_kobo, currency, status, created_at
		FROM escrow_accounts
		WHERE id = $1 AND tenant_id = $2`, accountID, tid).Scan(
		&ref, &partyA, &partyB, &balanceKobo, &currency, &status, &createdAt)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "escrow account not found"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}

	var heldKobo sql.NullInt64
	_ = db.QueryRow(`
		SELECT COALESCE(SUM(amount_kobo),0)
		FROM holds
		WHERE account_id = $1 AND status = 'active'`, accountID).Scan(&heldKobo)

	respondJSON(w, 200, map[string]interface{}{
		"id": accountID, "accountRef": ref, "partyAId": partyA, "partyBId": partyB,
		"balanceKobo": balanceKobo, "heldKobo": heldKobo.Int64,
		"availableKobo": balanceKobo - heldKobo.Int64,
		"currency": currency, "status": status, "createdAt": createdAt,
	})
}

func handleW35iEscrowCancel(w http.ResponseWriter, r *http.Request, accountID int) {
	tid := tenantID(r)
	var status string
	err := db.QueryRow(`
		UPDATE escrow_accounts
		SET status = 'closed', updated_at = NOW()
		WHERE id = $1 AND tenant_id = $2 AND status = 'active'
		RETURNING status`, accountID, tid).Scan(&status)
	if err == sql.ErrNoRows {
		var exists bool
		if qerr := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM escrow_accounts WHERE id = $1 AND tenant_id = $2)`,
			accountID, tid).Scan(&exists); qerr != nil {
			failClosed(w, qerr)
			return
		}
		if !exists {
			respondJSON(w, 404, map[string]string{"error": "escrow account not found"})
			return
		}
		respondJSON(w, 409, map[string]string{"error": "escrow account cannot be cancelled from its current status (only active accounts can be cancelled/closed)"})
		return
	}
	if err != nil {
		failClosed(w, err)
		return
	}
	respondJSON(w, 200, map[string]interface{}{"id": accountID, "status": status})
}
