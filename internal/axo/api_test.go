package axo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

type restFixture struct {
	router *gin.Engine
	db *ent.Client
	ctx context.Context
	stateDir string
}

func restSetup(t *testing.T) restFixture {
	t.Helper()
	Shutdown()
	stateDir := filepath.Join(t.TempDir(), "egress")
	require.NoError(t, os.MkdirAll(stateDir, 0700))
	// Resolver fixtures only: no transport is acquired and no capture is sent.
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "synthetic.json"), []byte(`{}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "profiles.json"), []byte(`{
		"default":{"claude-code":"synthetic-claude","codex-cli":"synthetic-codex"},
		"profiles":{
			"synthetic-claude":{"family":"claude-code","source":"test fixture","capture":"synthetic.json","client_hello_hex":"00","ja3":"test-ja3"},
			"synthetic-codex":{"family":"codex-cli","source":"test fixture","capture":"synthetic.json"}
		}
	}`), 0600))
	require.NoError(t, Initialize(stateDir))
	db := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { Shutdown(); _ = db.Close() })
	owner := &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated}
	ctx := contexts.WithUser(context.Background(), owner)
	ctx, err := authz.WithPrincipal(ctx, authz.Principal{Type: authz.PrincipalTypeUser, UserID: &owner.ID})
	require.NoError(t, err)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	RegisterRoutes(router.Group("/admin/axo"), db, func(ctx context.Context, id int, input objects.ChannelEgressSettings, headers *[]objects.OverrideOperation) (*ent.Channel, error) {
		ch, err := db.Channel.Get(ctx, id)
		if err != nil { return nil, err }
		return SaveChannelEgress(ctx, db, ch, input, headers)
	}, nil)
	return restFixture{router: router, db: db, ctx: ctx, stateDir: stateDir}
}

func restRequest(t *testing.T, router http.Handler, method, path string, input any, want int) *httptest.ResponseRecorder {
	t.Helper()
	var body []byte
	if input != nil {
		var err error
		body, err = json.Marshal(input)
		require.NoError(t, err)
	}
	request := httptest.NewRequest(method, "/admin/axo"+path, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, want, response.Code, response.Body.String())
	if want >= 400 {
		var failure map[string]any
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &failure))
		require.NotEmpty(t, failure["error"])
	}
	return response
}

func restJSON[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	var result T
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	return result
}

func restCreateAccount(t *testing.T, f restFixture, name, proxy string) Account {
	t.Helper()
	response := restRequest(t, f.router, http.MethodPost, "/accounts", restAccountInput{Name: name, Site: "fixture", ProxyURL: proxy}, http.StatusCreated)
	require.NotContains(t, response.Body.String(), "namespace")
	return restJSON[Account](t, response)
}

func restCreateChannel(t *testing.T, f restFixture, name string, credentials objects.ChannelCredentials) *ent.Channel {
	t.Helper()
	ch, err := f.db.Channel.Create().SetName(name).SetType(channel.TypeOpenai).
		SetBaseURL("https://fixture.invalid/v1").SetCredentials(credentials).
		SetSupportedModels([]string{"fixture-model"}).SetDefaultTestModel("fixture-model").
		SetStatus(channel.StatusEnabled).Save(f.ctx)
	require.NoError(t, err)
	return ch
}

func restLoadedChannel(t *testing.T, f restFixture, id int) *ent.Channel {
	t.Helper()
	ch, err := f.db.Channel.Get(f.ctx, id)
	require.NoError(t, err)
	return ch
}

func testConfig(c objects.ChannelEgressConfig) objects.ChannelEgressConfig {
	objects.NormalizeChannelEgressConfig(&c)
	return c
}

func restSaveChannel(t *testing.T, f restFixture, id int, config objects.ChannelEgressConfig, bindings []objects.ChannelEgressBinding, want int) *httptest.ResponseRecorder {
	t.Helper()
	return restRequest(t, f.router, http.MethodPut, fmt.Sprintf("/channels/%d", id), struct {
		Config objects.ChannelEgressConfig `json:"config"`
		Bindings []objects.ChannelEgressBinding `json:"bindings"`
	}{config, bindings}, want)
}

func TestRESTNativeTurnRecoveryRetainsLegacyChoice(t *testing.T) {
	f := restSetup(t)
	ch := f.db.Channel.Create().SetType(channel.TypeOpenaiResponses).SetName("Recovery fixture").
		SetBaseURL("http://127.0.0.1:1/v1").SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).
		SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses_compact"}}).
		SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").SetStatus(channel.StatusDisabled).SaveX(f.ctx)
	path := fmt.Sprintf("/channels/%d", ch.ID)
	state := func(on, available bool) {
		t.Helper()
		body := restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK)
		view := restJSON[StateView](t, body)
		require.Len(t, view.Channels, 1)
		require.Equal(t, on, view.Channels[0].Config.NativeTurnRecovery)
		require.Contains(t, body.Body.String(), fmt.Sprintf(`"native_turn_recovery":%t`, on))
		require.Equal(t, available, view.Channels[0].NativeTurnRecoveryAvailable)
		saved := restLoadedChannel(t, f, ch.ID)
		require.Equal(t, on, ChannelConfigFor(saved).NativeTurnRecovery)
		require.Equal(t, ch.Status, saved.Status)
		require.Equal(t, ch.Credentials, saved.Credentials)
	}
	put := func(config map[string]any, status int) {
		t.Helper()
		restRequest(t, f.router, http.MethodPut, path, map[string]any{"config": config}, status)
	}
	state(false, true)
	put(map[string]any{"native_turn_recovery": true}, http.StatusOK)
	state(true, true)
	// Removing the endpoint disables provider compaction. OMP still owns its journal.
	f.db.Channel.UpdateOneID(ch.ID).SetEndpoints([]objects.ChannelEndpoint{}).SaveX(f.ctx)
	for _, legacy := range []map[string]any{{"omp_tool_name_rewrite": true}, {"native_turn_recovery": nil}} {
		put(legacy, http.StatusOK)
		state(true, false)
	}
	put(map[string]any{"native_turn_recovery": false}, http.StatusOK)
	state(false, false)
	put(map[string]any{"native_turn_recovery": true}, http.StatusOK)
	state(true, false)
	put(map[string]any{"native_turn_recovery": false}, http.StatusOK)
	f.db.Channel.UpdateOneID(ch.ID).SetType(channel.TypeAnthropic).SaveX(f.ctx)
	put(map[string]any{"native_turn_recovery": true}, http.StatusBadRequest)
	state(false, false)
}

func TestRESTGeminiToolCallCompatibilityRoundTrip(t *testing.T) {
	f := restSetup(t)
	ch := restCreateChannel(t, f, "Gemini compatibility", objects.ChannelCredentials{APIKey: "key"})
	require.False(t, ChannelConfigFor(ch).GeminiToolCallCompatibility)
	for _, enabled := range []bool{true, false} {
		config := testConfig(objects.ChannelEgressConfig{GeminiToolCallCompatibility: enabled})
		response := restSaveChannel(t, f, ch.ID, config, nil, http.StatusOK)
		view := restJSON[ChannelView](t, response)
		require.Equal(t, config, view.Config)
		stored := restLoadedChannel(t, f, ch.ID)
		require.Equal(t, config, ChannelConfigFor(stored))
		require.Equal(t, ch.Type, stored.Type, "non-Gemini channels retain the setting without changing protocol")
		require.Equal(t, ch.Status, stored.Status)
		require.Equal(t, ch.Credentials, stored.Credentials)
	}
}

func TestRESTBindingsReachResolverWithoutKeyOrChannelAliasing(t *testing.T) {
	f := restSetup(t)
	shared := restCreateAccount(t, f, "shared", "http://alice:proxy-secret@127.0.0.1:10081")
	other := restCreateAccount(t, f, "other", "socks5://127.0.0.1:10082")
	first := restCreateChannel(t, f, "first", objects.ChannelCredentials{APIKey: " exact-key ", APIKeys: []string{"second-key", "third-key"}})
	second := restCreateChannel(t, f, "second", objects.ChannelCredentials{APIKeys: []string{" exact-key ", "second-key"}})
	config := testConfig(objects.ChannelEgressConfig{Persona: "claude-code", Isolation: "strict"})
	firstBindings := []objects.ChannelEgressBinding{{CredentialID(" exact-key "), shared.ID}, {CredentialID("second-key"), shared.ID}, {CredentialID("third-key"), other.ID}}
	response := restSaveChannel(t, f, first.ID, config, firstBindings, http.StatusOK)
	view := restJSON[ChannelView](t, response)
	require.Len(t, view.Credentials, 3)
	require.Equal(t, "Key 1", view.Credentials[0].Label)
	require.Equal(t, "account", view.Credentials[0].ProxySource)
	require.NotContains(t, response.Body.String(), "proxy-secret")
	require.NotContains(t, response.Body.String(), "exact-key")
	restSaveChannel(t, f, second.ID, config, []objects.ChannelEgressBinding{{CredentialID(" exact-key "), other.ID}, {CredentialID("second-key"), shared.ID}}, http.StatusOK)
	resolve := func(ch *ent.Channel, key string) string {
		resolved, source, display, err := ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, ch.ID), CredentialRef: key})
		require.NoError(t, err)
		require.Equal(t, CredentialID(key), resolved.KeyID)
		require.Equal(t, "account", source)
		require.NotContains(t, display, "proxy-secret")
		return resolved.Namespace
	}
	sharedNamespace := resolve(first, " exact-key ")
	require.NotEmpty(t, sharedNamespace)
	require.Equal(t, sharedNamespace, resolve(first, "second-key"))
	require.Equal(t, sharedNamespace, resolve(second, "second-key"))
	require.NotEqual(t, sharedNamespace, resolve(second, " exact-key "))
	resolvedFirst, _, _, err := ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, first.ID), CredentialRef: " exact-key "})
	require.NoError(t, err)
	resolvedSecond, _, _, err := ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, first.ID), CredentialRef: "second-key"})
	require.NoError(t, err)
	require.Equal(t, shared.ID, resolvedFirst.AccountID)
	require.Equal(t, resolvedFirst.AccountID, resolvedSecond.AccountID)
	require.NotEqual(t, resolvedFirst.KeyID, resolvedSecond.KeyID)
	_, _, _, err = ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, first.ID), CredentialRef: "exact-key"})
	require.Error(t, err, "whitespace in an actual key is identity material, not normalization")
	// Configuration edits do not modify host key material, enabled state or models.
	unchanged, err := f.db.Channel.Get(f.ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, first.Credentials, unchanged.Credentials)
	require.Equal(t, first.Status, unchanged.Status)
	require.Equal(t, first.SupportedModels, unchanged.SupportedModels)
}

func TestRESTKeyReplacementNeverInheritsBindingAndDoesNotTrapAccount(t *testing.T) {
	f := restSetup(t)
	account := restCreateAccount(t, f, "replaceable", "http://127.0.0.1:10081")
	ch := restCreateChannel(t, f, "rotating", objects.ChannelCredentials{APIKey: "old-key"})
	config := testConfig(objects.ChannelEgressConfig{Isolation: "strict"})
	restSaveChannel(t, f, ch.ID, config, []objects.ChannelEgressBinding{{CredentialID("old-key"), account.ID}}, http.StatusOK)
	restRequest(t, f.router, http.MethodDelete, fmt.Sprintf("/accounts/%d", account.ID), nil, http.StatusConflict)
	_, err := f.db.Channel.UpdateOneID(ch.ID).SetCredentials(objects.ChannelCredentials{APIKey: "new-key"}).Save(f.ctx)
	require.NoError(t, err)
	state := restJSON[StateView](t, restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK))
	require.Equal(t, CredentialID("new-key"), state.Channels[0].Credentials[0].ID)
	require.Zero(t, state.Channels[0].Credentials[0].AccountID)
	require.Equal(t, "unconfigured", state.Channels[0].Credentials[0].ProxySource)
	_, _, _, err = ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, ch.ID), CredentialRef: "new-key"})
	require.Error(t, err)
	restSaveChannel(t, f, ch.ID, config, []objects.ChannelEgressBinding{{CredentialID("old-key"), account.ID}}, http.StatusBadRequest)
	status := restJSON[StatusView](t, restRequest(t, f.router, http.MethodGet, "/status", nil, http.StatusOK))
	require.Contains(t, fmt.Sprint(status.Checks), "binding_invalid")
	restRequest(t, f.router, http.MethodDelete, fmt.Sprintf("/accounts/%d", account.ID), nil, http.StatusNoContent)
	Shutdown()
	require.NoError(t, Initialize(f.stateDir), "stale bindings must be removed from persisted state before deleting their account")
}

func TestRESTAccountRenamePreservesBothNamespacesAcrossRestart(t *testing.T) {
	f := restSetup(t)
	account := restCreateAccount(t, f, "before", "http://127.0.0.1:10081")
	s, err := activeStore()
	require.NoError(t, err)
	s.mu.RLock()
	before := s.state.Accounts[account.ID]
	s.mu.RUnlock()
	require.NotEmpty(t, before.ClaudeNamespace)
	require.NotEmpty(t, before.CodexNamespace)
	require.NotEqual(t, before.ClaudeNamespace, before.CodexNamespace)
	ch := restCreateChannel(t, f, "identity", objects.ChannelCredentials{APIKey: "key"})
	restSaveChannel(t, f, ch.ID, testConfig(objects.ChannelEgressConfig{Persona: "claude-code", Isolation: "strict"}), []objects.ChannelEgressBinding{{CredentialID("key"), account.ID}}, http.StatusOK)
	response := restRequest(t, f.router, http.MethodPut, fmt.Sprintf("/accounts/%d", account.ID), restAccountInput{Name: " after ", Site: "renamed site", ProxyURL: account.ProxyURL, Remark: "renamed"}, http.StatusOK)
	require.Equal(t, "after", restJSON[Account](t, response).Name)
	require.NotContains(t, response.Body.String(), "namespace")
	restRequest(t, f.router, http.MethodPut, fmt.Sprintf("/accounts/%d", account.ID), map[string]any{"name": "forged", "claude_namespace": "attacker"}, http.StatusBadRequest)
	Shutdown()
	require.NoError(t, Initialize(f.stateDir))
	s, err = activeStore()
	require.NoError(t, err)
	s.mu.RLock()
	after := s.state.Accounts[account.ID]
	s.mu.RUnlock()
	require.Equal(t, before.ClaudeNamespace, after.ClaudeNamespace)
	require.Equal(t, before.CodexNamespace, after.CodexNamespace)
	resolved, _, _, err := ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, ch.ID), CredentialRef: "key"})
	require.NoError(t, err)
	require.Equal(t, before.ClaudeNamespace, resolved.Namespace)
}

func TestRESTDisplayGroupRenameAndMovePreserveAccountIsolation(t *testing.T) {
	f := restSetup(t)
	first := restCreateAccount(t, f, "first", "http://127.0.0.1:10081")
	second := restCreateAccount(t, f, "second", "socks5://127.0.0.1:10082")
	before := make(map[int]storedAccount, 2)
	s, err := activeStore()
	require.NoError(t, err)
	s.mu.RLock()
	before[first.ID] = s.state.Accounts[first.ID]
	before[second.ID] = s.state.Accounts[second.ID]
	s.mu.RUnlock()
	group := "shared display"
	response := restRequest(t, f.router, http.MethodPost, "/account-groups/rename", map[string]any{
		"account_ids": []int{first.ID, second.ID}, "display_group": group,
	}, http.StatusOK)
	updated := restJSON[[]Account](t, response)
	require.Len(t, updated, 2)
	for _, account := range updated { require.Equal(t, group, account.DisplayGroup) }
	response = restRequest(t, f.router, http.MethodPut, fmt.Sprintf("/accounts/%d/display-group", first.ID), map[string]string{"display_group": ""}, http.StatusOK)
	moved := restJSON[[]Account](t, response)
	require.Len(t, moved, 1)
	require.Empty(t, moved[0].DisplayGroup)
	s.mu.RLock()
	afterFirst, afterSecond := s.state.Accounts[first.ID], s.state.Accounts[second.ID]
	s.mu.RUnlock()
	require.Equal(t, before[first.ID].ClaudeNamespace, afterFirst.ClaudeNamespace)
	require.Equal(t, before[first.ID].CodexNamespace, afterFirst.CodexNamespace)
	require.Equal(t, before[first.ID].Account.Site, afterFirst.Account.Site)
	require.Equal(t, before[first.ID].Account.ProxyURL, afterFirst.Account.ProxyURL)
	require.Equal(t, group, afterSecond.DisplayGroup)
	require.Equal(t, before[second.ID].ClaudeNamespace, afterSecond.ClaudeNamespace)
	require.Equal(t, before[second.ID].CodexNamespace, afterSecond.CodexNamespace)
}

func TestRESTRejectsInvalidBindingsAndStrictExitRemoval(t *testing.T) {
	f := restSetup(t)
	noExit := restCreateAccount(t, f, "no exit", "")
	account := restCreateAccount(t, f, "explicit exit", "http://127.0.0.1:10081")
	ch := restCreateChannel(t, f, "all refs required", objects.ChannelCredentials{APIKeys: []string{"one", "two"}})
	_, err := f.db.Channel.UpdateOneID(ch.ID).SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "two", DisabledAt: time.Now()}}).Save(f.ctx)
	require.NoError(t, err)
	strict := testConfig(objects.ChannelEgressConfig{Isolation: "strict"})
	for _, bindings := range [][]objects.ChannelEgressBinding{
		{{"not-a-digest", account.ID}},
		{{CredentialID("foreign"), account.ID}},
		{{CredentialID("one"), 9999}, {CredentialID("two"), account.ID}},
		{{CredentialID("one"), account.ID}, {CredentialID("one"), account.ID}},
		{{CredentialID("one"), account.ID}},
		{{CredentialID("one"), noExit.ID}, {CredentialID("two"), account.ID}},
	} {
		restSaveChannel(t, f, ch.ID, strict, bindings, http.StatusBadRequest)
		stored := restLoadedChannel(t, f, ch.ID)
		require.NotNil(t, stored.Settings)
		require.Nil(t, stored.Settings.AxoEgress, "failed validation must never publish a partial configuration")
	}
	restSaveChannel(t, f, ch.ID, testConfig(objects.ChannelEgressConfig{Persona: "claude-code"}), []objects.ChannelEgressBinding{{CredentialID("one"), account.ID}}, http.StatusBadRequest)
	valid := []objects.ChannelEgressBinding{{CredentialID("one"), account.ID}, {CredentialID("two"), account.ID}}
	restSaveChannel(t, f, ch.ID, strict, valid, http.StatusOK)
	restRequest(t, f.router, http.MethodPut, fmt.Sprintf("/accounts/%d", account.ID), restAccountInput{Name: account.Name}, http.StatusConflict)
	// Standard replacement explicitly unbinds keys and does not merge the old bindings.
	response := restSaveChannel(t, f, ch.ID, objects.ChannelEgressConfig{}, []objects.ChannelEgressBinding{{CredentialID("one"), 0}}, http.StatusOK)
	view := restJSON[ChannelView](t, response)
	for _, credential := range view.Credentials { require.Zero(t, credential.AccountID) }
	stored := restLoadedChannel(t, f, ch.ID)
	require.NotNil(t, stored.Settings)
	require.NotNil(t, stored.Settings.AxoEgress)
	require.Equal(t, testConfig(objects.ChannelEgressConfig{}), ChannelConfigFor(stored))
	restRequest(t, f.router, http.MethodDelete, fmt.Sprintf("/accounts/%d", account.ID), nil, http.StatusNoContent)
}

func TestRESTDeletedChannelBindingDoesNotTrapAccount(t *testing.T) {
	f := restSetup(t)
	account := restCreateAccount(t, f, "deleted channel", "http://127.0.0.1:10081")
	ch := restCreateChannel(t, f, "deleted", objects.ChannelCredentials{APIKey: "key"})
	restSaveChannel(t, f, ch.ID, testConfig(objects.ChannelEgressConfig{Isolation: "strict"}), []objects.ChannelEgressBinding{{CredentialID("key"), account.ID}}, http.StatusOK)
	_, err := f.db.Channel.UpdateOneID(ch.ID).SetStatus(channel.StatusDisabled).Save(f.ctx)
	require.NoError(t, err)
	restRequest(t, f.router, http.MethodDelete, fmt.Sprintf("/accounts/%d", account.ID), nil, http.StatusConflict)
	require.NoError(t, f.db.Channel.DeleteOneID(ch.ID).Exec(f.ctx))
	restRequest(t, f.router, http.MethodDelete, fmt.Sprintf("/accounts/%d", account.ID), nil, http.StatusNoContent)
	Shutdown()
	require.NoError(t, Initialize(f.stateDir))
}

func TestRESTOwnerGateRunsBeforeEveryHandler(t *testing.T) {
	for _, test := range []struct { name string; user *ent.User; status int }{
		{"anonymous", nil, http.StatusUnauthorized},
		{"non-owner", &ent.User{ID: 2, Status: user.StatusActivated}, http.StatusForbidden},
		{"inactive-owner", &ent.User{ID: 1, IsOwner: true, Status: user.StatusDeactivated}, http.StatusForbidden},
		{"deleted-owner", &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated, DeletedAt: 1}, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			router := gin.New()
			router.Use(func(c *gin.Context) {
				if test.user != nil { c.Request = c.Request.WithContext(contexts.WithUser(c.Request.Context(), test.user)) }
				c.Next()
			})
			RegisterRoutes(router.Group("/admin/axo"), nil, nil, nil)
			for _, endpoint := range []struct { method, path string }{
				{http.MethodGet, "/state"}, {http.MethodGet, "/status"},
				{http.MethodPost, "/accounts"}, {http.MethodPut, "/accounts/1"},
				{http.MethodDelete, "/accounts/1"}, {http.MethodPost, "/accounts/1/check-exit"},
				{http.MethodGet, "/channel-exit-options"}, {http.MethodPut, "/accounts/1/exit-preset"},
				{http.MethodGet, "/proxy-health"}, {http.MethodPost, "/proxy-health/check"}, {http.MethodPut, "/proxy-health/schedule"},
				{http.MethodPut, "/channels/1"}, {http.MethodGet, "/api-key-profiles"}, {http.MethodPut, "/api-key-profiles/1"},
			} { restRequest(t, router, endpoint.method, endpoint.path, nil, test.status) }
		})
	}
}

func TestRESTClientProfilesPersistAtIngressBoundary(t *testing.T) {
	f := restSetup(t)
	key, err := f.db.APIKey.Create().SetName("OMP caller").SetKey("inbound-secret").SetProjectID(1).Save(f.ctx)
	require.NoError(t, err)
	list := restRequest(t, f.router, http.MethodGet, "/api-key-profiles", nil, http.StatusOK)
	require.NotContains(t, list.Body.String(), "inbound-secret")
	require.Equal(t, []APIKeyProfileView{{ID: key.ID, Name: key.Name, ClientProfile: "default"}}, restJSON[[]APIKeyProfileView](t, list))
	path := fmt.Sprintf("/api-key-profiles/%d", key.ID)
	restRequest(t, f.router, http.MethodPut, path, gin.H{"client_profile": "unknown"}, http.StatusBadRequest)
	require.Equal(t, "default", ClientProfile(key.ID))
	restRequest(t, f.router, http.MethodPut, path, gin.H{"client_profile": "omp"}, http.StatusOK)
	require.Equal(t, "omp", ClientProfile(key.ID))
	Shutdown()
	require.NoError(t, Initialize(f.stateDir))
	require.Equal(t, "omp", ClientProfile(key.ID))
	profiles := restJSON[[]APIKeyProfileView](t, restRequest(t, f.router, http.MethodGet, "/api-key-profiles", nil, http.StatusOK))
	require.Equal(t, "omp", profiles[0].ClientProfile)
	restRequest(t, f.router, http.MethodPut, path, gin.H{"client_profile": "default"}, http.StatusOK)
	Shutdown()
	require.NoError(t, Initialize(f.stateDir))
	require.Equal(t, "default", ClientProfile(key.ID))
	restRequest(t, f.router, http.MethodPut, "/api-key-profiles/9999", gin.H{"client_profile": "omp"}, http.StatusNotFound)
}

func TestRESTOAuthUsesStableSentinelAndDisabledExpiry(t *testing.T) {
	f := restSetup(t)
	account := restCreateAccount(t, f, "oauth owner", "http://127.0.0.1:10081")
	ch := restCreateChannel(t, f, "oauth", objects.ChannelCredentials{OAuth: &objects.OAuthCredentials{AccessToken: "token-one"}})
	config := testConfig(objects.ChannelEgressConfig{Isolation: "strict"})
	restSaveChannel(t, f, ch.ID, config, []objects.ChannelEgressBinding{{CredentialID(objects.OAuthCredentialRef), account.ID}}, http.StatusOK)
	past := time.Now().Add(-time.Hour)
	_, err := f.db.Channel.UpdateOneID(ch.ID).
		SetCredentials(objects.ChannelCredentials{OAuth: &objects.OAuthCredentials{AccessToken: "token-two"}}).
		SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: objects.OAuthCredentialRef, ExpiresAt: &past}}).Save(f.ctx)
	require.NoError(t, err)
	response := restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK)
	view := restJSON[StateView](t, response).Channels[0].Credentials[0]
	require.Equal(t, CredentialID(objects.OAuthCredentialRef), view.ID)
	require.Equal(t, "OAuth", view.Label)
	require.Equal(t, account.ID, view.AccountID)
	require.True(t, view.Enabled)
	require.NotContains(t, response.Body.String(), "token-")
	resolved, _, _, err := ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, ch.ID), CredentialRef: objects.OAuthCredentialRef})
	require.NoError(t, err)
	require.Equal(t, account.ID, resolved.AccountID)
	_, err = f.db.Channel.UpdateOneID(ch.ID).SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: objects.OAuthCredentialRef}}).Save(f.ctx)
	require.NoError(t, err)
	view = restJSON[StateView](t, restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK)).Channels[0].Credentials[0]
	require.False(t, view.Enabled)
}

func TestAnyKeysUsesExplicitGateAndLiveEnabledDistinctKeys(t *testing.T) {
	f := restSetup(t)
	one := restCreateChannel(t, f, "not named after any service", objects.ChannelCredentials{APIKeys: []string{"shared", "blocked", "expired"}})
	two := restCreateChannel(t, f, "shared key", objects.ChannelCredentials{APIKey: "shared"})
	disabled := restCreateChannel(t, f, "disabled", objects.ChannelCredentials{APIKey: "disabled-channel-key"})
	oauth := restCreateChannel(t, f, "oauth", objects.ChannelCredentials{OAuth: &objects.OAuthCredentials{AccessToken: "oauth-token"}})
	guessed := restCreateChannel(t, f, "anyrouter URL is not configuration", objects.ChannelCredentials{APIKey: "must-not-guess"})
	_, err := f.db.Channel.UpdateOneID(guessed.ID).SetBaseURL("https://anyrouter.invalid/v1").Save(f.ctx)
	require.NoError(t, err)
	past := time.Now().Add(-time.Hour)
	_, err = f.db.Channel.UpdateOneID(one.ID).SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "blocked"}, {Key: "expired", ExpiresAt: &past}}).Save(f.ctx)
	require.NoError(t, err)
	_, err = f.db.Channel.UpdateOneID(disabled.ID).SetStatus(channel.StatusDisabled).Save(f.ctx)
	require.NoError(t, err)
	for _, ch := range []*ent.Channel{one, two, disabled, oauth} {
		restSaveChannel(t, f, ch.ID, testConfig(objects.ChannelEgressConfig{Gate: "any"}), []objects.ChannelEgressBinding{}, http.StatusOK)
	}
	require.ElementsMatch(t, []string{"shared", "expired"}, AnyKeys())
	require.NoError(t, f.db.Channel.DeleteOneID(one.ID).Exec(f.ctx))
	require.Equal(t, []string{"shared"}, AnyKeys())
	require.NoError(t, f.db.Close())
	require.Empty(t, AnyKeys(), "failed DB reads must force session identity scope, not reuse a cached account key")
}

func TestRESTExitCheckRequiresExplicitProxyWithoutSending(t *testing.T) {
	f := restSetup(t)
	account := restCreateAccount(t, f, "no proxy", "")
	response := restRequest(t, f.router, http.MethodPost, fmt.Sprintf("/accounts/%d/check-exit", account.ID), nil, http.StatusBadRequest)
	result := restJSON[restExitResult](t, response)
	require.Empty(t, result.IP)
	require.Zero(t, result.DurationMS)
	for _, raw := range []string{"", "127.0.0.1:1080", "http://", "ftp://127.0.0.1", "http://user:secret@localhost:99999", "http://localhost/?secret=1"} {
		_, err := restExitClient(raw)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
	client, err := restExitClient("http://user:secret@127.0.0.1:1080")
	require.NoError(t, err)
	defer client.CloseIdleConnections()
	require.Equal(t, 15*time.Second, client.Timeout)
	require.ErrorIs(t, client.CheckRedirect(httptest.NewRequest(http.MethodGet, "https://redirect.invalid", nil), nil), http.ErrUseLastResponse)
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	proxy, err := transport.Proxy(httptest.NewRequest(http.MethodGet, "https://api.ipify.org?format=json", nil))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:1080", proxy.Host)
	require.Equal(t, "user", proxy.User.Username())
	// Neither Do nor RoundTrip is called anywhere in this test.
}

func TestRESTProfileCatalogAndConfigValidation(t *testing.T) {
	f := restSetup(t)
	ch := restCreateChannel(t, f, "profiles", objects.ChannelCredentials{APIKey: "key"})
	account := restCreateAccount(t, f, "profile account", "")
	bindings := []objects.ChannelEgressBinding{{CredentialID("key"), account.ID}}
	for _, config := range []objects.ChannelEgressConfig{
		{Persona: "unknown"}, {Gate: "unknown"}, {Auth: "unknown"}, {Instructions: "unknown"}, {Isolation: "unknown"},
		{Persona: "claude-code", ProfileID: "missing"}, {Persona: "claude-code", ProfileID: "synthetic-codex"},
	} { restSaveChannel(t, f, ch.ID, config, bindings, http.StatusBadRequest) }
	restSaveChannel(t, f, ch.ID, objects.ChannelEgressConfig{Persona: "claude-code"}, bindings, http.StatusOK)
	stored := restLoadedChannel(t, f, ch.ID)
	require.NotNil(t, stored.Settings)
	require.NotNil(t, stored.Settings.AxoEgress)
	config := ChannelConfigFor(stored)
	require.Empty(t, config.ProfileID, "default selection remains explicit and tracks the family default")
	resolved, _, _, err := ResolveEgressConfig(EgressTarget{Channel: restLoadedChannel(t, f, ch.ID), CredentialRef: "key", ChannelProxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}})
	require.NoError(t, err)
	require.Equal(t, "synthetic-claude", resolved.ProfileID)
	response := restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK)
	profiles := restJSON[StateView](t, response).Profiles
	require.Len(t, profiles, 2)
	require.True(t, profiles[0].IsDefault)
	require.Equal(t, "test-ja3", profiles[0].TemplateJA3)
	require.Equal(t, "configured-template", profiles[0].TemplateFingerprintSource)
	require.Empty(t, profiles[0].ObservedJA3)
	for _, forbidden := range []string{`"client_hello_hex":`, `"capture":`, `"overrides":`, strings.ReplaceAll(f.stateDir, "\\", "\\\\")} {
		require.NotContains(t, response.Body.String(), forbidden)
	}
	// Owner-visible namespace labels are not the seed or a credential.
	view := restJSON[StateView](t, response)
	require.Equal(t, resolved.Namespace, view.Accounts[0].Identity.ClaudeNamespace)
	restRequest(t, f.router, http.MethodPut, fmt.Sprintf("/channels/%d", ch.ID), gin.H{"config": config}, http.StatusOK)
}
