package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/providerquotastatus"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/biz/provider_quota"
)

func routingScoreCandidate(id, priority, weight int) *ChannelModelsCandidate {
	return &ChannelModelsCandidate{Priority: priority, Channel: &biz.Channel{Channel: &ent.Channel{ID: id, OrderingWeight: weight}}}
}

func routingPart(t *testing.T, score RoutingScore, id string) RoutingScorePart {
	t.Helper()
	for _, part := range score.Parts {
		if part.ID == id {
			return part
		}
	}
	t.Fatalf("missing native contribution %q", id)
	return RoutingScorePart{}
}

func TestExplainRoutingScores_AdaptiveNativeContributionsAndOrder(t *testing.T) {
	now := time.Now()
	lastActivity, lastFailure := now.Add(-70*time.Second), now.Add(-90*time.Second)
	metrics := &biz.AggregatedMetrics{LastSelectedAt: &lastActivity, LastFailureAt: &lastFailure,
		StreamingSampleCount: 3, StreamingFirstTokenLatencyEWMA: 530, StreamingTokensPerSecondEWMA: 37,
		NonStreamingSampleCount: 2, NonStreamingLatencyEWMA: 1700}
	metrics.RequestCount, metrics.ConsecutiveFailures = 137, 2
	provider := &mockMetricsProvider{metrics: map[int]*biz.AggregatedMetrics{1: metrics, 2: {}, 3: nil}}
	tracker := NewChannelRequestTracker()
	quota := NewQuotaAwareStrategy(&mockQuotaStatusProvider{statuses: map[int]*biz.QuotaChannelStatus{
		1: {Status: providerquotastatus.StatusWarning, Ready: true, Limits: []provider_quota.QuotaLimitStatus{
			{Type: provider_quota.QuotaLimitTypeToken, Status: "warning", UsageRatio: .93, Ready: true},
			{Type: provider_quota.QuotaLimitTypeImage, Status: "available", UsageRatio: .2, Ready: true},
		}},
	}}, &mockQuotaEnforcementSettingsProvider{settings: &biz.QuotaEnforcementSettings{Enabled: true, Mode: biz.QuotaEnforcementModeDePrioritize}})
	quota.maxScore = 71
	errorAware, weighted, latency := NewErrorAwareStrategy(provider), NewWeightRoundRobinStrategy(provider), NewLatencyAwareStrategy(provider)
	errorAware.maxScore, weighted.maxScore, latency.maxScore = 177, 123, 66
	rate := NewRateLimitAwareStrategy(tracker, nil)
	rate.maxScore = 83
	lb := NewLoadBalancer(nil, nil, errorAware, weighted, latency, rate, quota)
	o := &ChatCompletionOrchestrator{adaptiveLoadBalancer: lb}
	candidates := []*ChannelModelsCandidate{routingScoreCandidate(1, 0, 37), routingScoreCandidate(2, 0, 62), routingScoreCandidate(3, 0, 91)}
	for _, stream := range []bool{false, true} {
		ctx := contextWithRequestStream(contextWithQuotaLimitType(contextWithRoutingNow(context.Background(), now), "token"), stream)
		explained, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyAdaptive, "model", stream, 800, candidates, now)
		require.NoError(t, err)
		for _, score := range explained {
			total := 0.0
			for i, native := range lb.strategies {
				actual := native.Score(ctx, score.Candidate.Channel)
				require.InDelta(t, actual, score.Parts[i].Value, 1e-10, native.Name())
				total += actual
			}
			require.InDelta(t, total, score.Score, 1e-10)
			require.Equal(t, score.Score, score.ScoreMax)
			if score.Candidate.Channel.ID == 1 {
				require.InDelta(t, -.93*71, routingPart(t, score, "quota-aware").Value, 1e-10)
			}
			if score.Candidate.Channel.ID == 3 {
				require.Nil(t, score.Metrics, "missing metrics must not be invented for display")
			}
		}
		production := lb.sortProduction(ctx, candidates, len(candidates), false)
		for i := range production {
			require.Same(t, production[i], explained[i].Candidate)
		}
	}
	imageCtx := contextWithQuotaLimitType(context.Background(), "image")
	explained, err := o.ExplainRoutingScores(imageCtx, biz.LoadBalancerStrategyAdaptive, "model", false, 0, candidates[:1], now)
	require.NoError(t, err)
	require.Zero(t, routingPart(t, explained[0], "quota-aware").Value, "token warning must not penalize image quota")
}

