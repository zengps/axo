package codex

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/looplj/axonhub/internal/egress"
	"github.com/looplj/axonhub/internal/egress/wire"
	"github.com/stretchr/testify/require"
)

// Native Codex TLS 1.2 capture, with no credentials or application state.
const portableHello = "16030300a00100009c03036b005a01f45511b51ffb85d4641dc505b687109a44bb9aa37c835ef088839ea5000024c02cc02bc030c02fc024c023c028c027c00ac009c014c013009d009c003d003c0035002f0100004f0000000e000c0000096c6f63616c686f7374000a00080006001d00170018000b00020100000d001a00180804080508060401050102010403050302030202060106030023000000170000ff01000100"

//go:embed testdata/codex-cli-0.156.1-profile.json
var portableProfile []byte

const portableSSE = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n"

func portableTransport(t *testing.T, state *State, namespace string, cfg wire.Config, limit int64) *transport {
	t.Helper()
	hello, err := hex.DecodeString(portableHello)
	require.NoError(t, err)
	cfg.ClientHello = hello
	cfg.DialTimeout, cfg.TLSHandshakeTimeout = time.Second, time.Second
	cfg.ResponseHeaderTimeout = time.Second
	sender, err := wire.New(cfg)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "capture.json")
	require.NoError(t, os.WriteFile(path, portableProfile, 0600))
	profile, err := LoadProfile(path, json.RawMessage(codex01561BodyOrder))
	require.NoError(t, err)
	profile.StaticHeaders["accept-encoding"] = "identity"
	tr, err := New(Options{Profile: profile, State: state, Namespace: namespace, Sender: sender, ProxyURL: cfg.ProxyURL, MaxResponseBytes: limit, TotalTimeout: 2 * time.Second})
	require.NoError(t, err)
	t.Cleanup(tr.Close)
	return tr.(*transport)
}

func portableRequest(t *testing.T, ctx context.Context, target string, stream bool, text string) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(ctx, "POST", target, strings.NewReader(fmt.Sprintf(`{"model":"gpt-6.2-astra","instructions":"stay exact","input":%q,"tools":[],"stream":%t}`, text, stream)))
	require.NoError(t, err)
	r.Header.Set("Authorization", "Bearer fixture-key")
	r.Header.Set("session-id", "same-conversation")
	return r
}

func portableRoots(server *httptest.Server) *x509.CertPool {
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return roots
}

func portableProxy(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "CONNECT" {
			http.Error(w, "CONNECT required", 400)
			return
		}
		target, err := net.DialTimeout("tcp", r.Host, time.Second)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			target.Close()
			return
		}
		defer conn.Close()
		defer target.Close()
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = rw.Flush()
		done := make(chan struct{})
		go func() { _, _ = io.Copy(target, rw); target.Close(); close(done) }()
		_, _ = io.Copy(conn, target)
		conn.Close()
		<-done
	}))
	t.Cleanup(proxy.Close)
	return proxy, calls
}

