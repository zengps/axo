package axomonitor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
)

func TestCatalogOrdersChannelsByNaturalFamilyNameAndDeterministicTieBreakers(t *testing.T) {
	t.Setenv("AXO_PAUSE_SCHEDULED_TASKS", "1")
	client := enttest.NewEntClient(t, "sqlite3", "file:monitor_catalog_order?mode=memory&_fk=0")
	defer client.Close()

	seed := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	add := func(name string, chType channel.Type, status channel.Status, models ...string) {
		client.Channel.Create().
			SetName(name).
			SetType(chType).
			SetStatus(status).
			SetBaseURL("https://fixture.invalid").
			SetCredentials(objects.ChannelCredentials{APIKey: "key-" + name + "-" + models[0]}).
			SetSupportedModels(models).
			SetDefaultTestModel(models[0]).
			SaveX(seed)
	}

	// Intentionally scrambled creation order matching real-world channel names.
	add("千刀 2", channel.TypeOpenaiResponses, channel.StatusEnabled, "gpt-6-astra")
	add("百倍2-5.5", channel.TypeAnthropic, channel.StatusDisabled, "claude-opus-5-5")
	add("HappyCoding", channel.TypeZhipuAnthropic, channel.StatusEnabled, "glm-5.3-flash")
	add("百倍-5.5", channel.TypeAnthropic, channel.StatusDisabled, "claude-opus-5-5")
	add("HappyCoding  ", channel.TypeDeepseekAnthropic, channel.StatusEnabled, "deepseek-v4.1-flash")
	add("千刀", channel.TypeOpenaiResponses, channel.StatusEnabled, "gpt-6-astra")
	add("any10-gemini", channel.TypeGemini, channel.StatusEnabled, "gemini-4-neon")
	add("any2-gemini", channel.TypeGemini, channel.StatusEnabled, "gemini-4-neon")
	add("any-gemini", channel.TypeGemini, channel.StatusEnabled, "gemini-4-neon")
	add("Ag 2", channel.TypeOpenaiResponses, channel.StatusEnabled, "gpt-6.2-sol", "gpt-6.2-astra")
	add("Ag", channel.TypeOpenaiResponses, channel.StatusEnabled, "gpt-6.2-sol", "gpt-6.2-astra")
	add("ArchivedChannel", channel.TypeOpenai, channel.StatusArchived, "gpt-6-astra")
	// Same normalized name: enabled channel sorts before disabled channel.
	add("RelayFor", channel.TypeOpenaiResponses, channel.StatusDisabled, "gpt-6.2-astra")
	add("RelayFor ", channel.TypeOpenaiResponses, channel.StatusEnabled, "gpt-6.2-astra")

	service := openMonitorFixture(t, t.TempDir(), client)
	catalog, err := service.Catalog(context.Background())
	require.NoError(t, err)

	type summary struct {
		name    string
		enabled bool
		model   string
	}
	got := make([]summary, 0, len(catalog.Channels))
	for _, ch := range catalog.Channels {
		got = append(got, summary{name: ch.Name, enabled: ch.Enabled, model: ch.Models[0]})
	}

	require.Equal(t, []summary{
		{name: "Ag", enabled: true, model: "gpt-6.2-astra"},
		{name: "Ag 2", enabled: true, model: "gpt-6.2-astra"},
		{name: "any-gemini", enabled: true, model: "gemini-4-neon"},
		{name: "any2-gemini", enabled: true, model: "gemini-4-neon"},
		{name: "any10-gemini", enabled: true, model: "gemini-4-neon"},
		{name: "HappyCoding  ", enabled: true, model: "deepseek-v4.1-flash"},
		{name: "HappyCoding", enabled: true, model: "glm-5.3-flash"},
		{name: "RelayFor ", enabled: true, model: "gpt-6.2-astra"},
		{name: "RelayFor", enabled: false, model: "gpt-6.2-astra"},
		{name: "千刀", enabled: true, model: "gpt-6-astra"},
		{name: "千刀 2", enabled: true, model: "gpt-6-astra"},
		{name: "百倍-5.5", enabled: false, model: "claude-opus-5-5"},
		{name: "百倍2-5.5", enabled: false, model: "claude-opus-5-5"},
	}, got)
}

func TestCatalogSeparatesDisabledRouteFromDisabledCredential(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:monitor_disabled_credential_catalog?mode=memory&_fk=0")
	defer client.Close()
	seed := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	expiresAt := time.Now().Add(-time.Minute)
	ch := client.Channel.Create().SetName("disabled route with three keys").SetType(channel.TypeOpenai).
		SetStatus(channel.StatusDisabled).SetBaseURL("https://fixture.invalid").
		SetCredentials(objects.ChannelCredentials{APIKeys: []string{"active-key", "disabled-key", "expired-key"}}).
		SetDisabledAPIKeys([]objects.DisabledAPIKey{
			{Key: "disabled-key", DisabledAt: time.Now(), ErrorCode: 401},
			{Key: "expired-key", DisabledAt: time.Now().Add(-time.Hour), ErrorCode: 401, ExpiresAt: &expiresAt},
		}).SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").SaveX(seed)
	service := openMonitorFixture(t, t.TempDir(), client)
	catalog, err := service.Catalog(context.Background())
	require.NoError(t, err)
	require.Len(t, catalog.Channels, 1)
	view := catalog.Channels[0]
	require.False(t, view.Enabled, "regular route switch does not disable monitoring")
	require.Len(t, view.Credentials, 3)
	active := targetView(Target{ChannelID: ch.ID, Model: "fixture", CredentialID: view.Credentials[0].ID}, catalog)
	disabled := targetView(Target{ChannelID: ch.ID, Model: "fixture", CredentialID: view.Credentials[1].ID}, catalog)
	expired := targetView(Target{ChannelID: ch.ID, Model: "fixture", CredentialID: view.Credentials[2].ID}, catalog)
	require.True(t, active.Available)
	require.False(t, active.CredentialDisabled)
	require.True(t, disabled.CredentialDisabled)
	require.False(t, disabled.Available)
	require.Equal(t, "Credential is disabled", disabled.ConfigurationError)
	require.True(t, expired.CredentialEnabled, "an expired credential disable matches ordinary routing eligibility")
	require.True(t, expired.Available)
}
