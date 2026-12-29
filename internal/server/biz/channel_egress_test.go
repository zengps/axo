package biz

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/llm/httpclient"
)

func setupChannelEgressRuntime(t *testing.T) {
	t.Helper()
	axo.Shutdown()
	root := t.TempDir()
	stateDir := filepath.Join(root, "egress")
	require.NoError(t, os.MkdirAll(stateDir, 0700))
	// Local validation fixtures only: no upstream request or transport is opened.
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "synthetic.json"), []byte(`{}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "profiles.json"), []byte(`{
		"default":{"claude-code":"synthetic-claude","codex-cli":"synthetic-codex"},
		"profiles":{
			"synthetic-claude":{"family":"claude-code","source":"test fixture","capture":"synthetic.json","client_hello_hex":"00"},
			"synthetic-codex":{"family":"codex-cli","source":"test fixture","capture":"synthetic.json"}
		}
	}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "axo.json"), []byte(`{
		"version":1,"next_account_id":3,"api_key_profiles":{},
		"accounts":{
			"1":{"id":1,"name":"proxied fixture","site":"fixture","proxy_url":"http://127.0.0.1:10081","claude_namespace":"fixture-claude-1","codex_namespace":"fixture-codex-1"},
			"2":{"id":2,"name":"direct fixture","site":"fixture","proxy_url":"","claude_namespace":"fixture-claude-2","codex_namespace":"fixture-codex-2"}
		}
	}`), 0600))
	require.NoError(t, axo.Initialize(stateDir))
	t.Cleanup(axo.Shutdown)
}

func channelEgressUserContext(client *ent.Client, current *ent.User) context.Context {
	ctx := authz.NewUserContext(ent.NewContext(context.Background(), client), current.ID)
	return contexts.WithUser(ctx, current)
}

func createChannelEgressFixture(t *testing.T, client *ent.Client, ctx context.Context, settings *objects.ChannelSettings) *ent.Channel {
	t.Helper()
	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenai).
		SetName(t.Name()).
		SetBaseURL("https://api.openai.com/v1").
		SetCredentials(objects.ChannelCredentials{APIKeys: []string{"one", "two"}}).
		SetSupportedModels([]string{}).
		SetDefaultTestModel("").
		SetStatus(channel.StatusDisabled).
		SetSettings(settings).
		Save(ctx)
	require.NoError(t, err)
	return ch
}

func TestChannelService_EgressRequiresActivatedOwner(t *testing.T) {
	setupChannelEgressRuntime(t)
	for _, tc := range []struct {
		name    string
		current *ent.User
	}{
		{"nonowner", &ent.User{ID: 42, Status: user.StatusActivated, Scopes: []string{"write_channels"}}},
		{"inactive owner", &ent.User{ID: 42, IsOwner: true, Status: user.StatusDeactivated}},
		{"deleted owner", &ent.User{ID: 42, IsOwner: true, Status: user.StatusActivated, DeletedAt: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, client := setupTestChannelService(t)
			defer client.Close()
			setupCtx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
			ctx := contexts.WithUser(setupCtx, tc.current)
			ch := createChannelEgressFixture(t, client, setupCtx, &objects.ChannelSettings{})
			input := objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{OMPToolNameRewrite: true}}

			created, err := svc.CreateChannel(ctx, ent.CreateChannelInput{
				Type: channel.TypeOpenai, Name: "forbidden egress", Credentials: objects.ChannelCredentials{APIKey: "key"},
				Settings: &objects.ChannelSettings{AxoEgress: &input},
			})
			require.Nil(t, created)
			require.ErrorContains(t, err, "activated system owner")

			updated, err := svc.UpdateChannel(ctx, ch.ID, &ent.UpdateChannelInput{
				Settings: &objects.ChannelSettings{AxoEgress: &input},
			})
			require.Nil(t, updated)
			require.ErrorContains(t, err, "activated system owner")
			_, err = svc.UpdateChannelEgress(ctx, ch.ID, input, nil)
			require.ErrorContains(t, err, "activated system owner")
			stored, err := client.Channel.Get(setupCtx, ch.ID)
			require.NoError(t, err)
			require.Nil(t, stored.Settings.AxoEgress)
			require.Equal(t, ch.Status, stored.Status)
			count, err := client.Channel.Query().Count(setupCtx)
			require.NoError(t, err)
			require.Equal(t, 1, count)
		})
	}
}

