package orchestrator

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

func routingTestChannel(t *testing.T, ctx context.Context, client *ent.Client, name, model string, weight int, status channel.Status) *ent.Channel {
	t.Helper()
	return client.Channel.Create().SetType(channel.TypeOpenai).SetName(name).
		SetBaseURL("https://example.invalid/v1").SetCredentials(objects.ChannelCredentials{APIKey: "private-test-key"}).
		SetSupportedModels([]string{model}).SetDefaultTestModel(model).SetOrderingWeight(weight).SetStatus(status).SaveX(ctx)
}

func routingTestOrchestrator(t *testing.T, client *ent.Client, channels ...*ent.Channel) *ChatCompletionOrchestrator {
	t.Helper()
	system := newTestSystemService(client)
	service := newTestChannelServiceForChannels(client)
	live := make([]*biz.Channel, 0, len(channels))
	for _, raw := range channels {
		live = append(live, &biz.Channel{Channel: raw})
	}
	service.SetEnabledChannelsForTest(live)
	t.Cleanup(service.Stop)
	tracker := NewChannelRequestTracker()
	breaker := biz.NewModelCircuitBreaker()
	rate, quota := NewRateLimitAwareStrategy(tracker, nil), NewQuotaAwareStrategy(nil, system)
	return &ChatCompletionOrchestrator{
		ChannelService: service, SystemService: system, ModelMapper: NewModelMapper(),
		channelSelector:  NewDefaultSelector(service, newTestModelService(client), system),
		rateLimitTracker: tracker, modelCircuitBreaker: breaker,
		adaptiveLoadBalancer:       NewLoadBalancer(system, service, NewErrorAwareStrategy(service), NewWeightRoundRobinStrategy(service), NewLatencyAwareStrategy(service), rate, quota),
		failoverLoadBalancer:       NewLoadBalancer(system, service, NewWeightStrategy(), NewRandomStrategy(), rate, quota),
		circuitBreakerLoadBalancer: NewLoadBalancer(system, service, NewWeightStrategy(), NewModelAwareCircuitBreakerStrategy(breaker), rate, quota),
		roundRobinLoadBalancer:     NewLoadBalancer(system, service, NewRoundRobinStrategy(service), rate, quota).WithoutWeightTieBreaker().WithRoundRobinHealthFilter(NewRoundRobinHealthStrategy(service)),
	}
}

func TestRoutingGroupsModelPrecedenceAndEmptyArrays(t *testing.T) {
	ctx, client := setupTest(t)
	legacy := routingTestChannel(t, ctx, client, "legacy", "virtual", 100, channel.StatusDisabled)
	target := routingTestChannel(t, ctx, client, "target", "upstream", 20, channel.StatusDisabled)
	client.Model.Create().SetModelID("virtual").SetName("Virtual").SetDeveloper("test").SetIcon("test").SetGroup("test").SetModelCard(&objects.ModelCard{}).SetStatus("enabled").SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{Type: "channel_model", Priority: 3, ChannelModel: &objects.ChannelModelAssociation{ChannelID: target.ID, ModelID: "upstream"}}}}).SaveX(ctx)
	client.Model.Create().SetModelID("empty").SetName("Empty").SetDeveloper("test").SetIcon("test").SetGroup("test").SetModelCard(&objects.ModelCard{}).SetStatus("enabled").SetSettings(&objects.ModelSettings{}).SaveX(ctx)
	o := routingTestOrchestrator(t, client)
	index, err := o.RoutingGroupsIndex(ctx)
	require.NoError(t, err)
	var found bool
	for _, group := range index.Groups {
		if group.Name == "virtual" {
			found = true
			require.Contains(t, group.Kinds, "model")
			require.Len(t, group.Members, 1)
			require.Equal(t, target.ID, group.Members[0].ChannelID)
			require.NotEqual(t, legacy.ID, group.Members[0].ChannelID)
			require.Equal(t, 3, *group.Members[0].AssociationPriority)
			require.True(t, group.Members[0].ParticipationEnabled, "missing settings default to participating")
		}
		if group.Name == "empty" {
			require.NotNil(t, group.Members)
			require.Empty(t, group.Members)
		}
	}
	require.True(t, found)
	encoded, err := json.Marshal(index)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "private-test-key")
	preview, err := o.PreviewRouting(ctx, RoutingPreviewRequest{InboundModel: "virtual", APIFormat: llm.APIFormatOpenAIChatCompletion})
	require.NoError(t, err)
	require.Equal(t, "all-disabled", preview.Availability)
	require.Len(t, preview.Members, 1)
	require.Nil(t, preview.Members[0].RankMin)
	require.Nil(t, preview.Members[0].RankMax)
	require.Equal(t, "excluded", preview.Members[0].TopKStatus)
	require.Nil(t, preview.Members[0].Score)
	require.False(t, preview.Members[0].Eligible)
}

