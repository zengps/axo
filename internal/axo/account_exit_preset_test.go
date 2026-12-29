package axo

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestAccountExitPresetDirectoryAndLegacyAccountEcho(t *testing.T) {
	f := restSetup(t)
	const address = "http://127.0.0.1:10881"
	const user, pass = "fixture-user", "fixture:p@ss/word"
	const private = "http://fixture-user:fixture%3Ap%40ss%2Fword@127.0.0.1:10881"
	entries := []savedExitPreset{
		{Name: "出口一", URL: address, Username: user, Password: pass},
		{Name: "出口一", URL: "socks5://127.0.0.1:10881"}, // Same port/name, different authentication and protocol.
		{Name: "https://legacy:private@host", URL: "https://[::1]:10882"},
		{Name: "dup-a", URL: "http://localhost:10882"}, {Name: "dup-b", URL: "http://localhost:10882"},
		{URL: private}, {URL: "https://localhost/?token=fixture-query-secret"}, {URL: "ftp://localhost"}, {URL: "http://127.0.0.1:65536"},
	}
	data, err := json.Marshal(entries)
	require.NoError(t, err)
	f.db.System.Create().SetKey(proxyPresetsKey).SetValue(string(data)).SaveX(f.ctx)
	account := restCreateAccount(t, f, "fixture account", private)
	require.Equal(t, address, account.ProxyURL)
	ch := restCreateChannel(t, f, "ordinary snapshot fixture", objects.ChannelCredentials{APIKey: "local-upstream-key"})
	restSaveChannel(t, f, ch.ID, testConfig(objects.ChannelEgressConfig{Isolation: IsolationStrict}), []objects.ChannelEgressBinding{{CredentialID: CredentialID("local-upstream-key"), AccountID: account.ID}}, http.StatusOK)

	list := restRequest(t, f.router, http.MethodGet, "/channel-exit-options", nil, http.StatusOK)
	require.Equal(t, "no-store", list.Header().Get("Cache-Control"))
	for _, text := range []string{user, "fixture%3A", "legacy:private", "fixture-query-secret", "local-upstream-key", "namespace", "username", "password", "client_hello", "credential_id", "accountExitPresetURL"} {
		require.False(t, strings.Contains(list.Body.String(), text), "private directory field leaked")
	}
	options := restJSON[channelExitOptionList](t, list)
	require.Equal(t, []channelExitPresetOption{{Name: "出口一", URL: address}, {Name: "出口一", URL: entries[1].URL}, {Name: "未命名出口", URL: entries[2].URL}}, options.Presets)
	require.Len(t, options.Accounts, 1)
	a := options.Accounts[0]
	require.NotNil(t, a.ExitURL)
	require.Equal(t, address, *a.ExitURL)
	require.Equal(t, []int{ch.ID}, a.ChannelIDs)
	require.Equal(t, 1, a.BindingCount)
	require.NotEmpty(t, a.Revision)
	require.True(t, a.EditSupported)
	require.Len(t, options.Profiles, 2)
	// Existing management endpoints must not re-expose newly resolved server
	// credentials, nor clear them when the old editor saves a different field.
	replies := []string{
		restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK).Body.String(),
		restRequest(t, f.router, http.MethodPut, "/accounts/1", restAccountInput{Name: "new name", Site: "fixture", ProxyURL: address}, http.StatusOK).Body.String(),
		restRequest(t, f.router, http.MethodPut, "/accounts/1/display-group", map[string]string{"display_group": "private"}, http.StatusOK).Body.String(),
	}
	for _, body := range replies {
		require.False(t, strings.Contains(body, user) || strings.Contains(body, "fixture%3A"), "account response disclosed proxy authentication")
	}
	config, source, _, err := ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, ch.ID), CredentialRef: "local-upstream-key"})
	require.NoError(t, err)
	require.Equal(t, ProxySourceAccount, source)
	u, err := url.Parse(config.ProxyURL)
	require.NoError(t, err)
	pw, ok := u.User.Password()
	require.True(t, ok && pw == pass && u.User.Username() == user, "a safe endpoint echo lost the account's authentication")
	// Authentication must not follow an explicit old-API edit to a different host.
	restRequest(t, f.router, http.MethodPut, "/accounts/1", restAccountInput{Name: "new name", Site: "fixture", ProxyURL: "http://localhost:10883"}, http.StatusOK)
	config, _, _, err = ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, ch.ID), CredentialRef: "local-upstream-key"})
	require.NoError(t, err)
	require.True(t, config.ProxyURL == "http://localhost:10883")
}

func TestAccountExitPresetExactLocalResolution(t *testing.T) {
	f := restSetup(t)
	other := enttest.NewEntClient(t, "sqlite3", ":memory:")
	defer other.Close()
	const address = "http://127.0.0.1:10881"
	const duplicate = "http://localhost:10882"
	f.db.System.Create().SetKey(proxyPresetsKey).SetValue(`[{"url":"` + address + `","username":"alpha","password":"only-A"},{"url":"` + duplicate + `"},{"url":"` + duplicate + `"}]`).SaveX(f.ctx)
	other.System.Create().SetKey(proxyPresetsKey).SetValue(`[{"url":"` + address + `","username":"beta","password":"only-B"},{"url":"http://localhost:10883"}]`).SaveX(f.ctx)
	first, err := resolveAccountExitPreset(f.ctx, f.db, address)
	require.NoError(t, err)
	second, err := resolveAccountExitPreset(f.ctx, other, address)
	require.NoError(t, err)
	require.True(t, strings.Contains(first, "alpha:only-A@") && strings.Contains(second, "beta:only-B@"), "instances shared proxy authentication")
	for _, invalid := range []string{"", " " + address, "http://", "http://[127.0.0.1]", "http://localhost:0", "http://localhost:66666", "ftp://host", "http://127.1:10881", "http://127.0.0.1:10881/path", "http://127.0.0.1:10881?key=private", "http://127.0.0.1:10881#private", "http://private@127.0.0.1:10881"} {
		got, err := resolveAccountExitPreset(f.ctx, f.db, invalid)
		require.Empty(t, got)
		require.ErrorIs(t, err, errExitPresetInvalid)
		require.NotContains(t, err.Error(), "private")
	}
	for _, missing := range []string{"socks5://127.0.0.1:10881", address + "/", "http://localhost:10883"} {
		_, err := resolveAccountExitPreset(f.ctx, f.db, missing)
		require.ErrorIs(t, err, errExitPresetMissing)
	}
	_, err = resolveAccountExitPreset(f.ctx, f.db, duplicate)
	require.ErrorIs(t, err, errExitPresetAmbiguous)
}

