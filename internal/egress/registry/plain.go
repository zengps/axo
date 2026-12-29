package registry

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/looplj/axonhub/internal/egress"
	"golang.org/x/net/proxy"
)

// RedactProxy renders a proxy URL without credentials and without a query or
// fragment. The credentials become a literal "***": URL.String would escape
// the asterisks, which reads like a corrupted address on the page.
func RedactProxy(raw string) string {
	if raw == "" {
		return "direct"
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "invalid proxy"
	}
	hadCredentials := parsed.User != nil
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	display := parsed.String()
	if hadCredentials {
		if index := strings.Index(display, "://"); index >= 0 {
			display = display[:index+3] + "***@" + display[index+3:]
		}
	}
	return display
}

// plain tracks exchanges and owns the pool lifecycle for non-emulating
// transports. The underlying RoundTripper owns the outbound request policy.
type plain struct {
	mu      sync.Mutex
	client  *http.Client
	kind    string
	account int
	proxy   string
	active  int
	closed  bool
	events  *egress.Ring
}

func newPlain(config Config) (egress.Transport, error) {
	if config.AccountID == 0 || config.ProxyURL == "" {
		return nil, fmt.Errorf("strict egress requires an account with a non-empty proxy")
	}
	client, err := newExplicitProxyClient(config.ProxyURL)
	if err != nil {
		return nil, fmt.Errorf("account %d: invalid proxy configuration", config.AccountID)
	}
	return newObservedProxyClient(config, egress.KindPlain, client), nil
}

func newObservedProxyClient(config Config, kind string, client *http.Client) *plain {
	return &plain{kind: kind, client: client, account: config.AccountID, proxy: RedactProxy(config.ProxyURL), events: egress.NewRing(100)}
}

func parseExplicitProxyURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("proxy url is empty")
	}
	proxyURL, err := url.Parse(raw)
	if err != nil || proxyURL.Opaque != "" || proxyURL.Hostname() == "" {
		return nil, fmt.Errorf("invalid proxy url")
	}
	switch proxyURL.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme: %s", proxyURL.Scheme)
	}
	if (proxyURL.Path != "" && proxyURL.Path != "/") || proxyURL.RawQuery != "" || proxyURL.ForceQuery || strings.Contains(raw, "#") {
		return nil, fmt.Errorf("proxy url must not contain a path, query or fragment")
	}
	host := proxyURL.Hostname()
	if strings.HasPrefix(proxyURL.Host, "[") {
		// net/url checks brackets, not whether the literal is a valid IP.
		address := host
		if zone := strings.LastIndexByte(address, '%'); zone >= 0 {
			address = address[:zone]
		}
		if net.ParseIP(address) == nil {
			return nil, fmt.Errorf("invalid proxy host")
		}
	} else if strings.Contains(host, ":") {
		return nil, fmt.Errorf("proxy IPv6 address must be bracketed")
	}
	if port := proxyURL.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, fmt.Errorf("invalid proxy port")
		}
	} else if strings.HasSuffix(proxyURL.Host, ":") {
		return nil, fmt.Errorf("invalid proxy port")
	}
	return proxyURL, nil
}

// newExplicitProxyClient keeps the source transport's pools and timeouts while
// routing every connection through the account's proxy, never the environment.
func newExplicitProxyClient(raw string) (*http.Client, error) {
	proxyURL, err := parseExplicitProxyURL(raw)
	if err != nil {
		return nil, err
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("default transport is not *http.Transport")
	}
	cloned := transport.Clone()
	switch proxyURL.Scheme {
	case "http", "https":
		cloned.Proxy = http.ProxyURL(proxyURL)
	case "socks5", "socks5h":
		// Preserve the source 30s timeout and keepalive for the proxy hop.
		socksDialer, err := proxy.FromURL(proxyURL, &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
		if err != nil {
			return nil, fmt.Errorf("invalid socks proxy: %w", err)
		}
		contextDialer, ok := socksDialer.(proxy.ContextDialer)
		if !ok {
			return nil, fmt.Errorf("socks proxy dialer does not support context")
		}
		cloned.Proxy = nil
		cloned.DialContext = contextDialer.DialContext
		// Custom TLS dialers could bypass DialContext and therefore the proxy.
		cloned.DialTLS = nil
		cloned.DialTLSContext = nil
	}
	return &http.Client{Transport: cloned}, nil
}

func (p *plain) RoundTrip(req *http.Request) (*http.Response, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, egress.ErrClosed
	}
	p.active++
	p.mu.Unlock()
	started := time.Now()
	var once sync.Once
	var firstTokenMu sync.Mutex
	var firstTokenMS int64
	markFirstToken := func() {
		firstTokenMu.Lock()
		defer firstTokenMu.Unlock()
		if firstTokenMS == 0 {
			firstTokenMS = time.Since(started).Milliseconds()
			if firstTokenMS == 0 {
				firstTokenMS = 1
			}
		}
	}
	firstToken := func() int64 {
		firstTokenMu.Lock()
		defer firstTokenMu.Unlock()
		return firstTokenMS
	}
	done := func(status int, err error) {
		once.Do(func() {
			outcome := "ok"
			message := ""
			if err != nil && err != io.EOF {
				outcome = "transport_error"
				// net errors can embed a proxy URL; don't retain it in event logs.
				message = "upstream transport failed"
				if req.Context().Err() != nil {
					outcome = "canceled"
					message = req.Context().Err().Error()
				}
			} else if status >= 400 {
				outcome = "upstream_error"
			}
			p.events.Add(egress.Event{At: time.Now(), Status: status, Outcome: outcome, DurationMS: time.Since(started).Milliseconds(), FirstTokenMS: firstToken(), Error: message})
			p.mu.Lock()
			p.active--
			closeIdle := p.closed && p.active == 0
			p.mu.Unlock()
			if closeIdle {
				p.client.CloseIdleConnections()
			}
		})
	}
	response, err := p.client.Transport.RoundTrip(req)
	if err != nil {
		done(0, err)
		return nil, err
	}
	if response.Body == nil {
		done(response.StatusCode, nil)
		return response, nil
	}
	response.Body = &observedBody{ReadCloser: response.Body, markFirstToken: markFirstToken, done: func(err error) { done(response.StatusCode, err) }}
	return response, nil
}

type observedBody struct {
	io.ReadCloser
	once           sync.Once
	markFirstToken func()
	done           func(error)
}

func (b *observedBody) Read(dst []byte) (int, error) {
	n, err := b.ReadCloser.Read(dst)
	if n > 0 {
		b.markFirstToken()
	}
	if err != nil {
		b.once.Do(func() { b.done(err) })
	}
	return n, err
}
func (b *observedBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { b.done(err) })
	return err
}
func (p *plain) CloseIdleConnections() { p.client.CloseIdleConnections() }
func (p *plain) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	// net/http closes idle sockets without interrupting active requests; a
	// request finishing after this call will run done and close its idle socket.
	p.client.CloseIdleConnections()
}
func (p *plain) Status() egress.Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return egress.Status{Kind: p.kind, AccountID: p.account, Proxy: p.proxy, InFlight: p.active, Closed: p.closed, Runtime: p.events.Summary(), Recent: p.events.Snapshot()}
}
