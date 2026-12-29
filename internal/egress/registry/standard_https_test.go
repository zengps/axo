package registry

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/looplj/axonhub/internal/egress"
)

const standardTestKey = "fixture-responses-key"

func standardTestConfig() Config {
	sum := sha256.Sum256([]byte(standardTestKey))
	return Config{Persona: egress.KindCodexCLI, AccountID: 19, KeyID: hex.EncodeToString(sum[:]),
		ProxyURL: "http://alice:proxy-secret@127.0.0.1:3128", StandardResponsesURL: "https://api.example.invalid/team/v1/responses"}
}

func standardTestTransport(t *testing.T, cfg Config) (*plain, *standardHTTPS) {
	t.Helper()
	tr, err := newStandardHTTPS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.Close)
	p := tr.(*plain)
	return p, p.client.Transport.(*standardHTTPS)
}

func standardTestRequest(t *testing.T, cfg Config, body string) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, cfg.StandardResponsesURL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+standardTestKey)
	return r
}

func TestStandardHTTPSRejectsUnboundConfiguration(t *testing.T) {
	for _, raw := range []string{"", "http://example.org/v1/responses", "https://example.org/v1/chat/completions",
		"https://user@example.org/v1/responses", "https://example.org/v1/responses?", "https://example.org/v1/responses#",
		"https://example.org/team/../v1/responses", "https://example.org/%2Fteam/v1/responses"} {
		cfg := standardTestConfig()
		cfg.StandardResponsesURL = raw
		if tr, err := newStandardHTTPS(cfg); err == nil || tr != nil {
			t.Fatalf("accepted target %q", raw)
		}
	}
	for _, mutate := range []func(*Config){
		func(c *Config) { c.ProxyURL = "" }, func(c *Config) { c.ProxyURL = "direct" },
		func(c *Config) { c.ProxyURL = "ftp://alice:proxy-secret@example.org" },
		func(c *Config) { c.KeyID = c.KeyID[:16] }, func(c *Config) { c.KeyID = strings.Repeat("z", 64) },
		func(c *Config) { c.KeyID = strings.ToUpper(c.KeyID) },
	} {
		cfg := standardTestConfig()
		mutate(&cfg)
		if tr, err := newStandardHTTPS(cfg); err == nil || tr != nil || strings.Contains(err.Error(), "proxy-secret") {
			t.Fatal("invalid generation accepted or proxy credential disclosed")
		}
	}
}

func TestStandardHTTPSProxyFailureHasNoFallback(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://environment.invalid:80")
	t.Setenv("NO_PROXY", "*")
	for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			cfg := standardTestConfig()
			cfg.ProxyURL = scheme + "://alice:proxy-secret@exit.invalid:3128"
			tr, policy := standardTestTransport(t, cfg)
			offline := errors.New("fixture proxy offline")
			var attempts atomic.Int32
			policy.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
				attempts.Add(1)
				if addr != "exit.invalid:3128" {
					t.Errorf("attempt to bypass the account proxy: %s", addr)
				}
				return nil, offline
			}
			if _, err := tr.RoundTrip(standardTestRequest(t, cfg, "{}")); !errors.Is(err, offline) || attempts.Load() != 1 {
				t.Fatalf("expected the single explicit proxy failure, got %v (%d dials)", err, attempts.Load())
			}
		})
	}
}

type standardUnsentBody struct{ closes int }

func (*standardUnsentBody) Read([]byte) (int, error) { panic("read a locally rejected body") }
func (b *standardUnsentBody) Close() error           { b.closes++; return nil }