func TestRoutingPreviewEnabledScoresAndNoSelectionWrites(t *testing.T) {
	ctx, client := setupTest(t)
	first := routingTestChannel(t, ctx, client, "first", "upstream", 80, channel.StatusEnabled)
	second := routingTestChannel(t, ctx, client, "second", "upstream", 20, channel.StatusEnabled)
	missing := routingTestChannel(t, ctx, client, "missing-cache", "upstream", 100, channel.StatusEnabled)
	o := routingTestOrchestrator(t, client, second, first)
	o.rateLimitTracker.SetCooldown(first.ID, time.Now().Add(-time.Minute))
	trackerBefore := o.rateLimitTracker.snapshot()
	breakerKeys := []biz.CircuitBreakerOrderKey{{ChannelID: first.ID, ModelID: "upstream"}, {ChannelID: second.ID, ModelID: "upstream"}}
	breakerBefore, _ := o.modelCircuitBreaker.ModelCircuitBreakerStatsSnapshotsAt(ctx, breakerKeys, time.Now())
	for _, strategy := range []string{"adaptive", "failover", "circuit-breaker", "round-robin"} {
		t.Run(strategy, func(t *testing.T) {
			preview, err := o.PreviewRouting(ctx, RoutingPreviewRequest{InboundModel: "upstream", Strategy: &strategy, Stream: lo.ToPtr(false), PromptTokens: lo.ToPtr(10), APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat})
			require.NoError(t, err)
			require.Len(t, preview.Members, 3)
			require.True(t, preview.Members[0].Eligible)
			require.NotNil(t, preview.Members[0].Score)
			require.NotEmpty(t, preview.Members[0].ScoreParts)
			require.Equal(t, 1, *preview.Members[0].RankMin)
			require.Equal(t, 1, *preview.Members[0].RankMax)
			require.Equal(t, "within", preview.Members[0].TopKStatus)
			require.Equal(t, "partial", preview.RankingKind)
			if strategy == "round-robin" {
				require.Equal(t, second.ID, preview.Members[0].ChannelID)
			}
			if strategy == "failover" || strategy == "circuit-breaker" {
				require.Greater(t, *preview.Members[0].ScoreMax, *preview.Members[0].Score)
			}
			require.Equal(t, missing.ID, preview.Members[2].ChannelID)
			require.False(t, preview.Members[2].Eligible)
			require.Equal(t, "missing-cache", preview.Members[2].Health)
			require.Nil(t, preview.Members[2].RankMin)
			require.Nil(t, preview.Members[2].RankMax)
			require.Equal(t, "excluded", preview.Members[2].TopKStatus)
		})
	}
	require.Empty(t, o.channelSelector.(*DefaultSelector).associationCache)
	require.Equal(t, trackerBefore, o.rateLimitTracker.snapshot())
	breakerAfter, _ := o.modelCircuitBreaker.ModelCircuitBreakerStatsSnapshotsAt(ctx, breakerKeys, time.Now())
	require.Equal(t, breakerBefore, breakerAfter)
	for _, metric := range o.ChannelService.ChannelMetricsSnapshots([]int{first.ID, second.ID}) {
		require.Nil(t, metric)
	}
	require.Zero(t, client.Request.Query().CountX(ctx))
	require.Zero(t, client.RequestExecution.Query().CountX(ctx))
}

