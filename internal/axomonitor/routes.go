package axomonitor

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
)

// RegisterRoutes mounts owner-only JSON endpoints below an already JWT-protected
// /admin/axo/monitor group. It never registers an unauthenticated probe surface.
func RegisterRoutes(group *gin.RouterGroup, service *Service) {
	group.Use(func(c *gin.Context) {
		user, ok := contexts.GetUser(c.Request.Context())
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		if !user.IsOwner {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "monitor requires the system owner"})
			return
		}
		c.Next()
	})
	group.GET("/targets", func(c *gin.Context) {
		catalog, err := service.Catalog(c.Request.Context())
		respond(c, catalog, err)
	})
	group.GET("/channel-health", func(c *gin.Context) {
		respond(c, service.store.latestChannelHealth(time.Now()), nil)
	})
	group.GET("/tasks", func(c *gin.Context) {
		views, err := service.List(c.Request.Context())
		respond(c, views, err)
	})
	group.GET("/tasks/:id", func(c *gin.Context) {
		view, err := service.view(c.Request.Context(), c.Param("id"))
		respond(c, view, err)
	})
	group.POST("/tasks", func(c *gin.Context) { saveTask(c, service, "") })
	group.PUT("/tasks/:id", func(c *gin.Context) { saveTask(c, service, c.Param("id")) })
	group.PUT("/tasks/:id/schedule", func(c *gin.Context) {
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&input); err != nil || input.Enabled == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "enabled must be a boolean"})
			return
		}
		id := c.Param("id")
		if err := service.setSchedule(c.Request.Context(), id, *input.Enabled); err != nil {
			respond(c, nil, err)
			return
		}
		view, err := service.view(c.Request.Context(), id)
		respond(c, view, err)
	})
	group.DELETE("/tasks/:id", func(c *gin.Context) {
		respond(c, gin.H{"deleted": true}, service.Delete(c.Param("id")))
	})
	group.POST("/tasks/:id/run", func(c *gin.Context) {
		var input RunInput
		if err := c.ShouldBindJSON(&input); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		sample, err := service.Run(c.Request.Context(), c.Param("id"), input)
		respond(c, sample, err)
	})
	group.GET("/tasks/:id/history", func(c *gin.Context) {
		offset, err := queryInt(c, "offset", 0, 0, 1000000)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		limit, err := queryInt(c, "limit", 200, 1, 500)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		var target *Target
		if c.Query("channel_id") != "" || c.Query("model") != "" || c.Query("credential_id") != "" {
			id, err := queryInt(c, "channel_id", 0, 1, int(^uint(0)>>1))
			if err != nil || c.Query("model") == "" || c.Query("credential_id") == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "history target requires channel_id, model and credential_id"})
				return
			}
			target = &Target{ChannelID: id, Model: c.Query("model"), CredentialID: c.Query("credential_id")}
		}
		page, err := service.History(c.Param("id"), target, offset, limit)
		respond(c, page, err)
	})
}

func saveTask(c *gin.Context, service *Service, id string) {
	var input TaskInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	view, err := service.saveWithOptions(c.Request.Context(), id, input, true)
	respond(c, view, err)
}

func queryInt(c *gin.Context, key string, fallback, minimum, maximum int) (int, error) {
	value := c.Query(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < minimum || parsed > maximum {
		return 0, fmt.Errorf("invalid %s", key)
	}
	return parsed, nil
}

func respond(c *gin.Context, data any, err error) {
	if err == nil {
		c.JSON(http.StatusOK, data)
		return
	}
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrBusy), errors.Is(err, ErrQuestionBankConflict):
		status = http.StatusConflict
	case errors.Is(err, ErrClosed):
		status = http.StatusServiceUnavailable
	}
	log.Warn(c.Request.Context(), "monitor API failed", log.Cause(err))
	c.JSON(status, gin.H{"error": err.Error()})
}
