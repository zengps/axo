package biz

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
)

func associationCheckFixture(t *testing.T) (*ModelService, *SystemService, *ent.Client, context.Context, *ent.Channel) {
	t.Helper()
	system, client := setupTestSystemService(t, xcache.Config{Mode: xcache.ModeMemory})
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	service := &ModelService{AbstractService: &AbstractService{db: client}, systemService: system}
	ch := client.Channel.Create().
		SetType("openai").SetName("Configuration audit fixture").SetStatus("disabled").
		SetCredentials(objects.ChannelCredentials{APIKeys: []string{"unused-fixture-key"}}).
		SetSupportedModels([]string{"covered", "raw", "hidden-native"}).SetDefaultTestModel("raw").
		SetSettings(&objects.ChannelSettings{
			ModelMappings:    []objects.ModelMapping{{From: "alias", To: "hidden-native"}},
			HideMappedModels: true,
		}).SaveX(ctx)
	return service, system, client, ctx, ch
}

func TestQueryUnassociatedChannels_ConfigurationScope(t *testing.T) {
	service, system, client, ctx, ch := associationCheckFixture(t)
	require.NoError(t, system.SetModelSettings(ctx, SystemModelSettings{
		DeveloperSettings: []*DeveloperModelSettings{{
			Developer: "fixture",
			Associations: []*objects.ModelAssociation{{
				Type:         "channel_model",
				ChannelModel: &objects.ChannelModelAssociation{ChannelID: ch.ID},
			}},
		}},
	}))
	client.Model.Create().SetModelID("covered").SetName("Disabled model still counts").
		SetDeveloper("fixture").SetIcon("").SetGroup("").SetStatus("disabled").
		SetModelCard(&objects.ModelCard{}).SetSettings(&objects.ModelSettings{}).SaveX(ctx)
	client.Model.Create().SetModelID("raw").SetName("Archived model is out of scope").
		SetDeveloper("fixture").SetIcon("").SetGroup("").SetStatus("archived").
		SetModelCard(&objects.ModelCard{}).SetSettings(&objects.ModelSettings{}).SaveX(ctx)
	client.Channel.Create().SetType("openai").SetName("Archived channel is out of scope").SetStatus("archived").
		SetCredentials(objects.ChannelCredentials{APIKeys: []string{"unused-fixture-key"}}).
		SetSupportedModels([]string{"archived-only"}).SetDefaultTestModel("archived-only").SaveX(ctx)

	rows, err := service.QueryUnassociatedChannels(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, ch.ID, rows[0].Channel.ID)
	require.ElementsMatch(t, []string{"raw", "alias"}, rows[0].Models)
}

func TestQueryUnassociatedChannels_SettingsDecodeError(t *testing.T) {
	service, system, _, ctx, _ := associationCheckFixture(t)
	require.NoError(t, system.setSystemValue(ctx, SystemKeyModelSettings, "{invalid-json"))

	rows, err := service.QueryUnassociatedChannels(ctx)
	require.ErrorContains(t, err, "failed to read model settings for association check")
	require.Nil(t, rows)
}

func TestQueryUnassociatedChannels_SettingsReadError(t *testing.T) {
	service, _, client, ctx, _ := associationCheckFixture(t)
	failure := errors.New("fixture settings unavailable")
	client.System.Intercept(ent.InterceptFunc(func(ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(context.Context, ent.Query) (ent.Value, error) {
			return nil, failure
		})
	}))

	rows, err := service.QueryUnassociatedChannels(ctx)
	require.ErrorIs(t, err, failure)
	require.ErrorContains(t, err, "failed to read model settings for association check")
	require.Nil(t, rows)
}

func TestQueryUnassociatedChannels_MissingSettingsAndTestAssembly(t *testing.T) {
	service, _, _, ctx, _ := associationCheckFixture(t)
	rows, err := service.QueryUnassociatedChannels(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.ElementsMatch(t, []string{"covered", "raw", "alias"}, rows[0].Models)

	// Existing unit-test assemblies may omit SystemService; production injects it.
	service.systemService = nil
	rows, err = service.QueryUnassociatedChannels(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.ElementsMatch(t, []string{"covered", "raw", "alias"}, rows[0].Models)
}
