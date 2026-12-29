package axo

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestProxyHealthTargetIdentityAndPrecedence(t *testing.T) {
	c := probeCatalog{}
	c.add("http://LOCALHOST.:09876", "", "", true)
	c.add("http://[::ffff:127.0.0.1]:9876", "", "", true)
	c.add("https://local-alias.example:9876", "", "", false)
	c.add("http://other:ignored@127.0.0.1:7897/", "", "", true)
	c.add("http://127.0.0.1:7897", "user", "secret", false)
	c.add("socks5://127.0.0.1:7897", "", "", true)
	c.add("https://remote.example", "", "", true) // unrelated non-local account is not a preset
	for _, bad := range []string{"http://host/path?key=hidden", "http://127.1:9876", "ftp://unsupported:21", "http://[fe80::1%25eth0]:98/", "http://169.254.169.254", "http://0.0.0.0"} {
		c.add(bad, "", "", false)
	}
	salt := []byte("test-instance-salt")
	rows := c.targets(salt)
	byAddr := make(map[string]proxyHealthTarget, len(rows))
	for _, r := range rows {
		byAddr[r.Address] = r
	}
	require.Equal(t, map[string]string{
		"127.0.0.1:7897":            "http://user:secret@127.0.0.1:7897",
		"[::ffff:127.0.0.1]:9876":   "http://[::ffff:127.0.0.1]:9876",
		"local-alias.example:9876":  "https://local-alias.example:9876",
		"localhost:9876":            "http://localhost:9876",
	}, func() map[string]string {
		got := make(map[string]string, len(byAddr))
		for k, v := range byAddr {
			got[k] = v.ProxyURL
		}
		return got
	}())
	wire, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NotContains(t, string(wire), "secret")
	require.NotContains(t, string(wire), "user:")
	baseline := c.targets(salt)
	require.Equal(t, baseline, c.targets(salt))
	otherInstance := c.targets([]byte("different instance"))
	require.NotEqual(t, baseline[0].ID, otherInstance[0].ID)
}

func TestProxyHealthTargetCatalogReadsConfiguredSourcesOnly(t *testing.T) {
	f := restSetup(t)
	api := restAPI{client: f.db}
	preset, err := f.db.System.Create().SetKey("system_proxy_presets").SetValue(`[{"url":"socks5://proxy.example:1081","username":"px","password":"test-proxy-password"}]`).Save(f.ctx)
	require.NoError(t, err)
	restCreateAccount(t, f, "local", "http://127.0.0.1:18800")
	ch := restCreateChannel(t, f, "fixture-only", objects.ChannelCredentials{APIKey: "never-use-upstream-key"})
	_, err = f.db.Channel.UpdateOneID(ch.ID).SetSettings(&objects.ChannelSettings{Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: "socks5h://localhost:18801", Username: "local", Password: "local-pass"}}).Save(f.ctx)
	require.NoError(t, err)
	rows, err := api.proxyHealthTargets(f.ctx)
	require.NoError(t, err)
	routes := make(map[string]proxyHealthTarget)
	for _, r := range rows {
		routes[r.Address] = r
		require.NotContains(t, r.ProxyURL, "never-use-upstream-key")
	}
	require.Equal(t, "socks5://px:test-proxy-password@proxy.example:1081", routes["proxy.example:1081"].ProxyURL)
	require.Equal(t, "http://127.0.0.1:18800", routes["127.0.0.1:18800"].ProxyURL)
	require.Equal(t, "socks5h://local:local-pass@localhost:18801", routes["localhost:18801"].ProxyURL)
	before := routes["proxy.example:1081"].ID
	_, err = f.db.System.UpdateOne(preset).SetValue(`[{"url":"socks5://proxy.example:1081","username":"px","password":"new-proxy-password"}]`).Save(f.ctx)
	require.NoError(t, err)
	rows, err = api.proxyHealthTargets(f.ctx)
	require.NoError(t, err)
	for _, r := range rows {
		if r.Address == "proxy.example:1081" {
			require.NotEqual(t, before, r.ID, "a rotated proxy identity must not inherit an old successful measurement")
			return
		}
	}
	t.Fatal("configured preset missing after credential change")
}

func TestProxyHealthPresetWinsOverChannelAuthOrProtocolDifference(t *testing.T) {
	f := restSetup(t)
	api := restAPI{client: f.db}
	store, err := activeStore()
	require.NoError(t, err)
	var calls atomic.Int32
	store.proxyHealth.measure = func(_ context.Context, _ proxyHealthTarget) proxyMeasurement {
		calls.Add(1)
		return proxyMeasurement{Status: "unavailable"}
	}
	presets := []map[string]string{
		{"url": "http://127.0.0.1:38081"},
		{"url": "socks5://px:test-password@proxy.example:21001"},
	}
	encoded, err := json.Marshal(presets)
	require.NoError(t, err)
	_, err = f.db.System.Create().SetKey("system_proxy_presets").SetValue(string(encoded)).Save(f.ctx)
	require.NoError(t, err)

	// Channel referencing the same local preset with autofilled auth and a
	// remote preset with a different scheme must not poison or replace the preset.
	ch1 := restCreateChannel(t, f, "local-autofill", objects.ChannelCredentials{APIKey: "fixture-key"})
	_, err = f.db.Channel.UpdateOneID(ch1.ID).SetSettings(&objects.ChannelSettings{
		Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: "http://127.0.0.1:38081", Username: "autofill", Password: "secret"},
	}).Save(f.ctx)
	require.NoError(t, err)
	ch2 := restCreateChannel(t, f, "remote-alt", objects.ChannelCredentials{APIKey: "fixture-key"})
	_, err = f.db.Channel.UpdateOneID(ch2.ID).SetSettings(&objects.ChannelSettings{
		Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: "http://proxy.example:21001"},
	}).Save(f.ctx)
	require.NoError(t, err)
	ch3 := restCreateChannel(t, f, "remote-unregistered", objects.ChannelCredentials{APIKey: "fixture-key"})
	_, err = f.db.Channel.UpdateOneID(ch3.ID).SetSettings(&objects.ChannelSettings{
		Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: "http://unregistered.example:21002"},
	}).Save(f.ctx)
	require.NoError(t, err)

	rows, err := api.proxyHealthTargets(f.ctx)
	require.NoError(t, err)
	targets := make(map[string]proxyHealthTarget, len(rows))
	for _, row := range rows {
		targets[row.Address] = row
	}
	require.Equal(t, "http://127.0.0.1:38081", targets["127.0.0.1:38081"].ProxyURL)
	require.Equal(t, "socks5://px:test-password@proxy.example:21001", targets["proxy.example:21001"].ProxyURL)
	require.NotContains(t, targets, "unregistered.example:21002", "unregistered remote channel references are not probed")

	response := restRequest(t, f.router, http.MethodGet, "/proxy-health", nil, http.StatusOK)
	snapshot := restJSON[proxyHealthSnapshot](t, response)
	for _, row := range snapshot.Rows {
		require.NotEqual(t, "restricted", row.Status)
	}
	require.NotContains(t, response.Body.String(), "password")
	require.NotContains(t, response.Body.String(), "secret")
	require.Zero(t, calls.Load())
}
