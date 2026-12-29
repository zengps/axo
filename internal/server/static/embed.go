package static

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-contrib/static"
	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/objects"
)

//go:embed all:dist/*
var dist embed.FS

var staticFS static.ServeFileSystem

type cachedAsset struct {
	raw          []byte
	gz           []byte
	etag         string
	contentType  string
	compressible bool
}

var (
	assetCacheMu sync.RWMutex
	assetCacheFS static.ServeFileSystem
	assetCache   map[string]*cachedAsset
)

var apiPrefixes = []string{
	"/admin",
	"/anthropic",
	"/doubao",
	"/gemini",
	"/jina",
	"/openapi",
	"/v1",
	"/v1beta",
}

func init() {
	var err error

	staticFS, err = static.EmbedFolder(dist, "dist")
	if err != nil {
		panic(err)
	}
}

func Handler() gin.HandlerFunc {
	return func(c *gin.Context) {
		reqPath := c.Request.URL.Path

		if isAPIPath(reqPath) {
			serveAPINotFound(c, reqPath)
			return
		}

		if isStaticAssetPath(reqPath) {
			serveStaticAsset(c, reqPath)
			return
		}

		serveSPAIndex(c)
	}
}

func serveAPINotFound(c *gin.Context, reqPath string) {
	err := fmt.Errorf("path not found: %s", reqPath)
	_ = c.Error(err)
	c.AbortWithStatusJSON(http.StatusNotFound, objects.ErrorResponse{
		Error: objects.Error{
			Type:    http.StatusText(http.StatusNotFound),
			Message: err.Error(),
		},
	})
}

func serveSPAIndex(c *gin.Context) {
	// SPA routes should always reload the latest index.html.
	c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")

	asset, ok := loadCachedAsset("/index.html")
	if !ok {
		c.FileFromFS("/", staticFS)
		return
	}

	writeAssetResponse(c, asset, false)
}

func serveStaticAsset(c *gin.Context, reqPath string) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.Status(http.StatusNotFound)
		return
	}

	cleanPath := path.Clean("/" + reqPath)
	if cleanPath == "/" || strings.Contains(cleanPath, "..") {
		c.Status(http.StatusNotFound)
		return
	}

	asset, ok := loadCachedAsset(cleanPath)
	if !ok {
		c.Status(http.StatusNotFound)
		return
	}

	if strings.HasPrefix(cleanPath, "/assets/") {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		c.Header("Cache-Control", "public, max-age=3600")
	}
	c.Header("ETag", asset.etag)
	if asset.compressible {
		c.Header("Vary", "Accept-Encoding")
	}

	if etagMatches(c.GetHeader("If-None-Match"), asset.etag) {
		c.Status(http.StatusNotModified)
		return
	}

	if c.GetHeader("Range") != "" {
		c.Header("Content-Type", asset.contentType)
		http.ServeContent(c.Writer, c.Request, path.Base(cleanPath), time.Time{}, bytes.NewReader(asset.raw))
		return
	}

	writeAssetResponse(c, asset, true)
}

func writeAssetResponse(c *gin.Context, asset *cachedAsset, skipVary bool) {
	if asset.compressible && !skipVary {
		c.Header("Vary", "Accept-Encoding")
	}

	body := asset.raw
	if len(asset.gz) > 0 && acceptsGzip(c.GetHeader("Accept-Encoding")) {
		c.Header("Content-Encoding", "gzip")
		body = asset.gz
	}

	c.Header("Content-Type", asset.contentType)
	c.Header("Content-Length", strconv.Itoa(len(body)))
	c.Status(http.StatusOK)
	if c.Request.Method == http.MethodHead {
		return
	}

	_, _ = c.Writer.Write(body)
}

func sameServeFS(a, b static.ServeFileSystem) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}

	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}

	return a == b
}

