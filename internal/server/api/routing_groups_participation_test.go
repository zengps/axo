package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	entgo "entgo.io/ent"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestRoutingParticipationHTTPConfiguredPairAndOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ch := client.Channel.Create().SetType(channel.TypeOpenai).SetName("participating").SetBaseURL("https://example.invalid/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "private-test-key"}).SetSupportedModels([]string{"group-a", "group-b"}).
		SetDefaultTestModel("group-a").SetStatus(channel.StatusEnabled).SaveX(ctx)
	other := client.Channel.Create().SetType(channel.TypeOpenai).SetName("other group").SetBaseURL("https://example.invalid/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "other-test-key"}).SetSupportedModels([]string{"unrelated"}).
		SetDefaultTestModel("unrelated").SetStatus(channel.StatusDisabled).SaveX(ctx)
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: client, CacheConfig: xcache.Config{Mode: xcache.ModeMemory}})
	channels := biz.NewChannelService(biz.ChannelServiceParams{Ent: client, SystemService: system})
	t.Cleanup(channels.Stop)
	o := &orchestrator.ChatCompletionOrchestrator{ChannelService: channels, SystemService: system}
	params := RoutingGroupsParams{Client: client, ChannelService: channels, SystemService: system,
		OpenAI: &OpenAIHandlers{ChatCompletionHandlers: &ChatCompletionHandlers{ChatCompletionOrchestrator: o}}}
	current := &ent.User{IsOwner: true, Status: user.StatusActivated}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Request = c.Request.WithContext(contexts.WithUser(ctx, current)) })
	RegisterRoutingGroups(router.Group("/admin"), params)
	put := func(body string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/admin/axo/groups/participation", strings.NewReader(body)))
		return response
	}
	valid := fmt.Sprintf(`{"group":"group-a","channel_id":%d,"enabled":false}`, ch.ID)
	for _, body := range []string{
		`{}`, `null`, valid + `{}`, fmt.Sprintf(`{"group":"group-a","channel_id":%d}`, ch.ID),
		fmt.Sprintf(`{"group":"group-a","channel_id":%d,"enabled":null}`, ch.ID),
		fmt.Sprintf(`{"group":"missing","channel_id":%d,"enabled":false}`, ch.ID),
		`{"group":"group-a","channel_id":999999,"enabled":false}`,
		fmt.Sprintf(`{"group":"group-a","channel_id":%d,"enabled":false}`, other.ID),
		fmt.Sprintf(`{"group":"group-a","channel_id":%d,"enabled":false,"extra":true}`, ch.ID),
	} {
		response := put(body)
		require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	}
	response := put(valid)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	stored := client.Channel.GetX(ctx, ch.ID)
	require.Equal(t, []string{"group-a"}, stored.Settings.AxoExcludedRoutingGroups)
	require.Equal(t, channel.StatusEnabled, stored.Status)
	require.False(t, channels.GetEnabledChannel(ch.ID).Settings.RoutingParticipationEnabled("group-a"))
	require.True(t, channels.GetEnabledChannel(ch.ID).Settings.RoutingParticipationEnabled("group-b"))
	response = put(valid)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Equal(t, []string{"group-a"}, client.Channel.GetX(ctx, ch.ID).Settings.AxoExcludedRoutingGroups)
	response = put(fmt.Sprintf(`{"group":"group-a","channel_id":%d,"enabled":true}`, ch.ID))
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.True(t, channels.GetEnabledChannel(ch.ID).Settings.RoutingParticipationEnabled("group-a"))

	current = nil
	require.Equal(t, http.StatusUnauthorized, put(valid).Code)
	current = &ent.User{Status: user.StatusActivated}
	require.Equal(t, http.StatusForbidden, put(valid).Code)
	current = &ent.User{IsOwner: true, Status: user.StatusDeactivated}
	require.Equal(t, http.StatusForbidden, put(valid).Code)
	current = &ent.User{IsOwner: true, Status: user.StatusActivated, DeletedAt: 1}
	require.Equal(t, http.StatusForbidden, put(valid).Code)
	require.True(t, client.Channel.GetX(ctx, ch.ID).Settings.RoutingParticipationEnabled("group-a"))
	require.Zero(t, client.Request.Query().CountX(ctx))
	require.Zero(t, client.RequestExecution.Query().CountX(ctx))
}