func TestStandardHTTPSRejectsBeforeDispatch(t *testing.T) {
	cfg := standardTestConfig()
	tr, policy := standardTestTransport(t, cfg)
	var dials atomic.Int32
	policy.DialContext = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("unexpected dial")
	}
	for name, mutate := range map[string]func(*http.Request){
		"method":         func(r *http.Request) { r.Method = http.MethodGet },
		"nil URL":        func(r *http.Request) { r.URL = nil },
		"other host":     func(r *http.Request) { r.URL.Host = "other.invalid"; r.Host = "" },
		"other resource": func(r *http.Request) { r.URL.Path += "/compact" },
		"host override":  func(r *http.Request) { r.Host = "other.invalid" },
		"host header":    func(r *http.Request) { r.Header["hOsT"] = []string{"other.invalid"} },
		"opaque URL":     func(r *http.Request) { r.URL.Opaque = "//" + r.URL.Host + r.URL.Path },
		"escaped path":   func(r *http.Request) { r.URL.RawPath = "/te%61m/v1/responses" },
		"userinfo":       func(r *http.Request) { r.URL.User = url.User("fixture") },
		"query":          func(r *http.Request) { r.URL.RawQuery = "extra=1" },
		"empty query":    func(r *http.Request) { r.URL.ForceQuery = true },
		"fragment":       func(r *http.Request) { r.URL.Fragment = "extra" },
		"URI override":   func(r *http.Request) { r.RequestURI = "/elsewhere" },
		"missing key":    func(r *http.Request) { r.Header.Del("Authorization") },
		"rotated key":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer fixture-other-key") },
		"other scheme":   func(r *http.Request) { r.Header.Set("Authorization", "Basic "+standardTestKey) },
		"extra space":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+standardTestKey+" ") },
		"repeated key":   func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+standardTestKey) },
		"case collision": func(r *http.Request) { r.Header["authorization"] = []string{"Bearer fixture-other-key"} },
	} {
		t.Run(name, func(t *testing.T) {
			r := standardTestRequest(t, cfg, "input")
			body := new(standardUnsentBody)
			r.Body = body
			mutate(r)
			if res, err := tr.RoundTrip(r); err == nil || res != nil || strings.Contains(err.Error(), "fixture-") {
				t.Fatal("invalid request accepted or credential disclosed")
			}
			if body.closes != 1 || dials.Load() != 0 || tr.Status().InFlight != 0 {
				t.Fatal("rejection did not release the unsent body locally")
			}
		})
	}
	tr.Close()
	r := standardTestRequest(t, cfg, "retired")
	body := new(standardUnsentBody)
	r.Body = body
	if _, err := tr.RoundTrip(r); !errors.Is(err, egress.ErrClosed) || body.closes != 1 || dials.Load() != 0 {
		t.Fatal("retired generation did not close the unsent body locally")
	}
}

// The proxy only ever connects to the fixture listener, never to a supplied
// hostname. Require configured proxy auth (not client auth) on every CONNECT.
func standardTestProxy(t *testing.T, origin *httptest.Server) (string, *atomic.Int32) {
	t.Helper()
	var connects atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connects.Add(1)
		if r.Method != http.MethodConnect || r.Header.Get("Proxy-Authorization") != "Basic YWxpY2U6cHJveHktc2VjcmV0" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		up, err := net.Dial("tcp", origin.Listener.Addr().String())
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer up.Close()
		down, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer down.Close()
		if _, err := io.WriteString(down, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
		_, _ = io.Copy(down, up)
	}))
	t.Cleanup(s.Close)
	return strings.Replace(s.URL, "://", "://alice:proxy-secret@", 1), &connects
}

func TestStandardHTTPSVerifiesOriginIndependentlyOfDefaultTransport(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unverified TLS connection received a POST")
	}))
	t.Cleanup(origin.Close)
	exit, connects := standardTestProxy(t, origin)
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	old := http.DefaultTransport
	http.DefaultTransport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("global dial") }}
	t.Cleanup(func() { http.DefaultTransport = old })
	t.Setenv("NO_PROXY", "*")
	cfg := standardTestConfig()
	cfg.StandardResponsesURL = origin.URL + "/v1/responses"
	cfg.ProxyURL = exit
	tr, _ := standardTestTransport(t, cfg)
	_, err := tr.RoundTrip(standardTestRequest(t, cfg, "{}"))
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) || connects.Load() != 1 {
		t.Fatalf("wanted root verification via configured proxy, got %v (CONNECTs %d)", err, connects.Load())
	}

	cfg.StandardResponsesURL = "https://not-in-certificate.invalid/v1/responses"
	other, policy := standardTestTransport(t, cfg)
	policy.TLSClientConfig = &tls.Config{RootCAs: roots} // Trust the test CA, not the other hostname.
	_, err = other.RoundTrip(standardTestRequest(t, cfg, "{}"))
	var mismatch x509.HostnameError
	if !errors.As(err, &mismatch) || connects.Load() != 2 {
		t.Fatalf("wanted TLS hostname verification via proxy, got %v (CONNECTs %d)", err, connects.Load())
	}
}

