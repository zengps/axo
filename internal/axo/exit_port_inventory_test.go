package axo

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/fstest"

	"entgo.io/ent/dialect/sql"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

// No Initialize/Shutdown, profile measurements, identity files or listeners.
// The only external interface used by this fixture is the real in-memory Ent DB.
func exitInventoryFixture(t *testing.T, urls map[int]string) (restAPI, context.Context) {
	t.Helper()
	s := &runtimeStore{state: diskState{Accounts: make(map[int]storedAccount)}}
	for id, raw := range urls {
		s.state.Accounts[id] = storedAccount{
			Account: Account{ID: id, Name: "account-identity-private", ProxyURL: raw},
			ClaudeNamespace: "namespace-private", CodexNamespace: "installation-private",
		}
	}
	current.Lock()
	previous := current.store
	current.store = s
	current.Unlock()
	t.Cleanup(func() {
		current.Lock()
		current.store = previous
		current.Unlock()
	})
	db := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { _ = db.Close() })
	owner := &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated}
	ctx, err := authz.WithPrincipal(contexts.WithUser(context.Background(), owner), authz.Principal{Type: authz.PrincipalTypeUser, UserID: &owner.ID})
	require.NoError(t, err)
	return restAPI{client: db}, ctx
}

func TestExitPortInventoryMembership(t *testing.T) {
	api, ctx := exitInventoryFixture(t, map[int]string{
		7:  "http://proxy-user-private:proxy-password-private@127.0.0.1:11421/",
		8:  "socks5h://127.0.0.1:011421",
		9:  "https://[::1]:11422",
		10: "http://LOCALHOST:11423",
		11: "http://example.invalid:11424",
		12: "http://localhost.bad.invalid:11425",
		13: "http://127.0.0.1:11426",
		14: "http://[::1]:11426",
		15: "http://127.0.0.1:11427",
	})
	create := func(name, raw string, status channel.Status, creds objects.ChannelCredentials) *ent.ChannelCreate {
		return api.client.Channel.Create().SetName(name).SetType(channel.TypeOpenai).
			SetBaseURL("https://127.0.0.1/target-path-private").SetStatus(status).SetCredentials(creds).
			SetSupportedModels([]string{"model-private"}).SetDefaultTestModel("model-private").
			SetSettings(&objects.ChannelSettings{Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: raw}})
	}
	proxy := "http://127.0.0.1:11421"
	multi := objects.ChannelCredentials{APIKey: " key-private ", APIKeys: []string{" key-private ", "other-key", "off"}}
	one := objects.ChannelCredentials{APIKey: "key-private"}
	create("strict", "", channel.StatusEnabled, multi).
		SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "off"}}).
		SetSettings(&objects.ChannelSettings{
			Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: "http://127.0.0.1:11429"},
			AxoEgress: &objects.ChannelEgressSettings{
				Config: objects.ChannelEgressConfig{Isolation: IsolationStrict},
				Bindings: []objects.ChannelEgressBinding{
					{CredentialID: CredentialID(" key-private "), AccountID: 7},
					{CredentialID: CredentialID("other-key"), AccountID: 8},
					{CredentialID: CredentialID("off"), AccountID: 9},
					{CredentialID: CredentialID("removed"), AccountID: 10},
				},
			},
		}).SaveX(ctx)
	create("ordinary, several active keys", proxy, channel.StatusEnabled, multi).SaveX(ctx)
	create("disabled channel", proxy, channel.StatusDisabled, one).SaveX(ctx)
	create("disabled last key", proxy, channel.StatusEnabled, one).
		SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "key-private"}}).SaveX(ctx)
	create("archived", proxy, channel.StatusArchived, one).SaveX(ctx)
	create("soft deleted", proxy, channel.StatusEnabled, one).SetDeletedAt(1).SaveX(ctx)
	create("keyless ordinary sharing strict settings", "http://127.0.0.1:11429", channel.StatusEnabled, objects.ChannelCredentials{}).SaveX(ctx)
	create("scoped and still an account exit", "http://127.0.0.1:11426", channel.StatusEnabled, one).SaveX(ctx)
	create("disabled proxy retains its setting", "", channel.StatusEnabled, one).
		SetSettings(&objects.ChannelSettings{Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled, URL: "http://127.0.0.1:11430"}}).SaveX(ctx)
	create("disabled OAuth sentinel", "http://127.0.0.1:11432", channel.StatusEnabled, objects.ChannelCredentials{
		OAuth: &objects.OAuthCredentials{AccessToken: "token-private", RefreshToken: "refresh-private"},
	}).SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: objects.OAuthCredentialRef}}).SaveX(ctx)
	create("enabled legacy OAuth", "http://127.0.0.1:11432", channel.StatusEnabled, objects.ChannelCredentials{
		APIKey: `{"access_token":"legacy-private"}`,
	}).SaveX(ctx)
	create("external", "http://127.0.0.1:private@example.invalid:11433", channel.StatusEnabled, one).SaveX(ctx)

	// Malformed unrelated body/credential subtrees would break a full typed
	// channel read. They have no bearing on membership and must stay in the DB.
	narrow := create("narrow projection", "", channel.StatusEnabled, one).SaveX(ctx)
	affected, err := api.client.Channel.Update().Where(channel.IDEQ(narrow.ID)).Modify(func(b *sql.UpdateBuilder) {
		b.Set(channel.FieldSettings, `{"proxy":{"type":"url","url":"http://127.0.0.1:11435","password":"separate-private"},"bodyOverrideOperations":"payload-private"}`)
		b.Set(channel.FieldCredentials, `{"apiKey":"fixture-key","gcp":"unused-credential-private"}`)
	}).Save(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, affected)

	managed := map[int]bool{658: true, 11421: true, 11422: true, 11423: true, 11427: true, 11430: true, 11432: false, 0: true, 90000: true}
	scoped := map[int]bool{11426: true, 11427: true, 11431: true, 11435: false, -1: true}
	rows, err := api.exitPortRowsFrom(ctx, managed, scoped, exitInventoryProc("", ""))
	require.NoError(t, err)
	const down = "not_listening"
	require.Equal(t, []exitPortRow{
		// address, port, listener, control, all channels, enabled channels, accounts
		{"127.0.0.1:658", 658, down, "managed", 0, 0, 0},
		{"127.0.0.1:11421", 11421, down, "account_fixed", 4, 2, 2},
		{"127.0.0.1:11422", 11422, down, "account_fixed", 0, 0, 0},
		{"[::1]:11422", 11422, down, "account_fixed", 1, 0, 1},
		{"127.0.0.1:11423", 11423, down, "account_fixed", 0, 0, 0},
		{"localhost:11423", 11423, down, "account_fixed", 0, 0, 1},
		{"127.0.0.1:11426", 11426, down, "scoped", 1, 1, 1},
		{"[::1]:11426", 11426, down, "account_fixed", 0, 0, 1},
		{"127.0.0.1:11427", 11427, down, "account_fixed", 0, 0, 1}, // overlapping registries: no control
		{"127.0.0.1:11429", 11429, down, "account_fixed", 2, 0, 0}, // settings only, never a strict fallback
		{"127.0.0.1:11430", 11430, down, "managed", 1, 0, 0},
		{"127.0.0.1:11431", 11431, down, "scoped", 0, 0, 0},
		{"127.0.0.1:11432", 11432, down, "unmanaged", 2, 1, 0},
		{"127.0.0.1:11435", 11435, down, "unmanaged", 1, 1, 0},
	}, rows)
	encoded, err := json.Marshal(rows[1])
	require.NoError(t, err)
	require.JSONEq(t, `{"address":"127.0.0.1:11421","port":11421,"listener":"not_listening","control":"account_fixed","channel_count":4,"enabled_channel_count":2,"account_count":2}`, string(encoded))
}