func TestPortableCodexCapturedTLSOrderedIdentityAndFold(t *testing.T) {
	certServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(certServer.Close)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", certServer.TLS.Clone())
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	type captured struct {
		headers []egress.Header
		payload []byte
		target  string
		err     error
	}
	captures := make(chan captured, 3)
	go func() {
		for range 3 {
			conn, err := listener.Accept()
			if err != nil {
				captures <- captured{err: err}
				return
			}
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			reader := bufio.NewReader(conn)
			line, err := reader.ReadString('\n')
			capture := captured{target: line, err: err}
			var n int
			for err == nil {
				line, err = reader.ReadString('\n')
				if err != nil || line == "\r\n" {
					break
				}
				name, value, _ := strings.Cut(strings.TrimSuffix(line, "\r\n"), ": ")
				capture.headers = append(capture.headers, egress.Header{Name: name, Value: value})
				if name == "content-length" {
					_, _ = fmt.Sscan(value, &n)
				}
			}
			capture.payload = make([]byte, n)
			_, capture.err = io.ReadFull(reader, capture.payload)
			captures <- capture
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close, X-Private\r\nX-Private: hidden\r\nContent-Length: %d\r\n\r\n%s", len(portableSSE), portableSSE)
			conn.Close()
		}
	}()
	state, err := OpenState(t.TempDir())
	require.NoError(t, err)
	proxy, connects := portableProxy(t)
	cfg := wire.Config{RootCAs: portableRoots(certServer), ProxyURL: proxy.URL}
	a := portableTransport(t, state, "account-a", cfg, 0)
	b := portableTransport(t, state, "account-b", cfg, 0)
	var sessions, installs []string
	for i, tr := range []*transport{a, a, b} {
		stream := i != 1
		request := portableRequest(t, t.Context(), "https://"+listener.Addr().String()+"/v1/responses?exact=1", stream, fmt.Sprintf("request-%d", i))
		resp, err := tr.RoundTrip(request)
		require.NoError(t, err)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		if stream {
			require.Equal(t, portableSSE, string(raw))
		} else {
			require.Contains(t, string(raw), `"status": "completed"`)
			require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		}
		require.Empty(t, resp.Header.Get("Connection"))
		require.Empty(t, resp.Header.Get("X-Private"))
		got := <-captures
		require.NoError(t, got.err)
		require.Equal(t, "POST /v1/responses?exact=1 HTTP/1.1\r\n", got.target)
		var order []string
		values := map[string]string{}
		for _, h := range got.headers {
			order = append(order, h.Name)
			values[h.Name] = h.Value
		}
		require.Equal(t, tr.o.Profile.HeaderOrder, order)
		require.Equal(t, "Bearer fixture-key", values["authorization"])
		require.Equal(t, "127.0.0.1", values["host"])
		var body map[string]any
		require.NoError(t, json.Unmarshal(got.payload, &body))
		require.Equal(t, "gpt-6.2-astra", body["model"])
		require.Equal(t, true, body["stream"])
		require.Equal(t, false, body["store"])
		require.Equal(t, "stay exact", body["instructions"])
		require.Contains(t, string(got.payload), fmt.Sprintf("request-%d", i))
		cm := body["client_metadata"].(map[string]any)
		require.Equal(t, values["session-id"], body["prompt_cache_key"])
		require.Equal(t, values["session-id"], cm["session_id"])
		require.Equal(t, values["x-codex-turn-metadata"], cm["x-codex-turn-metadata"])
		var tm map[string]any
		require.NoError(t, json.Unmarshal([]byte(values["x-codex-turn-metadata"]), &tm))
		require.Equal(t, "gpt-6.2-astra", tm["model"])
		require.Equal(t, cm["x-codex-installation-id"], tm["installation_id"])
		sessions = append(sessions, values["session-id"])
		installs = append(installs, tm["installation_id"].(string))
		require.Zero(t, tr.helpers)
		require.Zero(t, tr.Status().InFlight)
		require.Equal(t, "ok", tr.Status().Recent[len(tr.Status().Recent)-1].Outcome)
	}
	require.Equal(t, sessions[0], sessions[1])
	require.NotEqual(t, sessions[0], sessions[2])
	require.Equal(t, installs[0], installs[1])
	require.NotEqual(t, installs[0], installs[2])
	require.Equal(t, int32(3), connects.Load())
}

