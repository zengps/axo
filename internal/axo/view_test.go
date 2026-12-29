package axo

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/egress"
	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestCredentialViewEffectiveExitFollowsIsolationNotAccountPresence(t *testing.T) {
	account := storedAccount{Account: Account{ID: 1, ProxyURL: "http://account-user:account-secret@127.0.0.1:10081"}}
	for _, test := range []struct {
		name string
		isolation string
		account storedAccount
		proxy *httpclient.ProxyConfig
		source string
		display string
	}{
		{"strict account only", "strict", account, &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}, "account", "http://***@127.0.0.1:10081"},
		{"strict missing exit never falls back", "strict", storedAccount{}, &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: "http://127.0.0.1:10082"}, "unconfigured", "unconfigured"},
		{"standard ignores account exit", "standard", account, &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}, "direct", "direct"},
		{"standard channel auth masked", "standard", account, &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: "http://127.0.0.1:10082", Username: "channel-user", Password: "channel-secret"}, "channel", "http://***@127.0.0.1:10082"},
		{"nil proxy remains environment even for loopback direct", "standard", account, nil, "environment", "direct"},
		{"explicit environment remains environment", "standard", account, &httpclient.ProxyConfig{Type: httpclient.ProxyTypeEnvironment}, "environment", "direct"},
		{"invalid channel proxy is not direct", "standard", account, &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL}, "unconfigured", "unconfigured"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ch := &ent.Channel{BaseURL: "https://127.0.0.1/v1", Settings: &objects.ChannelSettings{Proxy: test.proxy}}
			display, source := restEffectiveProxy(ch, testConfig(objects.ChannelEgressConfig{Isolation: test.isolation}), test.account)
			require.Equal(t, test.source, source)
			require.Equal(t, test.display, display)
			require.NotContains(t, display, "secret")
			require.NotContains(t, display, "user")
		})
	}
}

// This transport provides hostile status strings only. No request is sent or
// successful response fabricated; RoundTrip fails if unexpectedly exercised.
type restStatusTransport struct{}

func (*restStatusTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("status-only fixture must never send a request")
}
func (*restStatusTransport) CloseIdleConnections() {}
func (*restStatusTransport) Close() {}
func (*restStatusTransport) Status() egress.Status {
	return egress.Status{Kind: egress.KindCodexCLI, AccountID: 1, Proxy: "http://proxy-user:proxy-secret@127.0.0.1:10081/?token=query-secret#fragment-secret",
		InFlight: 2, Pool: egress.PoolStats{Active: 2, Dials: 3},
		Recent: []egress.Event{{Status: http.StatusOK, InstallationID: "install-marker-secret", Session: "session-secret", Error: "raw-error-secret", RetryAfter: "header-secret"}}}
}

func TestRESTStatusSerializesOnlySafeTransportSummaries(t *testing.T) {
	f := restSetup(t)
	s, err := activeStore()
	require.NoError(t, err)
	reg := registry.New(func(registry.Config) (egress.Transport, error) { return &restStatusTransport{}, nil })
	_, release, err := reg.Acquire(registry.Config{
		ChannelID: 1, ChannelName: "fixture channel", KeyID: CredentialID("raw-key-secret"), KeyName: "raw-key-secret",
		Namespace: "namespace-secret", ProxyURL: "http://proxy-user:proxy-secret@127.0.0.1:10081",
		CapturePath: "capture-secret", ClientHelloHex: "clienthello-secret", Overrides: []byte(`{"secret":"override-secret"}`),
	})
	require.NoError(t, err)
	defer release()
	s.mu.Lock()
	s.registry.Close()
	s.registry = reg
	s.mu.Unlock()
	response := restRequest(t, f.router, http.MethodGet, "/status", nil, http.StatusOK)
	for _, secret := range []string{"raw-key-secret", "namespace-secret", "proxy-user", "proxy-secret", "query-secret", "fragment-secret", "capture-secret", "clienthello-secret", "override-secret", "install-marker-secret", "session-secret", "raw-error-secret", "header-secret"} {
		require.NotContains(t, response.Body.String(), secret)
	}
	status := restJSON[StatusView](t, response)
	require.Len(t, status.Transports, 1)
	require.Equal(t, "inference", status.Transports[0].Stack)
	require.Equal(t, "http://***@127.0.0.1:10081/", status.Transports[0].Proxy)
	require.Equal(t, 2, status.Transports[0].InFlight)
	require.Equal(t, int64(3), status.Transports[0].Pool.Dials)
	require.Equal(t, "session-secr…", status.Transports[0].Session)
	require.Equal(t, "install-mark…", status.Transports[0].InstallationID)
	require.Equal(t, "configuration_ok", status.Checks[0].Code)
}

func TestCredentialIDValidationRequiresFullCanonicalDigest(t *testing.T) {
	id := CredentialID("exact raw key")
	require.True(t, validCredentialID(id))
	for _, invalid := range []string{"", "key-1", id[:63], id + "0", "G" + id[1:]} {
		require.False(t, validCredentialID(invalid))
	}
}
