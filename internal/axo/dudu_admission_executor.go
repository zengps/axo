package axo

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
)

// AcquireDuduAdmissionExecutor retains the existing strict plain transport and
// its selected account proxy. It never falls back to a shared/environment client
// or selects an identity persona, and creates no UA or tool signature.
func AcquireDuduAdmissionExecutor(target EgressTarget, onDispatch func()) (pipeline.Executor, error) {
	settings := ChannelConfigFor(target.Channel)
	if settings.Isolation != IsolationStrict || (settings.Persona != "none" && settings.Persona != "headers") {
		return nil, NewDuduAdmissionError("dudu_proxy_unverified", "Dudu requires its existing strict account proxy without an identity persona", nil)
	}
	if target.CredentialRef == "" {
		return nil, NewDuduAdmissionError("dudu_credential_unverified", "Dudu requires the credential selected for this attempt", nil)
	}
	config, source, _, err := ResolveEgressConfig(target)
	if err != nil {
		return nil, NewDuduAdmissionError("dudu_proxy_unverified", "Dudu strict account proxy could not be resolved", err)
	}
	if source != ProxySourceAccount || config.AccountID <= 0 || config.ProxyURL == "" || config.Persona != "none" {
		return nil, NewDuduAdmissionError("dudu_proxy_unverified", "Dudu refuses a non-account exit", nil)
	}
	if proxy, err := url.Parse(config.ProxyURL); err != nil || !duduAdmissionProxy(proxy) {
		return nil, NewDuduAdmissionError("dudu_proxy_unverified", "Dudu requires the original authenticated local account proxy", nil)
	}
	s, err := activeStore()
	if err != nil {
		return nil, NewDuduAdmissionError("dudu_state_unavailable", "Dudu egress is unavailable", err)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.registry == nil {
		return nil, NewDuduAdmissionError("dudu_state_unavailable", "Dudu egress is unavailable", ErrNotInitialized)
	}
	client, release, err := s.registry.Acquire(config)
	if err != nil {
		return nil, NewDuduAdmissionError("dudu_proxy_unverified", "Dudu strict account transport could not be acquired", err)
	}
	copy := *client
	copy.Transport = &duduAdmissionTransport{next: client.Transport, lane: s.duduAdmission, credentialID: config.KeyID, onDispatch: onDispatch}
	exec := &acquiredExecutor{client: httpclient.NewHttpClientWithClient(&copy), release: release,
		meter: s.traffic.meter(config.ChannelID, true)}
	return s.observeAttempt(exec, config.ChannelID, config.ProxyURL), nil
}

// Admission is here, not at candidate selection or executor creation: headers
// and credential overrides are final, and each RoundTrip is a real send attempt.
type duduAdmissionTransport struct {
	next         http.RoundTripper
	lane         *duduAdmission
	credentialID string
	onDispatch   func()
}

func (t *duduAdmissionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.String() != duduAdmissionURL {
		return nil, NewDuduAdmissionError("dudu_endpoint_refused", "Dudu requires its fixed HTTPS Chat endpoint", nil)
	}
	auth := req.Header.Values("Authorization")
	if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") || CredentialID(strings.TrimPrefix(auth[0], "Bearer ")) != t.credentialID {
		return nil, NewDuduAdmissionError("dudu_credential_unverified", "Dudu authorization does not match the selected strict account", nil)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	observe, release, err := t.lane.acquire()
	if err != nil {
		return nil, err
	}
	// A buffered POST must not become replayable inside net/http.Transport if
	// a client forwarded an Idempotency-Key. Do not modify the header or body.
	noReplay := *req
	noReplay.GetBody = nil
	if t.onDispatch != nil {
		t.onDispatch()
	}
	response, err := t.next.RoundTrip(&noReplay)
	if err != nil {
		release()
		return nil, &duduAdmissionFailure{err: err}
	}
	observe(response)
	if response.StatusCode >= http.StatusBadRequest {
		// Headers (and the persisted cooldown) survive even a truncated/canceled
		// body read. Preserve the same bounded bytes as the ordinary HTTP client.
		var body []byte
		if response.Body != nil {
			httpclient.MeterResponse(req.Context(), response)
			body, _ = io.ReadAll(io.LimitReader(response.Body, httpclient.MaxErrorBodySize))
			_ = response.Body.Close()
		}
		release()
		return nil, &duduAdmissionFailure{err: &httpclient.Error{
			Method: req.Method, URL: duduAdmissionURL, StatusCode: response.StatusCode,
			Status: response.Status, Headers: response.Header, Body: body,
		}}
	}
	if response.Body == nil {
		release()
	} else {
		response.Body = &duduAdmissionBody{ReadCloser: response.Body, release: release}
	}
	return response, nil
}

func duduAdmissionProxy(proxy *url.URL) bool {
	if proxy == nil || proxy.Scheme != "http" || proxy.Hostname() != "127.0.0.1" || proxy.Port() != "7897" || proxy.User == nil || proxy.User.Username() == "" {
		return false
	}
	password, _ := proxy.User.Password()
	return password != "" && (proxy.Path == "" || proxy.Path == "/") && proxy.RawQuery == "" && !proxy.ForceQuery && proxy.Fragment == ""
}

type duduAdmissionBody struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (b *duduAdmissionBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}