func TestExplainRoutingScores_RoundRobinHealthStaysInsidePriorityBucket(t *testing.T) {
	now := time.Now()
	failureAt := now.Add(-time.Minute)
	failing := &biz.AggregatedMetrics{LastFailureAt: &failureAt}
	failing.ConsecutiveFailures = 4
	busy := &biz.AggregatedMetrics{}
	busy.RequestCount = 450
	provider := &mockMetricsProvider{metrics: map[int]*biz.AggregatedMetrics{1: failing, 2: busy, 3: {}, 4: {}}}
	tracker := NewChannelRequestTracker()
	tracker.cooldowns[4] = now.Add(time.Minute)
	lb := NewLoadBalancer(nil, nil, NewRoundRobinStrategy(provider), NewRateLimitAwareStrategy(tracker, nil)).WithoutWeightTieBreaker().WithRoundRobinHealthFilter(NewRoundRobinHealthStrategy(provider))
	o := &ChatCompletionOrchestrator{roundRobinLoadBalancer: lb}
	candidates := []*ChannelModelsCandidate{routingScoreCandidate(1, 0, 100), routingScoreCandidate(4, 0, 100), routingScoreCandidate(2, 0, 1), routingScoreCandidate(3, 1, 100)}
	explained, err := o.ExplainRoutingScores(context.Background(), biz.LoadBalancerStrategyRoundRobin, "model", false, 0, candidates, now)
	require.NoError(t, err)
	ids := make([]int, len(explained))
	for i := range explained {
		ids[i] = explained[i].Candidate.Channel.ID
	}
	require.Equal(t, []int{2, 1, 4, 3}, ids)
	require.Equal(t, "unhealthy", explained[1].Health)
	require.Equal(t, "hard-unavailable", explained[2].Health)
	require.True(t, explained[1].Deferred)
	require.True(t, explained[2].Deferred)
	ctx := contextWithRoutingNow(context.Background(), now)
	production := lb.sortProduction(ctx, candidates[:3], 3, false)
	for i := range production {
		require.Same(t, production[i], explained[i].Candidate)
	}
}

func TestExplainRoutingScores_RateLimitParityAndReadOnlyWindows(t *testing.T) {
	now := time.Now()
	tracker := NewChannelRequestTracker()
	tracker.counters[1] = &rateLimitWindow{requests: 24, tokens: 630, windowStart: now.Truncate(time.Minute)}
	tracker.counters[2] = &rateLimitWindow{requests: 50, tokens: 900, windowStart: now.Add(-time.Minute).Truncate(time.Minute)}
	tracker.cooldowns[2] = now.Add(-time.Second)
	manager := NewChannelLimiterManager()
	candidate := routingScoreCandidate(1, 0, 50)
	candidate.Channel.Settings = &objects.ChannelSettings{RateLimit: &objects.ChannelRateLimit{RPM: lo.ToPtr(int64(100)), TPM: lo.ToPtr(int64(1000)), MaxConcurrent: lo.ToPtr(int64(5)), QueueSize: lo.ToPtr(int64(3))}}
	limiter := manager.GetOrCreate(candidate.Channel)
	limiter.inFlight = 5
	limiter.waiters.PushBack(&slotReq{ch: make(chan struct{})})
	rate := NewRateLimitAwareStrategy(tracker, manager)
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: NewLoadBalancer(nil, nil, rate)}
	before := tracker.snapshot()
	limiterBefore := manager.Snapshot()
	explained, err := o.ExplainRoutingScores(context.Background(), biz.LoadBalancerStrategyFailover, "model", false, 0, []*ChannelModelsCandidate{candidate, routingScoreCandidate(2, 0, 50)}, now)
	require.NoError(t, err)
	for _, score := range explained {
		if score.Candidate.Channel.ID == 1 {
			require.InDelta(t, rate.Score(context.Background(), candidate.Channel), score.Score, 1e-10)
		}
	}
	require.Equal(t, before, tracker.snapshot(), "read must neither rollover stale windows nor clear expired cooldowns")
	require.Equal(t, limiterBefore, manager.Snapshot())
	for _, test := range []struct{ inFlight, waiting int }{{2, 0}, {5, 1}, {5, 3}} {
		limiter.inFlight = test.inFlight
		limiter.waiters.Init()
		for range test.waiting {
			limiter.waiters.PushBack(&slotReq{ch: make(chan struct{})})
		}
		scores, err := o.ExplainRoutingScores(context.Background(), biz.LoadBalancerStrategyFailover, "model", false, 0, []*ChannelModelsCandidate{candidate}, now)
		require.NoError(t, err)
		require.InDelta(t, rate.Score(context.Background(), candidate.Channel), scores[0].Score, 1e-10)
	}
	frozen := tracker.snapshot()
	require.Equal(t, int64(0), frozen.requestCount(2, now))
	require.Equal(t, int64(24), frozen.requestCount(1, now))
	_, cooling := frozen.cooldownUntil(2, now)
	require.False(t, cooling)
}