func TestRoutingPreviewMappedNameAccessAndScope(t *testing.T) {
	ctx, client := setupTest(t)
	wrong := routingTestChannel(t, ctx, client, "original-name", "alias-new", 100, channel.StatusEnabled)
	target := routingTestChannel(t, ctx, client, "mapped-name", "upstream", 20, channel.StatusEnabled)
	o := routingTestOrchestrator(t, client, wrong, target)
	key := &ent.APIKey{Profiles: &objects.APIKeyProfiles{ActiveProfile: "test", Profiles: []objects.APIKeyProfile{{Name: "test", ModelIDs: []string{"alias-new", "alias-not-enumerated"}, ModelMappings: []objects.ModelMapping{{From: "alias-.*", To: "upstream"}}, ChannelIDs: []int{target.ID}}}}}
	ctx = contexts.WithAPIKey(ctx, key)
	for _, name := range []string{"alias-new", "alias-not-enumerated"} {
		preview, err := o.PreviewRouting(ctx, RoutingPreviewRequest{InboundModel: name, APIFormat: llm.APIFormatOpenAIChatCompletion})
		require.NoError(t, err)
		require.Equal(t, "upstream", preview.MappedModel)
		require.Len(t, preview.Members, 1)
		require.Equal(t, target.ID, preview.Members[0].ChannelID)
		require.True(t, preview.Members[0].Eligible)
	}
	_, err := o.PreviewRouting(ctx, RoutingPreviewRequest{InboundModel: "alias-denied"})
	require.ErrorContains(t, err, "not allowed")
	key.Profiles.Profiles[0].ChannelIDs = []int{wrong.ID}
	preview, err := o.PreviewRouting(ctx, RoutingPreviewRequest{InboundModel: "alias-new", APIFormat: llm.APIFormatOpenAIChatCompletion})
	require.NoError(t, err)
	require.False(t, preview.Members[0].Eligible)
	require.Contains(t, preview.Members[0].EligibilityReason, "API-key channel IDs")
}

func TestRoutingPreviewConditionsAndPolicySources(t *testing.T) {
	now := time.Now()
	unknownHeader := objects.Condition{Type: objects.ConditionTypeCondition, Field: "request_header.X-Test", Operator: "eq", Value: "yes"}
	knownFalse := objects.Condition{Type: objects.ConditionTypeCondition, Field: "stream", Operator: "eq", Value: true}
	input := RoutingPreviewRequest{Stream: lo.ToPtr(false)}
	condition := objects.Condition{Type: objects.ConditionTypeGroup, Logic: "OR", Conditions: []objects.Condition{knownFalse, {Type: objects.ConditionTypeGroup, Logic: "AND", Conditions: []objects.Condition{unknownHeader}}}}
	value, known, missing := routingPreviewCondition(condition, input, now, true)
	require.True(t, value)
	require.False(t, known)
	require.NotEmpty(t, missing)
	condition.Logic = "AND"
	value, known, _ = routingPreviewCondition(condition, input, now, true)
	require.False(t, value)
	require.True(t, known)
	system := &biz.RetryPolicy{LoadBalancerStrategy: "adaptive", TraceStickyMode: biz.TraceStickyPreferPreviousChannel}
	model := &ModelRoutingPolicy{LoadBalancerStrategy: "failover", TraceStickyMode: "disabled"}
	key := &ent.APIKey{Profiles: &objects.APIKeyProfiles{ActiveProfile: "test", Profiles: []objects.APIKeyProfile{{Name: "test", LoadBalanceStrategy: lo.ToPtr("round-robin"), TraceStickyMode: lo.ToPtr("default")}}}}
	policy := routingPolicySnapshot(system, key, model)
	require.Equal(t, "round-robin", policy.Strategy)
	require.Equal(t, "api_key", policy.StrategySource)
	require.Equal(t, "disabled", policy.Sticky)
	require.Equal(t, "model", policy.StickySource)
}

func TestRoutingEligibilityIgnoresAvailabilityNotConditions(t *testing.T) {
	ctx, client := setupTest(t)
	target := routingTestChannel(t, ctx, client, "disabled", "upstream", 20, channel.StatusDisabled)
	client.Model.Create().SetModelID("virtual").SetName("Virtual").SetDeveloper("test").SetIcon("test").SetGroup("test").SetModelCard(&objects.ModelCard{}).SetStatus("enabled").SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: target.ID, ModelID: "upstream"}, When: &objects.ModelAssociationWhen{Enabled: true, Condition: &objects.Condition{Type: objects.ConditionTypeCondition, Field: "stream", Operator: "eq", Value: true}}}}}).SaveX(ctx)
	o := routingTestOrchestrator(t, client)
	selector := o.channelSelector.(*DefaultSelector)
	known, err := selector.IsKnownModel(ctx, "virtual")
	require.NoError(t, err)
	require.True(t, known)
	for _, stream := range []bool{false, true} {
		eligible, err := selector.IsModelEligibleForRequest(ctx, &llm.Request{Model: "virtual", Stream: &stream, APIFormat: llm.APIFormatOpenAIChatCompletion}, nil)
		require.NoError(t, err)
		require.Equal(t, stream, eligible)
	}
	require.Empty(t, selector.associationCache)
}
