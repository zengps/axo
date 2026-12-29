package middleware

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/log"
)

func WithTimeout(ts time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), ts)
		defer cancel()

		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// WithConditionalTimeout applies the normal request timeout unless bypass returns true
// after authentication middleware has populated the request context. It preserves
// client cancellation; bypassing only removes the gateway deadline.
func WithConditionalTimeout(ts time.Duration, bypass func(context.Context, string) bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if bypass != nil && bypass(c.Request.Context(), c.Request.URL.Path) {
			c.Next()
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), ts)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// WithRequestHold installs the logical POST request's lifetime after auth,
// before reading its body. Presence alone must not change body ownership.
func WithRequestHold(begin func(context.Context, string) (context.Context, func()), hasWindow func(context.Context) bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost {
			c.Next()
			return
		}
		ctx, cleanup := begin(c.Request.Context(), c.Request.URL.Path)
		if cleanup == nil {
			c.Next()
			return
		}
		defer cleanup()
		c.Request = c.Request.WithContext(ctx)
		if hasWindow(ctx) {
			// Hold requests manage their own pre-output deadline and SSE streams
			// set per-flush write deadlines. Clear the server-level WriteTimeout
			// so a hold that waits out the full window can still write its final
			// 504 + X-Should-Retry: false instead of having net/http drop TCP.
			_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Time{})
			if body := c.Request.Body; body != nil && body != http.NoBody {
				// Capture the original body: compatibility/trace middleware can replace it.
				defer interruptRequestBody(ctx, c.Writer, body)()
			}
		}
		c.Next()
	}
}

func interruptRequestBody(ctx context.Context, writer http.ResponseWriter, body io.ReadCloser) func() {
	controller := http.NewResponseController(writer)
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(finished)
		defer func() {
			if cause := recover(); cause != nil {
				log.Error(ctx, "panic interrupting canceled request body", log.Any("panic", cause))
			}
		}()
		// HTTP/1 body.Close waits for an active Read's lock. Expire the transport
		// read first; Close alone cannot interrupt a stalled client upload.
		// Custom bodies/recorders may not support deadlines, but still support Close.
		_ = controller.SetReadDeadline(time.Now())
		_ = body.Close()
	})
	return func() {
		if !stop() {
			// Do not let a late callback touch Gin's recycled writer or the next
			// request on a keep-alive connection. Only clear a deadline we set.
			<-finished
			_ = controller.SetReadDeadline(time.Time{})
		}
	}
}
