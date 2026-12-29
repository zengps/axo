package static

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	ginstatic "github.com/gin-contrib/static"

	"github.com/looplj/axonhub/internal/objects"
)

func useTestStaticFS(t *testing.T) string {
	t.Helper()

	tempDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "index.html"), []byte("<html><body>"+strings.Repeat("test ", 100)+"</body></html>"), 0o644))

	originalStaticFS := staticFS
	staticFS = ginstatic.LocalFile(tempDir, false)

	t.Cleanup(func() {
		staticFS = originalStaticFS
	})

	return tempDir
}

func TestHandler_ReturnsJSON404ForUnknownAPIPaths(t *testing.T) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	useTestStaticFS(t)

	router := gin.New()
	router.NoRoute(Handler())

	for _, path := range []string{"/v1/not-found", "/anthropic/not-found", "/admin/not-found"} {
		t.Run(path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, path, nil)

			router.ServeHTTP(recorder, req)

			require.Equal(t, http.StatusNotFound, recorder.Code)
			require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")

			var resp objects.ErrorResponse
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))
			require.Equal(t, http.StatusText(http.StatusNotFound), resp.Error.Type)
			require.Equal(t, "path not found: "+path, resp.Error.Message)
		})
	}
}

func TestHandler_ServesSPAIndexForFrontendRoutes(t *testing.T) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	useTestStaticFS(t)

	router := gin.New()
	router.NoRoute(Handler())

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/settings/profile", nil)

	router.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Header().Get("Content-Type"), "text/html")
	require.Equal(t, "no-cache, no-store, must-revalidate", recorder.Header().Get("Cache-Control"))
}

func TestHandler_DoesNotFallbackMissingStaticAssetToSPAIndex(t *testing.T) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	useTestStaticFS(t)

	router := gin.New()
	router.NoRoute(Handler())

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/assets/definitely-missing.js", nil)

	router.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusNotFound, recorder.Code)
	require.NotContains(t, recorder.Header().Get("Content-Type"), "text/html")
}

func TestHandler_StaticAssetsCacheETagAndGzip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tempDir := useTestStaticFS(t)

	assetsDir := filepath.Join(tempDir, "assets")
	require.NoError(t, os.MkdirAll(assetsDir, 0o755))
	jsBody := "export const msg = '" + strings.Repeat("axonhub-static-cache ", 120) + "';\n"
	require.NoError(t, os.WriteFile(filepath.Join(assetsDir, "index-AbCd1234.js"), []byte(jsBody), 0o644))
	jpgBody := []byte(strings.Repeat("\xff\xd8\xff\xe0jpg", 120))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "logo.jpg"), jpgBody, 0o644))

	router := gin.New()
	router.NoRoute(Handler())

	// 1. Hashed asset under /assets/ gets immutable cache + ETag + gzip when accepted
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/assets/index-AbCd1234.js", nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "public, max-age=31536000, immutable", rec.Header().Get("Cache-Control"))
	require.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))
	require.Equal(t, "Accept-Encoding", rec.Header().Get("Vary"))
	require.Contains(t, rec.Header().Get("Content-Type"), "text/javascript")
	etag := rec.Header().Get("ETag")
	require.NotEmpty(t, etag)
	require.Less(t, rec.Body.Len(), len(jsBody)/3)

	gr, err := gzip.NewReader(rec.Body)
	require.NoError(t, err)
	defer gr.Close()
	decoded, err := io.ReadAll(gr)
	require.NoError(t, err)
	require.Equal(t, jsBody, string(decoded))

	// 2. Matching If-None-Match returns 304 with empty body
	rec304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "/assets/index-AbCd1234.js", nil)
	req304.Header.Set("If-None-Match", etag)
	req304.Header.Set("Accept-Encoding", "gzip")
	router.ServeHTTP(rec304, req304)
	require.Equal(t, http.StatusNotModified, rec304.Code)
	require.Empty(t, rec304.Body.Bytes())
	require.Equal(t, etag, rec304.Header().Get("ETag"))

	// 3. gzip;q=0 returns uncompressed bytes while preserving Vary & immutable cache
	recRaw := httptest.NewRecorder()
	reqRaw := httptest.NewRequest(http.MethodGet, "/assets/index-AbCd1234.js", nil)
	reqRaw.Header.Set("Accept-Encoding", "gzip;q=0")
	router.ServeHTTP(recRaw, reqRaw)
	require.Equal(t, http.StatusOK, recRaw.Code)
	require.Empty(t, recRaw.Header().Get("Content-Encoding"))
	require.Equal(t, "Accept-Encoding", recRaw.Header().Get("Vary"))
	require.Equal(t, jsBody, recRaw.Body.String())

	// 4. HEAD returns headers & Content-Length without body
	recHead := httptest.NewRecorder()
	reqHead := httptest.NewRequest(http.MethodHead, "/assets/index-AbCd1234.js", nil)
	reqHead.Header.Set("Accept-Encoding", "gzip")
	router.ServeHTTP(recHead, reqHead)
	require.Equal(t, http.StatusOK, recHead.Code)
	require.Empty(t, recHead.Body.Bytes())
	require.NotEmpty(t, recHead.Header().Get("Content-Length"))

	// 5. Non-hashed image gets 1h cache and is not gzipped
	recImg := httptest.NewRecorder()
	reqImg := httptest.NewRequest(http.MethodGet, "/logo.jpg", nil)
	reqImg.Header.Set("Accept-Encoding", "gzip")
	router.ServeHTTP(recImg, reqImg)
	require.Equal(t, http.StatusOK, recImg.Code)
	require.Equal(t, "public, max-age=3600", recImg.Header().Get("Cache-Control"))
	require.Empty(t, recImg.Header().Get("Content-Encoding"))
	require.Equal(t, jpgBody, recImg.Body.Bytes())

	// 6. SPA index stays no-store but compresses with gzip when requested
	recIdx := httptest.NewRecorder()
	reqIdx := httptest.NewRequest(http.MethodGet, "/project/requests", nil)
	reqIdx.Header.Set("Accept-Encoding", "gzip")
	router.ServeHTTP(recIdx, reqIdx)
	require.Equal(t, http.StatusOK, recIdx.Code)
	require.Equal(t, "no-cache, no-store, must-revalidate", recIdx.Header().Get("Cache-Control"))
	require.Equal(t, "gzip", recIdx.Header().Get("Content-Encoding"))
}
