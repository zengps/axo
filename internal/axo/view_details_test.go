package axo

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/looplj/axonhub/internal/egress/codex"
	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/stretchr/testify/require"
)

func TestViewIdentityReadsNeverMintOrRewriteState(t *testing.T) {
	dir := t.TempDir()
	accounts := []AccountView{{Account: Account{ID: 1, Name: "local"}, Identity: AccountIdentityView{ClaudeNamespace: "cc-existing", CodexNamespace: "cx-existing"}}}
	readAccountIdentities(dir, accounts)
	require.Empty(t, accounts[0].Identity.ClaudeDeviceID)
	require.Empty(t, accounts[0].Identity.CodexInstallationID)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	seed := bytes.Repeat([]byte{0x5a}, 32)
	const state = `{"installations":{"cx-existing":"019f0b54-0000-7000-8000-000000000001"},"sessions":{"opaque":"not for the view to decode"}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "claude-seed.bin"), seed, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex-state.json"), []byte(state), 0600))
	readAccountIdentities(dir, accounts)
	require.Len(t, accounts[0].Identity.ClaudeDeviceID, 64)
	require.Equal(t, "019f0b54-0000-7000-8000-000000000001", accounts[0].Identity.CodexInstallationID)
	persisted, err := os.ReadFile(filepath.Join(dir, "codex-state.json"))
	require.NoError(t, err)
	require.Equal(t, state, string(persisted))
	raw, err := json.Marshal(accounts)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "sessions")
	require.NotContains(t, string(raw), "not for the view")
	require.NoFileExists(t, filepath.Join(dir, "codex-seed.bin"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex-state.json"), []byte("{"), 0600))
	// A second read must clear stale values without modifying the broken file.
	readAccountIdentities(dir, accounts)
	require.NotEmpty(t, accounts[0].Identity.Error)
	require.Empty(t, accounts[0].Identity.CodexInstallationID)
	persisted, err = os.ReadFile(filepath.Join(dir, "codex-state.json"))
	require.NoError(t, err)
	require.Equal(t, "{", string(persisted))
}

func TestViewProfileOmitsCapturedSecrets(t *testing.T) {
	file := filepath.Join(t.TempDir(), "capture.json")
	raw := []byte(`{"requests":[{"headers":[["User-Agent","claude-cli/2.1.278"],["x-api-key","credential-must-not-escape"],["X-Repeat","private-header-value"],["X-Repeat","private-second-value"]],"body_text":"{\"prompt\":\"private-prompt\"}"}]}`)
	require.NoError(t, os.WriteFile(file, raw, 0600))
	view := readProfileView(profiles.Entry{ID: "test", Family: profiles.FamilyClaudeCode, Capture: file})
	require.Equal(t, "claude-cli/2.1.278", view.UserAgent)
	require.Equal(t, []string{"User-Agent", "x-api-key", "X-Repeat", "X-Repeat"}, view.HeaderOrder)
	require.Equal(t, "configured-template", view.HeaderOrderSource)
	require.Empty(t, view.TemplateJA3) // Missing hello is not filled with a fabricated digest.
	require.Empty(t, view.ObservedJA3)
	require.Empty(t, view.ObservedSource)
	require.NotEmpty(t, view.Error)
	response, err := json.Marshal(view)
	require.NoError(t, err)
	require.NotContains(t, string(response), "credential-must-not-escape")
	require.NotContains(t, string(response), "private-prompt")
	require.NotContains(t, string(response), "private-header-value")
	require.NotContains(t, string(response), "private-second-value")
	persisted, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, raw, persisted)
}

func TestViewIdentityUsesExactNamespacesWithoutNameFallback(t *testing.T) {
	dir := t.TempDir()
	seed := bytes.Repeat([]byte{0x33}, 32)
	const state = `{"installations":{"old-name":"persisted-installation"}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "claude-seed.bin"), seed, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex-state.json"), []byte(state), 0600))
	accounts := []AccountView{
		{Account: Account{ID: 1, Name: "old-name"}, Identity: AccountIdentityView{ClaudeNamespace: "shared", CodexNamespace: "missing-namespace"}},
		{Account: Account{ID: 2, Name: "renamed"}, Identity: AccountIdentityView{ClaudeNamespace: "shared", CodexNamespace: "old-name"}},
		{Account: Account{ID: 3}, Identity: AccountIdentityView{ClaudeNamespace: "different"}},
	}
	readAccountIdentities(dir, accounts)
	require.Empty(t, accounts[0].Identity.CodexInstallationID)
	require.Equal(t, "persisted-installation", accounts[1].Identity.CodexInstallationID)
	require.Equal(t, accounts[0].Identity.ClaudeDeviceID, accounts[1].Identity.ClaudeDeviceID)
	require.NotEqual(t, accounts[0].Identity.ClaudeDeviceID, accounts[2].Identity.ClaudeDeviceID)
	persisted, err := os.ReadFile(filepath.Join(dir, "claude-seed.bin"))
	require.NoError(t, err)
	require.Equal(t, seed, persisted)
	response, err := json.Marshal(accounts)
	require.NoError(t, err)
	require.NotContains(t, string(response), string(seed))
}