func TestChannelService_EgressCreateRejectsInvalidSettingsAtomically(t *testing.T) {
	setupChannelEgressRuntime(t)
	for _, tc := range []struct {
		name  string
		input objects.ChannelEgressSettings
		want  string
	}{
		{"missing profile", objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{ProfileID: "missing"}}, "profile_id"},
		{"strict missing exit", objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{Isolation: "strict"}}, "strict isolation requires"},
		{"strict direct account", objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{Isolation: "strict"}, DefaultAccountID: 2}, "valid explicit proxy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, client := setupTestChannelService(t)
			defer client.Close()
			ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
			created, err := svc.CreateChannel(ctx, ent.CreateChannelInput{
				Type: channel.TypeOpenai, Name: tc.name,
				Credentials: objects.ChannelCredentials{APIKey: "key"},
				Settings:    &objects.ChannelSettings{AxoEgress: &tc.input},
			})
			require.Nil(t, created)
			require.ErrorContains(t, err, tc.want)
			count, err := client.Channel.Query().Count(ctx)
			require.NoError(t, err)
			require.Zero(t, count)
		})
	}
}

func TestChannelService_DisabledUnsupportedEgressCreateAndSave(t *testing.T) {
	setupChannelEgressRuntime(t)
	svc, client := setupTestChannelService(t)
	defer client.Close()
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	credentials := objects.ChannelCredentials{APIKey: "synthetic-credential"}
	egress := objects.ChannelEgressSettings{
		Config: objects.ChannelEgressConfig{Persona: "codex-cli", ProfileID: "synthetic-codex", Isolation: "strict"},
		Bindings: []objects.ChannelEgressBinding{{CredentialID: axo.CredentialID("synthetic-credential"), AccountID: 1}},
	}
	input := ent.CreateChannelInput{
		Type: channel.TypeOpenaiResponses, Name: "inactive Windows-only configuration",
		BaseURL: lo.ToPtr("https://fixture.invalid/v1"), Credentials: credentials, OrderingWeight: lo.ToPtr(75),
		Settings: &objects.ChannelSettings{AxoEgress: &egress},
	}
	created, err := svc.CreateChannel(ctx, input)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, created.Status)
	stored, err := client.Channel.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, 75, stored.OrderingWeight)
	require.Equal(t, egress.Bindings, stored.Settings.AxoEgress.Bindings)
	require.Equal(t, credentials, stored.Credentials)

	duplicate, err := svc.CreateChannel(ctx, input)
	require.Nil(t, duplicate)
	require.Error(t, err)
	count, err := client.Channel.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	for _, invalid := range []objects.ChannelEgressConfig{
		{Persona: "unrecognized", Isolation: "strict"},
		{Persona: "codex-cli", ProfileID: "missing", Isolation: "strict"},
		{Persona: "codex-cli", ProfileID: "synthetic-claude", Isolation: "strict"},
		{Persona: "codex-cli", Gate: "invalid", Isolation: "strict"},
		{Persona: "codex-cli", Auth: "invalid", Isolation: "strict"},
		{Persona: "codex-cli", Instructions: "invalid", Isolation: "strict"},
		{Persona: "codex-cli", Isolation: "invalid"},
	} {
		bad := egress
		bad.Config = invalid
		badInput := input
		badInput.Name = "illegal inactive configuration"
		badInput.Settings = &objects.ChannelSettings{AxoEgress: &bad}
		_, err := svc.CreateChannel(ctx, badInput)
		require.Error(t, err)
		_, err = svc.UpdateChannelEgress(ctx, created.ID, bad, nil)
		require.Error(t, err)
	}
	for _, accountID := range []int{2, 999} {
		bad := egress
		bad.Bindings = []objects.ChannelEgressBinding{{CredentialID: axo.CredentialID("synthetic-credential"), AccountID: accountID}}
		_, err := svc.UpdateChannelEgress(ctx, created.ID, bad, nil)
		require.Error(t, err)
	}
	bad := egress
	bad.Bindings = append(slices.Clone(egress.Bindings), egress.Bindings[0])
	_, err = svc.UpdateChannelEgress(ctx, created.ID, bad, nil)
	require.Error(t, err)
	stored, err = client.Channel.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, created.Settings, stored.Settings)
	require.Equal(t, credentials, stored.Credentials)
	require.Equal(t, channel.StatusDisabled, stored.Status)

	egress.Config.OMPToolNameRewrite = true
	updated, err := svc.UpdateChannel(ctx, created.ID, &ent.UpdateChannelInput{Settings: &objects.ChannelSettings{AxoEgress: &egress}})
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, updated.Status)
	updated, err = svc.UpdateChannelEgress(ctx, created.ID, egress, nil)
	require.NoError(t, err)
	require.True(t, updated.Settings.AxoEgress.Config.OMPToolNameRewrite)
	require.Equal(t, egress.Bindings, updated.Settings.AxoEgress.Bindings)
	stored, err = client.Channel.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, updated.Settings, stored.Settings)
	require.Equal(t, 75, stored.OrderingWeight)
	count, err = client.Channel.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	if runtime.GOOS == "windows" {
		return
	}
	var reached atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer trap.Close()
	_, err = svc.buildChannelWithTransformer(stored)
	require.ErrorContains(t, err, "Windows SChannel")
	fetcher := &ModelFetcher{channelService: svc, httpClient: httpclient.NewHttpClient(), clineRecommendedModelsURL: trap.URL}
	for _, typ := range []channel.Type{channel.TypeOpenaiResponses, channel.TypeCline} {
		result, err := fetcher.FetchModels(ctx, FetchModelsInput{ChannelID: &created.ID, ChannelType: typ.String(), BaseURL: trap.URL})
		require.NoError(t, err)
		require.NotNil(t, result.Error)
		require.Contains(t, *result.Error, "Windows SChannel")
		require.False(t, result.Fallback)
		require.Empty(t, result.Models)
	}
	require.Zero(t, reached.Load())
	_, err = svc.UpdateChannelStatus(ctx, created.ID, channel.StatusEnabled)
	require.ErrorContains(t, err, "Windows SChannel")
	_, err = svc.UpdateChannel(ctx, created.ID, &ent.UpdateChannelInput{Status: lo.ToPtr(channel.StatusEnabled)})
	require.ErrorContains(t, err, "Windows SChannel")
	ordinary, err := svc.CreateChannel(ctx, ent.CreateChannelInput{Type: channel.TypeOpenai, Name: "supported ordinary", Credentials: credentials})
	require.NoError(t, err)
	require.NoError(t, svc.BulkEnableChannels(ctx, []int{ordinary.ID}))
	require.NoError(t, svc.BulkDisableChannels(ctx, []int{ordinary.ID}))
	for _, enable := range []func(context.Context, []int) error{svc.BulkEnableChannels, svc.BulkRecoverChannels} {
		require.ErrorContains(t, enable(ctx, []int{ordinary.ID, created.ID}), "Windows SChannel")
		for _, id := range []int{ordinary.ID, created.ID} {
			stored, err := client.Channel.Get(ctx, id)
			require.NoError(t, err)
			require.Equal(t, channel.StatusDisabled, stored.Status)
		}
	}
}