func TestPortableCodexFailuresAndCleanup(t *testing.T) {
	for _, mode := range []string{"truncated", "oversize", "unterminated", "cancel", "close", "rate-limit", "certificate", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			var reached atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached.Add(1)
				if mode == "cancel" || mode == "close" {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				if mode == "rate-limit" {
					w.Header().Set("Retry-After", "7")
					w.WriteHeader(429)
					_, _ = io.WriteString(w, `{"error":"slow down"}`)
					return
				}
				if mode == "truncated" {
					w.Header().Set("Content-Length", "100")
					_, _ = io.WriteString(w, "short")
					return
				}
				if mode == "unterminated" {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				_, _ = io.WriteString(w, strings.Repeat("x", 64))
			}))
			defer server.Close()
			state, err := OpenState(t.TempDir())
			require.NoError(t, err)
			cfg := wire.Config{RootCAs: portableRoots(server)}
			var proxyCalls atomic.Int32
			if mode == "certificate" {
				cfg.RootCAs = nil
			}
			if mode == "proxy" {
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxyCalls.Add(1); w.WriteHeader(403) }))
				defer proxy.Close()
				cfg.ProxyURL = proxy.URL
			}
			limit := int64(1024)
			if mode == "oversize" {
				limit = 32
			}
			tr := portableTransport(t, state, "account", cfg, limit)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			resp, err := tr.RoundTrip(portableRequest(t, ctx, server.URL+"/v1/responses", true, mode))
			if mode == "certificate" || mode == "proxy" {
				require.Error(t, err)
				require.Zero(t, reached.Load())
				if mode == "proxy" {
					require.Equal(t, int32(1), proxyCalls.Load())
				}
				require.Equal(t, "transport_error", tr.Status().Recent[0].Outcome)
				return
			}
			require.NoError(t, err)
			if mode == "cancel" {
				cancel()
				require.Eventually(t, func() bool { return tr.Status().InFlight == 0 && tr.Status().Pool.Active == 0 }, time.Second, time.Millisecond)
			}
			if mode == "close" {
				readDone := make(chan error, 1)
				go func() { _, err := io.ReadAll(resp.Body); readDone <- err }()
				require.NoError(t, resp.Body.Close())
				select {
				case err := <-readDone:
					require.Error(t, err)
				case <-time.After(time.Second):
					t.Fatal("Close did not unblock Read")
				}
			} else {
				raw, readErr := io.ReadAll(resp.Body)
				if mode == "rate-limit" {
					require.NoError(t, readErr)
					require.Equal(t, 429, resp.StatusCode)
					require.Equal(t, "7", resp.Header.Get("Retry-After"))
					require.Equal(t, `{"error":"slow down"}`, string(raw))
				} else {
					require.Error(t, readErr)
				}
			}
			require.NoError(t, resp.Body.Close())
			require.NoError(t, resp.Body.Close())
			require.Zero(t, tr.Status().InFlight)
			require.Zero(t, tr.Status().Pool.Active)
			require.Len(t, tr.Status().Recent, 1)
			want := "truncated"
			if mode == "cancel" {
				want = "canceled"
			}
			if mode == "rate-limit" {
				want = "upstream_error"
			}
			require.Equal(t, want, tr.Status().Recent[0].Outcome)
			tr.Close()
			require.Zero(t, tr.Status().Pool.Idle)
		})
	}
}

func TestPortableCodexRetirementAndFoldCap(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, portableSSE)
	}))
	defer server.Close()
	state, err := OpenState(t.TempDir())
	require.NoError(t, err)
	for _, stream := range []bool{false, true} {
		tr := portableTransport(t, state, "account", wire.Config{RootCAs: portableRoots(server)}, 32)
		resp, err := tr.RoundTrip(portableRequest(t, t.Context(), server.URL+"/v1/responses", stream, "cap"))
		if stream {
			require.NoError(t, err)
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		require.Error(t, err)
		require.Equal(t, "truncated", tr.Status().Recent[0].Outcome)
		require.Zero(t, tr.Status().InFlight)
		require.Zero(t, tr.Status().Pool.Active)
	}
	tr := portableTransport(t, state, "account", wire.Config{RootCAs: portableRoots(server)}, 0)
	resp, err := tr.RoundTrip(portableRequest(t, t.Context(), server.URL+"/v1/responses", true, "retire"))
	require.NoError(t, err)
	tr.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.True(t, bytes.Equal(raw, []byte(portableSSE)))
	require.NoError(t, resp.Body.Close())
	require.Zero(t, tr.Status().Pool.Idle)
	_, err = tr.RoundTrip(portableRequest(t, t.Context(), server.URL+"/v1/responses", true, "closed"))
	require.ErrorIs(t, err, egress.ErrClosed)
}
