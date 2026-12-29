package codex

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Stage the exact release artifact (including a .new file) as an executable in
// isolation. With no candidate supplied, compile the checked-out source there.
func stageDispatchHelper(t *testing.T, artifact string) string {
	t.Helper()
	helper := filepath.Join(t.TempDir(), "codex_xport.exe")
	if artifact != "" {
		raw, err := os.ReadFile(artifact)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(helper, raw, 0700))
	} else {
		build := filepath.FromSlash("../../../tools/codex-xport/build.cmd")
		out, err := exec.CommandContext(t.Context(), "cmd.exe", "/d", "/c", build, helper).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	return helper
}

// The actual SChannel child must be able to release the server's header gate.
// The server then withholds its last SSE bytes until the client reads the first.
// Neither observation depends on wall-clock timestamps.
func TestSChannelWroteRequest(t *testing.T) {
	helper := stageDispatchHelper(t, os.Getenv("AXO_TEST_CODEX_XPORT"))
	t.Run("stdout-only", func(t *testing.T) {
		const nonce = "SYNTHETICNONCEONLYFORLOCALTEST"
		const frame = "\x00" + nonce + "\n"
		const request = "POST /empty HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n"
		const response = "HTTP/1.1 200 OK\r\nX-Wrote-Request-Nonce: " + nonce + "\r\nContent-Length: 2\r\n\r\n\x00\xff"
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wire, err := httputil.DumpRequest(r, true)
			if err != nil || bytes.Contains(wire, []byte(nonce)) || r.Host != "localhost" || r.RequestURI != "/empty" || r.ContentLength != 0 {
				t.Error("local protocol data leaked or empty upstream request changed")
			}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, response)
		}))
		defer srv.Close()
		host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
		require.NoError(t, err)
		args := []string{"--target", host, "--port", port, "--insecure"}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for _, prefix := range []string{"", frame} {
			if prefix != "" {
				args = append(args, "--wrote-request-nonce", nonce)
			}
			p, err := startHelper(ctx, helper, args)
			require.NoError(t, err)
			t.Cleanup(p.reap)
			require.NoError(t, p.writeRequest(ctx, []byte(request), nil))
			stdout, err := io.ReadAll(p.stdoutReader())
			require.NoError(t, err)
			require.Equal(t, prefix+response, string(stdout))
		}
	})

	const first = "event: response.created\ndata: {}\n\n"
	const last = "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	for _, mode := range []string{"observed", "no-trace", "no-write-hook", "legacy", "tls-failure", "truncated-then-resent"} {
		t.Run(mode, func(t *testing.T) {
			path := helper
			if mode == "legacy" {
				// An optional archived, pre-signal executable; never run from a live install.
				archive := os.Getenv("AXO_TEST_LEGACY_CODEX_XPORT")
				if archive == "" {
					if os.Getenv("AXO_TEST_CODEX_XPORT") != "" {
						t.Fatal("candidate acceptance also requires AXO_TEST_LEGACY_CODEX_XPORT")
					}
					t.Skip("set AXO_TEST_LEGACY_CODEX_XPORT to a pre-signal helper artifact")
				}
				path = stageDispatchHelper(t, archive)
			}
			state, err := OpenState(t.TempDir())
			require.NoError(t, err)
			tr, err := New(Options{Profile: codex01561TestProfile(t), State: state, Namespace: "local-test", HelperPath: path, Insecure: true, TotalTimeout: 5 * time.Second})
			require.NoError(t, err)
			t.Cleanup(tr.Close)

			ctx := t.Context()
			dispatched, readFirst := make(chan struct{}, 1), make(chan struct{}, 1)
			var callbacks, requests, hellos atomic.Int32
			if mode != "no-trace" {
				trace := &httptrace.ClientTrace{}
				if mode != "no-write-hook" {
					trace.WroteRequest = func(info httptrace.WroteRequestInfo) {
						if info.Err != nil {
							t.Errorf("unexpected write error: %v", info.Err)
						}
						callbacks.Add(1)
						select {
						case dispatched <- struct{}{}:
						default: // A duplicate must fail the count check, not hang the test.
						}
					}
				}
				ctx = httptrace.WithClientTrace(ctx, trace)
			}
			wantDispatch := mode == "observed" || mode == "truncated-then-resent"
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := requests.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Contains(body, []byte(`"input":[]`)) || r.Header.Get("Authorization") != "Bearer fixture-key" || r.URL.RequestURI() != "/v1/responses?exact=1" {
					t.Error("loopback did not receive the complete fixture request with its own credential and target")
				}
				if wantDispatch {
					select {
					case <-dispatched: // No status line, header or body byte has been sent yet.
					case <-ctx.Done():
						return
					}
				}
				length := len(first) + len(last)
				if mode == "truncated-then-resent" && n == 1 {
					length++
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Length", strconv.Itoa(length))
				w.Header().Set("X-Wrote-Request-Nonce", "untrusted-upstream")
				_, _ = io.WriteString(w, first)
				w.(http.Flusher).Flush()
				select {
				case <-readFirst:
					_, _ = io.WriteString(w, last)
				case <-ctx.Done():
				}
			}))
			srv.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
				hellos.Add(1) // The helper has already finished reading stdin, but has not uploaded.
				if callbacks.Load() > requests.Load() {
					t.Error("dispatch before TLS handshake")
				}
				if mode == "tls-failure" {
					return nil, errors.New("fixture rejects handshake before request write")
				}
				return nil, nil
			}}
			srv.StartTLS()
			t.Cleanup(srv.Close)

			attempts := 1
			if mode == "truncated-then-resent" {
				attempts = 2 // An explicit second invocation with the very same trace.
			}
			for i := 1; i <= attempts; i++ {
				req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/responses?exact=1", strings.NewReader(`{"input":[],"stream":true}`))
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer fixture-key")
				resp, err := tr.RoundTrip(req)
				if mode == "tls-failure" {
					require.Error(t, err)
					var pathFailure *helperTransportError
					require.ErrorAs(t, err, &pathFailure, "failed handshake affects this route without claiming an HTTP status")
					require.Nil(t, resp)
					require.Zero(t, callbacks.Load())
					require.Zero(t, requests.Load())
					require.Equal(t, int32(1), hellos.Load())
					return
				}
				require.NoError(t, err)
				t.Cleanup(func() { _ = resp.Body.Close() })
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.Equal(t, "untrusted-upstream", resp.Header.Get("X-Wrote-Request-Nonce"))
				prefix := make([]byte, len(first))
				_, err = io.ReadFull(resp.Body, prefix)
				require.NoError(t, err)
				require.Equal(t, first, string(prefix))
				readFirst <- struct{}{}
				tail, err := io.ReadAll(resp.Body)
				if mode == "truncated-then-resent" && i == 1 {
					var truncated *framingError
					require.ErrorAs(t, err, &truncated)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, last, string(tail))
				require.NoError(t, resp.Body.Close())
				require.Equal(t, int32(i), requests.Load(), "unexpected automatic replay")
				if wantDispatch {
					require.Equal(t, int32(i), callbacks.Load())
				} else {
					require.Zero(t, callbacks.Load())
				}
			}
		})
	}
}
