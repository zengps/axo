package orchestrator

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

func TestRoutingRankRangesNativeTiesAndTopK(t *testing.T) {
	// Deliberately reverse IDs to ensure they are never a native tie-breaker.
	input := []*ChannelModelsCandidate{routingScoreCandidate(9, 0, 50), routingScoreCandidate(1, 0, 50), routingScoreCandidate(4, 0, 50)}
	scores := []RoutingScore{
		{Candidate: input[0], Score: 100, ScoreMax: 100, Health: "healthy"},
		{Candidate: input[1], Score: 100, ScoreMax: 100, Health: "healthy"},
		{Candidate: input[2], Score: 80, ScoreMax: 80, Health: "healthy"},
	}
	lb := NewLoadBalancer(nil, nil)
	require.Equal(t, []routingRankRange{{1, 2, "possible"}, {1, 2, "possible"}, {3, 3, "outside"}}, routingRankRanges(scores, input, nil, lb, 1))
	require.Equal(t, []routingRankRange{{1, 2, "within"}, {1, 2, "within"}, {3, 3, "outside"}}, routingRankRanges(scores, input, nil, lb, 2))
	require.Equal(t, []routingRankRange{{1, 2, "within"}, {1, 2, "within"}, {3, 3, "within"}}, routingRankRanges(scores, input, nil, lb, 3))
	input[1].Channel.OrderingWeight = 60
	require.Equal(t, []routingRankRange{{2, 2, "outside"}, {1, 1, "within"}, {3, 3, "outside"}}, routingRankRanges(scores, input, nil, lb, 1))
	// Native input-order mode ignores weight and preserves its original input,
	// even if an explanatory display slice was rearranged.
	lb.WithoutWeightTieBreaker()
	scores[0], scores[1] = scores[1], scores[0]
	require.Equal(t, []routingRankRange{{2, 2, "outside"}, {1, 1, "within"}, {3, 3, "outside"}}, routingRankRanges(scores, input, nil, lb, 1))
}

