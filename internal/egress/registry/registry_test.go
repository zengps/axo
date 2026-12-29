package registry

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/looplj/axonhub/internal/egress"
)

type lifecycleTransport struct {
	mu     sync.Mutex
	closed bool
	closes int
}

func (s *lifecycleTransport) RoundTrip(*http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, egress.ErrClosed
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
}
func (s *lifecycleTransport) CloseIdleConnections() {}
func (s *lifecycleTransport) Close()                { s.mu.Lock(); defer s.mu.Unlock(); s.closed = true; s.closes++ }
func (s *lifecycleTransport) Status() egress.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return egress.Status{Closed: s.closed}
}

func TestPersonaRuntimeRequiresSupportedSChannelBackend(t *testing.T) {
	root := t.TempDir()
	helper := filepath.Join(root, "codex_xport.exe")
	if err := CheckPersonaRuntime("none", helper); err != nil {
		t.Fatal(err)
	}
	if err := CheckPersonaRuntime(egress.KindClaudeCode, helper); err != nil {
		t.Fatal(err)
	}
	err := CheckPersonaRuntime(egress.KindCodexCLI, helper)
	if err == nil || !strings.Contains(err.Error(), "Windows SChannel") {
		t.Fatalf("missing backend was accepted: %v", err)
	}
	if err := os.WriteFile(helper, []byte("synthetic helper; never executed"), 0600); err != nil {
		t.Fatal(err)
	}
	err = CheckPersonaRuntime(egress.KindCodexCLI, helper)
	if runtime.GOOS == "windows" {
		if err != nil {
			t.Fatal(err)
		}
	} else if err == nil || !strings.Contains(err.Error(), "Windows SChannel") {
		t.Fatalf("non-Windows host was accepted even with a helper file: %v", err)
	}
}

func TestPinnedGenerationSurvivesReplacementAndRetirement(t *testing.T) {
	var transports []*lifecycleTransport
	reg := New(func(Config) (egress.Transport, error) {
		transport := new(lifecycleTransport)
		transports = append(transports, transport)
		return transport, nil
	})
	t.Cleanup(reg.Close)
	config := Config{ChannelID: 1, KeyID: strings.Repeat("2", 64), AccountID: 3, Persona: egress.KindClaudeCode, Namespace: "stable", ProxyURL: "http://127.0.0.1:23123"}
	old, releaseOld, err := reg.Acquire(config)
	if err != nil {
		t.Fatal(err)
	}
	config.ProxyURL = "http://127.0.0.1:23124"
	newer, releaseNew, err := reg.Acquire(config)
	if err != nil {
		t.Fatal(err)
	}
	if response, err := old.Get("https://synthetic.invalid"); err != nil {
		t.Fatalf("configuration update retired a selected old request: %v", err)
	} else {
		_ = response.Body.Close()
	}
	entries := reg.Status()
	if len(entries) != 2 || !entries[0].Retired || entries[0].Status.Closed {
		t.Fatalf("old generation must remain live while pinned: %+v", entries)
	}
	releaseOld()
	releaseOld()
	if _, err := old.Get("https://synthetic.invalid"); !errors.Is(err, egress.ErrClosed) {
		t.Fatalf("released old generation should close: %v", err)
	}
	if transports[0].closes != 1 {
		t.Fatal("duplicate release closed a generation more than once")
	}
	if response, err := newer.Get("https://synthetic.invalid"); err != nil {
		t.Fatalf("old retirement affected new generation: %v", err)
	} else {
		_ = response.Body.Close()
	}
	reg.Retain(func(int, string) bool { return false })
	if response, err := newer.Get("https://synthetic.invalid"); err != nil {
		t.Fatalf("removing a key interrupted its pinned request: %v", err)
	} else {
		_ = response.Body.Close()
	}
	releaseNew()
	if _, err := newer.Get("https://synthetic.invalid"); !errors.Is(err, egress.ErrClosed) {
		t.Fatalf("removed generation remained active: %v", err)
	}
	if len(reg.Status()) != 0 {
		t.Fatal("retired generations were not collected")
	}
	reg.Close()
	if _, _, err := reg.Acquire(config); !errors.Is(err, egress.ErrClosed) {
		t.Fatalf("closed registry accepted a request: %v", err)
	}
}

func TestFailedReplacementNeverFallsBackToOldTransport(t *testing.T) {
	transport := new(lifecycleTransport)
	reg := New(func(config Config) (egress.Transport, error) {
		if config.ProxyURL == "unavailable" {
			return nil, errors.New("proxy unavailable")
		}
		return transport, nil
	})
	t.Cleanup(reg.Close)
	config := Config{ChannelID: 1, KeyID: strings.Repeat("1", 64), AccountID: 1, ProxyURL: "valid"}
	client, release, err := reg.Acquire(config)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	config.ProxyURL = "unavailable"
	if leaked, done, err := reg.Acquire(config); err == nil || leaked != nil || done != nil {
		t.Fatal("new configuration fell back to the old exit")
	}
	if response, err := client.Get("https://synthetic.invalid"); err != nil {
		t.Fatalf("failed replacement interrupted an old pinned request: %v", err)
	} else {
		_ = response.Body.Close()
	}
}

