package main

import "net/http"

// registerMissingRoutes registers W23 FTA missing routes.
// For trade-finance-go, the missing routes are already handled inline in main.go (W23-FMA2 block).
func registerMissingRoutes(mux *http.ServeMux) {
	// Routes already registered in main.go W23-FMA2 block
}
