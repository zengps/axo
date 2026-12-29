package orchestrator

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// Feed completed short replies through the same store API as the attempt observer.
func observeSlowReplies(h *biz.GroupFailoverHealth, group string, id int, actual string, count int, end time.Time) {
	for i := range count {
		h.ObserveSpeed(group, id, actual, 180*time.Second, 1000, 128, end.Add(time.Duration(i-count+1)*time.Second))
	}
}

func TestGroupSpeedOrdering_ProgressionScopeAndRecovery(t *testing.T) {
	const group, actual, retryModel = "group-a", "primary-model", "retry-model"
	health := &biz.GroupFailoverHealth{}
	start := time.Unix(1700000000, 0)
	input := []*ChannelModelsCandidate{
		failoverOrderCandidate(1, 0, 100, actual, retryModel),
		failoverOrderCandidate(2, 0, 98, actual, retryModel),
		failoverOrderCandidate(3, 0, 95, actual),
		failoverOrderCandidate(4, 0, 89, actual),
		failoverOrderCandidate(5, 0, 75, actual),
	}
	// Same channel but only its retry model is slow. A different channel's
	// primary model is slow only in group-b. Neither should leak into group-a.
	observeSlowReplies(health, group, 2, retryModel, 5, start)
	observeSlowReplies(health, "group-b", 3, actual, 5, start)

	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 4, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover}}
	lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(health)
	lb.debug = false // exercise both paths regardless of the environment default
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
	selector := WithLoadBalancedSelector(&staticChannelSelector{candidates: input}, lb, policy)
	check := func(model string, at time.Time, penalizedID, penalty int, want []int) {
		t.Helper()
		ctx := contextWithRoutingNow(t.Context(), at)
		scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, model, false, 0, input, at)
		require.NoError(t, err)
		require.Equal(t, want, explainedChannelIDs(scores))
		for _, score := range scores {
			ch := score.Candidate.Channel
			delta := 0.0
			if ch.ID == penalizedID {
				delta = float64(-penalty)
			}
			require.Equal(t, delta, routingPart(t, score, "group-speed").Value)
			require.Zero(t, routingPart(t, score, "group-failover").Value)
			require.Equal(t, float64(ch.OrderingWeight), routingPart(t, score, "weight").Value)
			require.Zero(t, routingPart(t, score, "random").Value)
			require.Equal(t, float64(ch.OrderingWeight)+delta, score.Score)
			require.Equal(t, score.Score+.5, score.ScoreMax)
			require.Equal(t, "healthy", score.Health)
			require.False(t, score.Deferred)
		}
		// All score gaps here exceed the full jitter range; either real draw
		// must yield the same shortlist, not just a plausible preview order.
		for _, selectCtx := range []context.Context{ctx, EnableDebugMode(ctx, &DebugOptions{Enabled: true})} {
			selected, err := selector.Select(selectCtx, &llm.Request{Model: model})
			require.NoError(t, err)
			require.Equal(t, want, candidateChannelIDs(selected))
		}
	}
	base := []int{1, 2, 3, 4, 5}
	near := []int{2, 1, 3, 4, 5}
	middle := []int{2, 3, 1, 4, 5}
	capped := []int{2, 3, 4, 1, 5}
	// The same wall time repeatedly spent generating a much longer reply is
	// not evidence of sustained slowness. The store, not the balancer, decides.
	for i := range 3 {
		health.ObserveSpeed(group, 1, actual, 180*time.Second, 1000, 2048, start.Add(time.Duration(i-2)*time.Second))
	}
	check(group, start, 1, 0, base)
	at := start
	type step struct {
		penalty int
		order   []int
	}
	for _, s := range []step{{0, base}, {3, near}, {6, middle}, {9, middle}, {12, capped}, {12, capped}} {
		at = at.Add(time.Second)
		health.ObserveSpeed(group, 1, actual, 180*time.Second, 1000, 128, at)
		check(group, at, 1, s.penalty, s.order)
	}
	check("group-b", at, 3, 12, []int{1, 2, 4, 3, 5})

	// Reading an aged-out snapshot cannot clear or refresh the live entry.
	// Deliberately supply a different context time: Explain must use capturedAt.
	aged, err := o.ExplainRoutingScores(contextWithRoutingNow(t.Context(), at), biz.LoadBalancerStrategyFailover, group, false, 0, input, at.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, base, explainedChannelIDs(aged))
	require.Zero(t, routingPart(t, aged[0], "group-speed").Value)
	check(group, at.Add(10*time.Minute), 1, 10, middle)
	check(group, at.Add(time.Hour), 1, 0, base)
	check(group, at, 1, 12, capped)
	for _, s := range []step{{9, middle}, {6, middle}, {3, near}, {0, base}} {
		at = at.Add(time.Second)
		health.ObserveSpeed(group, 1, actual, 20*time.Second, 1000, 128, at)
		check(group, at, 1, s.penalty, s.order)
	}
}

