package axo

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/egress/codex"
	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/internal/egress/wire"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

func TestCodexUTLSProfileLoadsMeasuresAndIsolatesAccounts(t *testing.T) {
	f := restSetup(t)
	captureSrc := filepath.Join("..", "egress", "codex", "testdata", "codex-cli-0.156.1-profile.json")
	captureBytes, err := os.ReadFile(captureSrc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.stateDir, "codex-a.json"), captureBytes, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(f.stateDir, "codex-b.json"), captureBytes, 0600))

	hello, _ := profileSampleTestHello(t)
	bodyOrder := []string{"model", "instructions", "input", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "store", "stream", "include", "prompt_cache_key", "text", "client_metadata"}
	catalog, err := json.Marshal(map[string]any{
		"default": map[string]string{profiles.FamilyCodexCLI: "codex-linux-a"},
		"profiles": map[string]any{
			"codex-linux-a": map[string]any{
				"family":           profiles.FamilyCodexCLI,
				"transport":        profiles.TransportUTLS,
				"capture":          "codex-a.json",
				"client_hello_hex": hello,
				"alpn":             []string{"http/1.1"},
				"overrides": map[string]any{
					"body_order":     bodyOrder,
					"static_headers": map[string]string{"user-agent": "codex-tui/0.174.0 (Linux; aarch64) profile-a"},
				},
			},
			"codex-linux-b": map[string]any{
				"family":           profiles.FamilyCodexCLI,
				"transport":        profiles.TransportUTLS,
				"capture":          "codex-b.json",
				"client_hello_hex": hello,
				"alpn":             []string{"http/1.1"},
				"overrides": map[string]any{
					"body_order":     bodyOrder,
					"static_headers": map[string]string{"user-agent": "codex_exec/0.174.0 (Linux; x86_64) profile-b"},
				},
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.stateDir, "profiles.json"), catalog, 0600))
	Shutdown()
	require.NoError(t, Initialize(f.stateDir))

	// Profile view & startup local-profile-sample work on every OS (Linux & Windows).
	state := restJSON[StateView](t, restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK))
	byID := make(map[string]ProfileView, len(state.Profiles))
	for _, p := range state.Profiles {
		byID[p.ID] = p
	}
	pa := byID["codex-linux-a"]
	require.Equal(t, "uTLS", pa.TLSStack)
	require.Equal(t, "codex-tui/0.174.0 (Linux; aarch64) profile-a", pa.UserAgent)
	require.Equal(t, "local-profile-sample", pa.ObservedSource)
	require.NotEmpty(t, pa.ObservedJA3)
	require.NotEmpty(t, pa.ObservedJA4)
	require.Empty(t, pa.Error)

	// Two accounts on the same site can both pass runtime admission and bind distinct profiles.
	acctA := restCreateAccount(t, f, "site-acct-a", "http://127.0.0.1:38081")
	acctB := restCreateAccount(t, f, "site-acct-b", "http://127.0.0.1:38082")
	chA := restCreateChannel(t, f, "Codex-A", objects.ChannelCredentials{APIKey: "key-a"})
	chB := restCreateChannel(t, f, "Codex-B", objects.ChannelCredentials{APIKey: "key-b"})

	cfgA := testConfig(objects.ChannelEgressConfig{Persona: profiles.FamilyCodexCLI, ProfileID: "codex-linux-a", Isolation: IsolationStrict})
	cfgB := testConfig(objects.ChannelEgressConfig{Persona: profiles.FamilyCodexCLI, ProfileID: "codex-linux-b", Isolation: IsolationStrict})
	restSaveChannel(t, f, chA.ID, cfgA, []objects.ChannelEgressBinding{{CredentialID: CredentialID("key-a"), AccountID: acctA.ID}}, http.StatusOK)
	restSaveChannel(t, f, chB.ID, cfgB, []objects.ChannelEgressBinding{{CredentialID: CredentialID("key-b"), AccountID: acctB.ID}}, http.StatusOK)

	loadedA := restLoadedChannel(t, f, chA.ID)
	loadedB := restLoadedChannel(t, f, chB.ID)
	require.NoError(t, ValidateChannelEgressRuntime(loadedA))
	require.NoError(t, ValidateChannelEgressRuntime(loadedB))
	require.Equal(t, channel.StatusEnabled, loadedA.Status)

	state = restJSON[StateView](t, restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK))
	chView := make(map[int]ChannelView, len(state.Channels))
	for _, cv := range state.Channels {
		chView[cv.ID] = cv
	}
	require.Empty(t, chView[chA.ID].RuntimeBackend)
	require.Equal(t, "codex-tui/0.174.0 (Linux; aarch64) profile-a", chView[chA.ID].UserAgent)
	require.Empty(t, chView[chB.ID].RuntimeBackend)
	require.Equal(t, "codex_exec/0.174.0 (Linux; x86_64) profile-b", chView[chB.ID].UserAgent)

	// Resolved configs carry TransportUTLS and build real portable transports via PersonaFactory.
	resolvedA, _, _, err := ResolveEgressConfig(EgressTarget{Channel: loadedA, CredentialRef: "key-a"})
	require.NoError(t, err)
	resolvedB, _, _, err := ResolveEgressConfig(EgressTarget{Channel: loadedB, CredentialRef: "key-b"})
	require.NoError(t, err)
	require.Equal(t, profiles.TransportUTLS, resolvedA.Transport)
	require.Equal(t, profiles.TransportUTLS, resolvedB.Transport)
	require.NotEqual(t, resolvedA.Namespace, resolvedB.Namespace)

	// PersonaFactory constructs distinct uTLS transports without any Windows helper.
	factory := registry.PersonaFactory(t.TempDir(), "missing-windows-helper")
	trA, err := factory(resolvedA)
	require.NoError(t, err)
	t.Cleanup(trA.Close)
	trB, err := factory(resolvedB)
	require.NoError(t, err)
	t.Cleanup(trB.Close)
	require.Equal(t, "codex-linux-a", trA.Status().Profile)
	require.Equal(t, "codex-linux-b", trB.Status().Profile)
}

