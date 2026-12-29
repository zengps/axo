package registry

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/egress"
)

// standardHTTPS is the wire policy inside the generation's observed client.
// It retains the admitted resource and credential digest, not the API key.
type standardHTTPS struct {
	*http.Transport
	target url.URL
	key    [sha256.Size]byte
}

func newStandardHTTPS(config Config) (egress.Transport, error) {
	if config.Persona != egress.KindCodexCLI || config.AccountID <= 0 {
		return nil, errors.New("standard HTTPS requires a Codex account")
	}
	exit, err := parseExplicitProxyURL(config.ProxyURL)
	if err != nil {
		return nil, errors.New("standard HTTPS requires an explicit account proxy")
	}
	u, err := url.Parse(config.StandardResponsesURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || u.EscapedPath() != u.Path ||
		!strings.HasSuffix(u.Path, "/v1/responses") || path.Clean(u.Path) != u.Path || u.String() != config.StandardResponsesURL {
		return nil, errors.New("standard HTTPS requires a canonical HTTPS Responses URL")
	}
	t := &standardHTTPS{target: *u}
	if len(config.KeyID) != 2*len(t.key) || strings.ToLower(config.KeyID) != config.KeyID {
		return nil, errors.New("standard HTTPS requires a full credential digest")
	}
	if _, err := hex.Decode(t.key[:], []byte(config.KeyID)); err != nil {
		return nil, errors.New("standard HTTPS requires a full credential digest")
	}

	// An independent net/http pool, including the CONNECT/SOCKS handshake
	// and crypto/tls system roots + hostname verification for each TLS hop.
	// Never clone a process-global proxy, TLS config, or dial hook. HTTP/1
	// avoids HTTP/2's automatic REFUSED_STREAM retries of non-idempotent POSTs.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	t.Transport = &http.Transport{
		Proxy:                 http.ProxyURL(exit),
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		Protocols:             protocols,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
	return newObservedProxyClient(config, StandardHTTPS, &http.Client{Transport: t}), nil
}

func (t *standardHTTPS) RoundTrip(req *http.Request) (*http.Response, error) {
	out, err := t.outbound(req)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	// A single RoundTrip, never Client.Do: return redirects and errors to the
	// caller without following Location, pre-reading or decoding the response.
	return t.Transport.RoundTrip(out)
}

func (t *standardHTTPS) outbound(req *http.Request) (*http.Request, error) {
	if err := context.Cause(req.Context()); err != nil {
		return nil, err
	}
	if req.Method != http.MethodPost || req.URL == nil || *req.URL != t.target ||
		req.RequestURI != "" || (req.Host != "" && req.Host != t.target.Host) {
		return nil, errors.New("standard HTTPS request does not match the admitted POST resource")
	}

	headers := make(http.Header, 5)
	for name, values := range req.Header {
		name = http.CanonicalHeaderKey(name)
		switch name {
		case "Host":
			return nil, errors.New("standard HTTPS disallows a Host header override")
		case "Authorization", "Content-Type", "Openai-Organization", "Openai-Project":
			if len(values) != 1 || headers[name] != nil {
				return nil, errors.New("standard HTTPS requires unambiguous request headers")
			}
		case "Accept":
		default:
			continue
		}
		headers[name] = append(headers[name], values...)
	}
	scheme, key, ok := strings.Cut(headers.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || key == "" || strings.ContainsFunc(key, func(r rune) bool {
		return r <= ' ' || r > '~' || r == ','
	}) {
		return nil, errors.New("standard HTTPS requires one bearer credential")
	}
	sum := sha256.Sum256([]byte(key))
	if subtle.ConstantTimeCompare(sum[:], t.key[:]) != 1 {
		return nil, errors.New("standard HTTPS credential does not match this generation")
	}

	// Start clean: no replay callback, trailers, transfer-encoding, cookies,
	// custom UA, client identity headers or proxy credentials from the request.
	// Copy the URL value: Response.Request must never expose the generation's
	// own mutable URL. Only the caller's streaming body and cancellation pass on.
	target := t.target
	return (&http.Request{
		Method:        http.MethodPost,
		URL:           &target,
		Host:          target.Host,
		Header:        headers,
		Body:          req.Body,
		ContentLength: req.ContentLength,
		Cancel:        req.Cancel, //nolint:staticcheck // Preserve legacy net/http cancellation as well as Context.
	}).WithContext(req.Context()), nil
}
