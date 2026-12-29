package gql

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/99designs/gqlgen/client"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestChannelSettingsRoutingParticipationGraphQLRoundTrip(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	ch := db.Channel.Create().SetType(channel.TypeOpenai).SetName("participation").
		SetCredentials(objects.ChannelCredentials{APIKey: "key"}).SetSupportedModels([]string{"group-a", "group-b"}).
		SetDefaultTestModel("group-a").SetStatus(channel.StatusDisabled).SaveX(ctx)
	channels := biz.NewChannelServiceForTest(db)
	t.Cleanup(channels.Stop)
	handler := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: channels})
	graphqlClient := client.New(handler.Graphql, func(request *client.Request) {
		request.HTTP = request.HTTP.WithContext(authz.WithTestBypass(request.HTTP.Context()))
	})
	const mutation = `mutation ($id: ID!, $input: UpdateChannelInput!) {
		updateChannel(id: $id, input: $input) { settings { axoExcludedRoutingGroups } }
	}`
	for _, test := range []struct {
		name     string
		settings map[string]any
		want     []string
	}{
		{"exclude", map[string]any{"axoExcludedRoutingGroups": []string{"group-a"}}, []string{"group-a"}},
		{"omitted", map[string]any{"hideOriginalModels": true}, []string{"group-a"}},
		{"explicit empty", map[string]any{"axoExcludedRoutingGroups": []string{}}, []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var response struct {
				UpdateChannel struct {
					Settings struct {
						AxoExcludedRoutingGroups []string
					}
				}
			}
			err := graphqlClient.Post(mutation, &response,
				client.Var("id", fmt.Sprintf("gid://axonhub/Channel/%d", ch.ID)),
				client.Var("input", map[string]any{"settings": test.settings}))
			require.NoError(t, err)
			require.Equal(t, test.want, response.UpdateChannel.Settings.AxoExcludedRoutingGroups)
			require.Equal(t, test.want, db.Channel.GetX(ctx, ch.ID).Settings.AxoExcludedRoutingGroups)
		})
	}
}

func TestChannelEgressGeminiCompatibilityGraphQLRoundTrip(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:gemini_egress_gql?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	ch := db.Channel.Create().SetType(channel.TypeGemini).SetName("Gemini compatibility").
		SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetSupportedModels([]string{}).
		SetDefaultTestModel("").SetStatus(channel.StatusDisabled).SaveX(ctx)
	channels := biz.NewChannelServiceForTest(db)
	t.Cleanup(channels.Stop)
	handler := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: channels})
	graphqlClient := client.New(handler.Graphql, func(request *client.Request) {
		request.HTTP = request.HTTP.WithContext(authz.WithTestBypass(request.HTTP.Context()))
	})
	const query = `query ($id: ID!) { node(id: $id) { ... on Channel {
		settings { axoEgress { config { geminiToolCallCompatibility ompToolNameRewrite ompHistoryCompatibility } } }
	} } }`
	for _, value := range []any{true, false, nil} {
		input := map[string]any{
			"persona": "none", "profileID": "", "gate": "basic", "auth": "x-api-key",
			"instructions": "top", "isolation": "standard", "ompHistoryCompatibility": false,
			"ompToolNameRewrite": false, "headerTemplateID": "",
		}
		if value != nil { input["geminiToolCallCompatibility"] = value }
		// Exercise gqlgen's generated input binding, including legacy omission.
		config, err := (&executionContext{}).unmarshalInputChannelEgressConfigInput(ctx, input)
		require.NoError(t, err)
		require.Equal(t, value == true, config.GeminiToolCallCompatibility)
		db.Channel.UpdateOneID(ch.ID).SetSettings(&objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: config}}).SaveX(ctx)
		var response struct {
			Node struct {
				Settings struct {
					AxoEgress struct {
						Config struct {
							GeminiToolCallCompatibility bool
							OMPToolNameRewrite bool
							OMPHistoryCompatibility bool
						}
					}
				}
			}
		}
		require.NoError(t, graphqlClient.Post(query, &response, client.Var("id", fmt.Sprintf("gid://axonhub/Channel/%d", ch.ID))))
		require.Equal(t, value == true, response.Node.Settings.AxoEgress.Config.GeminiToolCallCompatibility)
		require.False(t, response.Node.Settings.AxoEgress.Config.OMPToolNameRewrite)
		require.False(t, response.Node.Settings.AxoEgress.Config.OMPHistoryCompatibility)
	}
}

