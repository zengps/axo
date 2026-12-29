package orchestrator

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/biz/provider_quota"
)

// RoutingScorePart explains a native score contribution or an ordering indicator.
// The group-failover indicator is debt, not part of Score or ScoreMax.
type RoutingScorePart struct {
	ID     string  `json:"id"`
	Value  float64 `json:"value"`
	Detail string  `json:"detail"`
}

// RoutingScore is a read-only explanation of one candidate. Score is the
// deterministic lower bound, including the failover speed contribution. ScoreMax
// is its exclusive upper bound when a native strategy contains jitter. Overlapping
// bounds do not predict the order of a future random draw.
type RoutingScore struct {
	Candidate    *ChannelModelsCandidate `json:"candidate"`
	Score        float64                 `json:"score"`
	ScoreMax     float64                 `json:"score_max"`
	Parts        []RoutingScorePart      `json:"parts"`
	Metrics      *biz.AggregatedMetrics  `json:"metrics"`
	Health       string                  `json:"health"`
	Deferred     bool                    `json:"deferred"`
	Notes        []string                `json:"notes"`
	failoverTier failoverOrderTier
}

type routingMetricsSnapshot struct {
	values map[int]*biz.AggregatedMetrics
	errors map[int]error
}

type routingStrategySnapshot struct {
	strategy LoadBalanceStrategy
	metrics  *routingMetricsSnapshot
	tracker  rateLimitTrackerSnapshot
	limiters map[int]ChannelLimiterSnapshot
	quota    map[int]*biz.QuotaChannelStatus
	settings *biz.QuotaEnforcementSettings
	cbPolicy *biz.ModelCircuitBreakerPolicy
	cb       map[biz.CircuitBreakerOrderKey]*biz.CircuitBreakerSnapshot
}

// ExplainRoutingScores explains the live load balancer, without selecting,
// tracking, probing, clearing cooldowns or creating metrics/breaker state.
// Native strategies use snapshots; scoped debt and speed are read once per
// candidate at capturedAt. This is not a historical or globally atomic snapshot.
// The result contains the entire priority-bucketed fallback list, before sticky
// selection and retry top-K. Quota modality is read from the same context value as
// production (contextWithQuotaLimitType). Prompt tokens are metadata: the native
// scorer uses recorded RPM/TPM, not a prediction of this request's token usage.
func (o *ChatCompletionOrchestrator) ExplainRoutingScores(
	ctx context.Context,
	strategy, model string,
	stream bool,
	promptTokens int,
	candidates []*ChannelModelsCandidate,
	capturedAt time.Time,
) ([]RoutingScore, error) {
	return o.explainRoutingScores(ctx, strategy, model, stream, promptTokens, candidates, capturedAt, nil)
}

