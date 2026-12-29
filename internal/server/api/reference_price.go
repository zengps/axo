package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
)

func RegisterReferencePrices(admin *gin.RouterGroup, service *biz.ReferencePriceService) {
	group := admin.Group("/axo/model-prices", routingGroupsOwner, middleware.WithGzip())
	group.GET("", func(c *gin.Context) {
		c.JSON(http.StatusOK, service.Snapshot())
	})
	group.PUT("", func(c *gin.Context) {
		var input struct {
			Interval *int `json:"interval_hours"`
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
		if err := c.ShouldBindJSON(&input); err != nil || input.Interval == nil || *input.Interval < 0 || *input.Interval > 168 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "interval_hours must be an integer from 0 to 168"})
			return
		}
		view, err := service.SetInterval(c.Request.Context(), *input.Interval)
		writeReferencePriceResult(c, view, err, http.StatusInternalServerError, "could not save the refresh interval")
	})
	group.PUT("/snapshot", func(c *gin.Context) {
		var input biz.ReferencePriceSnapshot
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<20)
		if err := c.ShouldBindJSON(&input); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reference model price snapshot"})
			return
		}
		view, err := service.ImportReferencePriceSnapshot(c.Request.Context(), input)
		if errors.Is(err, biz.ErrInvalidReferencePriceSnapshot) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		writeReferencePriceResult(c, view, err, http.StatusInternalServerError, "could not install the reference price snapshot")
	})
	group.POST("/refresh", func(c *gin.Context) {
		view, err := service.Refresh(c.Request.Context())
		writeReferencePriceResult(c, view, err, http.StatusBadGateway, "could not refresh the reference catalog; previous prices were kept")
	})
}

func writeReferencePriceResult(c *gin.Context, view biz.ReferencePriceSnapshot, err error, status int, message string) {
	if err == nil {
		c.JSON(http.StatusOK, view)
		return
	}
	if errors.Is(err, biz.ErrReferencePriceBusy) {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	log.Warn(c.Request.Context(), message, log.Cause(err))
	c.JSON(status, gin.H{"error": message})
}
