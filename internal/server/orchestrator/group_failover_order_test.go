package orchestrator

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/providerquotastatus"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

func failoverOrderCandidate(id, priority, weight int, actualModels ...string) *ChannelModelsCandidate {
	models := make([]biz.ChannelModelEntry, 0, len(actualModels))
	for _, actual := range actualModels {
		models = append(models, biz.ChannelModelEntry{ActualModel: actual})
	}
	return &ChannelModelsCandidate{
		Priority: priority,
		Models:   models,
		Channel:  &biz.Channel{Channel: &ent.Channel{ID: id, Name: "ch", OrderingWeight: weight}},
	}
}

func candidateChannelIDs(candidates []*ChannelModelsCandidate) []int {
	ids := make([]int, len(candidates))
	for i, c := range candidates {
		ids[i] = c.Channel.ID
	}
	return ids
}

func explainedChannelIDs(scores []RoutingScore) []int {
	ids := make([]int, len(scores))
	for i, s := range scores {
		ids[i] = s.Candidate.Channel.ID
	}
	return ids
}

func TestGroupFailoverOrdering_DebtDemotesHigherWeightAndMatchesPreviewAndDebug(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	health := &biz.GroupFailoverHealth{}
	// All configured weight differences lose to a cleaner debt tier.
	health.Observe("group-a", 1, "upstream-1", false, now.Add(-2*time.Minute))
	health.Observe("group-a", 1, "upstream-1", false, now.Add(-time.Minute))
	health.Observe("group-a", 2, "upstream-2", false, now.Add(-time.Minute))

	tracker := NewChannelRequestTracker()
	rate := NewRateLimitAwareStrategy(tracker, nil)
	quota := NewQuotaAwareStrategy(nil, &mockQuotaEnforcementSettingsProvider{settings: &biz.QuotaEnforcementSettings{}})
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 3, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover}}
	failover := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy(), rate, quota).WithGroupFailover(health)
	adaptive := NewLoadBalancer(policy, nil, NewWeightStrategy(), rate, quota)
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: failover, adaptiveLoadBalancer: adaptive}

	candidates := []*ChannelModelsCandidate{
		failoverOrderCandidate(1, 0, 100, "upstream-1", "upstream-fallback"),
		failoverOrderCandidate(2, 0, 10000, "upstream-2"),
		failoverOrderCandidate(3, 0, 1, "upstream-3"),
	}

	ctx := contextWithRoutingNow(context.Background(), now)
	for range 20 {
		prod := failover.Sort(ctx, candidates, "group-a", false)
		require.Equal(t, []int{3, 2, 1}, candidateChannelIDs(prod))

		debugCtx := EnableDebugMode(ctx, &DebugOptions{Enabled: true})
		dbg := failover.Sort(debugCtx, candidates, "group-a", false)
		require.Equal(t, []int{3, 2, 1}, candidateChannelIDs(dbg))
	}

	explained, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "group-a", false, 0, candidates, now)
	require.NoError(t, err)
	require.Equal(t, []int{3, 2, 1}, explainedChannelIDs(explained))
	require.Equal(t, float64(0), routingPart(t, explained[0], "group-failover").Value)
	require.Equal(t, float64(2), routingPart(t, explained[1], "group-failover").Value)
	require.Equal(t, float64(4), routingPart(t, explained[2], "group-failover").Value)
	require.False(t, explained[0].Deferred)
	require.True(t, explained[1].Deferred)
	require.True(t, explained[2].Deferred)
	require.Equal(t, "group-deferred", explained[2].Health)
	// group-failover is an ordering indicator and must not alter native Score/ScoreMax.
	require.InDelta(t, 101.0, explained[0].Score, 1e-10)
	require.InDelta(t, 101.5, explained[0].ScoreMax, 1e-10)
	require.InDelta(t, 10100.0, explained[1].Score, 1e-10)
	require.InDelta(t, 200.0, explained[2].Score, 1e-10)

	ranges := routingRankRanges(explained, candidates, nil, failover, 2)
	require.Equal(t, []routingRankRange{
		{Min: 1, Max: 1, TopKStatus: "within"},
		{Min: 2, Max: 2, TopKStatus: "within"},
		{Min: 3, Max: 3, TopKStatus: "outside"},
	}, ranges)

	// Other strategies must not consume failover debt.
	adaptiveScores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyAdaptive, "group-a", false, 0, candidates, now)
	require.NoError(t, err)
	require.Equal(t, []int{2, 1, 3}, explainedChannelIDs(adaptiveScores))
	for _, part := range adaptiveScores[0].Parts {
		require.NotEqual(t, "group-failover", part.ID)
	}
}