func TestStandardHTTPSWireAndBodyLifecycle(t *testing.T) {
	const payload = " { \"input\" : [], \"stream\": true }\n"
	const frames = "event: response.completed\ndata: {\"usage\":{\"input_tokens\":17}}\n\n"
	for _, tc := range []struct {
		name, media, reply string
		status             int
	}{
		{"SSE", "text/event-stream", frames, http.StatusOK},
		{"rate limit", "application/json", `{"error":"quota"}`, http.StatusTooManyRequests},
		{"redirect", "text/plain", "redirect body", http.StatusTemporaryRedirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			ctx, cancel := context.WithCancel(limit)
			defer cancel()
			var posts atomic.Int32
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				b, err := io.ReadAll(r.Body)
				if err != nil || string(b) != payload || r.Method != http.MethodPost || r.URL.RequestURI() != "/tenant/v1/responses" {
					t.Error("upstream POST changed")
				}
				want := http.Header{"Authorization": {"Bearer " + standardTestKey}, "Content-Type": {"application/json"}, "Accept": {"text/event-stream"},
					"Openai-Organization": {"org-fixture"}, "Openai-Project": {"proj-fixture"}, "User-Agent": {"Go-http-client/1.1"}}
				h := r.Header.Clone()
				h.Del("Content-Length") // transport-owned framing
				if !reflect.DeepEqual(h, want) || len(r.Trailer) != 0 {
					t.Error("upstream headers were not exactly the permitted API headers and real Go user agent")
				}
				w.Header().Set("Content-Type", tc.media)
				w.Header().Set("Retry-After", "15")
				if tc.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "/tenant/v1/responses")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
				if tc.status == http.StatusOK {
					// Withhold EOF. The caller must be able to consume the usage
					// frame and cancel the still-live stream without a second POST.
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-limit.Done():
					}
				}
			}))
			t.Cleanup(origin.Close)
			cfg := standardTestConfig()
			cfg.ProxyURL, _ = standardTestProxy(t, origin)
			cfg.StandardResponsesURL = origin.URL + "/tenant/v1/responses"
			tr, policy := standardTestTransport(t, cfg)
			roots := x509.NewCertPool()
			roots.AddCert(origin.Certificate())
			policy.TLSClientConfig = &tls.Config{RootCAs: roots}
			r := standardTestRequest(t, cfg, payload).WithContext(ctx)
			r.Header = http.Header{"authorization": {"Bearer " + standardTestKey}, "Content-Type": {"application/json"}, "Accept": {"text/event-stream"},
				"OpenAI-Organization": {"org-fixture"}, "OpenAI-Project": {"proj-fixture"}, "user-agent": {"spoofed"}, "Cookie": {"id=private"},
				"Session-Id": {"untrusted"}, "X-Codex-Turn-Metadata": {"untrusted"}, "Idempotency-Key": {"replay"}, "X-Idempotency-Key": {"replay"},
				"Forwarded": {"host=other.invalid"}, "Proxy-Authorization": {"Basic untrusted"}}
			r.Trailer = http.Header{"X-Trailer": {"untrusted"}}
			r.TransferEncoding = []string{"chunked"}
			r.GetBody = func() (io.ReadCloser, error) { panic("attempted body replay") }
			out, err := policy.outbound(r)
			if err != nil || out.Body != r.Body || out.GetBody != nil || out.Trailer != nil || len(out.TransferEncoding) != 0 {
				t.Fatal("outbound body is not the original one-shot stream")
			}
			res, err := tr.RoundTrip(r)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if s := tr.Status(); s.Kind != StandardHTTPS || s.AccountID != cfg.AccountID || s.InFlight != 1 || strings.Contains(s.Proxy, "proxy-secret") {
				t.Fatal("open response lost generation identity, redaction or inflight ownership")
			}
			tr.Close() // retire without aborting this stream
			b := make([]byte, len(tc.reply))
			if _, err := io.ReadFull(res.Body, b); err != nil || string(b) != tc.reply || res.StatusCode != tc.status || res.Header.Get("Retry-After") != "15" {
				t.Fatal("upstream status, headers or body changed")
			}
			var endError error
			if tc.status == http.StatusOK {
				cancel()
				endError = context.Canceled
			}
			rest, err := io.ReadAll(res.Body)
			if len(rest) != 0 || !errors.Is(err, endError) || posts.Load() != 1 {
				t.Fatalf("unexpected end of stream: %v (%d POSTs)", err, posts.Load())
			}
			if s := tr.Status(); !s.Closed || s.InFlight != 0 || len(s.Recent) != 1 || s.Recent[0].Status != tc.status {
				t.Fatal("generation did not finish exactly one exchange")
			}
		})
	}
}

func TestStandardHTTPSCanceledBeforeSend(t *testing.T) {
	cfg := standardTestConfig()
	tr, _ := standardTestTransport(t, cfg)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := standardTestRequest(t, cfg, "{}").WithContext(ctx)
	body := new(standardUnsentBody)
	r.Body = body
	if _, err := tr.RoundTrip(r); !errors.Is(err, context.Canceled) || body.closes != 1 {
		t.Fatal("cancellation must reach the caller and close the unsent body")
	}
	if s := tr.Status(); s.InFlight != 0 || len(s.Recent) != 1 || s.Recent[0].Outcome != "canceled" {
		t.Fatal("canceled exchange left inflight or misclassified")
	}
}