func TestExplainRoutingScores_PreservesTiesAndSelectionCounter(t *testing.T) {
	now := time.Now()
	metrics := &mockMetricsProvider{metrics: map[int]*biz.AggregatedMetrics{1: {}, 2: {}}}
	selection := &routingSelectionCounter{}
	rr := NewLoadBalancer(nil, selection, NewRoundRobinStrategy(metrics)).WithoutWeightTieBreaker()
	failover := NewLoadBalancer(nil, selection, NewWeightStrategy())
	candidates := []*ChannelModelsCandidate{routingScoreCandidate(1, 0, 10), routingScoreCandidate(2, 0, 90)}
	o := &ChatCompletionOrchestrator{roundRobinLoadBalancer: rr, failoverLoadBalancer: failover}
	scores, err := o.ExplainRoutingScores(context.Background(), biz.LoadBalancerStrategyRoundRobin, "model", false, 0, candidates, now)
	require.NoError(t, err)
	require.Same(t, candidates[0], scores[0].Candidate, "RR tie preserves input order rather than weight")
	scores, err = o.ExplainRoutingScores(context.Background(), biz.LoadBalancerStrategyFailover, "model", false, 0, candidates, now)
	require.NoError(t, err)
	require.Same(t, candidates[1], scores[0].Candidate)
	require.Zero(t, selection.count)
}

type routingSelectionCounter struct{ count int }

func (counter *routingSelectionCounter) IncrementChannelSelection(int) { counter.count++ }

func TestExplainRoutingScores_MetricErrorsUseNativeFallbacks(t *testing.T) {
	now := time.Now()
	provider := &mockMetricsProvider{err: errors.New("metrics unavailable")}
	errorAware, weighted, latency := NewErrorAwareStrategy(provider), NewWeightRoundRobinStrategy(provider), NewLatencyAwareStrategy(provider)
	errorAware.maxScore, weighted.maxScore, weighted.minScore, latency.maxScore = 171, 137, 9, 63
	lb := NewLoadBalancer(nil, nil, errorAware, weighted, latency)
	o := &ChatCompletionOrchestrator{adaptiveLoadBalancer: lb}
	candidate := routingScoreCandidate(1, 0, 44)
	scores, err := o.ExplainRoutingScores(context.Background(), biz.LoadBalancerStrategyAdaptive, "model", true, 0, []*ChannelModelsCandidate{candidate}, now)
	require.NoError(t, err)
	for i, native := range lb.strategies {
		require.Equal(t, native.Score(context.Background(), candidate.Channel), scores[0].Parts[i].Value)
	}
	require.Nil(t, scores[0].Metrics)
	require.Contains(t, scores[0].Notes[0], "metrics read failed")
}