func TestGroupFailoverOrdering_HardLimitsPriorityStickyTopKAndEqualDebtTies(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	health := &biz.GroupFailoverHealth{}
	// Hard rate/quota limits outrank debt, even when their sum is positive due to
	// unusually large configured weights. Equal debt keeps weight/jitter ties.
	health.Observe("group-a", 1, "m1", false, now)
	health.Observe("group-a", 4, "m4", false, now)
	health.Observe("group-a", 5, "m5", false, now)
	health.Observe("group-a", 6, "m6", false, now)

	tracker := NewChannelRequestTracker()
	tracker.SetCooldown(2, now.AddDate(100, 0, 0))
	tracker.SetCooldown(6, now.AddDate(100, 0, 0))
	rate := NewRateLimitAwareStrategy(tracker, nil)
	quota := NewQuotaAwareStrategy(&mockQuotaStatusProvider{
		statuses: map[int]*biz.QuotaChannelStatus{
			3: {Status: providerquotastatus.StatusExhausted, Ready: true},
		},
	}, &mockQuotaEnforcementSettingsProvider{
		settings: &biz.QuotaEnforcementSettings{Enabled: true, Mode: biz.QuotaEnforcementModeDePrioritize},
	})
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 2, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: biz.TraceStickyPreferPreviousChannel}}
	failover := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy(), rate, quota).WithGroupFailover(health)
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: failover}

	candidates := []*ChannelModelsCandidate{
		failoverOrderCandidate(2, 0, 10000, "m2"),
		failoverOrderCandidate(3, 0, 10000, "m3"),
		failoverOrderCandidate(4, 0, 50, "m4"),
		failoverOrderCandidate(5, 0, 50, "m5"),
		failoverOrderCandidate(1, 0, 100, "m1"),
		failoverOrderCandidate(6, 1, 100, "m6"),
	}

	ctx := contextWithRoutingNow(context.Background(), now)
	explained, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "group-a", false, 0, candidates, now)
	require.NoError(t, err)
	// Both limited channels come after all available peers. Channel 3 still has
	// rate headroom; channel 2 is cooling down, so their native scores do not tie.
	require.Equal(t, []int{1, 4, 5, 3, 2, 6}, explainedChannelIDs(explained))
	require.Equal(t, "hard-unavailable", explained[3].Health)
	require.Equal(t, "hard-unavailable", explained[4].Health)

	// Equal debt preserves weight (ch1 > ch4,ch5) and jitter tie range (ch4 <-> ch5).
	ranges := routingRankRanges(explained, candidates, nil, failover, 3)
	require.Equal(t, routingRankRange{Min: 1, Max: 1, TopKStatus: "within"}, ranges[0])
	require.Equal(t, routingRankRange{Min: 2, Max: 3, TopKStatus: "within"}, ranges[1])
	require.Equal(t, routingRankRange{Min: 2, Max: 3, TopKStatus: "within"}, ranges[2])
	require.Equal(t, routingRankRange{Min: 4, Max: 4, TopKStatus: "outside"}, ranges[3])
	require.Equal(t, routingRankRange{Min: 5, Max: 5, TopKStatus: "outside"}, ranges[4])
	require.Equal(t, routingRankRange{Min: 6, Max: 6, TopKStatus: "outside"}, ranges[5])

	// Retry-disabled Top-K still applies the tiers before truncation.
	top1Policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: false, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover}}
	failoverTop1 := NewLoadBalancer(top1Policy, nil, NewWeightStrategy(), NewRandomStrategy(), rate, quota).WithGroupFailover(health)
	for range 20 {
		selected := failoverTop1.Sort(ctx, candidates[:5], "group-a", false)
		require.Equal(t, []int{1}, candidateChannelIDs(selected))
	}

	// Real selector respects association priority first. A cooling/indebted sticky
	// channel yields to normal healthy ranking rather than bypassing health.
	selector := WithTraceStickyLoadBalancedSelector(
		&staticChannelSelector{candidates: candidates},
		failover,
		policy,
		&fakePreviousChannelProvider{traceChannelIDs: map[int]int{10: 6}},
	)
	noTraceSelected, err := selector.Select(ctx, &llm.Request{Model: "group-a"})
	require.NoError(t, err)
	require.Len(t, noTraceSelected, 3)
	require.Equal(t, 1, noTraceSelected[0].Channel.ID)
	require.ElementsMatch(t, []int{4, 5}, []int{noTraceSelected[1].Channel.ID, noTraceSelected[2].Channel.ID})

	traceCtx := contexts.WithTrace(ctx, &ent.Trace{ID: 10})
	coolingStickySelected, err := selector.Select(traceCtx, &llm.Request{Model: "group-a"})
	require.NoError(t, err)
	require.Len(t, coolingStickySelected, 3)
	require.Equal(t, 1, coolingStickySelected[0].Channel.ID)
	require.False(t, coolingStickySelected[0].TraceSticky)
	require.ElementsMatch(t, []int{4, 5}, []int{coolingStickySelected[1].Channel.ID, coolingStickySelected[2].Channel.ID})

	// A healthy sticky channel at lower priority still keeps trace affinity.
	healthyLower := failoverOrderCandidate(7, 1, 100, "m7")
	withHealthyLower := append(append([]*ChannelModelsCandidate{}, candidates...), healthyLower)
	healthyStickySelector := WithTraceStickyLoadBalancedSelector(
		&staticChannelSelector{candidates: withHealthyLower},
		failover,
		policy,
		&fakePreviousChannelProvider{traceChannelIDs: map[int]int{10: 7}},
	)
	stickySelected, err := healthyStickySelector.Select(traceCtx, &llm.Request{Model: "group-a"})
	require.NoError(t, err)
	require.Len(t, stickySelected, 3)
	require.Equal(t, 7, stickySelected[0].Channel.ID)
	require.True(t, stickySelected[0].TraceSticky)
	require.Equal(t, 1, stickySelected[1].Channel.ID)
	require.Contains(t, []int{4, 5}, stickySelected[2].Channel.ID)

	sticky, remaining := extractStickyCandidate(candidates, 6)
	stickyScores := orderRoutingStickyScores(explained, sticky, remaining)
	stickyRanges := routingRankRanges(stickyScores, candidates, sticky, failover, 3)
	require.Equal(t, routingRankRange{Min: 1, Max: 1, TopKStatus: "within"}, stickyRanges[0])
	require.Equal(t, routingRankRange{Min: 2, Max: 2, TopKStatus: "within"}, stickyRanges[1])
	require.Equal(t, routingRankRange{Min: 3, Max: 4, TopKStatus: "possible"}, stickyRanges[2])
	require.Equal(t, routingRankRange{Min: 3, Max: 4, TopKStatus: "possible"}, stickyRanges[3])
}