func (o *ChatCompletionOrchestrator) explainRoutingScores(ctx context.Context, strategy, model string, stream bool, promptTokens int, candidates []*ChannelModelsCandidate, capturedAt time.Time, sticky *ChannelModelsCandidate) ([]RoutingScore, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var lb *LoadBalancer
	if !validRoutingScoreStrategy(strategy) {
		return nil, fmt.Errorf("unknown routing strategy %q", strategy)
	}
	switch strategy {
	case biz.LoadBalancerStrategyAdaptive:
		lb = o.adaptiveLoadBalancer
	case biz.LoadBalancerStrategyFailover:
		lb = o.failoverLoadBalancer
	case biz.LoadBalancerStrategyCircuitBreaker:
		lb = o.circuitBreakerLoadBalancer
	case biz.LoadBalancerStrategyRoundRobin:
		lb = o.roundRobinLoadBalancer
	default:
		return nil, fmt.Errorf("unknown routing strategy %q", strategy)
	}
	if lb == nil {
		return nil, fmt.Errorf("routing strategy %q has no live load balancer", strategy)
	}
	if capturedAt.IsZero() {
		capturedAt = time.Now()
	}

	channelIDs := make([]int, 0, len(candidates))
	seen := make(map[int]bool, len(candidates))
	for _, candidate := range candidates {
		if candidate == nil || candidate.Channel == nil {
			return nil, fmt.Errorf("routing candidate has no channel")
		}
		if id := candidate.Channel.ID; !seen[id] {
			seen[id] = true
			channelIDs = append(channelIDs, id)
		}
	}

	// Native metric providers are shared by the component strategies. Cache by
	// provider identity so a candidate has one metrics copy across all components.
	metricsByProvider := make(map[ChannelMetricsProvider]*routingMetricsSnapshot)
	captureMetrics := func(provider ChannelMetricsProvider) (*routingMetricsSnapshot, error) {
		if provider == nil {
			return nil, fmt.Errorf("native metrics provider is not initialized")
		}
		if snapshot, ok := metricsByProvider[provider]; ok {
			return snapshot, nil
		}
		snapshot := &routingMetricsSnapshot{errors: make(map[int]error)}
		if reader, ok := provider.(interface {
			ChannelMetricsSnapshots([]int) map[int]*biz.AggregatedMetrics
		}); ok {
			snapshot.values = reader.ChannelMetricsSnapshots(channelIDs)
		} else {
			snapshot.values = make(map[int]*biz.AggregatedMetrics, len(channelIDs))
			for _, id := range channelIDs {
				metrics, err := provider.GetChannelMetrics(ctx, id)
				if metrics != nil {
					snapshot.values[id] = metrics.Clone()
				} else {
					snapshot.values[id] = nil
				}
				if err != nil {
					snapshot.errors[id] = err
				}
			}
		}
		metricsByProvider[provider] = snapshot
		return snapshot, nil
	}

	snapshots := make([]routingStrategySnapshot, 0, len(lb.strategies))
	var reportedMetrics *routingMetricsSnapshot
	for _, native := range lb.strategies {
		snapshot := routingStrategySnapshot{strategy: native}
		var provider ChannelMetricsProvider
		needsMetrics := false
		switch s := native.(type) {
		case *ErrorAwareStrategy:
			provider = s.metricsProvider
			needsMetrics = true
		case *WeightRoundRobinStrategy:
			provider = s.metricsProvider
			needsMetrics = true
		case *RoundRobinStrategy:
			provider = s.metricsProvider
			needsMetrics = true
		case *LatencyAwareStrategy:
			provider = s.metricsProvider
			needsMetrics = true
		case *WeightStrategy, *RandomStrategy:
		case *RateLimitAwareStrategy:
			if s.requestTracker == nil {
				return nil, fmt.Errorf("native rate-limit tracker is not initialized")
			}
			snapshot.tracker = s.requestTracker.snapshot()
			snapshot.limiters = make(map[int]ChannelLimiterSnapshot)
			if s.limiterManager != nil {
				for _, limiter := range s.limiterManager.Snapshot() {
					snapshot.limiters[limiter.ChannelID] = limiter
				}
			}
		case *QuotaAwareStrategy:
			if s.systemService == nil {
				return nil, fmt.Errorf("native quota settings provider is not initialized")
			}
			settings := *s.systemService.QuotaEnforcementSettingsOrDefault(ctx)
			snapshot.settings = &settings
			snapshot.quota = make(map[int]*biz.QuotaChannelStatus, len(channelIDs))
			if settings.Enabled && s.provider != nil {
				for _, id := range channelIDs {
					snapshot.quota[id] = cloneQuotaStatus(s.provider.GetQuotaStatus(ctx, id))
				}
			}
		case *ModelAwareCircuitBreakerStrategy:
			if model != "" {
				reader, ok := s.cbProvider.(interface {
					ModelCircuitBreakerStatsSnapshotsAt(context.Context, []biz.CircuitBreakerOrderKey, time.Time) (map[biz.CircuitBreakerOrderKey]*biz.CircuitBreakerSnapshot, *biz.ModelCircuitBreakerPolicy)
				})
				if !ok {
					return nil, fmt.Errorf("native circuit breaker does not support read-only snapshots")
				}
				keys := make([]biz.CircuitBreakerOrderKey, 0, len(channelIDs))
				for _, id := range channelIDs {
					keys = append(keys, biz.CircuitBreakerOrderKey{ChannelID: id, ModelID: model})
				}
				snapshot.cb, snapshot.cbPolicy = reader.ModelCircuitBreakerStatsSnapshotsAt(ctx, keys, capturedAt)
			}
		default:
			return nil, fmt.Errorf("native strategy %T does not support read-only explanations", native)
		}
		if needsMetrics {
			var err error
			snapshot.metrics, err = captureMetrics(provider)
			if err != nil {
				return nil, err
			}
			if reportedMetrics == nil {
				reportedMetrics = snapshot.metrics
			}
		}
		snapshots = append(snapshots, snapshot)
	}
	var healthMetrics *routingMetricsSnapshot
	if lb.roundRobinHealthFilter != nil {
		var err error
		healthMetrics, err = captureMetrics(lb.roundRobinHealthFilter.metricsProvider)
		if err != nil {
			return nil, err
		}
		if reportedMetrics == nil {
			reportedMetrics = healthMetrics
		}
	}
	if reportedMetrics == nil && o.ChannelService != nil {
		var err error
		reportedMetrics, err = captureMetrics(o.ChannelService)
		if err != nil {
			return nil, err
		}
	}

	limitType := provider_quota.QuotaLimitType(quotaLimitTypeFromContext(ctx))
	explanations := make([]RoutingScore, 0, len(candidates))
	partCount := lb.scorePartCount()
	for _, candidate := range candidates {
		channel := candidate.Channel
		explanation := RoutingScore{Candidate: candidate, Health: "healthy", Parts: make([]RoutingScorePart, 0, partCount)}
		if reportedMetrics != nil {
			explanation.Metrics = reportedMetrics.values[channel.ID]
			if err := reportedMetrics.errors[channel.ID]; err != nil {
				explanation.Notes = append(explanation.Notes, "native metrics read failed; component fallback scores apply: "+err.Error())
			} else if explanation.Metrics == nil {
				explanation.Notes = append(explanation.Notes, "no runtime metrics entry; native zero-history scoring applies")
			}
		}
		for _, snapshot := range snapshots {
			part, jitter, health := snapshot.score(channel, model, stream, limitType, capturedAt)
			explanation.Parts = append(explanation.Parts, part)
			explanation.Score += part.Value
			explanation.ScoreMax += part.Value + jitter
			if healthRank(health) > healthRank(explanation.Health) {
				explanation.Health = health
			}
			if lb.groupFailoverOrdering {
				explanation.failoverTier.addStrategy(snapshot.strategy, part.Value)
			}
		}
		hardUnavailable := explanation.failoverTier.hardUnavailable || isHardUnavailableScore(explanation.Score)
		if lb.groupFailoverOrdering {
			var speedScore float64
			explanation.failoverTier.GroupFailoverSnapshot, speedScore = lb.failoverAdjustments(candidate, model, capturedAt)
			explanation.Score += speedScore
			explanation.failoverTier.stableScore += speedScore
			explanation.ScoreMax += speedScore
			explanation.Parts = append(explanation.Parts,
				RoutingScorePart{ID: "group-failover", Value: float64(explanation.failoverTier.Debt), Detail: "remaining failure penalty; confirmed successes move a limited number of places per reply"},
				RoutingScorePart{ID: groupSpeedScoreID, Value: speedScore, Detail: "sustained slowness on this group and upstream model subtracts at most 12 points from the native score"},
			)
		}
		unhealthy := healthMetrics != nil && healthMetrics.errors[channel.ID] == nil && lb.roundRobinHealthFilter.isUnhealthyAt(healthMetrics.values[channel.ID], capturedAt)
		if healthMetrics != nil {
			explanation.Health = "healthy"
		}
		if hardUnavailable {
			explanation.Health = "hard-unavailable"
		} else if unhealthy {
			explanation.Health = "unhealthy"
		} else if explanation.failoverTier.Base > 0 && (candidate != sticky || explanation.failoverTier.Debt > 0) {
			explanation.Health = "group-deferred"
			steps := explanation.failoverTier.Steps
			if len(steps) != 0 && steps[len(steps)-1].Credit > 0 {
				explanation.Health = "group-recovering"
				explanation.Parts = append(explanation.Parts, RoutingScorePart{ID: "group-recovery", Value: 1, Detail: "gradual re-entry, not score points"})
			}
		}
		explanation.Deferred = explanation.Health != "healthy"
		if explanation.ScoreMax > explanation.Score {
			explanation.Notes = append(explanation.Notes, "native jitter is not drawn; score_max is exclusive and overlapping intervals may reorder")
		}
		if explanation.Deferred && explanation.Health != "group-deferred" && explanation.Health != "group-recovering" {
			explanation.Notes = append(explanation.Notes, "candidate remains in the full fallback list but is deferred by native health/limit ordering")
		}
		if promptTokens > 0 {
			explanation.Notes = append(explanation.Notes, fmt.Sprintf("prompt_tokens=%d is metadata; native TPM scoring uses captured usage", promptTokens))
		}
		explanations = append(explanations, explanation)
	}

	if lb.groupFailoverOrdering {
		pool := explanations
		if sticky != nil && len(pool) != 0 && pool[len(pool)-1].Candidate == sticky {
			pool = pool[:len(pool)-1]
		}
		planFailover(pool, func(row *RoutingScore) (*failoverOrderTier, *biz.Channel, int) {
			return &row.failoverTier, row.Candidate.Channel, row.Candidate.Priority
		})
		for i := range pool {
			if pool[i].failoverTier.recoveredHome && (pool[i].Health == "group-recovering" || pool[i].Health == "group-deferred") {
				pool[i].Health = "healthy"
				pool[i].Deferred = false
				pool[i].Parts = slices.DeleteFunc(pool[i].Parts, func(part RoutingScorePart) bool {
					return part.ID == "group-recovery"
				})
			}
		}
	}
	sort.SliceStable(explanations, func(i, j int) bool {
		left, right := explanations[i], explanations[j]
		if left.Candidate.Priority != right.Candidate.Priority {
			return left.Candidate.Priority < right.Candidate.Priority
		}
		if order := lb.compareFailoverTiers(left.failoverTier, right.failoverTier); order != 0 {
			return order < 0
		}
		return lb.compareScoreAndTie(left.Score, right.Score, left.Candidate.Channel, right.Candidate.Channel, 0, 0) < 0
	})
	if lb.roundRobinHealthFilter != nil {
		reorderRoundRobinHealth(explanations)
	}
	return explanations, nil
}