func TestChannelService_UnsupportedEgressRecoveryRemainsDisabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux-only unsupported backend contract")
	}
	setupChannelEgressRuntime(t)
	_, client := setupTestChannelService(t)
	defer client.Close()
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	ch := createChannelEgressFixture(t, client, ctx, &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
		Config: objects.ChannelEgressConfig{Persona: "codex-cli", Isolation: "strict"},
		Bindings: []objects.ChannelEgressBinding{{CredentialID: axo.CredentialID("one"), AccountID: 1}, {CredentialID: axo.CredentialID("two"), AccountID: 1}},
	}})
	ch, err := client.Channel.UpdateOneID(ch.ID).SetErrorMessage(allKeysDisabledErrorPrefix).Save(ctx)
	require.NoError(t, err)
	updated, err := applyRecoveredChannelStatus(ctx, client.Channel.UpdateOneID(ch.ID), ch, ch.Credentials, nil).Save(ctx)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, updated.Status)
	require.NotNil(t, updated.ErrorMessage)
}

func TestChannelService_AutoCreatesAccountAndBindsNewCredentials(t *testing.T) {
	setupChannelEgressRuntime(t)
	svc, client := setupTestChannelService(t)
	defer client.Close()
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	created, err := svc.CreateChannel(ctx, ent.CreateChannelInput{
		Type:        channel.TypeOpenai,
		Name:        "auto-account",
		BaseURL:     lo.ToPtr("https://provider.example/v1"),
		Credentials: objects.ChannelCredentials{APIKey: "first-key"},
		Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
			Config: objects.ChannelEgressConfig{Persona: "claude-code"},
		}},
	})
	require.NoError(t, err)
	require.Len(t, created.Settings.AxoEgress.Bindings, 1)
	firstAccountID := created.Settings.AxoEgress.Bindings[0].AccountID
	require.Greater(t, firstAccountID, 2)
	require.Equal(t, axo.CredentialID("first-key"), created.Settings.AxoEgress.Bindings[0].CredentialID)
	_, _, _, err = axo.ResolveEgressConfig(axo.EgressTarget{Channel: created, CredentialRef: "first-key", TargetURL: created.BaseURL})
	require.NoError(t, err)

	updated, err := svc.UpdateChannel(ctx, created.ID, &ent.UpdateChannelInput{
		Credentials: &objects.ChannelCredentials{APIKey: "replacement-key"},
	})
	require.NoError(t, err)
	require.Len(t, updated.Settings.AxoEgress.Bindings, 1)
	require.Equal(t, axo.CredentialID("replacement-key"), updated.Settings.AxoEgress.Bindings[0].CredentialID)
	require.NotEqual(t, firstAccountID, updated.Settings.AxoEgress.Bindings[0].AccountID)
	_, _, _, err = axo.ResolveEgressConfig(axo.EgressTarget{Channel: updated, CredentialRef: "replacement-key", TargetURL: updated.BaseURL})
	require.NoError(t, err)
}