// Startup and fixture authentication are deliberately outside the PUT measurement.
// Only the real management route is registered; no generation endpoint or network
// transport is available to these tests.
func routingParticipationRuntime(t *testing.T, client *ent.Client) (context.Context, *biz.ChannelService, *orchestrator.DefaultSelector, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	seed := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	project := client.Project.Create().SetName("participation fixture project").SaveX(seed)
	client.APIKey.Create().SetProjectID(project.ID).SetName("unrelated fixture key").SetKey("fixture-only-project-key").SaveX(seed)
	owner := &ent.User{IsOwner: true, Status: user.StatusActivated}
	ctx := contexts.WithProjectID(contexts.WithUser(ent.NewContext(context.Background(), client), owner), project.ID)
	var outboundCalls atomic.Int32
	hc := httpclient.NewHttpClientWithClient(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		outboundCalls.Add(1)
		return nil, fmt.Errorf("participation fixture forbids outbound HTTP")
	})})
	t.Cleanup(func() {
		require.Zero(t, outboundCalls.Load(), "participation must never contact an upstream")
		require.Zero(t, client.Request.Query().CountX(seed))
		require.Zero(t, client.RequestExecution.Query().CountX(seed))
	})
	cache := xcache.Config{Mode: xcache.ModeMemory}
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: client, CacheConfig: cache})
	require.NoError(t, system.SetModelSettings(seed, biz.SystemModelSettings{FallbackToChannelsOnModelNotFound: true}))
	channels := biz.NewChannelService(biz.ChannelServiceParams{Ent: client, CacheConfig: cache, SystemService: system, HttpClient: hc})
	t.Cleanup(channels.Stop)
	models := biz.NewModelService(biz.ModelServiceParams{Ent: client, ChannelService: channels, SystemService: system})
	selector := orchestrator.NewDefaultSelector(channels, models, system)
	o := (&orchestrator.ChatCompletionOrchestrator{ChannelService: channels, SystemService: system}).WithChannelSelector(selector)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		requestContext := contexts.WithProjectID(contexts.WithUser(ent.NewContext(c.Request.Context(), client), owner), project.ID)
		c.Request = c.Request.WithContext(requestContext)
	})
	RegisterRoutingGroups(router.Group("/admin"), RoutingGroupsParams{
		Client: client, ChannelService: channels, SystemService: system,
		OpenAI: &OpenAIHandlers{ChatCompletionHandlers: &ChatCompletionHandlers{ChatCompletionOrchestrator: o}},
	})
	return ctx, channels, selector, router
}

func routingParticipationModel(ctx context.Context, client *ent.Client, name string, status model.Status, associations ...*objects.ModelAssociation) {
	client.Model.Create().SetModelID(name).SetName(name).SetDeveloper("fixture").SetIcon("").SetGroup("fixture").
		SetModelCard(&objects.ModelCard{}).SetStatus(status).
		SetSettings(&objects.ModelSettings{Associations: associations}).SaveX(ctx)
}