func TestViewCodexHeaderOrderUsesFinalOverrides(t *testing.T) {
	if runtime.GOOS != "windows" {
		view := readProfileView(profiles.Entry{ID: "codex", Family: profiles.FamilyCodexCLI, Capture: "not-read-on-linux"})
		require.Contains(t, view.TLSStack, "Windows SChannel")
		require.Contains(t, view.TLSConfig, "not used")
		require.Empty(t, view.UserAgent)
		require.Empty(t, view.HeaderOrder)
		require.Empty(t, view.ObservedSource)
		require.Empty(t, view.Error)
		return
	}
	capture := filepath.Join("..", "egress", "codex", "testdata", "codex-cli-0.156.1-profile.json")
	bodyOrder := []string{"model", "instructions", "input", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "store", "stream", "include", "prompt_cache_key", "text", "client_metadata"}
	overrides, err := json.Marshal(map[string]any{"body_order": bodyOrder})
	require.NoError(t, err)
	profile, err := codex.LoadProfile(capture, overrides)
	require.NoError(t, err)
	order := append([]string(nil), profile.HeaderOrder...)
	order[0], order[1] = order[1], order[0]
	overrides, err = json.Marshal(map[string]any{"body_order": bodyOrder, "header_order": order, "static_headers": map[string]string{"user-agent": "configured-codex-agent"}})
	require.NoError(t, err)
	view := readProfileView(profiles.Entry{ID: "codex", Family: profiles.FamilyCodexCLI, Capture: capture, Overrides: overrides, JA3: "configured-template-only"})
	require.Empty(t, view.Error)
	require.Equal(t, order, view.HeaderOrder)
	require.Equal(t, "configured-template", view.HeaderOrderSource)
	require.Equal(t, "configured-codex-agent", view.UserAgent)
	require.Equal(t, "configured-template-only", view.TemplateJA3)
	require.Equal(t, "configured-template", view.TemplateFingerprintSource)
	require.Empty(t, view.ObservedJA3)
	require.Empty(t, view.ObservedJA4)
	require.Empty(t, view.ObservedSource)
	require.Equal(t, "Windows SChannel (codex_xport)", view.TLSStack)
}

func TestViewPlainModesDoNotAcquireOrderedProfiles(t *testing.T) {
	for _, family := range []string{"none", "headers"} {
		view := readProfileView(profiles.Entry{ID: "unused", Family: family, JA3: "not-a-transport-fingerprint"})
		require.Empty(t, view.HeaderOrder)
		require.Empty(t, view.HeaderOrderSource)
		require.Empty(t, view.TemplateJA3)
		require.Empty(t, view.TLSStack)
		require.Empty(t, view.ObservedSource)
	}
}

func TestViewUserAgentOverridePrecedence(t *testing.T) {
	ch := &ent.Channel{Settings: &objects.ChannelSettings{HeaderOverrideOperations: []objects.OverrideOperation{
		{Op: objects.OverrideOpSet, Path: "User-Agent", Value: "client-a"},
		{Op: objects.OverrideOpDelete, Path: "user-agent"},
	}}}
	agent, source := plainChannelAgent(ch)
	require.Equal(t, "axonhub/1.0", agent)
	require.Equal(t, "default", source)
	ch.Settings.HeaderOverrideOperations = append(ch.Settings.HeaderOverrideOperations, objects.OverrideOperation{Op: objects.OverrideOpSet, Path: "USER-AGENT", Value: "client-b"})
	agent, source = plainChannelAgent(ch)
	require.Equal(t, "client-b", agent)
	require.Equal(t, "custom", source)
	ch.Settings.HeaderOverrideOperations = append(ch.Settings.HeaderOverrideOperations, objects.OverrideOperation{Op: objects.OverrideOpSet, Path: "User-Agent", Value: "{{.RequestHeader}}"})
	agent, source = plainChannelAgent(ch)
	require.Empty(t, agent)
	require.Equal(t, "custom", source)
}