func TestGroupFailoverOrdering_HardConcurrencyAndEqualDebtHeadroom(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	health := &biz.GroupFailoverHealth{}
	input := []*ChannelModelsCandidate{
		failoverOrderCandidate(1, 0, 10000, "model"),
		failoverOrderCandidate(2, 0, 50, "model"),
		failoverOrderCandidate(3, 0, 50, "model"),
	}
	for _, candidate := range input {
		candidate.Channel.Settings = &objects.ChannelSettings{RateLimit: &objects.ChannelRateLimit{
			MaxConcurrent: lo.ToPtr(int64(2)), QueueSize: lo.ToPtr(int64(1)),
		}}
	}
	health.Observe("group", 2, "model", false, now)
	health.Observe("group", 3, "model", false, now)
	manager := NewChannelLimiterManager()
	full := manager.GetOrCreate(input[0].Channel)
	full.inFlight = 2
	full.waiters.PushBack(&slotReq{ch: make(chan struct{})})
	manager.GetOrCreate(input[1].Channel).inFlight = 1
	manager.GetOrCreate(input[2].Channel)
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 2}}
	lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy(), NewRateLimitAwareStrategy(NewChannelRequestTracker(), manager)).WithGroupFailover(health)
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
	ctx := contextWithRoutingNow(context.Background(), now)
	scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "group", false, 0, input, now)
	require.NoError(t, err)
	require.Equal(t, []int{3, 2, 1}, explainedChannelIDs(scores))
	require.Equal(t, "hard-unavailable", scores[2].Health)
	ranges := routingRankRanges(scores, input, nil, lb, 1)
	require.Equal(t, []routingRankRange{{1, 1, "within"}, {2, 2, "outside"}, {3, 3, "outside"}}, ranges)
	for _, debug := range []bool{false, true} {
		lb.debug = debug
		require.Equal(t, []int{3, 2, 1}, candidateChannelIDs(lb.Sort(ctx, input, "group", false)))
	}
}

func TestGroupFailoverOrdering_TenFailedRoutesRotateBeforeWeights(t *testing.T) {
	const group, model = "any", "upstream"
	at := time.Unix(1800000000, 0)
	h := &biz.GroupFailoverHealth{}
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 2, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover}}
	lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
	var input []*ChannelModelsCandidate
	for id := 10; id > 0; id-- {
		// Later failures would win by weight; the first two also overlap in jitter.
		input = append(input, failoverOrderCandidate(id, 0, max(2, id)*10, model))
	}
	check := func(want []int) {
		t.Helper()
		ctx := contextWithRoutingNow(t.Context(), at)
		for _, debug := range []bool{false, true} {
			lb.debug = debug
			require.Equal(t, want[:3], candidateChannelIDs(lb.Sort(ctx, input, group, false)))
		}
		scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, group, false, 0, input, at)
		require.NoError(t, err)
		require.Equal(t, want, explainedChannelIDs(scores))
		for i, rank := range routingRankRanges(scores, input, nil, lb, 3) {
			require.Equal(t, i+1, rank.Min)
			require.Equal(t, i+1, rank.Max)
		}
	}
	for range 4 {
		for id := 1; id <= 10; id++ {
			at = at.Add(time.Second)
			h.Observe(group, id, model, false, at)
		}
		check([]int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	}
	at = at.Add(time.Second)
	h.Observe(group, 1, model, false, at)
	check([]int{2, 3, 4, 5, 6, 7, 8, 9, 10, 1})
	// All alternatives have higher debt. Their FIFO order must survive the win.
	h.RecoverAttempt("gpt", 10, model, at, at)
	check([]int{10, 2, 3, 4, 5, 6, 7, 8, 9, 1})
	h.Observe(group, 10, model, true, at)
	require.Equal(t, 5, h.Debt(group, 10, model, at))
	check([]int{10, 2, 3, 4, 5, 6, 7, 8, 9, 1})
	at = at.Add(80 * time.Minute)
	ctx := contextWithRoutingNow(t.Context(), at)
	require.Equal(t, []int{10, 9, 8}, candidateChannelIDs(lb.Sort(ctx, input, group, false)))
}