func TestGroupSpeedOrdering_TiersJitterStickyAndTopK(t *testing.T) {
	const group, actual = "group", "upstream"
	now := time.Unix(1700000000, 0)
	health := &biz.GroupFailoverHealth{}
	observeSlowReplies(health, group, 1, actual, 5, now)
	for range 4 {
		health.Observe(group, 4, actual, false, now)
	}
	input := []*ChannelModelsCandidate{
		failoverOrderCandidate(1, 0, 100, actual), // adjusted to 88: genuine jitter tie with channel 3
		failoverOrderCandidate(2, 0, 98, actual),
		failoverOrderCandidate(3, 0, 88, actual),
		failoverOrderCandidate(4, 0, 10000, actual), // serious failure debt; keep in the fallback list
		failoverOrderCandidate(5, 0, 20000, actual), // hard limit outranks even failure debt
		failoverOrderCandidate(6, 1, 30000, actual), // separate association priority
	}
	manager := NewChannelLimiterManager()
	input[4].Channel.Settings = &objects.ChannelSettings{RateLimit: &objects.ChannelRateLimit{MaxConcurrent: lo.ToPtr(int64(1)), QueueSize: lo.ToPtr(int64(1))}}
	full := manager.GetOrCreate(input[4].Channel)
	full.inFlight = 1
	full.waiters.PushBack(&slotReq{ch: make(chan struct{})})
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 5, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: biz.TraceStickyPreferPreviousChannel}}
	lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy(), newFailoverBurstStrategy(NewChannelRequestTracker(), manager)).WithGroupFailover(health)
	lb.debug = false
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
	ctx := contextWithRoutingNow(t.Context(), now)
	scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, group, false, 0, input, now)
	require.NoError(t, err)
	require.Equal(t, []int{2, 1, 3, 4, 5, 6}, explainedChannelIDs(scores))
	require.Equal(t, float64(-12), routingPart(t, scores[1], "group-speed").Value)
	require.Equal(t, float64(8), routingPart(t, scores[3], "group-failover").Value)
	require.Equal(t, "group-deferred", scores[3].Health)
	require.Equal(t, 10100.0, scores[3].Score, "debt is not a score deduction")
	require.Equal(t, "hard-unavailable", scores[4].Health)
	require.Equal(t, float64(rateLimitExhaustedScore), routingPart(t, scores[4], "rate-limit-aware").Value)
	require.Equal(t, []routingRankRange{{1, 1, "within"}, {2, 3, "possible"}, {2, 3, "possible"}, {4, 4, "outside"}, {5, 5, "outside"}, {6, 6, "outside"}}, routingRankRanges(scores, input, nil, lb, 2))
	decisions := lb.debugDecisions(ctx, input, group)
	for _, s := range scores {
		d, ok := lo.Find(decisions, func(d ChannelDecision) bool { return d.Channel == s.Candidate.Channel })
		require.True(t, ok)
		parts := make(map[string]float64)
		for _, part := range d.StrategyScores {
			parts[part.StrategyName] = part.Score
		}
		for _, id := range []string{"group-speed", "group-failover"} {
			require.Contains(t, parts, id)
			require.Equal(t, routingPart(t, s, id).Value, parts[id])
		}
		require.InDelta(t, s.Score, d.TotalScore-parts["Random"], 1e-9, "only the original jitter draw differs from preview")
	}

	selector := WithTraceStickyLoadBalancedSelector(&staticChannelSelector{candidates: input}, lb, policy, &fakePreviousChannelProvider{traceChannelIDs: map[int]int{42: 1}})
	for _, selectCtx := range []context.Context{ctx, EnableDebugMode(ctx, &DebugOptions{Enabled: true})} {
		policy.policy.MaxChannelRetries = 5
		all, err := selector.Select(selectCtx, &llm.Request{Model: group})
		require.NoError(t, err)
		ids := candidateChannelIDs(all)
		require.Len(t, ids, 6)
		require.Equal(t, 2, ids[0])
		require.ElementsMatch(t, []int{1, 3}, ids[1:3])
		require.Equal(t, []int{4, 5, 6}, ids[3:])
		policy.policy.MaxChannelRetries = 1
		short, err := selector.Select(selectCtx, &llm.Request{Model: group})
		require.NoError(t, err)
		require.Len(t, short, 2)
		require.Equal(t, 2, short[0].Channel.ID)
		require.Contains(t, []int{1, 3}, short[1].Channel.ID)
		sticky, err := selector.Select(contexts.WithTrace(selectCtx, &ent.Trace{ID: 42}), &llm.Request{Model: group})
		require.NoError(t, err)
		require.Equal(t, []int{1, 2}, candidateChannelIDs(sticky))
		require.True(t, sticky[0].TraceSticky)
	}
}

