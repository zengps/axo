package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

// JSONError returns a JSON error response and adds the error to gin context for access logging.
func JSONError(c *gin.Context, status int, err error) {
	_ = c.Error(err)
	c.JSON(status, objects.ErrorResponse{
		Error: objects.Error{
			Type:    http.StatusText(status),
			Message: err.Error(),
		},
	})
}

func writeVideoTaskError(c *gin.Context, err error) {
	if !managedCaller(c.Request.Context()) {
		JSONError(c, http.StatusInternalServerError, err)
		return
	}
	if errors.Is(err, biz.ErrManagedRouteDenied) {
		JSONError(c, http.StatusNotFound, errors.New("Video task does not exist or is not available"))
		return
	}
	_ = c.Error(err)
	JSONError(c, http.StatusBadGateway, errors.New(biz.DefaultUpstreamErrorMessage))
}
