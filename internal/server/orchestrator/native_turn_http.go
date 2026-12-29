package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/looplj/axonhub/llm/httpclient"
)

// Only a known HTTP client with a stable, body-transparent transport can be
// pinned. Never replace an unknown transport, bypass proxy/TLS configuration,
// follow a redirect or let net/http rewind/resend a non-idempotent generation.
func nativeSingleSendClient(source *httpclient.HttpClient, generation, compact string) *httpclient.HttpClient {
	if source == nil || source.GetNativeClient() == nil {
		return nil
	}
	c := *source.GetNativeClient()
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	t, ok := base.(*http.Transport)
	if !ok || c.Jar != nil {
		return nil
	}
	t = t.Clone()
	if t.Proxy != nil {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, generation, nil)
		if err != nil {
			return nil
		}
		exit, err := t.Proxy(req)
		if err != nil {
			return nil
		}
		// Freeze the actual selected proxy, including direct. Querying again
		// for the compact URL could select another exit in a custom PAC.
		t.Proxy = func(*http.Request) (*url.URL, error) { return exit, nil }
	}
	// HTTP/2 can retry a refused stream below http.Client, even with POST.
	// Fresh HTTP/1 connections and a non-rewindable body instead fail once.
	t.DisableKeepAlives = true
	t.ForceAttemptHTTP2 = false
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	t.TLSNextProto = nil
	if t.TLSClientConfig != nil {
		t.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.Transport = nativeOneExchange{t, generation, compact}
	return httpclient.NewHttpClientWithClient(&c)
}

type nativeOneExchange struct {
	next                *http.Transport
	generation, compact string
}

func (t nativeOneExchange) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.Body == nil || req.ContentLength <= 0 ||
		(req.URL.String() != t.generation && req.URL.String() != t.compact) {
		return nil, errors.New("native Responses dispatch is not the admitted resource")
	}
	if err := httpclient.CheckDispatchGuard(req.Context()); err != nil {
		return nil, err
	}
	one := *req
	one.GetBody = nil
	res, err := t.next.RoundTrip(&one)
	if err != nil {
		return nil, err
	}
	// httpclient accepts 3xx as transport successes, including when a decoder
	// can parse their bodies. They are not successful Responses operations.
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		_ = res.Body.Close()
		return nil, nativeNoReplay{&httpclient.Error{Method: req.Method, URL: req.URL.String(), StatusCode: res.StatusCode, Status: res.Status, Headers: res.Header}}
	}
	// An event-stream-shaped body behind another response media type is not
	// proof that the provider sent Responses events. Preserve the normal
	// reader but disallow native SSE recovery for this exchange.
	if strings.EqualFold(req.Header.Get("Accept"), "text/event-stream") {
		if signal, _ := req.Context().Value(nativeEventMediaKey{}).(*bool); signal != nil {
			*signal = res.StatusCode == http.StatusOK && strings.EqualFold(strings.TrimSpace(strings.Split(res.Header.Get("Content-Type"), ";")[0]), "text/event-stream") && res.Header.Get("Retry-After") == ""
		}
	}
	return res, nil
}

type nativeEventMediaKey struct{}