func TestChannelService_EnablingProtectedEgressAutoBindsExistingCredentials(t *testing.T) {
	setupChannelEgressRuntime(t)
	svc, client := setupTestChannelService(t)
	defer client.Close()
	setupCtx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ch := createChannelEgressFixture(t, client, setupCtx, &objects.ChannelSettings{})
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	updated, err := svc.UpdateChannel(ctx, ch.ID, &ent.UpdateChannelInput{
		Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
			Config: objects.ChannelEgressConfig{Persona: "claude-code"},
		}},
	})
	require.NoError(t, err)
	require.Len(t, updated.Settings.AxoEgress.Bindings, 2)
	accountID := updated.Settings.AxoEgress.Bindings[0].AccountID
	require.Greater(t, accountID, 2)
	for _, binding := range updated.Settings.AxoEgress.Bindings {
		require.Equal(t, accountID, binding.AccountID)
	}
	for _, ref := range []string{"one", "two"} {
		_, _, _, err := axo.ResolveEgressConfig(axo.EgressTarget{Channel: updated, CredentialRef: ref, TargetURL: updated.BaseURL})
		require.NoError(t, err)
	}
}

func TestChannelService_AutomaticAccountRollsBackWithChannel(t *testing.T) {
	setupChannelEgressRuntime(t)
	svc, client := setupTestChannelService(t)
	defer client.Close()
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	err := svc.RunInTransaction(ctx, func(txCtx context.Context) error {
		_, err := svc.createChannel(txCtx, ent.CreateChannelInput{
			Type:        channel.TypeOpenai,
			Name:        "rolled-back-auto-account",
			Credentials: objects.ChannelCredentials{APIKey: "rolled-back-key"},
			Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
				Config: objects.ChannelEgressConfig{Persona: "claude-code"},
			}},
		})
		if err != nil {
			return err
		}
		return errors.New("force rollback")
	})
	require.ErrorContains(t, err, "force rollback")

	_, err = svc.CreateChannel(ctx, ent.CreateChannelInput{
		Type:        channel.TypeOpenai,
		Name:        "stale-account-probe",
		Credentials: objects.ChannelCredentials{APIKey: "probe-key"},
		Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
			Config:   objects.ChannelEgressConfig{Persona: "claude-code"},
			Bindings: []objects.ChannelEgressBinding{{CredentialID: axo.CredentialID("probe-key"), AccountID: 3}},
		}},
	})
	require.ErrorContains(t, err, "binding account_id does not exist")
}

