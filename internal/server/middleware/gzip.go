package middleware

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

const (
	gzipMinBytes       = 1024
	gzipMaxBufferBytes = 8 * 1024 * 1024
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
		return w
	},
}

// AcceptsGzip reports whether an Accept-Encoding header permits gzip according to RFC 9110 q-values.
func AcceptsGzip(header string) bool {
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

func isCompressibleJSONOrText(contentType string) bool {
	if contentType == "" {
		return false
	}

	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if mediaType == "text/event-stream" {
		return false
	}

	return mediaType == "application/json" ||
		mediaType == "application/graphql-response+json" ||
		mediaType == "application/javascript" ||
		strings.HasPrefix(mediaType, "text/")
}

func appendVaryHeader(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}

	h.Add("Vary", token)
}

type gzipResponseWriter struct {
	gin.ResponseWriter
	buf         bytes.Buffer
	status      int
	wroteHeader bool
	passthrough bool
	size        int
}

func (w *gzipResponseWriter) switchToPassthrough() {
	if w.passthrough {
		return
	}

	w.passthrough = true
	if !w.wroteHeader {
		return
	}

	status := w.status
	if status == 0 {
		status = http.StatusOK
	}

	w.ResponseWriter.WriteHeader(status)
	if w.buf.Len() > 0 {
		n, _ := w.ResponseWriter.Write(w.buf.Bytes())
		w.size = n
		w.buf.Reset()
	}
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if w.passthrough {
		w.ResponseWriter.WriteHeader(code)
		return
	}

	if w.wroteHeader {
		return
	}

	w.status = code
	w.wroteHeader = true

	ct := w.Header().Get("Content-Type")
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "text/event-stream") ||
		w.Header().Get("Content-Encoding") != "" ||
		code < 200 || code == http.StatusNoContent || code == http.StatusNotModified {
		w.switchToPassthrough()
	}
}

func (w *gzipResponseWriter) WriteHeaderNow() {
	if w.passthrough {
		w.ResponseWriter.WriteHeaderNow()
		return
	}

	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}

	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(w.Header().Get("Content-Type"))), "text/event-stream") {
		w.switchToPassthrough()
		w.ResponseWriter.WriteHeaderNow()
	}
}

func (w *gzipResponseWriter) Write(data []byte) (int, error) {
	if w.passthrough {
		n, err := w.ResponseWriter.Write(data)
		w.size += n
		return n, err
	}

	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
		if w.passthrough {
			n, err := w.ResponseWriter.Write(data)
			w.size += n
			return n, err
		}
	}

	if w.buf.Len()+len(data) > gzipMaxBufferBytes {
		w.switchToPassthrough()
		n, err := w.ResponseWriter.Write(data)
		w.size += n
		return n, err
	}

	n, err := w.buf.Write(data)
	w.size += n
	return n, err
}

func (w *gzipResponseWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *gzipResponseWriter) Flush() {
	w.switchToPassthrough()
	w.ResponseWriter.Flush()
}

func (w *gzipResponseWriter) Status() int {
	if w.passthrough {
		return w.ResponseWriter.Status()
	}

	if w.status != 0 {
		return w.status
	}

	return w.ResponseWriter.Status()
}

func (w *gzipResponseWriter) Size() int {
	if w.passthrough {
		return w.ResponseWriter.Size()
	}

	if !w.wroteHeader {
		return -1
	}

	return w.size
}

func (w *gzipResponseWriter) Written() bool {
	return w.wroteHeader || w.ResponseWriter.Written()
}

func (w *gzipResponseWriter) finish() {
	if w.passthrough || (!w.wroteHeader && w.buf.Len() == 0) {
		return
	}

	status := w.status
	if status == 0 {
		status = http.StatusOK
	}

	raw := w.buf.Bytes()
	ct := w.Header().Get("Content-Type")
	if ct == "" && len(raw) > 0 {
		ct = http.DetectContentType(raw)
		w.Header().Set("Content-Type", ct)
	}

	eligible := status >= 200 && status < 300 &&
		len(raw) >= gzipMinBytes &&
		w.Header().Get("Content-Encoding") == "" &&
		isCompressibleJSONOrText(ct)

	if eligible {
		var compressed bytes.Buffer
		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(&compressed)
		_, writeErr := gz.Write(raw)
		closeErr := gz.Close()
		gzipWriterPool.Put(gz)

		if writeErr == nil && closeErr == nil && compressed.Len() < len(raw) {
			appendVaryHeader(w.Header(), "Accept-Encoding")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
			w.ResponseWriter.WriteHeader(status)
			_, _ = w.ResponseWriter.Write(compressed.Bytes())
			w.size = compressed.Len()
			w.buf.Reset()
			return
		}
	}

	if isCompressibleJSONOrText(ct) && w.Header().Get("Content-Encoding") == "" {
		appendVaryHeader(w.Header(), "Accept-Encoding")
	}

	w.ResponseWriter.WriteHeader(status)
	if len(raw) > 0 {
		_, _ = w.ResponseWriter.Write(raw)
	}
	w.buf.Reset()
}

// WithGzip compresses eligible non-streaming JSON/text responses when the client accepts gzip.
// Streaming responses (text/event-stream or callers invoking Flush) bypass buffering immediately.
func WithGzip() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodHead ||
			c.GetHeader("Upgrade") != "" ||
			c.GetHeader("Range") != "" ||
			!AcceptsGzip(c.GetHeader("Accept-Encoding")) {
			c.Next()
			return
		}

		gw := &gzipResponseWriter{ResponseWriter: c.Writer}
		c.Writer = gw
		defer func() {
			gw.finish()
			c.Writer = gw.ResponseWriter
		}()

		c.Next()
	}
}