func TestExitPortInventoryEnvironmentMembership(t *testing.T) {
	inv := make(exitInventory)
	ch := exitChannelRecord{Status: channel.StatusEnabled, BaseURL: "https://example.invalid/private", ProxyType: httpclient.ProxyTypeEnvironment,
		APIKeys: []byte(`["one-private","two-private"]`), ProxyURL: "http://127.0.0.1:19322"}
	calls := 0
	local := func(target string) string {
		calls++
		require.Equal(t, ch.BaseURL, target)
		return "http://env-user:env-pass@localhost:19321"
	}
	require.NoError(t, ch.add(inv, nil, local))
	require.Equal(t, 1, inv[19321].rows[netip.Addr{}].EnabledChannelCount)
	require.Equal(t, 1, inv[19321].rows[netip.Addr{}].ChannelCount)
	require.Equal(t, 0, inv[19322].rows[exitIPv4Loopback].EnabledChannelCount)
	for _, typ := range []httpclient.ProxyType{httpclient.ProxyTypeDisabled, "unknown", ""} {
		ch.ProxyType = typ
		require.NoError(t, ch.add(inv, nil, local))
	}
	ch.ProxyType, ch.Isolation = httpclient.ProxyTypeEnvironment, IsolationStrict
	require.NoError(t, ch.add(inv, nil, local)) // strict without a binding never falls back
	require.Equal(t, 1, calls)
	require.Len(t, inv, 2)
	require.True(t, inv[19322].fixed)
}