func TestChannelService_UnchangedEgressAllowsWriteOnlySettingsUpdates(t *testing.T) {
	// An unrelated update must not need owner permission or the AXO runtime.
	axo.Shutdown()
	svc, client := setupTestChannelService(t)
	defer client.Close()
	setupCtx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	egress := objects.ChannelEgressSettings{
		Config: objects.ChannelEgressConfig{Isolation: "strict", OMPToolNameRewrite: true},
		Bindings: []objects.ChannelEgressBinding{
			{CredentialID: axo.CredentialID("one"), AccountID: 1},
			{CredentialID: axo.CredentialID("two"), AccountID: 2},
		},
	}
	ch := createChannelEgressFixture(t, client, setupCtx, &objects.ChannelSettings{AxoEgress: &egress})
	ctx := channelEgressUserContext(client, &ent.User{ID: 42, Status: user.StatusActivated, Scopes: []string{"write_channels"}})
	for _, tc := range []struct {
		name  string
		input *objects.ChannelEgressSettings
	}{
		{"omitted", nil},
		{"unchanged", &egress},
		{"omitted bindings", &objects.ChannelEgressSettings{Config: egress.Config}},
		{"reordered bindings", &objects.ChannelEgressSettings{Config: egress.Config, Bindings: []objects.ChannelEgressBinding{egress.Bindings[1], egress.Bindings[0]}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated, err := svc.UpdateChannel(ctx, ch.ID, &ent.UpdateChannelInput{
				Settings: &objects.ChannelSettings{AxoEgress: tc.input, RetryableStatusCodes: []int{403}},
			})
			require.NoError(t, err)
			require.Equal(t, &egress, updated.Settings.AxoEgress)
			require.Equal(t, []int{403}, updated.Settings.RetryableStatusCodes)
			require.Equal(t, ch.Status, updated.Status)
		})
	}
}