func TestGroupFailoverOrdering_LowerDebtWinsBeforeTopK(t *testing.T) {
	at := time.Unix(1800000000, 0)
	for _, replay := range []bool{false, true} {
		h := &biz.GroupFailoverHealth{}
		policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 1}}
		lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
		o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
		var routes []*ChannelModelsCandidate
		for id := 1; id <= 8; id++ {
			routes = append(routes, failoverOrderCandidate(id, 0, 100-id, "m"))
			if id == 2 || id == 4 || id == 6 {
				continue
			}
			when := at.Add(-10*time.Minute + time.Duration(id)*time.Millisecond)
			if id == 3 {
				h.Observe("any", id, "m", false, at)
				continue
			}
			h.Observe("any", id, "m", false, when)
			if id != 8 || replay {
				h.Observe("any", id, "m", false, when)
			}
		}
		now := at.Add(time.Second)
		if replay {
			h.RecoverAttempt("any", 8, "m", now, now)
		}
		ctx := contextWithRoutingNow(t.Context(), now)
		scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "any", false, 0, routes, now)
		require.NoError(t, err)
		var levels []int
		for _, s := range scores {
			if debt := int(routingPart(t, s, "group-failover").Value); debt > 0 {
				levels = append(levels, debt)
			}
		}
		require.Equal(t, []int{1, 2, 3, 3, 3}, levels)
		for _, debug := range []bool{false, true} {
			lb.debug = debug
			full := candidateChannelIDs(lb.sort(ctx, routes, "any", false, false, true))
			require.Equal(t, explainedChannelIDs(scores), full)
			require.Equal(t, full[:2], candidateChannelIDs(lb.Sort(ctx, routes, "any", false)))
			require.Less(t, slices.Index(full, 8), slices.Index(full, 1))
		}
	}
}

func TestGroupFailoverOrdering_AdjacentWinsAndGradualReentry(t *testing.T) {
	const group, actual = "any", "upstream"
	for _, weight := range []int{5, 95} {
		t.Run(strconv.Itoa(weight), func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			h := &biz.GroupFailoverHealth{}
			policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 9}}
			lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
			o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
			var input []*ChannelModelsCandidate
			for id := 1; id <= 10; id++ {
				input = append(input, failoverOrderCandidate(id, 0, weight, actual))
				now = now.Add(time.Second)
				h.Observe(group, id, actual, false, now)
			}
			check := func(want ...int) {
				t.Helper()
				ctx := contextWithRoutingNow(t.Context(), now)
				scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, group, false, 0, input, now)
				require.NoError(t, err)
				require.Equal(t, want, explainedChannelIDs(scores))
				for i, r := range routingRankRanges(scores, input, nil, lb, 3) {
					require.Equal(t, i+1, r.Min)
					require.Equal(t, r.Min, r.Max)
				}
				for _, debug := range []bool{false, true} {
					lb.debug = debug
					require.Equal(t, want, candidateChannelIDs(lb.SortWithoutTracking(ctx, input, group, false)))
				}
			}
			check(1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
			h.RecoverAttempt("gpt", 9, actual, now, now)
			h.RecoverAttempt("ds", 10, actual, now, now)
			check(9, 10, 1, 2, 3, 4, 5, 6, 7, 8)
			// The second peer reply clears debt and restores session stickiness.
			h.RecoverAttempt("gpt", 10, actual, now, now)
			require.Zero(t, h.Debt(group, 10, actual, now))
			require.True(t, lb.StickyCandidateHealthy(contextWithRoutingNow(t.Context(), now), input[9], group, false))
			check(10, 9, 1, 2, 3, 4, 5, 6, 7, 8)
			now = now.Add(time.Second)
			h.Observe(group, 10, actual, false, now)
			if weight == 95 {
				check(9, 1, 2, 3, 4, 5, 6, 10, 7, 8)
			} else {
				check(9, 1, 2, 3, 4, 5, 6, 7, 8, 10)
			}
			h.RecoverAttempt("ds", 10, actual, now.Add(-time.Second), now)
			require.Equal(t, 2, h.Debt(group, 10, actual, now))
			now = now.Add(20 * time.Minute)
			require.True(t, lb.StickyCandidateHealthy(contextWithRoutingNow(t.Context(), now), input[9], group, false))
		})
	}
}

