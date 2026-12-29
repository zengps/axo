package middleware

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/objects"
)
// AbortWithError aborts the request with a JSON error response and adds the error to gin context for access logging.
func AbortWithError(c *gin.Context, status int, err error) {
	_ = c.Error(err)
	c.AbortWithStatusJSON(status, objects.ErrorResponse{
		Error: objects.Error{
			Type:    http.StatusText(status),
			Message: err.Error(),
		},
	})
}

// AbortTransportFailure never serializes a protocol/application error. Once
// headers are committed only net/http can end the response truthfully (HTTP/1
// truncated body or HTTP/2 reset); Recovery must pass its sentinel through.
func AbortTransportFailure(c *gin.Context, status int) {
	if c.Writer.Written() {
		panic(http.ErrAbortHandler)
	}
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(10 * time.Second))
	header := c.Writer.Header()
	header.Del("Content-Type")
	header.Del("Content-Encoding")
	header.Set("Content-Length", "0")
	header.Set("X-Should-Retry", "false")
	c.AbortWithStatus(status)
}