func TestNativeTurnRecoveryGraphQLAdminRoundTrip(t *testing.T) {
	axo.Shutdown()
	require.NoError(t, axo.Initialize(filepath.Join(t.TempDir(), "egress")))
	t.Cleanup(axo.Shutdown)
	db := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { _ = db.Close() })
	service := biz.NewChannelServiceForTest(db)
	t.Cleanup(service.Stop)
	handler := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: service}).Graphql
	as := func(owner bool) *client.Client {
		return client.New(handler, func(r *client.Request) {
			u := &ent.User{ID: 7, IsOwner: owner, Status: user.StatusActivated, Scopes: []string{"read_channels", "write_channels"}}
			r.HTTP = r.HTTP.WithContext(contexts.WithUser(authz.NewUserContext(r.HTTP.Context(), u.ID), u))
		})
	}
	cli := as(true)
	config := map[string]any{"persona": "none", "profileID": "", "gate": "basic", "auth": "x-api-key", "instructions": "top",
		"isolation": "standard", "ompHistoryCompatibility": false, "ompToolNameRewrite": false, "headerTemplateID": ""}
	settings := map[string]any{"axoEgress": map[string]any{"config": config}}
	const projection = `{id nativeTurnRecoveryAvailable settings{axoEgress{config{nativeTurnRecovery ompToolNameRewrite}}}}`
	const create = `mutation($i:CreateChannelInput!){ch:createChannel(input:$i)` + projection + `}`
	const update = `mutation($id:ID!,$i:UpdateChannelInput!){ch:updateChannel(id:$id,input:$i)` + projection + `}`
	const duplicate = `mutation($id:ID!,$i:CreateChannelInput!){ch:duplicateChannel(sourceID:$id,input:$i)` + projection + `}`
	const query = `query($id:ID!){ch:node(id:$id){... on Channel` + projection + `}}`
	var data struct {
		Ch struct {
			ID string
			NativeTurnRecoveryAvailable bool
			Settings struct{ AxoEgress struct{ Config struct{ NativeTurnRecovery, OmpToolNameRewrite bool } } }
		}
	}
	input := map[string]any{"type": "openai_responses", "name": "native source", "baseURL": "https://fixture.invalid/v1",
		"credentials": map[string]any{"apiKey": "fixture"}, "supportedModels": []string{"fixture"}, "defaultTestModel": "fixture",
		"endpoints": []map[string]any{{"apiFormat": "openai/responses_compact"}}, "settings": settings}
	require.NoError(t, cli.Post(create, &data, client.Var("i", input)))
	id := data.Ch.ID
	read := func(id string, enabled bool) {
		t.Helper()
		require.NoError(t, cli.Post(query, &data, client.Var("id", id)))
		require.True(t, data.Ch.NativeTurnRecoveryAvailable)
		require.Equal(t, enabled, data.Ch.Settings.AxoEgress.Config.NativeTurnRecovery)
	}
	args := []client.Option{client.Var("id", id), client.Var("i", map[string]any{"settings": settings})}
	read(id, false)
	config["nativeTurnRecovery"] = true
	require.Error(t, as(false).Post(update, &data, args...))
	read(id, false)
	require.NoError(t, cli.Post(update, &data, args...))
	read(id, true)
	delete(config, "nativeTurnRecovery") // old full settings form must not turn off the opt-in
	config["ompToolNameRewrite"] = true
	require.NoError(t, cli.Post(update, &data, args...))
	read(id, true)
	require.True(t, data.Ch.Settings.AxoEgress.Config.OmpToolNameRewrite)
	config["nativeTurnRecovery"] = true
	input["name"] = "native copy"
	delete(input, "endpoints")
	require.NoError(t, cli.Post(duplicate, &data, client.Var("id", id), client.Var("i", input)))
	copyID := data.Ch.ID
	read(copyID, true)
	config["nativeTurnRecovery"] = false
	require.NoError(t, cli.Post(update, &data, args...))
	read(id, false)
	read(copyID, true)
}