func loadCachedAsset(cleanPath string) (*cachedAsset, bool) {
	fs := staticFS
	if fs == nil {
		return nil, false
	}

	assetCacheMu.RLock()
	if sameServeFS(assetCacheFS, fs) && assetCache != nil {
		if cached, ok := assetCache[cleanPath]; ok {
			assetCacheMu.RUnlock()
			return cached, true
		}
	}
	assetCacheMu.RUnlock()

	if !fs.Exists("/", cleanPath) {
		return nil, false
	}

	file, err := fs.Open(cleanPath)
	if err != nil {
		return nil, false
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || info.IsDir() {
		return nil, false
	}

	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, false
	}

	sum := sha256.Sum256(raw)
	ext := strings.ToLower(path.Ext(cleanPath))
	compressible := isCompressibleExt(ext)
	var gzBytes []byte
	if compressible && len(raw) >= 256 {
		var buf bytes.Buffer
		if gw, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression); err == nil {
			if _, werr := gw.Write(raw); werr == nil && gw.Close() == nil && buf.Len() < len(raw) {
				gzBytes = buf.Bytes()
			}
		}
	}

	entry := &cachedAsset{
		raw:          raw,
		gz:           gzBytes,
		etag:         fmt.Sprintf(`W/"%s"`, hex.EncodeToString(sum[:8])),
		contentType:  detectAssetContentType(ext, raw),
		compressible: compressible,
	}

	assetCacheMu.Lock()
	if !sameServeFS(assetCacheFS, fs) || assetCache == nil {
		assetCacheFS = fs
		assetCache = make(map[string]*cachedAsset)
	}
	assetCache[cleanPath] = entry
	assetCacheMu.Unlock()

	return entry, true
}

func detectAssetContentType(ext string, raw []byte) string {
	switch ext {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".ttf":
		return "font/ttf"
	case ".ico":
		return "image/x-icon"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	}

	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}

	return http.DetectContentType(raw)
}

func isCompressibleExt(ext string) bool {
	switch ext {
	case ".js", ".mjs", ".css", ".html", ".htm", ".svg", ".json", ".map", ".txt", ".xml", ".wasm", ".ttf":
		return true
	default:
		return false
	}
}

func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}

	var (
		hasGzip     bool
		gzipAllowed bool
		hasWildcard bool
		wildAllowed bool
	)

	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		coding := part
		allowed := true
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			coding = strings.TrimSpace(part[:semi])
			for _, param := range strings.Split(part[semi+1:], ";") {
				param = strings.TrimSpace(param)
				if len(param) >= 2 && (param[0] == 'q' || param[0] == 'Q') && param[1] == '=' {
					q, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64)
					if err != nil || q <= 0 {
						allowed = false
					}
				}
			}
		}

		switch strings.ToLower(coding) {
		case "gzip":
			hasGzip = true
			gzipAllowed = allowed
		case "*":
			hasWildcard = true
			wildAllowed = allowed
		}
	}

	if hasGzip {
		return gzipAllowed
	}

	return hasWildcard && wildAllowed
}

func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}

	target := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" {
			return true
		}
		if strings.TrimPrefix(candidate, "W/") == target {
			return true
		}
	}

	return false
}

func isAPIPath(reqPath string) bool {
	for _, prefix := range apiPrefixes {
		if hasPathPrefix(reqPath, prefix) {
			return true
		}
	}

	return false
}

// isStaticAssetPath determines if a path should be served as a static asset.
func isStaticAssetPath(reqPath string) bool {
	if strings.HasPrefix(reqPath, "/assets/") ||
		strings.HasPrefix(reqPath, "/images/") ||
		reqPath == "/favicon.ico" ||
		strings.HasSuffix(reqPath, ".js") ||
		strings.HasSuffix(reqPath, ".mjs") ||
		strings.HasSuffix(reqPath, ".css") ||
		strings.HasSuffix(reqPath, ".png") ||
		strings.HasSuffix(reqPath, ".jpg") ||
		strings.HasSuffix(reqPath, ".jpeg") ||
		strings.HasSuffix(reqPath, ".gif") ||
		strings.HasSuffix(reqPath, ".svg") ||
		strings.HasSuffix(reqPath, ".webp") ||
		strings.HasSuffix(reqPath, ".woff") ||
		strings.HasSuffix(reqPath, ".woff2") ||
		strings.HasSuffix(reqPath, ".ttf") ||
		strings.HasSuffix(reqPath, ".wasm") {
		return true
	}

	return false
}

func hasPathPrefix(reqPath, prefix string) bool {
	return reqPath == prefix || strings.HasPrefix(reqPath, prefix+"/")
}