func TestAccountExitPresetRejectsReservedLocalPorts(t *testing.T) {
	scope := accountExitScope{ordinary: map[int]bool{10881: true, 10882: false, 80: true}, shared: true}
	for _, raw := range []string{"http://127.0.0.1:10881", "socks5://[::1]:10882", "http://LocalHost.", "http://[::ffff:127.1.2.3]:010881", "http://some-dns-name.example:10881", "http://127.0.0.1:7979"} {
		u, ok := parseAccountExitEndpoint(raw)
		require.True(t, ok)
		require.False(t, scope.allows(u))
	}
	for _, raw := range []string{"http://127.0.0.1:10883", "https://192.0.2.44:10881"} {
		u, ok := parseAccountExitEndpoint(raw)
		require.True(t, ok && scope.allows(u))
		require.False(t, (accountExitScope{invalid: true}).allows(u))
	}
}

func TestAccountExitUnsafeLegacyEchoKeepsSavedRoute(t *testing.T) {
	f := restSetup(t)
	const unsafe = "http://private-user:private-credential@localhost:10881/?legacy=private-token"
	account := restCreateAccount(t, f, "metadata-only", "")
	s, err := activeStore()
	require.NoError(t, err)
	// Current account writers and startup validation reject this format. Even
	// a historical account snapshot must not be echoed or silently cleared.
	s.mu.Lock()
	a := s.state.Accounts[account.ID]
	a.ProxyURL = unsafe
	s.state.Accounts[account.ID] = a
	s.mu.Unlock()
	state := restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK)
	shown := restJSON[StateView](t, state).Accounts[0]
	require.Empty(t, shown.ProxyURL)
	require.False(t, strings.Contains(state.Body.String(), "private-token"))
	updated := restRequest(t, f.router, http.MethodPut, "/accounts/1", restAccountInput{Name: "renamed", Remark: "only metadata", ProxyURL: shown.ProxyURL}, http.StatusOK)
	require.Empty(t, restJSON[Account](t, updated).ProxyURL)
	s.mu.RLock()
	stored := s.state.Accounts[account.ID]
	s.mu.RUnlock()
	require.True(t, stored.ProxyURL == unsafe)
	require.Equal(t, "only metadata", stored.Remark)
}

func TestStrictExistingAccountRejectsOrdinaryPortAtSaveAndDispatch(t *testing.T) {
	f := restSetup(t)
	var hits atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); w.WriteHeader(http.StatusTeapot) }))
	defer trap.Close()
	u, err := url.Parse(trap.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	// Synthetic instance registration (no host environment, OS-specific port,
	// listener/controller discovery, or real proxy/configuration involved).
	previous := localAccountExitScope
	t.Cleanup(func() { localAccountExitScope = previous })
	localAccountExitScope = func() accountExitScope { return accountExitScope{ordinary: map[int]bool{port: false}} }
	account := restCreateAccount(t, f, "existing", trap.URL)
	ch := restCreateChannel(t, f, "protected snapshot", objects.ChannelCredentials{APIKey: "fixture"})
	e := objects.ChannelEgressSettings{Config: testConfig(objects.ChannelEgressConfig{Isolation: IsolationStrict}), DefaultAccountID: account.ID}
	rejected := restRequest(t, f.router, http.MethodPut, "/channels/"+strconv.Itoa(ch.ID), e, http.StatusBadRequest)
	require.Contains(t, rejected.Body.String(), "reserved")
	// An older persisted binding must refuse at the actual executor gate as well.
	e.DefaultAccountID = 0
	e.Bindings = []objects.ChannelEgressBinding{{CredentialID: CredentialID("fixture"), AccountID: account.ID}}
	settings := &objects.ChannelSettings{AxoEgress: &e, Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: trap.URL}}
	ch = f.db.Channel.UpdateOneID(ch.ID).SetSettings(settings).SaveX(f.ctx)
	ex := CustomizeExecutor(ch, EgressTarget{CredentialRef: "fixture", ChannelProxy: settings.Proxy, TargetURL: trap.URL}, httpclient.NewHttpClientWithProxy(settings.Proxy))
	_, err = ex.Do(t.Context(), &httpclient.Request{Method: http.MethodPost, URL: trap.URL})
	require.ErrorContains(t, err, "reserved")
	require.Zero(t, hits.Load())
	// The same private account without an ordinary-only registration still
	// works without a catalog entry. No outbound request is needed to confirm.
	localAccountExitScope = func() accountExitScope { return accountExitScope{} }
	resolved, source, _, err := ResolveEgressConfig(EgressTarget{Channel: ch, CredentialRef: "fixture"})
	require.NoError(t, err)
	require.Equal(t, ProxySourceAccount, source)
	require.Equal(t, trap.URL, resolved.ProxyURL)
}