// The primary's base rank is one. A single ordinary failure must neither
// keep it pinned there nor throw it behind all nine healthy alternatives.
func TestGroupFailoverOrdering_ProgressiveLossAndRecoveryAgainstHealthyPeers(t *testing.T) {
	const group, model = "any", "upstream"
	start := time.Unix(1800000000, 0)
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 9}}
	var routes []*ChannelModelsCandidate
	for id := 1; id <= 10; id++ {
		routes = append(routes, failoverOrderCandidate(id, 0, 105-id*10, model))
	}
	for _, tc := range []struct {
		name  string
		steps string
		want  []int
	}{
		{"failure run and independent age", "FFFFaaaaaaaa", []int{3, 6, 8, 10, 9, 8, 7, 6, 4, 3, 2, 1}},
		{"peer wins never teleport", "FFFFpppppppp", []int{3, 6, 8, 10, 9, 8, 7, 6, 4, 3, 2, 1}},
		{"local wins repay at most three places", "FFFFwwww", []int{3, 6, 8, 10, 8, 6, 3, 1}},
		{"slip after recovery starts here", "FFFFwwwwFw", []int{3, 6, 8, 10, 8, 6, 3, 1, 3, 1}},
		{"mixed failures and local success", "FwFwFw", []int{3, 1, 3, 1, 3, 1}},
		{"independent time and peer evidence", "FFpap", []int{3, 6, 4, 3, 2}},
		{"single relapse still ages smoothly", "FwFa", []int{3, 1, 3, 2}},
		{"deeper relapse resets and ages cleanly", "FwFFFaaaaaa", []int{3, 1, 3, 6, 8, 7, 6, 4, 3, 2, 1}},
		{"partial recovery relapse ages cleanly", "FFFFwwFaaaaaa", []int{3, 6, 8, 10, 8, 6, 8, 7, 6, 4, 3, 2, 1}},
		{"double relapse after recovery ages cleanly", "FFFFwwwFFaaaaaa", []int{3, 6, 8, 10, 8, 6, 3, 6, 8, 7, 6, 4, 3, 2, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := start
			h := &biz.GroupFailoverHealth{}
			lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
			o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
			for i, event := range tc.steps {
				switch event {
				case 'F':
					h.Observe(group, 1, model, false, at)
				case 'w':
					h.Observe(group, 1, model, true, at)
				case 'p':
					h.RecoverAttempt("gpt", 1, model, at, at)
				case 'a':
					at = at.Add(10 * time.Minute)
				}
				ctx := contextWithRoutingNow(t.Context(), at)
				scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, group, false, 0, routes, at)
				require.NoError(t, err)
				ids := explainedChannelIDs(scores)
				require.Equal(t, tc.want[i], slices.Index(ids, 1)+1, tc.steps[:i+1])
				require.Equal(t, 95, routes[0].Channel.OrderingWeight)
				for _, debug := range []bool{false, true} {
					lb.debug = debug
					require.Equal(t, ids, candidateChannelIDs(lb.SortWithoutTracking(ctx, routes, group, false)))
				}
				at = at.Add(time.Second)
			}
		})
	}
}

func TestGroupFailoverOrdering_EveryRouteGetsAChanceAndScopeStaysLocal(t *testing.T) {
	for _, size := range []int{1, 2, 3, 5, 10, 40} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			h := &biz.GroupFailoverHealth{}
			at := time.Unix(1800000000, 0)
			policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 2}}
			lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
			var routes []*ChannelModelsCandidate
			for id := 1; id <= size; id++ {
				routes = append(routes, failoverOrderCandidate(id, 0, 101-id, "m"))
			}
			for turn := 0; turn < 6*size; turn++ {
				ctx := contextWithRoutingNow(t.Context(), at)
				winner := lb.SortWithoutTracking(ctx, routes, "any", true)[0].Channel.ID
				require.Equal(t, turn%size+1, winner, "turn %d", turn)
				h.Observe("any", winner, "m", false, at)
				at = at.Add(time.Millisecond)
			}
			ctx := contextWithRoutingNow(t.Context(), at)
			require.Equal(t, 1, lb.Sort(ctx, routes, "gpt", true)[0].Channel.ID)
			if size >= 5 {
				h.RecoverAttempt("gpt", size, "m", at, at)
				full := candidateChannelIDs(lb.sort(ctx, routes, "any", true, false, true))
				for range 10 {
					short := lb.SortWithoutTracking(ctx, routes[size-3:], "any", true)
					require.ElementsMatch(t, []int{size - 2, size - 1, size}, candidateChannelIDs(short))
				}
				require.Equal(t, full, candidateChannelIDs(lb.sort(ctx, routes, "any", true, false, true)))
				require.Equal(t, full[:3], candidateChannelIDs(lb.Sort(ctx, routes, "any", true)))
			}
		})
	}
}