func TestChannelService_CredentialUpdatesRequireOwnerForAutomaticAccount(t *testing.T) {
	setupChannelEgressRuntime(t)
	svc, client := setupTestChannelService(t)
	defer client.Close()
	setupCtx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	egress := objects.ChannelEgressSettings{
		Config: objects.ChannelEgressConfig{Isolation: "strict"},
		Bindings: []objects.ChannelEgressBinding{
			{CredentialID: axo.CredentialID("one"), AccountID: 1},
			{CredentialID: axo.CredentialID("two"), AccountID: 1},
		},
	}
	ch := createChannelEgressFixture(t, client, setupCtx, &objects.ChannelSettings{AxoEgress: &egress})
	ctx := channelEgressUserContext(client, &ent.User{ID: 42, Status: user.StatusActivated, Scopes: []string{"write_channels"}})

	_, err := client.Channel.UpdateOneID(ch.ID).
		SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "new", DisabledAt: time.Now(), ErrorCode: 429}}).
		Save(setupCtx)
	require.NoError(t, err)

	_, err = svc.UpdateChannel(ctx, ch.ID, &ent.UpdateChannelInput{
		Credentials: &objects.ChannelCredentials{APIKeys: []string{"one", "two", "new"}},
	})
	require.ErrorContains(t, err, "activated system owner")
	stored, err := client.Channel.Get(setupCtx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, ch.Credentials, stored.Credentials)
	require.Equal(t, ch.Settings, stored.Settings)
	require.Equal(t, ch.Status, stored.Status)

	// A changed explicit binding list must reject stale digests.
	changed := egress
	changed.Bindings = []objects.ChannelEgressBinding{egress.Bindings[1]}
	_, err = svc.UpdateChannel(ctx, ch.ID, &ent.UpdateChannelInput{
		Credentials: &objects.ChannelCredentials{APIKey: "one"},
		Settings:    &objects.ChannelSettings{AxoEgress: &changed},
	})
	require.ErrorContains(t, err, "credential_id")

	for _, tc := range []struct {
		name     string
		settings *objects.ChannelSettings
	}{
		{"omitted", nil},
		{"unchanged full settings", &objects.ChannelSettings{AxoEgress: &egress}},
		{"unchanged reordered bindings", &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
			Config: egress.Config, Bindings: []objects.ChannelEgressBinding{egress.Bindings[1], egress.Bindings[0]},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := createChannelEgressFixture(t, client, setupCtx, &objects.ChannelSettings{AxoEgress: &egress})
			updated, err := svc.UpdateChannel(ctx, candidate.ID, &ent.UpdateChannelInput{
				Credentials: &objects.ChannelCredentials{APIKey: "one"}, Settings: tc.settings,
			})
			require.NoError(t, err)
			require.Equal(t, []objects.ChannelEgressBinding{{CredentialID: axo.CredentialID("one"), AccountID: 1}}, updated.Settings.AxoEgress.Bindings)
			require.Equal(t, candidate.Status, updated.Status)
		})
	}
}

func TestChannelService_EgressDefaultAccountPreservesExplicitBindings(t *testing.T) {
	setupChannelEgressRuntime(t)
	svc, client := setupTestChannelService(t)
	defer client.Close()
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	created, err := svc.CreateChannel(ctx, ent.CreateChannelInput{
		Type: channel.TypeOpenai, Name: "default account expansion", BaseURL: lo.ToPtr("https://api.openai.com/v1"),
		Credentials: objects.ChannelCredentials{APIKeys: []string{"one", "two"}},
		Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
			DefaultAccountID: 1,
			Bindings:        []objects.ChannelEgressBinding{{CredentialID: axo.CredentialID("one"), AccountID: 2}},
		}},
	})
	require.NoError(t, err)
	require.Zero(t, created.Settings.AxoEgress.DefaultAccountID)
	require.ElementsMatch(t, []objects.ChannelEgressBinding{
		{CredentialID: axo.CredentialID("one"), AccountID: 2},
		{CredentialID: axo.CredentialID("two"), AccountID: 1},
	}, created.Settings.AxoEgress.Bindings)
}

