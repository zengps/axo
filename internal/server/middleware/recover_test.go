package middleware

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("panic recovery with custom middleware", func(t *testing.T) {
		router := gin.New()
		router.Use(Recovery())

		router.GET("/panic", func(c *gin.Context) {
			panic("test panic")
		})

		req := httptest.NewRequest(http.MethodGet, "/panic", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != 500 {
			t.Errorf("expected status 500, got %d", w.Code)
		}
	})

	t.Run("normal request without panic", func(t *testing.T) {
		router := gin.New()
		router.Use(Recovery())

		router.GET("/ok", func(c *gin.Context) {
			c.String(200, "OK")
		})

		req := httptest.NewRequest(http.MethodGet, "/ok", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != 200 {
			t.Errorf("expected status 200, got %d", w.Code)
		}

		if !strings.Contains(w.Body.String(), "OK") {
			t.Errorf("expected body to contain 'OK', got %s", w.Body.String())
		}
	})

	t.Run("panic with nil value", func(t *testing.T) {
		router := gin.New()
		router.Use(Recovery())

		router.GET("/panic-nil", func(c *gin.Context) {
			panic(nil)
		})

		req := httptest.NewRequest(http.MethodGet, "/panic-nil", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != 500 {
			t.Errorf("expected status 500, got %d", w.Code)
		}
	})
}

func TestRecoveryLetsHTTPAbortReachTransport(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		for _, committed := range []bool{false, true} {
			for _, wrapped := range []bool{false, true} {
				t.Run(fmt.Sprintf("http2-%t/committed-%t/wrapped-%t", http2, committed, wrapped), func(t *testing.T) {
					router := gin.New()
					router.Use(Recovery())
					router.POST("/abort", func(c *gin.Context) {
						if committed {
							c.Header("Content-Type", "text/event-stream")
							_, _ = c.Writer.WriteString("data: accepted\n\n")
							c.Writer.Flush()
						}
						if wrapped {
							panic(fmt.Errorf("abort response: %w", http.ErrAbortHandler))
						}
						panic(http.ErrAbortHandler)
					})
					server := httptest.NewUnstartedServer(router)
					server.EnableHTTP2 = http2
					server.StartTLS()
					defer server.Close()
					client := server.Client()
					client.Timeout = time.Second
					response, err := client.Post(server.URL+"/abort", "application/json", strings.NewReader(`{}`))
					if !committed {
						require.Error(t, err)
						require.Nil(t, response, "abort before headers must not become an empty 200 or JSON 500")
						return
					}
					require.NoError(t, err)
					defer response.Body.Close()
					body, readErr := io.ReadAll(response.Body)
					require.Error(t, readErr)
					require.False(t, errors.Is(readErr, io.EOF), "must signal truncation rather than clean completion")
					require.Equal(t, "data: accepted\n\n", string(body))
					require.Equal(t, http.StatusOK, response.StatusCode)
					if http2 {
						require.Equal(t, 2, response.ProtoMajor)
					}
				})
			}
		}
	}
}