func TestExplainRoutingScores_JitterBoundsAndEmptyModel(t *testing.T) {
	now := time.Now()
	candidate := routingScoreCandidate(1, 0, 55)
	random := NewRandomStrategy()
	random.min, random.max = .2, .8
	weight := NewWeightStrategy()
	weight.maxScore = 61
	failover := NewLoadBalancer(nil, nil, weight, random)
	breaker := biz.NewModelCircuitBreaker()
	cbStrategy := NewModelAwareCircuitBreakerStrategy(breaker)
	cbStrategy.maxScore = 179
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: failover, circuitBreakerLoadBalancer: NewLoadBalancer(nil, nil, weight, cbStrategy)}
	for _, strategy := range []string{biz.LoadBalancerStrategyFailover, biz.LoadBalancerStrategyCircuitBreaker} {
		explained, err := o.ExplainRoutingScores(context.Background(), strategy, "model", false, 0, []*ChannelModelsCandidate{candidate}, now)
		require.NoError(t, err)
		var lb *LoadBalancer
		if strategy == biz.LoadBalancerStrategyFailover {
			lb = failover
			require.InDelta(t, .6, explained[0].ScoreMax-explained[0].Score, 1e-10)
		} else {
			lb = o.circuitBreakerLoadBalancer
			require.InDelta(t, .5, explained[0].ScoreMax-explained[0].Score, 1e-10)
			key := biz.CircuitBreakerOrderKey{ChannelID: candidate.Channel.ID, ModelID: "model"}
			states, _ := breaker.ModelCircuitBreakerStatsSnapshotsAt(context.Background(), []biz.CircuitBreakerOrderKey{key}, now)
			require.Nil(t, states[key], "Explain must not call live GetEffectiveWeight and create CB state")
		}
		ctx := contextWithRequestedModel(context.Background(), "model")
		for range 20 {
			actual := 0.0
			for _, native := range lb.strategies {
				actual += native.Score(ctx, candidate.Channel)
			}
			require.GreaterOrEqual(t, actual, explained[0].Score)
			require.Less(t, actual, explained[0].ScoreMax)
		}
	}
	empty, err := o.ExplainRoutingScores(context.Background(), biz.LoadBalancerStrategyCircuitBreaker, "", false, 0, []*ChannelModelsCandidate{candidate}, now)
	require.NoError(t, err)
	require.Equal(t, empty[0].Score, empty[0].ScoreMax)
	require.Equal(t, cbStrategy.maxScore*.5, routingPart(t, empty[0], "circuit-breaker").Value)
}

func TestExplainRoutingScores_OpenBreakerHasNoJitter(t *testing.T) {
	ctx := context.Background()
	breaker := biz.NewModelCircuitBreaker()
	for range breaker.GetPolicy(ctx).OpenThreshold {
		breaker.RecordError(ctx, 1, "model", false)
	}
	before := breaker.GetModelCircuitBreakerStats(ctx, 1, "model")
	native := NewModelAwareCircuitBreakerStrategy(breaker)
	o := &ChatCompletionOrchestrator{circuitBreakerLoadBalancer: NewLoadBalancer(nil, nil, native)}
	candidate := routingScoreCandidate(1, 0, 50)
	scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyCircuitBreaker, "model", false, 0, []*ChannelModelsCandidate{candidate}, time.Now())
	require.NoError(t, err)
	require.Zero(t, scores[0].Score)
	require.Equal(t, scores[0].Score, scores[0].ScoreMax)
	require.Equal(t, "hard-unavailable", scores[0].Health)
	require.Equal(t, native.Score(contextWithRequestedModel(ctx, "model"), candidate.Channel), scores[0].Score)
	after := breaker.GetModelCircuitBreakerStats(ctx, 1, "model")
	require.Equal(t, before.State, after.State)
	require.Equal(t, before.ConsecutiveFailures, after.ConsecutiveFailures)
	require.Equal(t, before.NextProbeAt, after.NextProbeAt)
}

func TestExplainRoutingScores_RequiresLiveNativeLoadBalancer(t *testing.T) {
	_, err := (&ChatCompletionOrchestrator{}).ExplainRoutingScores(context.Background(), biz.LoadBalancerStrategyAdaptive, "model", false, 0, nil, time.Now())
	require.ErrorContains(t, err, "no live load balancer")
}
