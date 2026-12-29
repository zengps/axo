package gql

import (
	"testing"

	gqlclient "github.com/99designs/gqlgen/client"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestChannelModelAssociationCheckGraphQL(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:association-check-graphql?mode=memory&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	setup := authz.WithTestBypass(t.Context())
	db.Channel.Create().SetName("Real channel name").SetType("openai").SetStatus("disabled").
		SetCredentials(objects.ChannelCredentials{APIKeys: []string{"unused-fixture-key"}}).
		SetSupportedModels([]string{"UPSTREAM/Case"}).SetDefaultTestModel("UPSTREAM/Case").
		SetSettings(&objects.ChannelSettings{
			ModelMappings:    []objects.ModelMapping{{From: "alias", To: "UPSTREAM/Case"}},
			HideMappedModels: true,
		}).SaveX(setup)
	db.Model.Create().SetModelID("alias").SetName("Unassociated same-name configuration").SetStatus("enabled").
		SetDeveloper("fixture").SetIcon("").SetGroup("").SetModelCard(&objects.ModelCard{}).
		SetSettings(&objects.ModelSettings{}).SaveX(setup)
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: db, CacheConfig: xcache.Config{Mode: xcache.ModeMemory}})
	models := biz.NewModelService(biz.ModelServiceParams{Ent: db, SystemService: system})
	handler := NewGraphqlHandlers(Dependencies{Ent: db, SystemService: system, ModelService: models})
	as := func(scopes ...string) *gqlclient.Client {
		return gqlclient.New(handler.Graphql, func(req *gqlclient.Request) {
			viewer := &ent.User{ID: 99, Scopes: scopes}
			ctx := contexts.WithUser(authz.NewUserContext(req.HTTP.Context(), viewer.ID), viewer)
			req.HTTP = req.HTTP.WithContext(ctx)
		})
	}
	const query = `query ChannelModelAssociationCheck($includeSettings: Boolean!) {
		queryUnassociatedChannels {
			channel { id name type status allModelEntries { requestModel actualModel source }
				settings { hideOriginalModels hideMappedModels lowercaseModelId axoExcludedRoutingGroups } }
			models
		}
		models(where: { status: enabled }) { edges { node { modelID } } }
		systemModelSettings @include(if: $includeSettings) {
			fallbackToChannelsOnModelNotFound queryAllChannelModels modelBlacklistRegex hideUnroutableModelsInList
		}
	}`
	type response struct {
		QueryUnassociatedChannels []struct {
			Channel struct {
				ID, Name, Type, Status string
				AllModelEntries       []struct{ RequestModel, ActualModel, Source string }
				Settings              struct {
					HideOriginalModels, HideMappedModels, LowercaseModelID bool
					AxoExcludedRoutingGroups                             []string
				}
			}
			Models []string
		}
		Models              struct{ Edges []struct{ Node struct{ ModelID string } } }
		SystemModelSettings *struct {
			FallbackToChannelsOnModelNotFound, QueryAllChannelModels, HideUnroutableModelsInList bool
			ModelBlacklistRegex                                                              string
		}
	}

	t.Run("read permission and actual entries", func(t *testing.T) {
		var data response
		require.NoError(t, as("read_channels").Post(query, &data, gqlclient.Var("includeSettings", false)))
		require.Len(t, data.QueryUnassociatedChannels, 1)
		row := data.QueryUnassociatedChannels[0]
		require.Equal(t, "Real channel name", row.Channel.Name)
		require.Equal(t, "disabled", row.Channel.Status)
		require.True(t, row.Channel.Settings.HideMappedModels)
		require.Equal(t, []string{"alias"}, row.Models)
		require.Len(t, row.Channel.AllModelEntries, 1)
		require.Equal(t, "UPSTREAM/Case", row.Channel.AllModelEntries[0].ActualModel)
		require.Equal(t, "mapping", row.Channel.AllModelEntries[0].Source)
		require.Len(t, data.Models.Edges, 1)
		require.Equal(t, "alias", data.Models.Edges[0].Node.ModelID)
		require.Nil(t, data.SystemModelSettings)
	})
	t.Run("write permission does not grant read", func(t *testing.T) {
		var data response
		require.ErrorContains(t, as("write_channels").Post(query, &data, gqlclient.Var("includeSettings", false)), "permission denied")
	})
	t.Run("settings evidence", func(t *testing.T) {
		var data response
		require.NoError(t, as("read_channels", "read_settings").Post(query, &data, gqlclient.Var("includeSettings", true)))
		require.NotNil(t, data.SystemModelSettings)
	})
	t.Run("invalid settings fail even when policy fields are not selected", func(t *testing.T) {
		db.System.Create().SetKey(biz.SystemKeyModelSettings).SetValue("{invalid-json").SaveX(setup)
		var data response
		require.ErrorContains(t, as("read_channels").Post(query, &data, gqlclient.Var("includeSettings", false)), "failed to read model settings for association check")
	})
}