func TestRoutingRankRangesJitterExclusiveBounds(t *testing.T) {
	for _, test := range []struct {
		name                                 string
		leftMin, leftMax, rightMin, rightMax float64
		leftWeight, rightWeight              int
		want                                 []routingRankRange
	}{
		{"overlap", 100, 100.6, 100.3, 100.9, 10, 90, []routingRankRange{{1, 2, "possible"}, {1, 2, "possible"}}},
		{"touching-exclusive", 100, 101, 101, 102, 90, 10, []routingRankRange{{2, 2, "outside"}, {1, 1, "within"}}},
		{"point-at-exclusive-end", 100, 101, 101, 101, 90, 10, []routingRankRange{{2, 2, "outside"}, {1, 1, "within"}}},
		{"equal-floor-weight-wins", 101, 102, 101, 101, 90, 10, []routingRankRange{{1, 1, "within"}, {2, 2, "outside"}}},
		{"equal-floor-weight-loses", 101, 102, 101, 101, 10, 90, []routingRankRange{{1, 2, "possible"}, {1, 2, "possible"}}},
		{"equal-floor-equal-weight", 101, 102, 101, 101, 50, 50, []routingRankRange{{1, 2, "possible"}, {1, 2, "possible"}}},
		{"separate", 104, 105, 100, 103, 10, 90, []routingRankRange{{1, 1, "within"}, {2, 2, "outside"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := []*ChannelModelsCandidate{routingScoreCandidate(7, 0, test.leftWeight), routingScoreCandidate(1, 0, test.rightWeight)}
			scores := []RoutingScore{
				{Candidate: input[0], Score: test.leftMin, ScoreMax: test.leftMax, Health: "healthy"},
				{Candidate: input[1], Score: test.rightMin, ScoreMax: test.rightMax, Health: "healthy"},
			}
			require.Equal(t, test.want, routingRankRanges(scores, input, nil, NewLoadBalancer(nil, nil), 1))
		})
	}
}

func TestRoutingRankRangesPriorityStickyAndHealth(t *testing.T) {
	input := []*ChannelModelsCandidate{
		routingScoreCandidate(8, 0, 50), routingScoreCandidate(2, 0, 50),
		routingScoreCandidate(6, 0, 50), routingScoreCandidate(3, 1, 50),
	}
	scores := []RoutingScore{
		{Candidate: input[0], Score: 1000, ScoreMax: 1000, Health: "hard-unavailable"},
		{Candidate: input[1], Score: 500, ScoreMax: 500, Health: "unhealthy"},
		{Candidate: input[2], Score: 10, ScoreMax: 10, Health: "healthy"},
		{Candidate: input[3], Score: 2000, ScoreMax: 2000, Health: "healthy"},
	}
	lb := NewLoadBalancer(nil, nil).WithoutWeightTieBreaker().WithRoundRobinHealthFilter(NewRoundRobinHealthStrategy(nil))
	require.Equal(t, []routingRankRange{{3, 3, "outside"}, {2, 2, "within"}, {1, 1, "within"}, {4, 4, "outside"}}, routingRankRanges(scores, input, nil, lb, 2))
	// Without the native health partition, health is explanatory metadata only:
	// other strategies have already included its effect in their score bounds.
	require.Equal(t, []routingRankRange{{1, 1, "within"}, {2, 2, "within"}, {3, 3, "outside"}, {4, 4, "outside"}}, routingRankRanges(scores, input, nil, NewLoadBalancer(nil, nil), 2))
	// A sticky candidate is first even when its association has lower priority.
	require.Equal(t, []routingRankRange{{4, 4, "outside"}, {3, 3, "outside"}, {2, 2, "within"}, {1, 1, "within"}}, routingRankRanges(scores, input, input[3], lb, 2))
}

func TestRoutingPreviewNativeTieRangesAndJitter(t *testing.T) {
	ctx, client := setupTest(t)
	first := routingTestChannel(t, ctx, client, "first", "upstream", 50, channel.StatusEnabled)
	second := routingTestChannel(t, ctx, client, "second", "upstream", 50, channel.StatusEnabled)
	third := routingTestChannel(t, ctx, client, "third", "upstream", 50, channel.StatusEnabled)
	o := routingTestOrchestrator(t, client, third, second, first)
	for _, strategy := range []string{biz.LoadBalancerStrategyAdaptive, biz.LoadBalancerStrategyFailover, biz.LoadBalancerStrategyCircuitBreaker, biz.LoadBalancerStrategyRoundRobin} {
		t.Run(strategy, func(t *testing.T) {
			require.NoError(t, o.SystemService.SetRetryPolicy(ctx, &biz.RetryPolicy{Enabled: false, LoadBalancerStrategy: strategy, TraceStickyMode: biz.TraceStickyDisabled}))
			preview, err := o.PreviewRouting(ctx, RoutingPreviewRequest{InboundModel: "upstream", APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat, Stream: lo.ToPtr(false), PromptTokens: lo.ToPtr(0)})
			require.NoError(t, err)
			require.Len(t, preview.Members, 3)
			for i, member := range preview.Members {
				require.True(t, member.Eligible)
				if strategy == biz.LoadBalancerStrategyRoundRobin {
					require.Equal(t, i+1, *member.RankMin)
					require.Equal(t, i+1, *member.RankMax)
					if i == 0 {
						require.Equal(t, "within", member.TopKStatus)
					} else {
						require.Equal(t, "outside", member.TopKStatus)
					}
				} else {
					require.Equal(t, 1, *member.RankMin)
					require.Equal(t, 3, *member.RankMax)
					require.Equal(t, "possible", member.TopKStatus)
				}
				if strategy == biz.LoadBalancerStrategyFailover || strategy == biz.LoadBalancerStrategyCircuitBreaker {
					require.Greater(t, *member.ScoreMax, *member.Score)
				}
			}
			if strategy == biz.LoadBalancerStrategyRoundRobin {
				require.Equal(t, third.ID, preview.Members[0].ChannelID)
			}
			encoded, err := json.Marshal(preview)
			require.NoError(t, err)
			for _, obsolete := range []string{`"actual_rank"`, `"preview_rank"`, `"in_top_k"`} {
				require.NotContains(t, string(encoded), obsolete)
			}
		})
	}
	for _, metrics := range o.ChannelService.ChannelMetricsSnapshots([]int{first.ID, second.ID, third.ID}) {
		require.Nil(t, metrics)
	}
	require.Zero(t, client.Request.Query().CountX(ctx))
	require.Zero(t, client.RequestExecution.Query().CountX(ctx))
}

func TestRoutingPreviewStickyRangesUseLiveAffinityWithoutSelection(t *testing.T) {
	ctx, client := setupTest(t)
	first := routingTestChannel(t, ctx, client, "ordinary-a", "upstream", 50, channel.StatusEnabled)
	second := routingTestChannel(t, ctx, client, "ordinary-b", "upstream", 50, channel.StatusEnabled)
	sticky := routingTestChannel(t, ctx, client, "sticky", "upstream", 1, channel.StatusEnabled)
	sticky = client.Channel.UpdateOne(sticky).SetSupportedModels([]string{"upstream", "upstream-alternate"}).SaveX(ctx)
	associations := []*objects.ModelAssociation{
		{Type: "channel_model", Priority: 0, ChannelModel: &objects.ChannelModelAssociation{ChannelID: first.ID, ModelID: "upstream"}},
		{Type: "channel_model", Priority: 0, ChannelModel: &objects.ChannelModelAssociation{ChannelID: second.ID, ModelID: "upstream"}},
		{Type: "channel_model", Priority: 5, ChannelModel: &objects.ChannelModelAssociation{ChannelID: sticky.ID, ModelID: "upstream"}},
		{Type: "channel_model", Priority: 6, ChannelModel: &objects.ChannelModelAssociation{ChannelID: sticky.ID, ModelID: "upstream-alternate"}},
	}
	client.Model.Create().SetModelID("virtual").SetName("Virtual").SetDeveloper("test").SetIcon("test").SetGroup("test").SetModelCard(&objects.ModelCard{}).SetStatus("enabled").SetSettings(&objects.ModelSettings{Associations: associations}).SaveX(ctx)
	o := routingTestOrchestrator(t, client, sticky, second, first)
	o.RequestService = newTestRequestServiceForChannels(client, o.SystemService)
	require.NoError(t, o.SystemService.SetRetryPolicy(ctx, &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 1, LoadBalancerStrategy: biz.LoadBalancerStrategyAdaptive, TraceStickyMode: biz.TraceStickyPreferPreviousChannel}))
	project := client.Project.Create().SetName("selected").SaveX(ctx)
	thread := client.Thread.Create().SetProjectID(project.ID).SetThreadID("live-thread").SaveX(ctx)
	trace := client.Trace.Create().SetProjectID(project.ID).SetTraceID("live-trace").SetThreadID(thread.ID).SaveX(ctx)
	ctx = contexts.WithProjectID(ctx, project.ID)
	ctx = contexts.WithTrace(contexts.WithThread(ctx, thread), trace)
	prior := client.Request.Create().SetProjectID(project.ID).SetTraceID(trace.ID).SetChannelID(sticky.ID).SetModelID("virtual").SetRequestBody([]byte(`{}`)).SetStatus(request.StatusCompleted).SaveX(ctx)
	o.RequestService.RememberSelectedChannel(ctx, prior)
	trackerBefore := o.rateLimitTracker.snapshot()
	before := o.ChannelService.ChannelMetricsSnapshots([]int{first.ID, second.ID, sticky.ID})
	input := RoutingPreviewRequest{InboundModel: "virtual", APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat, TraceID: &trace.TraceID, ThreadID: &thread.ThreadID, Stream: lo.ToPtr(false), PromptTokens: lo.ToPtr(0)}
	preview, err := o.PreviewRouting(ctx, input)
	require.NoError(t, err)
	require.Len(t, preview.Members, 4)
	require.Equal(t, sticky.ID, preview.Members[0].ChannelID)
	require.Equal(t, 5, *preview.Members[0].AssociationPriority)
	require.Equal(t, "trace", preview.Members[0].StickySource)
	require.Equal(t, 1, *preview.Members[0].RankMin)
	require.Equal(t, 1, *preview.Members[0].RankMax)
	require.Equal(t, "within", preview.Members[0].TopKStatus)
	for _, member := range preview.Members[1:3] {
		require.Equal(t, 2, *member.RankMin)
		require.Equal(t, 3, *member.RankMax)
		require.Equal(t, "possible", member.TopKStatus)
	}
	require.Equal(t, sticky.ID, preview.Members[3].ChannelID)
	require.Equal(t, 6, *preview.Members[3].AssociationPriority)
	require.Nil(t, preview.Members[3].RankMin)
	require.Nil(t, preview.Members[3].RankMax)
	require.Equal(t, "excluded", preview.Members[3].TopKStatus)
	require.Contains(t, preview.Members[3].EligibilityReason, "sticky channel")
	// A new trace in the same thread reuses the live thread cache.
	newTrace := client.Trace.Create().SetProjectID(project.ID).SetTraceID("new-trace").SetThreadID(thread.ID).SaveX(ctx)
	input.TraceID = &newTrace.TraceID
	threadPreview, err := o.PreviewRouting(contexts.WithTrace(ctx, newTrace), input)
	require.NoError(t, err)
	require.Equal(t, sticky.ID, threadPreview.Members[0].ChannelID)
	require.Equal(t, "thread", threadPreview.Members[0].StickySource)
	require.Equal(t, before, o.ChannelService.ChannelMetricsSnapshots([]int{first.ID, second.ID, sticky.ID}))
	require.Equal(t, trackerBefore, o.rateLimitTracker.snapshot())
	// Once the sticky channel enters cooldown, preview drops sticky affinity so healthy peers lead.
	o.rateLimitTracker.SetCooldown(sticky.ID, time.Now().Add(time.Minute))
	input.TraceID = &trace.TraceID
	coolingPreview, err := o.PreviewRouting(ctx, input)
	require.NoError(t, err)
	require.NotEqual(t, sticky.ID, coolingPreview.Members[0].ChannelID)
	require.Empty(t, coolingPreview.Members[0].StickySource)
	channelID, err := o.RequestService.GetPreviousChannelID(ctx, trace.ID, biz.LoadBalancerStrategyAdaptive)
	require.NoError(t, err)
	require.Equal(t, sticky.ID, channelID)
	channelID, err = o.RequestService.GetPreviousChannelIDByThread(ctx, thread.ID, biz.LoadBalancerStrategyAdaptive)
	require.NoError(t, err)
	require.Equal(t, sticky.ID, channelID)
	require.Equal(t, 1, client.Request.Query().CountX(ctx))
	require.Zero(t, client.RequestExecution.Query().CountX(ctx))
}

