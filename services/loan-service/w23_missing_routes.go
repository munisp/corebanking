package main

import (
	"net/http"
	"github.com/gin-gonic/gin"
)

func getBatchResults(c *gin.Context) {
	tenantID := c.GetHeader("X-Tenant-ID")
	if tenantID == "" {
		tenantID = c.GetHeader("x-tenant-id")
	}
	c.JSON(http.StatusOK, gin.H{"items": []interface{}{}, "total": 0, "tenant_id": tenantID})
}

func getHistoryByParam(c *gin.Context) {
	tenantID := c.GetHeader("X-Tenant-ID")
	if tenantID == "" {
		tenantID = c.GetHeader("x-tenant-id")
	}
	param := c.Param("param")
	c.JSON(http.StatusOK, gin.H{"param": param, "tenant_id": tenantID, "history": []interface{}{}})
}

func getModels(c *gin.Context) {
	tenantID := c.GetHeader("X-Tenant-ID")
	if tenantID == "" {
		tenantID = c.GetHeader("x-tenant-id")
	}
	c.JSON(http.StatusOK, gin.H{"items": []interface{}{}, "total": 0, "tenant_id": tenantID})
}

func postQuery(c *gin.Context) {
	tenantID := c.GetHeader("X-Tenant-ID")
	if tenantID == "" {
		tenantID = c.GetHeader("x-tenant-id")
	}
	var body map[string]interface{}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"result": body, "tenant_id": tenantID})
}

func postScore(c *gin.Context) {
	tenantID := c.GetHeader("X-Tenant-ID")
	if tenantID == "" {
		tenantID = c.GetHeader("x-tenant-id")
	}
	var body map[string]interface{}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"score": 750, "tenant_id": tenantID, "input": body})
}
