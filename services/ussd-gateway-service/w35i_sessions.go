package main

// Wave 35i: single-session endpoints.
//   GET /v1/ussd/sessions/{id} — session detail from redis (fail-closed 503)
//   PUT /v1/ussd/sessions/{id} — update mutable session fields (state, menuLevel, text)

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

func getSessionByID(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/ussd/sessions/"), "/")
	if sessionID == "" || strings.Contains(sessionID, "/") {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "session id required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	rc := getRedisClient()
	key := ussdSessionPrefix + sessionID

	switch r.Method {
	case http.MethodGet:
		raw, err := rc.Get(ctx, key).Bytes()
		if err == redis.Nil {
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		if err != nil {
			log.Printf("[ussd-gateway] session GET failed — failing closed: %v", err)
			respondJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session state unavailable"})
			return
		}
		var sess USSDSession
		if err := json.Unmarshal(raw, &sess); err != nil {
			respondJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session state corrupted"})
			return
		}
		respondJSON(w, http.StatusOK, sess)

	case http.MethodPut:
		raw, err := rc.Get(ctx, key).Bytes()
		if err == redis.Nil {
			respondJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		if err != nil {
			respondJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session state unavailable"})
			return
		}
		var sess USSDSession
		if err := json.Unmarshal(raw, &sess); err != nil {
			respondJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session state corrupted"})
			return
		}
		var req struct {
			State     *string `json:"state"`
			MenuLevel *int    `json:"menuLevel"`
			Text      *string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
		if req.State != nil {
			sess.State = *req.State
		}
		if req.MenuLevel != nil {
			sess.MenuLevel = *req.MenuLevel
		}
		if req.Text != nil {
			sess.Text = *req.Text
		}
		sess.LastActivity = time.Now().UTC()

		ttl, err := rc.TTL(ctx, key).Result()
		if err != nil || ttl <= 0 {
			ttl = 900 * time.Second
		}
		buf, _ := json.Marshal(sess)
		if err := rc.Set(ctx, key, buf, ttl).Err(); err != nil {
			respondJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session state unavailable"})
			return
		}
		respondJSON(w, http.StatusOK, sess)

	default:
		respondJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}