func TestProxyStatusNeverIncludesCredentials(t *testing.T) {
	got := RedactProxy("http://alice:secret@127.0.0.1:23123/?key=secret#secret")
	if strings.Contains(got, "alice") || strings.Contains(got, "secret") || !strings.Contains(got, "127.0.0.1:23123") {
		t.Fatalf("unsafe proxy display %q", got)
	}
}

func TestFullCredentialDigestSeparatesSlots(t *testing.T) {
	reg := New(func(Config) (egress.Transport, error) { return new(lifecycleTransport), nil })
	t.Cleanup(reg.Close)
	config := Config{ChannelID: 1, KeyID: strings.Repeat("0", 63) + "1", AccountID: 1}
	_, releaseFirst, err := reg.Acquire(config)
	if err != nil {
		t.Fatal(err)
	}
	releaseFirst()
	firstKey := config.KeyID
	config.KeyID = strings.Repeat("0", 63) + "2"
	_, releaseSecond, err := reg.Acquire(config)
	if err != nil {
		t.Fatal(err)
	}
	releaseSecond()
	if len(reg.Status()) != 2 {
		t.Fatal("different full credential digests shared a transport slot")
	}
	reg.Retain(func(channelID int, keyID string) bool { return channelID == 1 && keyID == firstKey })
	if len(reg.Status()) != 1 {
		t.Fatal("retention did not distinguish full credential digests")
	}
}

func TestExplicitProxyClientRejectsInvalidConfiguration(t *testing.T) {
	for _, raw := range []string{
		"", " ", "127.0.0.1:1080", "/proxy", "http://", "http:///proxy",
		"http:proxy", "http://:1080", "http://user@", "ftp://127.0.0.1:21",
		"http://127.0.0.1:abc", "http://127.0.0.1:", "http://127.0.0.1:0",
		"http://127.0.0.1:65536", "http://[not-an-ip]:1080", "http://::1:1080",
		"http://127.0.0.1:1080/path", "http://127.0.0.1:1080?query",
		"http://127.0.0.1:1080?", "http://127.0.0.1:1080#fragment",
	} {
		t.Run(raw, func(t *testing.T) {
			client, err := newExplicitProxyClient(raw)
			if err == nil || client != nil {
				t.Fatalf("invalid proxy %q returned a client", raw)
			}
		})
	}
}

func TestExplicitProxyClientPreservesPoolsAndIgnoresEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://environment.invalid:3128")
	t.Setenv("HTTPS_PROXY", "http://environment.invalid:3128")
	t.Setenv("ALL_PROXY", "socks5://environment.invalid:1080")
	t.Setenv("NO_PROXY", "*")
	defaults := http.DefaultTransport.(*http.Transport)
	request, err := http.NewRequest(http.MethodGet, "https://synthetic.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"http://alice:secret@127.0.0.1:23123", "https://127.0.0.1:23123/",
		"socks5://alice:secret@127.0.0.1:23123", "socks5h://127.0.0.1:23123",
		"http://localhost", "https://[::1]:23123", "socks5h://localhost",
	} {
		t.Run(raw, func(t *testing.T) {
			client, err := newExplicitProxyClient(raw)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.CloseIdleConnections)
			transport := client.Transport.(*http.Transport)
			if transport == defaults || transport.MaxIdleConns != defaults.MaxIdleConns || transport.MaxIdleConnsPerHost != defaults.MaxIdleConnsPerHost || transport.IdleConnTimeout != defaults.IdleConnTimeout || transport.TLSHandshakeTimeout != defaults.TLSHandshakeTimeout || transport.ResponseHeaderTimeout != defaults.ResponseHeaderTimeout || transport.ExpectContinueTimeout != defaults.ExpectContinueTimeout {
				t.Fatal("explicit proxy did not preserve the source pools and timeouts")
			}
			if strings.HasPrefix(raw, "socks") {
				if transport.Proxy != nil || transport.DialContext == nil || transport.DialTLS != nil || transport.DialTLSContext != nil {
					t.Fatal("SOCKS proxy left a route that could bypass its context dialer")
				}
			} else {
				if transport.Proxy == nil {
					t.Fatal("HTTP proxy left a direct route")
				}
				selected, err := transport.Proxy(request)
				if err != nil || selected == nil || selected.String() != raw {
					t.Fatal("HTTP proxy was not the explicitly configured account proxy")
				}
			}
		})
	}
}