func TestViewUserAgentSummaryDistinguishesDeletionFromSuppression(t *testing.T) {
	for _, tc := range []struct {
		name          string
		ops           []objects.OverrideOperation
		agent, source string
	}{
		{"delete", []objects.OverrideOperation{{Op: objects.OverrideOpDelete, Path: "user-agent"}}, "axonhub/1.0", "default"},
		{"rename-away", []objects.OverrideOperation{{Op: objects.OverrideOpRename, From: "User-Agent", To: "X-Original-UA"}}, "axonhub/1.0", "default"},
		{"clear-directive", []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "User-Agent", Value: "__AXONHUB_CLEAR__"}}, "axonhub/1.0", "default"},
		{"explicit-empty", []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "User-Agent"}}, "", "removed"},
		{"empty-then-delete", []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "User-Agent"}, {Op: objects.OverrideOpDelete, Path: "User-Agent"}}, "axonhub/1.0", "default"},
		{"delete-then-empty", []objects.OverrideOperation{{Op: objects.OverrideOpDelete, Path: "User-Agent"}, {Op: objects.OverrideOpSet, Path: "User-Agent"}}, "", "removed"},
		{"conditional-delete", []objects.OverrideOperation{{Op: objects.OverrideOpDelete, Path: "User-Agent", Condition: "model == 'fixture'"}}, "", "custom"},
		{"conditional-empty", []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "User-Agent", Condition: "model == 'fixture'"}}, "", "custom"},
		{"conditional-rename", []objects.OverrideOperation{{Op: objects.OverrideOpRename, From: "User-Agent", To: "X-Original-UA", Condition: "model == 'fixture'"}}, "", "custom"},
		{"template", []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "User-Agent", Value: "{{.RequestHeader}}"}}, "", "custom"},
		{"copy-in", []objects.OverrideOperation{{Op: objects.OverrideOpCopy, From: "X-Client-UA", To: "User-Agent"}}, "", "custom"},
		{"rename-in", []objects.OverrideOperation{{Op: objects.OverrideOpRename, From: "X-Client-UA", To: "User-Agent"}}, "", "custom"},
		{"copy-out", []objects.OverrideOperation{{Op: objects.OverrideOpCopy, From: "User-Agent", To: "X-Original-UA"}}, "", "client"},
		{"unused-fields", []objects.OverrideOperation{{Op: objects.OverrideOpDelete, Path: "X-Other", To: "User-Agent"}}, "", "client"},
		{"spaced-name", []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: " User-Agent ", Value: "not-a-UA-header"}}, "", "client"},
		{"unknown-then-literal", []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "User-Agent", Value: "{{.RequestHeader}}"}, {Op: objects.OverrideOpSet, Path: "User-Agent", Value: "configured-UA"}}, "configured-UA", "custom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := true
			ch := &ent.Channel{Settings: &objects.ChannelSettings{PassThroughUserAgent: &client, HeaderOverrideOperations: tc.ops}}
			agent, source := plainChannelAgent(ch)
			require.Equal(t, tc.agent, agent)
			require.Equal(t, tc.source, source)
		})
	}
	ch := &ent.Channel{Settings: &objects.ChannelSettings{OverrideHeaders: []objects.HeaderEntry{{Key: "User-Agent", Value: "__AXONHUB_CLEAR__"}}}}
	agent, source := plainChannelAgent(ch)
	require.Equal(t, "axonhub/1.0", agent)
	require.Equal(t, "default", source)
	ch.Settings.HeaderOverrideOperations = []objects.OverrideOperation{}
	agent, source = plainChannelAgent(ch)
	require.Empty(t, agent, "explicitly empty modern rules override legacy headers")
	require.Equal(t, "default", source)
}

func TestViewUserAgentSummaryMatchesPlainHTTPDefault(t *testing.T) {
	for _, explicitEmpty := range []bool{false, true} {
		headers := http.Header{"User-Agent": {"client-UA"}}
		op := objects.OverrideOperation{Op: objects.OverrideOpDelete, Path: "User-Agent"}
		if explicitEmpty {
			headers.Set("User-Agent", "")
			op.Op = objects.OverrideOpSet
		} else {
			headers.Del("User-Agent")
		}
		request, err := httpclient.BuildHttpRequest(context.Background(), &httpclient.Request{
			Method: http.MethodGet, URL: "https://fixture.invalid", Headers: headers,
		})
		require.NoError(t, err)
		agent, source := plainChannelAgent(&ent.Channel{Settings: &objects.ChannelSettings{HeaderOverrideOperations: []objects.OverrideOperation{op}}})
		require.Equal(t, request.Header.Get("User-Agent"), agent)
		if explicitEmpty {
			require.Equal(t, "removed", source)
		} else {
			require.Equal(t, "default", source)
		}
	}
}