func TestExitPortInventoryAuthorities(t *testing.T) {
	for input, address := range map[string]string{
		"http://USER:P%40SS@127.0.0.1:00081/": "127.0.0.1:81",
		"https://LOCALHOST.":                   "localhost:443",
		"socks5h://127.0.0.2":                   "127.0.0.2:1080",
		"http://[0:0:0:0:0:0:0:1%25zone-private]": "[::1]:80",
		"http://[::ffff:127.0.0.1]:65535":         "[::ffff:127.0.0.1]:65535",
	} {
		require.Equal(t, address, exitProxyEndpoint(input).address(), input)
	}
	for _, input := range []string{
		"http://127.0.0.1.example:17", "http://notlocalhost:18", "http://localhost.example:19", "http://localhoſt:20",
		"http://localhost:81@external.invalid:82", "http://external.invalid/path/127.0.0.1:1234", "http://[localhost]:1",
		"http://[::]:99", "http://0.0.0.0:99", "http://192.0.2.1:99", "http://[::2]:99", "http://::1:99",
		"http://127.0.0.1:81/path-private", "http://127.0.0.1:81/?query-private", "http://127.0.0.1:81#fragment-private",
		"http://127.0.0.1:81?", "file://127.0.0.1:81/", "127.0.0.1:81", "http://localhost:", "http://localhost:0", "http://localhost:65536",
	} {
		require.Zero(t, exitProxyEndpoint(input).port, input)
	}
}

func exitInventoryProc(v4, v6 string) fstest.MapFS {
	return fstest.MapFS{
		"tcp":  &fstest.MapFile{Data: []byte("  sl  local_address rem_address   st tx_queue rx_queue\n" + v4)},
		"tcp6": &fstest.MapFile{Data: []byte("  sl  local_address remote_address st tx_queue rx_queue\n" + v6)},
	}
}

// Encode the kernel's per-word native-endian integers from network bytes. The
// remote port is deliberately plausible to catch use of the wrong proc column.
func exitInventorySocket(ip string, port int, state string) string {
	var address strings.Builder
	raw := netip.MustParseAddr(ip).AsSlice()
	for i := 0; i < len(raw); i += 4 {
		fmt.Fprintf(&address, "%08X", binary.NativeEndian.Uint32(raw[i:i+4]))
	}
	return fmt.Sprintf("  0: %s:%04X %s:BEEF %s 00000000:00000000 00:00000000\n", address.String(), port, strings.Repeat("0", address.Len()), state)
}

