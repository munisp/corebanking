// sharia_bridge.go — proxy helpers to sharia-governance-go
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"

	"github.com/gin-gonic/gin"
)

func shariaBaseURL() string {
	if u := os.Getenv("SHARIA_GOVERNANCE_URL"); u != "" {
		return u
	}
	return "http://localhost:9613"
}

func shariaProxyPOST(c *gin.Context, path string, body interface{}) {
	url := shariaBaseURL() + path
	jsonBody, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(c.Request.Context(), "POST", url, bytes.NewReader(jsonBody))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "proxy_request_failed"})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", c.GetHeader("Authorization"))
	req.Header.Set("X-Tenant-ID", c.GetHeader("X-Tenant-ID"))
	if ik := c.GetHeader("Idempotency-Key"); ik != "" {
		req.Header.Set("Idempotency-Key", ik)
	}
	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sharia_governance_unavailable"})
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	c.Data(resp.StatusCode, "application/json", respBody)
}

func shariaProxyGET(c *gin.Context, path string) {
	url := shariaBaseURL() + path
	req, err := http.NewRequestWithContext(c.Request.Context(), "GET", url, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "proxy_request_failed"})
		return
	}
	req.Header.Set("Authorization", c.GetHeader("Authorization"))
	req.Header.Set("X-Tenant-ID", c.GetHeader("X-Tenant-ID"))
	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sharia_governance_unavailable"})
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	c.Data(resp.StatusCode, "application/json", respBody)
}

// ── Fatwa submit on product creation ──

type fatwaSubmitRequest struct {
	Title       string   `json:"title"`
	Description string   `json:"description"`
	SubmittedBy string   `json:"submitted_by"`
	ScholarIDs  []string `json:"scholar_ids,omitempty"`
}

func submitFatwaOnProduct(c *gin.Context) {
	var req fatwaSubmitRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON"})
		return
	}
	if req.Title == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "title required"})
		return
	}
	shariaProxyPOST(c, "/api/v1/fatwas", req)
}

// ── AAOIFI posting proxy ──

type aaoifiPostingRequest struct {
	PostingType string      `json:"posting_type"`
	Reference   string      `json:"reference"`
	Currency    string      `json:"currency"`
	Legs        []gin.H     `json:"legs"`
}

func proxyAAOIFIPosting(c *gin.Context) {
	var req map[string]interface{}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON"})
		return
	}
	postingType := c.Param("type")
	var path string
	switch postingType {
	case "commodity-murabaha":
		path = "/api/v1/aaoifi/postings/commodity-murabaha"
	case "ijara-rental":
		path = "/api/v1/aaoifi/postings/ijara-rental"
	case "mudaraba-profit":
		path = "/api/v1/aaoifi/postings/mudaraba-profit"
	default:
		path = "/api/v1/aaoifi/postings"
	}
	shariaProxyPOST(c, path, req)
}

// ── Zakat compute proxy ──

type zakatComputeRequest struct {
	AccountID          string `json:"account_id"`
	EligibleAssetsKobo int64  `json:"eligible_assets_kobo"`
	LiabilitiesKobo    int64  `json:"liabilities_kobo"`
	HawlStart          string `json:"hawl_start"`
	HawlEnd            string `json:"hawl_end"`
}

func proxyZakatCompute(c *gin.Context) {
	var req zakatComputeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON"})
		return
	}
	shariaProxyPOST(c, "/api/v1/zakat/compute", req)
}

// ── Non-compliance detect proxy ──

type nonComplianceDetectRequest struct {
	TransactionRef string `json:"transaction_ref"`
	AmountKobo     int64  `json:"amount_kobo"`
	Currency       string `json:"currency"`
	RuleID         string `json:"rule_id"`
}

func proxyNonComplianceDetect(c *gin.Context) {
	var req nonComplianceDetectRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON"})
		return
	}
	shariaProxyPOST(c, "/api/v1/noncompliance/detect", req)
}

// ── Direct pass-through helpers ──

func proxyShariaGet(c *gin.Context) {
	path := c.Param("proxyPath")
	shariaProxyGET(c, "/api/v1/"+path+"?"+c.Request.URL.RawQuery)
}

func proxyShariaPost(c *gin.Context) {
	path := c.Param("proxyPath")
	var body map[string]interface{}
	_ = c.ShouldBindJSON(&body)
	shariaProxyPOST(c, "/api/v1/"+path, body)
}

// Triggered after product creation to auto-submit fatwa
func autoSubmitFatwaOnProductCreated(productType, productID, tenantID, authHeader string) {
	url := shariaBaseURL() + "/api/v1/fatwas"
	reqBody := fatwaSubmitRequest{
		Title:       fmt.Sprintf("Fatwa request for %s product %s", productType, productID),
		Description: fmt.Sprintf("Automated fatwa submission for newly created %s product %s", productType, productID),
		SubmittedBy: "islamic-banking-service",
	}
	jsonBody, _ := json.Marshal(reqBody)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(jsonBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("X-Tenant-ID", tenantID)
	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		log.Printf("[sharia-bridge] auto fatwa submit failed for %s %s: %v", productType, productID, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		log.Printf("[sharia-bridge] auto fatwa submitted for %s %s", productType, productID)
	} else {
		bodyBytes, _ := io.ReadAll(resp.Body)
		log.Printf("[sharia-bridge] auto fatwa submit rejected for %s %s: %d %s", productType, productID, resp.StatusCode, string(bodyBytes))
	}
}