func TestRoutingRankRangesNativeRoundRobinHealthSnapshot(t *testing.T) {
	now := time.Now()
	failureAt := now.Add(-time.Minute)
	failing := &biz.AggregatedMetrics{LastFailureAt: &failureAt}
	failing.ConsecutiveFailures = 4
	busy := &biz.AggregatedMetrics{}
	busy.RequestCount = 400
	provider := &mockMetricsProvider{metrics: map[int]*biz.AggregatedMetrics{1: failing, 2: busy, 3: {}, 4: {}}}
	tracker := NewChannelRequestTracker()
	tracker.SetCooldown(4, now.Add(time.Minute))
	lb := NewLoadBalancer(nil, nil, NewRoundRobinStrategy(provider), NewRateLimitAwareStrategy(tracker, nil)).WithoutWeightTieBreaker().WithRoundRobinHealthFilter(NewRoundRobinHealthStrategy(provider))
	o := &ChatCompletionOrchestrator{roundRobinLoadBalancer: lb}
	input := []*ChannelModelsCandidate{routingScoreCandidate(1, 0, 100), routingScoreCandidate(4, 0, 100), routingScoreCandidate(2, 0, 1), routingScoreCandidate(3, 1, 100)}
	scores, err := o.ExplainRoutingScores(context.Background(), biz.LoadBalancerStrategyRoundRobin, "model", false, 0, input, now)
	require.NoError(t, err)
	ranks := routingRankRanges(scores, input, nil, lb, 2)
	require.Equal(t, []routingRankRange{{1, 1, "within"}, {2, 2, "within"}, {3, 3, "outside"}, {4, 4, "outside"}}, ranks)
	require.Equal(t, 2, scores[0].Candidate.Channel.ID)
	require.Equal(t, "unhealthy", scores[1].Health)
	require.Equal(t, "hard-unavailable", scores[2].Health)
	require.Equal(t, 3, scores[3].Candidate.Channel.ID)
}