func TestExitPortInventoryListenerEvidence(t *testing.T) {
	inv := make(exitInventory)
	for _, p := range []uint16{3140, 3141, 3142, 3143, 3144, 3145, 3146, 3147, 3148, 0xbeef} {
		inv.row(exitEndpoint{exitIPv4Loopback, p}, false)
	}
	proc := exitInventoryProc(
		exitInventorySocket("0.0.0.0", 3140, "0A")+exitInventorySocket("127.0.0.2", 3141, "0A")+
			exitInventorySocket("127.0.0.1", 3142, "01")+exitInventorySocket("192.0.2.1", 3143, "0A"),
		exitInventorySocket("::1", 3144, "0A")+exitInventorySocket("::", 3145, "0A")+
			exitInventorySocket("::ffff:127.0.0.1", 3146, "0A")+exitInventorySocket("::ffff:0.0.0.0", 3147, "0A")+
			exitInventorySocket("::1", 42, "0A"),
	)
	ctx := context.Background()
	l := readExitListeners(ctx, proc, inv)
	for _, tc := range []struct {
		host string
		port uint16
		want string
	}{
		{"127.0.0.1", 3140, "listening"}, {"::1", 3140, "not_listening"}, {"localhost", 3140, "listening"},
		{"127.0.0.1", 3141, "not_listening"}, {"127.0.0.2", 3141, "listening"},
		{"127.0.0.1", 3142, "not_listening"}, {"127.0.0.1", 3143, "not_listening"},
		{"::1", 3144, "listening"}, {"127.0.0.1", 3144, "not_listening"}, {"localhost", 3144, "listening"},
		{"::1", 3145, "listening"}, {"127.0.0.1", 3145, "unknown"}, // tcp6 alone cannot establish dual stack
		{"127.0.0.1", 3146, "listening"}, {"::ffff:127.0.0.1", 3146, "listening"},
		{"127.0.0.1", 3147, "listening"}, {"localhost", 3148, "not_listening"}, {"localhost", 0xbeef, "not_listening"},
	} {
		ip, err := netip.ParseAddr(tc.host)
		if tc.host != "localhost" {
			require.NoError(t, err)
		}
		require.Equal(t, tc.want, l.state(ip, tc.port), "%s:%d", tc.host, tc.port)
	}
	require.False(t, l.bound[netip.AddrPortFrom(netip.IPv6Loopback(), 42)], "unconfigured sockets must not expand the inventory")

	v4 := fstest.MapFS{"tcp": proc["tcp"]}
	v6 := fstest.MapFS{"tcp6": proc["tcp6"]}
	for _, tc := range []struct {
		proc fs.FS
		ip   netip.Addr
		port uint16
		want string
	}{
		{v4, exitIPv4Loopback, 3140, "listening"}, {v4, exitIPv4Loopback, 3148, "unknown"},
		{v4, netip.IPv6Loopback(), 3140, "unknown"}, {v6, netip.IPv6Loopback(), 3144, "listening"},
		{v6, netip.IPv6Loopback(), 3148, "not_listening"}, {v6, exitIPv4Loopback, 3148, "unknown"},
		{nil, exitIPv4Loopback, 3140, "unknown"}, {fstest.MapFS{}, netip.Addr{}, 3140, "unknown"},
		{exitInventoryProc("malformed\n", ""), exitIPv4Loopback, 3148, "unknown"},
		{exitInventoryProc(" 0: bad-address:0C44 00000000:0000 0A\n", ""), exitIPv4Loopback, 3148, "unknown"},
	} {
		got := readExitListeners(ctx, tc.proc, inv)
		require.Equal(t, tc.want, got.state(tc.ip, tc.port))
	}
}

func TestExitPortInventoryHandler(t *testing.T) {
	api, ctx := exitInventoryFixture(t, nil)
	managed, scoped := map[int]bool{}, map[int]bool{}
	router := gin.New()
	router.GET("/exit-ports", api.listExitPorts(managed, scoped))
	managed[12345], scoped[12346] = true, true // registration takes a copy
	request := httptest.NewRequest(http.MethodGet, "/exit-ports?managed=12347&scoped=12348&url=http://localhost:12349", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, request)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.JSONEq(t, `{"ports":[]}`, w.Body.String())

	// A DB failure is not an empty inventory or a list of implicitly writable
	// registered ports. SQL/driver/authentication details never escape via HTTP.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	w = httptest.NewRecorder()
	router.ServeHTTP(w, request.WithContext(cancelled))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.JSONEq(t, `{"error":"unavailable"}`, w.Body.String())
}