func TestChannelService_UpdateChannelEgressValidatesHeadersBeforeSave(t *testing.T) {
	setupChannelEgressRuntime(t)
	svc, client := setupTestChannelService(t)
	defer client.Close()
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	headers := []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "x-fixture", Value: "keep"}}
	ch := createChannelEgressFixture(t, client, ctx, &objects.ChannelSettings{
		HeaderOverrideOperations: headers,
		RetryableStatusCodes:     []int{403},
	})
	input := objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{OMPHistoryCompatibility: true}}
	invalid := []objects.OverrideOperation{{Op: objects.OverrideOpSet}}
	_, err := svc.UpdateChannelEgress(ctx, ch.ID, input, &invalid)
	require.ErrorContains(t, err, "invalid header override operations")
	stored, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Nil(t, stored.Settings.AxoEgress)
	require.Equal(t, headers, stored.Settings.HeaderOverrideOperations)

	updated, err := svc.UpdateChannelEgress(ctx, ch.ID, input, nil)
	require.NoError(t, err)
	require.True(t, updated.Settings.AxoEgress.Config.OMPHistoryCompatibility)
	require.Equal(t, headers, updated.Settings.HeaderOverrideOperations)
	require.Equal(t, []int{403}, updated.Settings.RetryableStatusCodes)
	clearHeaders := []objects.OverrideOperation{}
	updated, err = svc.UpdateChannelEgress(ctx, ch.ID, input, &clearHeaders)
	require.NoError(t, err)
	require.NotNil(t, updated.Settings.HeaderOverrideOperations)
	require.Empty(t, updated.Settings.HeaderOverrideOperations)
	require.Equal(t, ch.Status, updated.Status)
}

func TestChannelService_EgressAndCredentialWritesRejectStaleSnapshot(t *testing.T) {
	setupChannelEgressRuntime(t)
	for _, tc := range []struct {
		name  string
		input ent.UpdateChannelInput
	}{
		{"settings preserve omitted egress", ent.UpdateChannelInput{Settings: &objects.ChannelSettings{RetryableStatusCodes: []int{403}}}},
		{"credentials", ent.UpdateChannelInput{Credentials: &objects.ChannelCredentials{APIKey: "replacement"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, client := setupTestChannelService(t)
			defer client.Close()
			ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
			ch := createChannelEgressFixture(t, client, ctx, &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{}})
			injected := false
			client.Channel.Use(func(next ent.Mutator) ent.Mutator {
				return ent.MutateFunc(func(mutationCtx context.Context, mutation ent.Mutation) (ent.Value, error) {
					if !injected && mutation.Op().Is(ent.OpUpdateOne) {
						injected = true
						// Advance the stored version after validation but before the
						// guarded save, using the same transaction to avoid SQLite locks.
						_, err := svc.entFromContext(mutationCtx).Channel.UpdateOneID(ch.ID).
							SetUpdatedAt(ch.UpdatedAt.Add(time.Second)).Save(mutationCtx)
						if err != nil {
							return nil, err
						}
					}
					return next.Mutate(mutationCtx, mutation)
				})
			})
			updated, err := svc.UpdateChannel(ctx, ch.ID, &tc.input)
			require.True(t, injected)
			require.Nil(t, updated)
			require.ErrorContains(t, err, "updated concurrently")
			stored, err := client.Channel.Get(ctx, ch.ID)
			require.NoError(t, err)
			require.Equal(t, ch.Settings, stored.Settings)
			require.Equal(t, ch.Credentials, stored.Credentials)
			require.Equal(t, ch.Status, stored.Status)
		})
	}
}

