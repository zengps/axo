package middleware

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAcceptsGzip(t *testing.T) {
	require.False(t, AcceptsGzip(""))
	require.False(t, AcceptsGzip("br, deflate"))
	require.False(t, AcceptsGzip("gzip;q=0"))
	require.False(t, AcceptsGzip("gzip;q=0.0, *"))
	require.True(t, AcceptsGzip("gzip, deflate, br"))
	require.True(t, AcceptsGzip("br, gzip;q=0.5"))
	require.True(t, AcceptsGzip("*;q=0.8"))
}

func TestWithGzip_CompressesLargeJSONAndPreservesSmallOrStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)

	largePayload := strings.Repeat(`{"channel":"NOFX","model":"gemini-4-neon","status":"enabled"},`, 80)

	router := gin.New()
	router.Use(WithGzip())
	router.GET("/large", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/json; charset=utf-8", []byte("["+largePayload+"]"))
	})
	router.GET("/small", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	router.GET("/binary", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/octet-stream", []byte(strings.Repeat("A", 4096)))
	})
	router.GET("/sse", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		c.Writer.WriteHeader(http.StatusOK)
		_, _ = c.Writer.Write([]byte("data: " + strings.Repeat("hello ", 400) + "\n\n"))
		c.Writer.Flush()
	})

	t.Run("compresses large JSON when client accepts gzip", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/large", nil)
		req.Header.Set("Accept-Encoding", "gzip, br")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))
		require.Contains(t, rec.Header().Get("Vary"), "Accept-Encoding")
		require.Less(t, rec.Body.Len(), len(largePayload)/2)

		gr, err := gzip.NewReader(rec.Body)
		require.NoError(t, err)
		defer gr.Close()
		plain, err := io.ReadAll(gr)
		require.NoError(t, err)
		require.Equal(t, "["+largePayload+"]", string(plain))
	})

	t.Run("skips gzip when q=0", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/large", nil)
		req.Header.Set("Accept-Encoding", "gzip;q=0")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Equal(t, "["+largePayload+"]", rec.Body.String())
	})

	t.Run("skips small JSON below threshold", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/small", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Contains(t, rec.Body.String(), `"ok":true`)
	})

	t.Run("skips binary content type", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/binary", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Equal(t, 4096, rec.Body.Len())
	})

	t.Run("bypasses text/event-stream without buffering", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sse", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
		require.True(t, strings.HasPrefix(rec.Body.String(), "data: hello "))
	})
}