func (snapshot routingStrategySnapshot) score(channel *biz.Channel, model string, stream bool, limitType provider_quota.QuotaLimitType, now time.Time) (RoutingScorePart, float64, string) {
	part := RoutingScorePart{}
	health := "healthy"
	var jitter float64
	var metrics *biz.AggregatedMetrics
	var metricsError error
	if snapshot.metrics != nil {
		metrics = snapshot.metrics.values[channel.ID]
		metricsError = snapshot.metrics.errors[channel.ID]
	}
	switch s := snapshot.strategy.(type) {
	case *ErrorAwareStrategy:
		part.ID, part.Detail = "error-aware", "native recent-error decay"
		part.Value = s.scoreMetricsAt(metrics, metricsError, now)
	case *WeightRoundRobinStrategy:
		part.ID, part.Detail = "weight-round-robin", "native request load normalized by ordering weight"
		part.Value = s.scoreMetricsAt(metrics, metricsError, channel.OrderingWeight, now)
	case *RoundRobinStrategy:
		part.ID, part.Detail = "round-robin", "native request load with inactivity decay"
		part.Value = s.scoreMetricsAt(metrics, metricsError, now)
	case *LatencyAwareStrategy:
		part.ID, part.Detail = "latency-aware", "native stream latency/throughput or non-stream latency"
		part.Value = s.scoreMetricsAt(metrics, metricsError, stream)
	case *WeightStrategy:
		part.ID, part.Detail = "weight", "native ordering weight"
		part.Value = weightStrategyScore(channel.OrderingWeight, s.maxScore)
	case *RandomStrategy:
		part.ID = "random"
		var upper float64
		part.Value, upper = s.scoreBounds()
		jitter = upper - part.Value
		part.Detail = fmt.Sprintf("native jitter bounds [%g, %g); no draw", part.Value, upper)
	case *RateLimitAwareStrategy:
		part.ID = "rate-limit-aware"
		part.Value, part.Detail = snapshot.rateLimitScore(s, channel, now)
		if part.Value == rateLimitExhaustedScore {
			health = "hard-unavailable"
		}
	case *QuotaAwareStrategy:
		part.ID = "quota-aware"
		part.Value, part.Detail = s.scoreStatus(snapshot.settings, snapshot.quota[channel.ID], limitType, nil)
		if part.Value == quotaExhaustedScore {
			health = "hard-unavailable"
		}
	case *ModelAwareCircuitBreakerStrategy:
		part.ID, part.Detail = "circuit-breaker", "native model breaker weight; any positive-weight jitter is bounded, not drawn"
		cb := snapshot.cb[biz.CircuitBreakerOrderKey{ChannelID: channel.ID, ModelID: model}]
		weight := biz.CircuitBreakerSnapshotEffectiveWeight(cb, snapshot.cbPolicy, now, 1)
		var upper float64
		part.Value, upper = s.scoreBounds(model, weight)
		jitter = upper - part.Value
		if model != "" {
			health = biz.CircuitBreakerSnapshotHealth(cb, snapshot.cbPolicy, now)
		}
	}
	return part, jitter, health
}