// Exercise the production constructor, association resolver, preview, selector
// and first outbound call together. Only the provider transport is simulated;
// no external site is contacted and the execution is persisted in the test DB.
func TestGroupSpeedOrdering_DispatchAndReadOnlyPreview(t *testing.T) {
	const group = "speed-group"
	ctx, db := setupTest(t)
	ctx = contexts.WithProjectID(ctx, createTestProject(t, ctx, db).ID)
	channels, requests, system, usage := setupTestServices(t, db)
	t.Cleanup(channels.Stop)
	selector := NewDefaultSelector(channels, newTestModelService(db), system)
	o := NewChatCompletionOrchestrator(channels, selector, requests, nil, openai.NewInboundTransformer(), system, usage, nil, nil, nil, nil, NewChannelLimiterManager(), nil)
	o.PromptProvider, o.PromptProtecter = &stubPromptProvider{}, nil
	require.NoError(t, system.SetRetryPolicy(ctx, &biz.RetryPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: biz.TraceStickyDisabled}))
	add := func(name string, weight int) *biz.Channel {
		t.Helper()
		row := routingTestChannel(t, ctx, db, name, name+"-model", weight, channel.StatusEnabled)
		out, err := openai.NewOutboundTransformer(row.BaseURL, row.Credentials.APIKey)
		require.NoError(t, err)
		return &biz.Channel{Channel: row, Outbound: out}
	}
	first, near := add("first", 100), add("near", 98)
	channels.SetEnabledChannelsForTest([]*biz.Channel{first, near})
	db.Model.Create().SetModelID(group).SetName(group).SetDeveloper("test").SetIcon("test").SetGroup("catalog-only").SetModelCard(&objects.ModelCard{}).SetStatus("enabled").SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{
		{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: first.ID, ModelID: first.DefaultTestModel}},
		{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: near.ID, ModelID: near.DefaultTestModel}},
	}}).SaveX(ctx)
	preview := func(strategy string) []RoutingPreviewMember {
		t.Helper()
		p, err := o.PreviewRouting(ctx, RoutingPreviewRequest{InboundModel: group, Strategy: &strategy, APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat, Stream: lo.ToPtr(false)})
		require.NoError(t, err)
		require.Len(t, p.Members, 2)
		return p.Members
	}
	otherBalancers := map[string]*LoadBalancer{
		biz.LoadBalancerStrategyAdaptive:       o.adaptiveLoadBalancer,
		biz.LoadBalancerStrategyRoundRobin:     o.roundRobinLoadBalancer,
		biz.LoadBalancerStrategyCircuitBreaker: o.circuitBreakerLoadBalancer,
	}
	before := make(map[string][]RoutingPreviewMember)
	for strategy := range otherBalancers {
		before[strategy] = preview(strategy)
	}
	require.Equal(t, first.ID, preview(biz.LoadBalancerStrategyFailover)[0].ChannelID)
	observeSlowReplies(channels.GroupFailover, group, first.ID, first.DefaultTestModel, 5, time.Now())
	for strategy, baseline := range before {
		got := preview(strategy)
		require.Equal(t, baseline, got, "%s must ignore scoped speed samples", strategy)
		for _, member := range got {
			for _, part := range member.ScoreParts {
				require.NotEqual(t, "group-speed", part.ID)
			}
		}
	}
	for range 2 {
		members := preview(biz.LoadBalancerStrategyFailover)
		require.Equal(t, near.ID, members[0].ChannelID)
		require.Equal(t, "within", members[0].TopKStatus)
		require.Equal(t, first.ID, members[1].ChannelID)
		require.Equal(t, "outside", members[1].TopKStatus)
		require.Equal(t, float64(-12), routingPart(t, RoutingScore{Parts: members[1].ScoreParts}, "group-speed").Value)
	}
	require.Empty(t, selector.associationCache, "preview must not populate the live selector cache")
	for _, metrics := range channels.ChannelMetricsSnapshots([]int{first.ID, near.ID}) {
		require.Nil(t, metrics, "preview must not track a selection")
	}
	require.Empty(t, o.channelLimiterManager.Snapshot())
	require.Zero(t, db.Request.Query().CountX(ctx))
	require.Zero(t, db.RequestExecution.Query().CountX(ctx))

	// Only now let the real selector populate its association cache. Non-failover
	// balancers must still pick their original winner despite the live slow route.
	candidates, err := selector.Select(ctx, &llm.Request{Model: group, APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat})
	require.NoError(t, err)
	for strategy, lb := range otherBalancers {
		selected := lb.SortWithoutTracking(ctx, candidates, group, false)
		require.Equal(t, []int{before[strategy][0].ChannelID}, candidateChannelIDs(selected), strategy)
	}

	var dispatched []string
	o.PipelineFactory = pipeline.NewFactory(&groupFailoverAttemptExecutor{do: func(_ context.Context, wire *httpclient.Request) (*httpclient.Response, error) {
		model := gjson.GetBytes(wire.Body, "model").String()
		dispatched = append(dispatched, model)
		return &httpclient.Response{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": {"application/json"}}, Body: buildMockOpenAIResponse("r", model, "ok", 1000, 128)}, nil
	}})
	result, err := o.Process(ctx, buildTestRequest(group, "hello", false))
	require.NoError(t, err)
	require.NotNil(t, result.ChatCompletion)
	require.Equal(t, []string{near.DefaultTestModel}, dispatched)
	exec := db.RequestExecution.Query().OnlyX(ctx)
	require.Equal(t, near.ID, exec.ChannelID)
	require.Equal(t, near.DefaultTestModel, exec.ModelID)
	require.Equal(t, "completed", string(exec.Status))
}
