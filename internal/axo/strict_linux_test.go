//go:build linux

package axo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func TestLinuxCodexDisabledRegistrationNeverAuthorizesRuntime(t *testing.T) {
	f := restSetup(t)
	var reached atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer trap.Close()
	account := restCreateAccount(t, f, "owner", trap.URL)
	ch := restCreateChannel(t, f, "Responses", objects.ChannelCredentials{APIKey: "fixture"})
	_, err := f.db.Channel.UpdateOneID(ch.ID).SetStatus(channel.StatusDisabled).Save(f.ctx)
	require.NoError(t, err)
	bindings := []objects.ChannelEgressBinding{{CredentialID: CredentialID("fixture"), AccountID: account.ID}}
	hello := "16030300a00100009c03036b005a01f45511b51ffb85d4641dc505b687109a44bb9aa37c835ef088839ea5000024c02cc02bc030c02fc024c023c028c027c00ac009c014c013009d009c003d003c0035002f0100004f0000000e000c0000096c6f63616c686f7374000a00080006001d00170018000b00020100000d001a00180804080508060401050102010403050302030202060106030023000000170000ff01000100"
	// Captured TLS data is not evidence of a supported Windows SChannel backend.
	catalog, err := json.Marshal(map[string]any{"default": map[string]string{"codex-cli": "synthetic-codex"}, "profiles": map[string]any{"synthetic-codex": map[string]any{"family": "codex-cli", "capture": "synthetic.json", "client_hello_hex": hello}}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.stateDir, "profiles.json"), catalog, 0600))
	Shutdown()
	require.NoError(t, Initialize(f.stateDir))
	base, err := openai.NewOutboundTransformer(trap.URL+"/v1", "fixture")
	require.NoError(t, err)
	for _, id := range []string{"", "synthetic-codex"} {
		config := testConfig(objects.ChannelEgressConfig{Persona: "codex-cli", ProfileID: id, Isolation: IsolationStrict})
		restSaveChannel(t, f, ch.ID, config, bindings, http.StatusOK)
		stored := restLoadedChannel(t, f, ch.ID)
		require.Equal(t, config, ChannelConfigFor(stored))
		require.Equal(t, bindings, stored.Settings.AxoEgress.Bindings)
		require.Equal(t, channel.StatusDisabled, stored.Status)
		require.ErrorContains(t, ValidateChannelEgressRuntime(stored), "Windows SChannel")
		_, _, _, err := ResolveEgressConfig(EgressTarget{Channel: stored, CredentialRef: "fixture"})
		require.ErrorContains(t, err, "Windows SChannel")
		// Actual dispatch and both test shapes must not use another key, channel,
		// plain executor, proxy or direct connection after local admission fails.
		for _, stream := range []bool{false, true} {
			ex := CustomizeExecutor(stored, EgressTarget{CredentialRef: "fixture"}, httpclient.NewHttpClient())
			out := &duduFixtureOutbound{Outbound: base}
			p := pipeline.NewFactory(ex).Pipeline(openai.NewInboundTransformer(), out,
				pipeline.WithRetry(2, 2, 0), pipeline.WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
					t.Error("unsupported backend entered alternate-channel recovery")
					return false, nil
				}))
			_, err := p.Process(t.Context(), &httpclient.Request{Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: []byte(fmt.Sprintf(`{"model":"fixture","messages":[{"role":"user","content":"fixture"}],"stream":%t}`, stream))})
			require.ErrorContains(t, err, "Windows SChannel")
			var local localEgressRefusal
			require.ErrorAs(t, err, &local)
			require.Zero(t, out.retries)
			require.Zero(t, reached.Load())
		}
		// A stale enabled snapshot is still refused and cannot be rewritten as a
		// runnable configuration through the egress-only management surface.
		_, err = f.db.Channel.UpdateOneID(ch.ID).SetStatus(channel.StatusEnabled).Save(f.ctx)
		require.NoError(t, err)
		rejected := restSaveChannel(t, f, ch.ID, config, bindings, http.StatusBadRequest)
		require.Contains(t, rejected.Body.String(), "Windows SChannel")
		_, err = f.db.Channel.UpdateOneID(ch.ID).SetStatus(channel.StatusDisabled).Save(f.ctx)
		require.NoError(t, err)
	}
	status := restJSON[StatusView](t, restRequest(t, f.router, http.MethodGet, "/status", nil, http.StatusOK))
	foundUnavailable := false
	for _, check := range status.Checks {
		if check.ChannelName == ch.Name && check.Code == "runtime_backend_unavailable" {
			foundUnavailable = true
			require.Equal(t, "warning", check.Severity)
			require.Contains(t, check.Message, "Windows SChannel")
		}
	}
	require.True(t, foundUnavailable, "inactive unsupported backend must be diagnosed separately from invalid configuration")
	identityDir := filepath.Join(t.TempDir(), "identity")
	factory := registry.PersonaFactory(identityDir, "missing-windows-helper")
	for _, value := range []string{"", "bad-hex", "00", hello} {
		_, err := factory(registry.Config{Persona: "codex-cli", Namespace: "account", CapturePath: filepath.Join(f.stateDir, "synthetic.json"), ClientHelloHex: value, ProxyURL: trap.URL})
		require.ErrorContains(t, err, "Windows SChannel")
		_, err = os.Stat(identityDir)
		require.True(t, os.IsNotExist(err), "runtime refusal must not open identity state")
	}
	require.Zero(t, reached.Load())
}

func TestLinuxStrictProxyRefusalNeverSelectsBackup(t *testing.T) {
	f := restSetup(t)
	var connects, reached atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connects.Add(1)
		if r.Method != http.MethodConnect {
			t.Errorf("unexpected proxy request %s", r.Method)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer target.Close()
	account := restCreateAccount(t, f, "fixed", proxy.URL)
	ch := restCreateChannel(t, f, "Chat", objects.ChannelCredentials{APIKey: "fixture"})
	restSaveChannel(t, f, ch.ID, testConfig(objects.ChannelEgressConfig{Isolation: IsolationStrict}),
		[]objects.ChannelEgressBinding{{CredentialID: CredentialID("fixture"), AccountID: account.ID}}, http.StatusOK)
	ch = restLoadedChannel(t, f, ch.ID)
	base, err := openai.NewOutboundTransformer(target.URL+"/v1", "fixture")
	require.NoError(t, err)
	for _, key := range []string{"fixture", "unbound"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", key, stream), func(t *testing.T) {
				before := connects.Load()
				ex := CustomizeExecutor(ch, EgressTarget{CredentialRef: key}, nil)
				out := &duduFixtureOutbound{Outbound: base} // always offers both retry and another channel
				p := pipeline.NewFactory(ex).Pipeline(openai.NewInboundTransformer(), out,
					pipeline.WithRetry(2, 2, 0), pipeline.WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
						t.Error("fixed exit failure entered all-failed recovery")
						return false, nil
					}))
				_, err := p.Process(t.Context(), &httpclient.Request{Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: []byte(fmt.Sprintf(`{"model":"fixture","messages":[{"role":"user","content":"fixture"}],"stream":%t}`, stream))})
				require.Error(t, err)
				var terminal interface{ NonRetryable() bool }
				require.True(t, errors.As(err, &terminal) && terminal.NonRetryable(), "%v", err)
				require.Zero(t, out.retries)
				require.Zero(t, reached.Load())
				if key == "fixture" {
					require.Equal(t, before+1, connects.Load())
				} else {
					require.Equal(t, before, connects.Load())
				}
			})
		}
	}
}