func (snapshot routingStrategySnapshot) rateLimitScore(s *RateLimitAwareStrategy, channel *biz.Channel, now time.Time) (float64, string) {
	until, cooling := snapshot.tracker.cooldownUntil(channel.ID, now)
	limiter, exists := snapshot.limiters[channel.ID]
	score, reason := s.scoreValues(channel, until, cooling, snapshot.tracker.requestCount(channel.ID, now), snapshot.tracker.tokenCount(channel.ID, now), limiter.InFlight, limiter.Waiting, exists, nil)
	if reason == "cooldown" {
		return score, "cooldown until " + until.Format(time.RFC3339)
	}
	if reason != "" {
		return score, reason
	}
	if s.failoverBurst {
		return score, "native RPM/TPM; failover concurrency pressure up to 5 points below capacity; native full/queue penalties"
	}
	return score, "native RPM/TPM and concurrency headroom"
}

func cloneQuotaStatus(status *biz.QuotaChannelStatus) *biz.QuotaChannelStatus {
	if status == nil {
		return nil
	}
	clone := *status
	clone.Limits = append([]provider_quota.QuotaLimitStatus(nil), status.Limits...)
	for i := range clone.Limits {
		limit := &clone.Limits[i]
		if limit.NextResetAt != nil {
			value := *limit.NextResetAt
			limit.NextResetAt = &value
		}
		if limit.PeriodStart != nil {
			value := *limit.PeriodStart
			limit.PeriodStart = &value
		}
		if limit.PeriodCost != nil {
			value := *limit.PeriodCost
			limit.PeriodCost = &value
		}
		if limit.PeriodQuota != nil {
			value := *limit.PeriodQuota
			limit.PeriodQuota = &value
		}
	}
	return &clone
}

func validRoutingScoreStrategy(strategy string) bool {
	switch strategy {
	case biz.LoadBalancerStrategyAdaptive, biz.LoadBalancerStrategyFailover, biz.LoadBalancerStrategyCircuitBreaker, biz.LoadBalancerStrategyRoundRobin:
		return true
	default:
		return false
	}
}

func reorderRoundRobinHealth(scores []RoutingScore) {
	for start := 0; start < len(scores); {
		end := start + 1
		priority := scores[start].Candidate.Priority
		for end < len(scores) && scores[end].Candidate.Priority == priority {
			end++
		}
		bucket := scores[start:end]
		sort.SliceStable(bucket, func(i, j int) bool {
			return healthRank(bucket[i].Health) < healthRank(bucket[j].Health)
		})
		start = end
	}
}

func healthRank(health string) int {
	switch health {
	case "healthy":
		return 0
	case "unhealthy":
		return 1
	default:
		return 2
	}
}