func TestCodexUTLSProfileRequiresClientHello(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cap.json"), []byte(`{}`), 0600))
	raw, err := json.Marshal(map[string]any{
		"profiles": map[string]any{
			"bad-utls": map[string]any{
				"family":    profiles.FamilyCodexCLI,
				"transport": profiles.TransportUTLS,
				"capture":   "cap.json",
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "profiles.json"), raw, 0600))
	_, err = profiles.Load(dir)
	require.ErrorContains(t, err, "client_hello_hex is required")
}

func TestCodexUTLSFactoryRejectsEmptyHelloAndIsolatesWireExchange(t *testing.T) {
	factory := registry.PersonaFactory(t.TempDir(), "missing-windows-helper")
	captureSrc := filepath.Join("..", "egress", "codex", "testdata", "codex-cli-0.156.1-profile.json")
	bodyOrder, err := json.Marshal(map[string]any{
		"body_order": []string{"model", "instructions", "input", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "store", "stream", "include", "prompt_cache_key", "text", "client_metadata"},
	})
	require.NoError(t, err)
	_, err = factory(registry.Config{
		Persona:     profiles.FamilyCodexCLI,
		Transport:   profiles.TransportUTLS,
		Namespace:   "acct-1",
		ProfileID:   "no-hello",
		CapturePath: captureSrc,
		Overrides:   bodyOrder,
	})
	require.ErrorContains(t, err, "no valid ClientHello")

	// Verify real TLS server sees distinct installation_id & UA per account when using custom roots via codex.New + wire.
	var mu sync.Mutex
	var seenUA, seenInstall []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		var tm map[string]any
		_ = json.Unmarshal([]byte(r.Header.Get("x-codex-turn-metadata")), &tm)
		mu.Lock()
		seenUA = append(seenUA, r.Header.Get("User-Agent"))
		if id, ok := tm["installation_id"].(string); ok {
			seenInstall = append(seenInstall, id)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[]}}\n\n")
	}))
	srv.TLS = &tls.Config{NextProtos: []string{"http/1.1"}}
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	helloHex, _ := profileSampleTestHello(t)
	helloBytes, err := hex.DecodeString(helloHex)
	require.NoError(t, err)
	state, err := codex.OpenState(t.TempDir())
	require.NoError(t, err)
	for _, tc := range []struct{ ns, ua string }{
		{"acct-a", "codex-tui/0.174.0 (Linux; aarch64) acct-a"},
		{"acct-b", "codex_exec/0.174.0 (Linux; x86_64) acct-b"},
	} {
		ov, err := json.Marshal(map[string]any{
			"body_order":     []string{"model", "instructions", "input", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "store", "stream", "include", "prompt_cache_key", "text", "client_metadata"},
			"static_headers": map[string]string{"user-agent": tc.ua},
		})
		require.NoError(t, err)
		prof, err := codex.LoadProfile(captureSrc, ov)
		require.NoError(t, err)
		sender, err := wire.New(wire.Config{ClientHello: helloBytes, ALPN: []string{"http/1.1"}, RootCAs: roots})
		require.NoError(t, err)
		tr, err := codex.New(codex.Options{Profile: prof, State: state, Namespace: tc.ns, Sender: sender})
		require.NoError(t, err)
		t.Cleanup(tr.Close)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/responses",
			strings.NewReader(`{"model":"gpt-6-sol","instructions":"hi","input":"ping","tools":[],"stream":true}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer fixture-token")
		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	require.Len(t, seenUA, 2)
	require.NotEqual(t, seenUA[0], seenUA[1])
	require.Len(t, seenInstall, 2)
	require.NotEqual(t, seenInstall[0], seenInstall[1])
}