func TestRoutingParticipationHTTPAny52ImmediateWithdrawal(t *testing.T) {
	const members = 52
	client := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { _ = client.Close() })
	seed := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	memberIDs := make([]int, 0, members)
	for i := range members {
		ch := client.Channel.Create().SetType(channel.TypeOpenai).SetName(fmt.Sprintf("synthetic any %02d", i+1)).
			SetBaseURL("https://example.invalid/v1").SetCredentials(objects.ChannelCredentials{APIKey: fmt.Sprintf("fixture-key-%02d", i+1)}).
			SetSupportedModels([]string{"fixture-upstream", "other-group"}).SetDefaultTestModel("fixture-upstream").
			SetSettings(&objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: "any", To: "fixture-upstream"}}}).
			SetStatus(channel.StatusEnabled).SaveX(seed)
		memberIDs = append(memberIDs, ch.ID)
	}
	// Keep count and latest-channel timestamp unchanged by the target write:
	// only publication of the new snapshot can invalidate the warm association cache.
	client.Channel.UpdateOneID(memberIDs[1]).SetUpdatedAt(time.Date(2100, time.January, 1, 0, 0, 0, 0, time.UTC)).SaveX(seed)
	routingParticipationModel(seed, client, "any", model.StatusEnabled, &objects.ModelAssociation{
		Type: "model", ModelID: &objects.ModelIDAssociation{ModelID: "fixture-upstream"},
	})
	ctx, channels, selector, router := routingParticipationRuntime(t, client)
	request := &llm.Request{Model: "any", APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat}
	// Both calls use the production model association cache. Retain the old
	// channel snapshots so the next Select cannot pass by mutating its cached input.
	for range 2 {
		candidates, err := selector.Select(ctx, request)
		require.NoError(t, err)
		ids := make([]int, 0, len(candidates))
		for _, candidate := range candidates {
			ids = append(ids, candidate.Channel.ID)
		}
		require.ElementsMatch(t, memberIDs, ids)
	}
	before := make(map[int]*biz.Channel, members)
	for _, ch := range channels.GetEnabledChannels() {
		before[ch.ID] = ch
	}
	require.Len(t, before, members)
	target := memberIDs[0]

	// Observe only the registered PUT's queries, not startup, asynchronous
	// maintenance, or the persistence assertions below. No production metrics.
	type measuredPUT struct{}
	var channelIDsRead []int
	var credentialReads, keyReads, priceReads int
	client.Channel.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			value, err := next.Query(ctx, query)
			if ctx.Value(measuredPUT{}) == true {
				fields := entgo.QueryFromContext(ctx)
				if fields == nil || len(fields.Fields) == 0 || slices.Contains(fields.Fields, channel.FieldCredentials) {
					credentialReads++
				}
				if rows, ok := value.([]*ent.Channel); ok {
					for _, row := range rows {
						channelIDsRead = append(channelIDsRead, row.ID)
					}
				}
			}
			return value, err
		})
	}))
	countReads := func(count *int) ent.Interceptor {
		return ent.InterceptFunc(func(next ent.Querier) ent.Querier {
			return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
				if ctx.Value(measuredPUT{}) == true {
					*count++
				}
				return next.Query(ctx, query)
			})
		})
	}
	client.APIKey.Intercept(countReads(&keyReads))
	client.ChannelModelPrice.Intercept(countReads(&priceReads))
	body := fmt.Sprintf(`{"group":"any","channel_id":%d,"enabled":false}`, target)
	response := httptest.NewRecorder()
	put := httptest.NewRequest(http.MethodPut, "/admin/axo/groups/participation", strings.NewReader(body)).
		WithContext(context.WithValue(ctx, measuredPUT{}, true))
	started := time.Now()
	router.ServeHTTP(response, put)
	elapsed := time.Since(started)
	t.Logf("elapsed=%s members=52; includes registered handler/commit/local runtime publication; excludes cold start/init, auth-session/network/preview", elapsed)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())

	stored := client.Channel.GetX(ctx, target)
	require.Equal(t, []string{"any"}, stored.Settings.AxoExcludedRoutingGroups)
	require.Equal(t, channel.StatusEnabled, stored.Status)
	after := channels.GetEnabledChannel(target)
	require.NotNil(t, after)
	require.False(t, after.Settings.RoutingParticipationEnabled("any"))
	require.True(t, after.Settings.RoutingParticipationEnabled("other-group"))
	require.True(t, before[target].Settings.RoutingParticipationEnabled("any"), "published snapshots remain immutable")
	candidates, err := selector.Select(ctx, request)
	require.NoError(t, err)
	remaining := make([]int, 0, len(candidates))
	for _, candidate := range candidates {
		remaining = append(remaining, candidate.Channel.ID)
	}
	require.NotContains(t, remaining, target, "the prewarmed association cache must not retain the withdrawn member")
	require.ElementsMatch(t, memberIDs[1:], remaining)
	require.Len(t, channels.GetEnabledChannels(), members, "group withdrawal must not disable a channel")
	for _, id := range memberIDs[1:] {
		require.Same(t, before[id], channels.GetEnabledChannel(id), "unaffected channel %d must not be rebuilt", id)
		require.Same(t, before[id].Outbound, channels.GetEnabledChannel(id).Outbound)
		require.True(t, channels.GetEnabledChannel(id).Settings.RoutingParticipationEnabled("any"))
	}
	for _, id := range channelIDsRead {
		require.Equal(t, target, id, "PUT must not fetch unrelated channel rows")
	}
	require.Zero(t, credentialReads, "PUT must not select channel credentials")
	require.Zero(t, keyReads, "PUT must not read the selected project's API keys")
	require.Zero(t, priceReads, "PUT must not reload channel prices")
	require.Zero(t, client.Request.Query().CountX(ctx))
	require.Zero(t, client.RequestExecution.Query().CountX(ctx))
}