func TestGroupFailoverOrdering_RelapseQueueOrderAgedPeerStepAndExchange(t *testing.T) {
	const group, actual = "any", "upstream"
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 9}}

	t.Run("deepening relapse yields behind less impaired failed peers", func(t *testing.T) {
		now := time.Unix(1800000000, 0)
		h := &biz.GroupFailoverHealth{}
		lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
		o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
		var routes []*ChannelModelsCandidate
		for id := 1; id <= 10; id++ {
			routes = append(routes, failoverOrderCandidate(id, 0, 105-id*10, actual))
			now = now.Add(time.Second)
			h.Observe(group, id, actual, false, now)
		}
		now = now.Add(time.Second)
		h.Observe(group, 1, actual, true, now)
		now = now.Add(time.Second)
		h.Observe(group, 1, actual, false, now)
		now = now.Add(time.Second)
		h.Observe(group, 2, actual, false, now)
		now = now.Add(time.Second)
		h.Observe(group, 3, actual, false, now)
		now = now.Add(time.Second)
		h.Observe(group, 1, actual, false, now)
		want := []int{4, 5, 6, 7, 8, 9, 10, 2, 3, 1}
		ctx := contextWithRoutingNow(t.Context(), now)
		scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, group, false, 0, routes, now)
		require.NoError(t, err)
		require.Equal(t, want, explainedChannelIDs(scores))
		for _, debug := range []bool{false, true} {
			lb.debug = debug
			require.Equal(t, want, candidateChannelIDs(lb.SortWithoutTracking(ctx, routes, group, false)))
		}
	})

	t.Run("aged relapse clears ahead of peers still in debt", func(t *testing.T) {
		now := time.Unix(1800000000, 0)
		h := &biz.GroupFailoverHealth{}
		lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
		o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
		var routes []*ChannelModelsCandidate
		for id := 1; id <= 10; id++ {
			routes = append(routes, failoverOrderCandidate(id, 0, 5, actual))
		}
		for id := 1; id <= 9; id++ {
			for range 3 {
				now = now.Add(time.Second)
				h.Observe(group, id, actual, false, now)
			}
		}
		for range 3 {
			now = now.Add(time.Second)
			h.Observe(group, 10, actual, false, now)
		}
		now = now.Add(time.Second)
		h.Observe(group, 10, actual, true, now)
		now = now.Add(time.Second)
		h.Observe(group, 10, actual, true, now)
		now = now.Add(time.Second)
		h.Observe(group, 10, actual, false, now)
		now = now.Add(time.Second)
		h.Observe(group, 10, actual, false, now)
		now = now.Add(50 * time.Minute)
		h.RecoverAttempt("gpt", 10, actual, now, now)
		want := []int{10, 1, 2, 3, 4, 5, 6, 7, 8, 9}
		ctx := contextWithRoutingNow(t.Context(), now)
		scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, group, false, 0, routes, now)
		require.NoError(t, err)
		require.Equal(t, want, explainedChannelIDs(scores))
		require.Equal(t, want, candidateChannelIDs(lb.SortWithoutTracking(ctx, routes, group, false)))
	})

	t.Run("local exchange recovery moves local rank without touching peers", func(t *testing.T) {
		now := time.Unix(1800000000, 0)
		h := &biz.GroupFailoverHealth{}
		lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
		o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
		var routes []*ChannelModelsCandidate
		for id := 1; id <= 10; id++ {
			routes = append(routes, failoverOrderCandidate(id, 0, 105-id*10, actual))
		}
		for range 4 {
			h.Observe(group, 1, actual, false, now)
			h.Observe("gpt", 1, actual, false, now)
		}
		now = now.Add(time.Second)
		h.RecoverExchange(group, 1, actual, now, now)
		ctx := contextWithRoutingNow(t.Context(), now)
		anyScores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, group, false, 0, routes, now)
		require.NoError(t, err)
		gptScores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "gpt", false, 0, routes, now)
		require.NoError(t, err)
		require.Equal(t, 8, slices.Index(explainedChannelIDs(anyScores), 1)+1)
		require.Equal(t, 10, slices.Index(explainedChannelIDs(gptScores), 1)+1)
		require.Equal(t, explainedChannelIDs(anyScores), candidateChannelIDs(lb.SortWithoutTracking(ctx, routes, group, false)))
	})
}

