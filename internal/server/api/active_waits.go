package api

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

// RegisterActiveWaitRoutes installs the owner-only active hold registry API.
// The parent server mounts this on the authenticated /admin group.
func RegisterActiveWaitRoutes(r gin.IRouter) {
	r.GET("/system/active-waits", listActiveWaits)
	r.POST("/system/active-waits/:id/cancel", cancelActiveWait)
	r.GET("/system/request-activity", listRequestActivity)
}

func requireWaitOwner(c *gin.Context) bool {
	user, ok := contexts.GetUser(c.Request.Context())
	if !ok || user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return false
	}
	if !user.IsOwner {
		c.JSON(http.StatusForbidden, gin.H{"error": "owner access required"})
		return false
	}
	return true
}

func listActiveWaits(c *gin.Context) {
	if !requireWaitOwner(c) {
		return
	}
	waits := orchestrator.ListActiveWaits()
	if waits == nil {
		waits = []orchestrator.ActiveWait{}
	}
	c.JSON(http.StatusOK, gin.H{"waits": waits})
}

func cancelActiveWait(c *gin.Context) {
	if !requireWaitOwner(c) {
		return
	}
	if !orchestrator.CancelActiveWait(c.Param("id")) {
		c.JSON(http.StatusNotFound, gin.H{"error": "active wait not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"canceled": true})
}

func listRequestActivity(c *gin.Context) {
	if !requireWaitOwner(c) {
		return
	}
	projectID, ok := contexts.GetProjectID(c.Request.Context())
	if !ok || projectID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid project scope is required"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, orchestrator.RequestActivity(projectID))
}
