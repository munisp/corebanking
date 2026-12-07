package main

// Wave 35i: PG-backed banking command registry (replaces the hardcoded GET
// list) + PUT /v1/telegram/commands/{id} for command administration.

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"github.com/gorilla/mux"
)

var w35iTGCommandSeeds = []struct {
	Command     string
	Description string
}{
	{"/balance", "Check account balance"},
	{"/transfer", "Transfer funds"},
	{"/statement", "Mini statement"},
	{"/airtime", "Buy airtime"},
	{"/bills", "Pay bills"},
	{"/help", "Show commands"},
}

func ensureW35iTGCommandSchema() {
	if srv.db == nil {
		return
	}
	if _, err := srv.db.Exec(`CREATE TABLE IF NOT EXISTS telegram_commands (
		command TEXT PRIMARY KEY,
		description TEXT NOT NULL DEFAULT '',
		enabled BOOLEAN NOT NULL DEFAULT TRUE,
		tenant_id TEXT NOT NULL DEFAULT '',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Printf("[telegram-service] telegram_commands DDL failed: %v", err)
		return
	}
	for _, s := range w35iTGCommandSeeds {
		_, _ = srv.db.Exec(`INSERT INTO telegram_commands (command, description)
			VALUES ($1, $2) ON CONFLICT (command) DO NOTHING`, s.Command, s.Description)
	}
}

// w35iCommands lists the command registry from Postgres (fail-closed).
func w35iCommands(w http.ResponseWriter, _ *http.Request) {
	if srv.db == nil {
		storeUnavailableTG(w)
		return
	}
	rows, err := srv.db.Query(`SELECT command, description, enabled FROM telegram_commands ORDER BY command`)
	if err != nil {
		log.Printf("[telegram-service] commands query failed: %v", err)
		storeUnavailableTG(w)
		return
	}
	defer rows.Close()
	cmds := []map[string]interface{}{}
	for rows.Next() {
		var cmd, desc string
		var enabled bool
		if err := rows.Scan(&cmd, &desc, &enabled); err != nil {
			storeUnavailableTG(w)
			return
		}
		cmds = append(cmds, map[string]interface{}{"command": cmd, "description": desc, "enabled": enabled})
	}
	respondJSON(w, 200, map[string]interface{}{"commands": cmds, "total": len(cmds)})
}

// w35iUpdateCommand handles PUT /v1/telegram/commands/{id}.
func w35iUpdateCommand(w http.ResponseWriter, r *http.Request) {
	if srv.db == nil {
		storeUnavailableTG(w)
		return
	}
	id := mux.Vars(r)["id"]
	if id != "" && !strings.HasPrefix(id, "/") {
		id = "/" + id
	}
	var req struct {
		Description *string `json:"description"`
		Enabled     *bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, 400, map[string]string{"error": "invalid JSON body"})
		return
	}
	if req.Description == nil && req.Enabled == nil {
		respondJSON(w, 422, map[string]string{"error": "description or enabled is required"})
		return
	}

	var desc string
	var enabled bool
	err := srv.db.QueryRow(`SELECT description, enabled FROM telegram_commands WHERE command = $1`, id).Scan(&desc, &enabled)
	if err == sql.ErrNoRows {
		respondJSON(w, 404, map[string]string{"error": "command not found"})
		return
	}
	if err != nil {
		storeUnavailableTG(w)
		return
	}
	if req.Description != nil {
		desc = *req.Description
	}
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	if _, err := srv.db.Exec(`UPDATE telegram_commands SET description = $2, enabled = $3, updated_at = NOW() WHERE command = $1`,
		id, desc, enabled); err != nil {
		storeUnavailableTG(w)
		return
	}
	respondJSON(w, 200, map[string]interface{}{"command": id, "description": desc, "enabled": enabled})
}

func registerW35iTGRoutes(r *mux.Router) {
	r.HandleFunc("/v1/telegram/commands/{id}", permifyAuthzGuard("payment_order", "manage", w35iUpdateCommand)).Methods("PUT")
}