func TestRoutingPreviewLiveMetricsChangesRankRanges(t *testing.T) {
	ctx, client := setupTest(t)
	first := routingTestChannel(t, ctx, client, "first", "upstream", 50, channel.StatusEnabled)
	second := routingTestChannel(t, ctx, client, "second", "upstream", 50, channel.StatusEnabled)
	o := routingTestOrchestrator(t, client, second, first)
	require.NoError(t, o.SystemService.SetRetryPolicy(ctx, &biz.RetryPolicy{Enabled: false, LoadBalancerStrategy: biz.LoadBalancerStrategyAdaptive, TraceStickyMode: biz.TraceStickyDisabled}))
	input := RoutingPreviewRequest{InboundModel: "upstream", APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat, Stream: lo.ToPtr(false), PromptTokens: lo.ToPtr(0)}
	preview, err := o.PreviewRouting(ctx, input)
	require.NoError(t, err)
	require.Equal(t, second.ID, preview.Members[0].ChannelID)
	for _, member := range preview.Members {
		require.Equal(t, 1, *member.RankMin)
		require.Equal(t, 2, *member.RankMax)
		require.Equal(t, "possible", member.TopKStatus)
	}
	// Seed a native selection counter as an external event, without selecting
	// from preview. The next read must use live load rather than configured IDs.
	o.ChannelService.IncrementChannelSelection(second.ID)
	before := o.ChannelService.ChannelMetricsSnapshots([]int{first.ID, second.ID})
	preview, err = o.PreviewRouting(ctx, input)
	require.NoError(t, err)
	require.Equal(t, first.ID, preview.Members[0].ChannelID)
	require.Equal(t, 1, *preview.Members[0].RankMin)
	require.Equal(t, 1, *preview.Members[0].RankMax)
	require.Equal(t, "within", preview.Members[0].TopKStatus)
	require.Equal(t, second.ID, preview.Members[1].ChannelID)
	require.Equal(t, 2, *preview.Members[1].RankMin)
	require.Equal(t, 2, *preview.Members[1].RankMax)
	require.Equal(t, "outside", preview.Members[1].TopKStatus)
	require.Equal(t, before, o.ChannelService.ChannelMetricsSnapshots([]int{first.ID, second.ID}))
	require.Zero(t, client.Request.Query().CountX(ctx))
	require.Zero(t, client.RequestExecution.Query().CountX(ctx))
}