func TestRoutingParticipationHTTPMembershipBoundaries(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { _ = client.Close() })
	seed := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	createChannel := func(name string, status channel.Status, supported []string, settings *objects.ChannelSettings) *ent.Channel {
		return client.Channel.Create().SetType(channel.TypeOpenai).SetName(name).SetBaseURL("https://example.invalid/v1").
			SetCredentials(objects.ChannelCredentials{APIKey: "fixture-only-static-key"}).SetStatus(status).
			SetSupportedModels(supported).SetDefaultTestModel(supported[0]).SetSettings(settings).SaveX(seed)
	}
	direct := createChannel("direct", channel.StatusEnabled, []string{
		"direct", "shadow-no-match", "shadow-disabled-association", "shadow-empty", "shadow-other-channel", "disabled-model",
	}, &objects.ChannelSettings{})
	mapped := createChannel("mapped", channel.StatusEnabled, []string{"upstream"}, &objects.ChannelSettings{
		ModelMappings: []objects.ModelMapping{{From: "alias", To: "upstream"}},
	})
	associated := createChannel("associated", channel.StatusEnabled, []string{"upstream"}, &objects.ChannelSettings{})
	disabled := createChannel("disabled", channel.StatusDisabled, []string{"disabled-direct", "upstream"}, &objects.ChannelSettings{
		ModelMappings: []objects.ModelMapping{{From: "disabled-alias", To: "upstream"}},
	})
	excluded := createChannel("excluded", channel.StatusEnabled, []string{"upstream"}, &objects.ChannelSettings{
		AxoExcludedRoutingGroups: []string{"excluded-association", "unmodified-group"},
	})
	deleted := createChannel("deleted", channel.StatusEnabled, []string{"deleted-direct"}, &objects.ChannelSettings{})
	client.Channel.UpdateOne(deleted).SetDeletedAt(1).SaveX(seed)
	association := func(ch *ent.Channel, name string) *objects.ModelAssociation {
		return &objects.ModelAssociation{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: ch.ID, ModelID: name}}
	}
	routingParticipationModel(seed, client, "association", model.StatusEnabled, association(associated, "upstream"))
	routingParticipationModel(seed, client, "disabled-association", model.StatusEnabled, association(disabled, "upstream"))
	routingParticipationModel(seed, client, "excluded-association", model.StatusEnabled, association(excluded, "upstream"))
	routingParticipationModel(seed, client, "shadow-no-match", model.StatusEnabled, association(direct, "missing-upstream"))
	disabledAssociation := association(direct, "shadow-disabled-association")
	disabledAssociation.Disabled = true
	routingParticipationModel(seed, client, "shadow-disabled-association", model.StatusEnabled, disabledAssociation)
	routingParticipationModel(seed, client, "shadow-empty", model.StatusEnabled)
	routingParticipationModel(seed, client, "shadow-other-channel", model.StatusEnabled, association(associated, "upstream"))
	routingParticipationModel(seed, client, "disabled-model", model.StatusDisabled, association(associated, "upstream"))
	conditional := association(associated, "upstream")
	conditional.When = &objects.ModelAssociationWhen{Enabled: true, Condition: &objects.Condition{
		Type: objects.ConditionTypeGroup, Logic: "and", Conditions: []objects.Condition{{
			Type: objects.ConditionTypeCondition, Field: objects.ModelAssociationConditionFieldStream, Operator: "eq", Value: true,
		}},
	}}
	routingParticipationModel(seed, client, "conditional-association", model.StatusEnabled, conditional)
	ctx, channels, selector, router := routingParticipationRuntime(t, client)
	for _, test := range []struct {
		name  string
		group string
		ch    *ent.Channel
		code  int
	}{
		{"direct name", "direct", direct, http.StatusNoContent},
		{"mapped name", "alias", mapped, http.StatusNoContent},
		{"model association", "association", associated, http.StatusNoContent},
		{"disabled direct member", "disabled-direct", disabled, http.StatusNoContent},
		{"disabled mapped member", "disabled-alias", disabled, http.StatusNoContent},
		{"disabled associated member", "disabled-association", disabled, http.StatusNoContent},
		{"already excluded member", "excluded-association", excluded, http.StatusNoContent},
		{"conditional member remains configurable", "conditional-association", associated, http.StatusNoContent},
		{"disabled model does not shadow direct name", "disabled-model", direct, http.StatusNoContent},
		{"enabled model with no match shadows direct name", "shadow-no-match", direct, http.StatusBadRequest},
		{"disabled association shadows direct name", "shadow-disabled-association", direct, http.StatusBadRequest},
		{"enabled model without associations shadows direct name", "shadow-empty", direct, http.StatusBadRequest},
		{"association to another channel shadows direct name", "shadow-other-channel", direct, http.StatusBadRequest},
		{"unrelated channel cannot join model group", "association", mapped, http.StatusBadRequest},
		{"soft deleted member cannot participate", "deleted-direct", deleted, http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			prior := client.Channel.GetX(schematype.SkipSoftDelete(seed), test.ch.ID)
			for _, enabled := range []bool{false, true} {
				body := fmt.Sprintf(`{"group":%q,"channel_id":%d,"enabled":%t}`, test.group, test.ch.ID, enabled)
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/admin/axo/groups/participation", strings.NewReader(body)))
				require.Equal(t, test.code, response.Code, response.Body.String())
				stored := client.Channel.GetX(schematype.SkipSoftDelete(seed), test.ch.ID)
				require.Equal(t, prior.Status, stored.Status)
				require.Equal(t, prior.DeletedAt, stored.DeletedAt)
				require.Equal(t, prior.Credentials, stored.Credentials)
				require.Equal(t, prior.SupportedModels, stored.SupportedModels)
				require.Equal(t, prior.Settings.ModelMappings, stored.Settings.ModelMappings)
				if test.code != http.StatusNoContent {
					require.Equal(t, prior.Settings, stored.Settings, "rejection must not mutate participation")
					continue
				}
				require.Equal(t, enabled, stored.Settings.RoutingParticipationEnabled(test.group))
				if test.ch.ID == excluded.ID {
					require.Contains(t, stored.Settings.AxoExcludedRoutingGroups, "unmodified-group")
				}
				if test.ch.Status == channel.StatusDisabled {
					require.Nil(t, channels.GetEnabledChannel(test.ch.ID), "participation must not activate a disabled channel")
				} else {
					require.Equal(t, enabled, channels.GetEnabledChannel(test.ch.ID).Settings.RoutingParticipationEnabled(test.group))
				}
				stream := true
				candidates, err := selector.Select(ctx, &llm.Request{
					Model: test.group, APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat, Stream: &stream,
				})
				require.NoError(t, err)
				ids := make([]int, 0, len(candidates))
				for _, candidate := range candidates {
					ids = append(ids, candidate.Channel.ID)
				}
				if enabled && test.ch.Status == channel.StatusEnabled {
					require.Contains(t, ids, test.ch.ID)
				} else {
					require.NotContains(t, ids, test.ch.ID)
				}
			}
			require.Zero(t, client.Request.Query().CountX(ctx))
			require.Zero(t, client.RequestExecution.Query().CountX(ctx))
		})
	}
	// Membership validation must not erase or evaluate away request conditions.
	nonStreaming, err := selector.Select(ctx, &llm.Request{
		Model: "conditional-association", APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat,
	})
	require.NoError(t, err)
	require.Empty(t, nonStreaming)
}