func TestGroupFailoverOrdering_ScopingRecoveryNilStoreAndFirstModelKey(t *testing.T) {

	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	health := &biz.GroupFailoverHealth{}
	// Debt recorded on (group-a, ch1, model-primary) and (group-a, ch2, model-secondary).
	// ch1 dispatches model-primary first; ch2 dispatches model-primary first and model-secondary only on retry.
	health.Observe("group-a", 1, "model-primary", false, now)
	health.Observe("group-a", 2, "model-secondary", false, now)
	health.Observe("group-b", 2, "model-primary", false, now)

	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 2, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover}}
	failover := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(health)
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: failover}

	candidates := []*ChannelModelsCandidate{
		failoverOrderCandidate(1, 0, 100, "model-primary", "model-secondary"),
		failoverOrderCandidate(2, 0, 10, "model-primary", "model-secondary"),
	}

	ctx := contextWithRoutingNow(context.Background(), now)
	// In group-a, only ch1 has debt on its first effective model; ch2's debt is on model-secondary and group-b.
	require.Equal(t, []int{2, 1}, candidateChannelIDs(failover.Sort(ctx, candidates, "group-a", false)))
	explainedA, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "group-a", false, 0, candidates, now)
	require.NoError(t, err)
	require.Equal(t, []int{2, 1}, explainedChannelIDs(explainedA))
	require.Equal(t, float64(0), routingPart(t, explainedA[0], "group-failover").Value)
	require.Equal(t, float64(2), routingPart(t, explainedA[1], "group-failover").Value)

	// In group-b, ch2 has debt while ch1 is clean; groups are never conflated.
	require.Equal(t, []int{1, 2}, candidateChannelIDs(failover.Sort(ctx, candidates, "group-b", false)))

	// Recovery restores ch1 to base tier (no bonus above 0), so its weight 100 leads again.
	health.Observe("group-a", 1, "model-primary", true, now.Add(time.Second))
	health.Observe("group-a", 1, "model-primary", true, now.Add(2*time.Second))
	recoveredAt := now.Add(3 * time.Second)
	recoveredCtx := contextWithRoutingNow(context.Background(), recoveredAt)
	require.Equal(t, []int{1, 2}, candidateChannelIDs(failover.Sort(recoveredCtx, candidates, "group-a", false)))
	explainedRecovered, err := o.ExplainRoutingScores(recoveredCtx, biz.LoadBalancerStrategyFailover, "group-a", false, 0, candidates, recoveredAt)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, explainedChannelIDs(explainedRecovered))
	require.Equal(t, float64(0), routingPart(t, explainedRecovered[0], "group-failover").Value)
	require.Equal(t, float64(0), routingPart(t, explainedRecovered[1], "group-failover").Value)

	// Aging recovery at capturedAt works consistently across real selector and preview.
	health.Observe("group-a", 1, "model-primary", false, recoveredAt)
	agedAt := recoveredAt.Add(20 * time.Minute)
	agedCtx := contextWithRoutingNow(context.Background(), agedAt)
	require.Equal(t, []int{1, 2}, candidateChannelIDs(failover.Sort(agedCtx, candidates, "group-a", false)))
	explainedAged, err := o.ExplainRoutingScores(agedCtx, biz.LoadBalancerStrategyFailover, "group-a", false, 0, candidates, agedAt)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, explainedChannelIDs(explainedAged))

	// Nil GroupFailoverHealth store is safe and preserves configured weight order.
	nilFailover := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(nil)
	nilOrch := &ChatCompletionOrchestrator{failoverLoadBalancer: nilFailover}
	require.Equal(t, []int{1, 2}, candidateChannelIDs(nilFailover.Sort(ctx, candidates, "group-a", false)))
	explainedNil, err := nilOrch.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "group-a", false, 0, candidates, now)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, explainedChannelIDs(explainedNil))
	require.Equal(t, float64(0), routingPart(t, explainedNil[0], "group-failover").Value)
}

func TestGroupFailoverOrdering_FreshLossAfterRecoveryJoinsFailedTail(t *testing.T) {
	now := time.Unix(1800000000, 0)
	health := &biz.GroupFailoverHealth{}
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 3}}
	lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(health)
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
	var routes []*ChannelModelsCandidate
	for id := 1; id <= 4; id++ {
		routes = append(routes, failoverOrderCandidate(id, 0, 100-id*10, "m"))
		now = now.Add(time.Second)
		health.Observe("any", id, "m", false, now)
	}
	now = now.Add(time.Second)
	health.Observe("any", 1, "m", true, now)
	require.Zero(t, health.Debt("any", 1, "m", now))
	now = now.Add(time.Second)
	health.Observe("any", 1, "m", false, now)
	ctx := contextWithRoutingNow(t.Context(), now)
	want := []int{2, 3, 4, 1}
	for _, debug := range []bool{false, true} {
		lb.debug = debug
		require.Equal(t, want, candidateChannelIDs(lb.SortWithoutTracking(ctx, routes, "any", false)))
	}
	scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "any", false, 0, routes, now)
	require.NoError(t, err)
	require.Equal(t, want, explainedChannelIDs(scores))
	for i, rank := range routingRankRanges(scores, routes, nil, lb, len(routes)) {
		require.Equal(t, i+1, rank.Min)
		require.Equal(t, i+1, rank.Max)
	}
}

