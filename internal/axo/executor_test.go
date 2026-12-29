package axo

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
)

func isTerminalNonRetryable(err error) bool {
	var marker interface{ NonRetryable() bool }
	return errors.As(err, &marker) && marker.NonRetryable()
}

func TestAcquiredExecutorAttemptError_FixedStrictAllowsFailoverOnTransientAnd429(t *testing.T) {
	ex := &acquiredExecutor{fixed: true}

	// Transient transport errors, 5xx, 429, and 403 must stay retryable/failover-eligible
	// so Linux strict channels behave like Windows instead of dead-stopping the group.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"eof", io.EOF},
		{"unexpected_eof", io.ErrUnexpectedEOF},
		{"econnreset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}},
		{"econnrefused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
		{"timeout", context.DeadlineExceeded},
		{"http_429", &httpclient.Error{StatusCode: http.StatusTooManyRequests}},
		{"http_401", &httpclient.Error{StatusCode: http.StatusUnauthorized}},
		{"http_402", &httpclient.Error{StatusCode: http.StatusPaymentRequired}},
		{"http_403", &httpclient.Error{StatusCode: http.StatusForbidden}},
		{"http_502", &httpclient.Error{StatusCode: http.StatusBadGateway}},
		{"http_503", &httpclient.Error{StatusCode: http.StatusServiceUnavailable}},
		{"proxy_502", errors.New("wire: proxy CONNECT returned 502 Bad Gateway")},
	} {
		t.Run("retryable/"+tc.name, func(t *testing.T) {
			got := ex.attemptError(tc.err)
			require.False(t, isTerminalNonRetryable(got), "expected %s to allow failover, got %v", tc.name, got)
		})
	}

	// Explicit proxy and legal restrictions stay terminal.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"http_407", &httpclient.Error{StatusCode: http.StatusProxyAuthRequired}},
		{"http_451", &httpclient.Error{StatusCode: http.StatusUnavailableForLegalReasons}},
		{"wire_proxy_403", errors.New("wire: proxy CONNECT returned 403 Forbidden")},
		{"wire_proxy_407", errors.New("wire: proxy CONNECT returned 407 Proxy Authentication Required")},
		{"stdlib_proxy_403", &url.Error{Op: "Post", URL: "https://example.invalid", Err: errors.New("Forbidden")}},
		{"stdlib_proxy_407", &url.Error{Op: "Post", URL: "https://example.invalid", Err: errors.New("Proxy Authentication Required")}},
	} {
		t.Run("terminal/"+tc.name, func(t *testing.T) {
			got := ex.attemptError(tc.err)
			require.True(t, isTerminalNonRetryable(got), "expected %s to remain NonRetryable, got %v", tc.name, got)
		})
	}
}

func TestAcquiredExecutorAttemptError_RealProxyConnect403IsTerminal(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()

	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
	}
	ex := &acquiredExecutor{
		client:  httpclient.NewHttpClientWithClient(client),
		release: func() {},
		fixed:   true,
	}
	_, err = ex.Do(t.Context(), &httpclient.Request{
		Method: http.MethodPost,
		URL:    "https://127.0.0.1:1/v1/chat/completions",
	})
	require.Error(t, err)
	require.True(t, isTerminalNonRetryable(err), "real HTTP proxy 403 CONNECT refusal must stay NonRetryable, got %v", err)
}

func TestAcquiredExecutorAttemptError_StandardSingleDispatchAlwaysTerminal(t *testing.T) {
	ex := &acquiredExecutor{fixed: true, standard: true}
	raw := &httpclient.Error{StatusCode: http.StatusBadGateway, Body: []byte(`{"error":"bad gateway"}`)}
	got := ex.attemptError(raw)
	require.True(t, isTerminalNonRetryable(got))
	require.Same(t, raw, pipeline.PreservedHTTPError(got))
}