func TestChannelService_EgressRESTSaveRefreshesSelectedChannelSnapshot(t *testing.T) {
	setupChannelEgressRuntime(t)
	fixture, client := setupTestChannelService(t)
	defer client.Close()
	fixture.Stop()
	svc := NewChannelService(ChannelServiceParams{
		CacheConfig: xcache.Config{Mode: xcache.ModeMemory}, Ent: client,
		SystemService: fixture.SystemService, HttpClient: httpclient.NewHttpClient(),
	})
	defer svc.Stop()
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	ch := createChannelEgressFixture(t, client, ctx, &objects.ChannelSettings{})
	_, err := client.Channel.UpdateOneID(ch.ID).SetType(channel.TypeGemini).SetBaseURL("http://127.0.0.1:1/v1").SetStatus(channel.StatusEnabled).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, svc.ReloadEnabledChannelsCache(ctx))
	before := svc.GetEnabledChannel(ch.ID)
	require.NotNil(t, before)
	require.False(t, axo.ChannelConfigFor(before.Channel).OMPToolNameRewrite)
	require.False(t, axo.ChannelConfigFor(before.Channel).GeminiToolCallCompatibility)
	assertGeminiToolFragmentCompatibility(t, before.Outbound, false)
	_, err = svc.UpdateChannelEgress(ctx, ch.ID, objects.ChannelEgressSettings{
		Config: objects.ChannelEgressConfig{Persona: "headers", Isolation: "strict", OMPToolNameRewrite: true, GeminiToolCallCompatibility: true},
		DefaultAccountID: 1,
	}, nil)
	require.NoError(t, err)
	after := svc.GetEnabledChannel(ch.ID)
	require.NotNil(t, after)
	require.True(t, axo.ChannelConfigFor(after.Channel).OMPToolNameRewrite)
	require.True(t, axo.ChannelConfigFor(after.Channel).GeminiToolCallCompatibility)
	require.True(t, axo.Protected(after.Channel))
	require.Equal(t, channel.StatusEnabled, after.Status)
	require.False(t, axo.ChannelConfigFor(before.Channel).OMPToolNameRewrite, "published snapshots must remain immutable")
	require.False(t, axo.ChannelConfigFor(before.Channel).GeminiToolCallCompatibility, "published snapshots must remain immutable")
	assertGeminiToolFragmentCompatibility(t, after.Outbound, true)
	assertGeminiToolFragmentCompatibility(t, before.Outbound, false)
	_, err = svc.UpdateChannelEgress(ctx, ch.ID, objects.ChannelEgressSettings{
		Config: objects.ChannelEgressConfig{Persona: "headers", Isolation: "strict", OMPToolNameRewrite: true},
	}, nil)
	require.NoError(t, err)
	assertGeminiToolFragmentCompatibility(t, svc.GetEnabledChannel(ch.ID).Outbound, false)
	assertGeminiToolFragmentCompatibility(t, after.Outbound, true)
}

func TestChannelService_DuplicateChannelPreservesExactEgressBindings(t *testing.T) {
	setupChannelEgressRuntime(t)
	svc, client := setupTestChannelService(t)
	defer client.Close()
	ctx := channelEgressUserContext(client, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	source := createChannelEgressFixture(t, client, ctx, &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
		Config: objects.ChannelEgressConfig{GeminiToolCallCompatibility: true},
		Bindings: []objects.ChannelEgressBinding{
			{CredentialID: axo.CredentialID("one"), AccountID: 1},
			{CredentialID: axo.CredentialID("two"), AccountID: 2},
		},
	}})
	for _, tc := range []struct {
		name        string
		keys        []string
		bindings    []objects.ChannelEgressBinding
		want        []objects.ChannelEgressBinding
	}{
		{"reordered", []string{"two", "one"}, nil, source.Settings.AxoEgress.Bindings},
		{"new credential", []string{"new", "one"}, nil, []objects.ChannelEgressBinding{{CredentialID: axo.CredentialID("one"), AccountID: 1}}},
		{"explicitly unbound", []string{"one", "two"}, []objects.ChannelEgressBinding{}, []objects.ChannelEgressBinding{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			duplicated, err := svc.DuplicateChannel(ctx, source.ID, ent.CreateChannelInput{
				Type: channel.TypeOpenai, Name: tc.name,
				Credentials: objects.ChannelCredentials{APIKeys: tc.keys},
				Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: source.Settings.AxoEgress.Config, Bindings: tc.bindings}},
			})
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, duplicated.Settings.AxoEgress.Bindings)
			stored, err := client.Channel.Get(ctx, duplicated.ID)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, stored.Settings.AxoEgress.Bindings)
			require.True(t, stored.Settings.AxoEgress.Config.GeminiToolCallCompatibility)
		})
	}
}