func TestGroupFailoverOrdering_InterleavedLossesAndReturns(t *testing.T) {
	for _, tc := range []struct {
		name  string
		size  int
		steps string // A..H fail, a..h win in this group; 1..8 win in a peer group
		ties  bool
	}{
		{"relapse precedes later failure", 2, "A11AB", false},
		{"later failures cannot bury recovered primary", 8, "AAaaBCDEFGH", false},
		{"returning peer cannot split a healthy tie", 3, "B22A11", true},
		{"win after a full journal", 2, "A" + strings.Repeat("aA", 32) + "a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &biz.GroupFailoverHealth{}
			now := time.Unix(1800000000, 0)
			policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 9}}
			lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
			o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
			var routes []*ChannelModelsCandidate
			for id := 1; id <= tc.size; id++ {
				weight := 105 - id*10
				if tc.ties {
					weight = 90
				}
				routes = append(routes, failoverOrderCandidate(id, 0, weight, "m"))
			}
			for _, event := range tc.steps {
				now = now.Add(time.Second)
				switch {
				case event >= 'a':
					h.Observe("any", int(event-'a')+1, "m", true, now)
				case event >= 'A':
					h.Observe("any", int(event-'A')+1, "m", false, now)
				default:
					h.RecoverAttempt("gpt", int(event-'0'), "m", now, now)
				}
			}
			ctx := contextWithRoutingNow(t.Context(), now)
			scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "any", false, 0, routes, now)
			require.NoError(t, err)
			if tc.ties {
				for i, rank := range routingRankRanges(scores, routes, nil, lb, tc.size) {
					require.Equal(t, routingRankRange{Min: 1, Max: tc.size, TopKStatus: "within"}, rank)
					require.Equal(t, "healthy", scores[i].Health)
				}
				return
			}
			require.Equal(t, 1, scores[0].Candidate.Channel.ID)
			for _, debug := range []bool{false, true} {
				lb.debug = debug
				require.Equal(t, 1, lb.SortWithoutTracking(ctx, routes, "any", false)[0].Channel.ID)
			}
		})
	}
}

func TestGroupFailoverOrdering_ZeroDebtSingletonAndStickyPreview(t *testing.T) {
	now := time.Unix(1800000000, 0)
	h := &biz.GroupFailoverHealth{}
	h.Observe("any", 1, "m", false, now)
	h.Observe("any", 1, "m", true, now.Add(time.Second))
	lb := NewLoadBalancer(nil, nil, NewWeightStrategy()).WithGroupFailover(h)
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
	a, b := failoverOrderCandidate(1, 0, 90, "m"), failoverOrderCandidate(2, 1, 50, "m")
	for _, in := range [][]*ChannelModelsCandidate{{a}, {a, b}, {b, a}} {
		var sticky *ChannelModelsCandidate
		if in[0] == b {
			sticky = a
		}
		scores, err := o.explainRoutingScores(t.Context(), biz.LoadBalancerStrategyFailover, "any", false, 0, in, now.Add(2*time.Second), sticky)
		require.NoError(t, err)
		require.Equal(t, a.Channel.ID, scores[0].Candidate.Channel.ID)
		require.Equal(t, "healthy", scores[0].Health)
		require.False(t, scores[0].Deferred)
	}
}

func TestGroupFailoverOrdering_EqualWeightRecoveredRejoinsPrimaryBandAndSticky(t *testing.T) {
	const group, actual = "any", "upstream"
	now := time.Unix(1800000000, 0)
	h := &biz.GroupFailoverHealth{}
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 5}}
	lb := NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy()).WithGroupFailover(h)
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}

	var peers []*ChannelModelsCandidate
	for id := 1; id <= 5; id++ {
		peers = append(peers, failoverOrderCandidate(id, 0, 85, actual))
	}

	// Peer 5 fails once: it demotes behind its equal-weight peers and yields stickiness.
	h.Observe(group, 5, actual, false, now)
	ctx := contextWithRoutingNow(t.Context(), now)
	require.False(t, lb.StickyCandidateHealthy(ctx, peers[4], group, false))
	scores, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, group, false, 0, peers, now)
	require.NoError(t, err)
	require.Equal(t, 5, scores[4].Candidate.Channel.ID)
	require.Equal(t, "group-deferred", scores[4].Health)
	require.True(t, scores[4].Deferred)
	ranges := routingRankRanges(scores, peers, nil, lb, 5)
	require.Equal(t, 5, ranges[4].Min)
	require.Equal(t, 5, ranges[4].Max)

	// One local success pays off debt: peer 5 rejoins the equal-weight primary band
	// with healthy status and restored session stickiness, without waiting 20m for Base expiry.
	now = now.Add(time.Second)
	h.Observe(group, 5, actual, true, now)
	ctx = contextWithRoutingNow(t.Context(), now)
	require.Zero(t, h.Debt(group, 5, actual, now))
	require.True(t, lb.StickyCandidateHealthy(ctx, peers[4], group, false))
	scores, err = o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, group, false, 0, peers, now)
	require.NoError(t, err)
	for _, sc := range scores {
		require.Equal(t, "healthy", sc.Health)
		require.False(t, sc.Deferred)
		for _, part := range sc.Parts {
			require.NotEqual(t, "group-recovery", part.ID)
		}
	}
	ranges = routingRankRanges(scores, peers, nil, lb, 5)
	for _, r := range ranges {
		require.Equal(t, 1, r.Min)
		require.Equal(t, 5, r.Max)
	}
}
