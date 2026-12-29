package orchestrator

import (
	"context"
	"time"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
)

// rateLimitExhaustedScore is the penalty applied to channels that have hit a
// hard limit (RPM, TPM, queue) or are in cooldown. It must dominate the maximum
// positive sum from all other strategies so exhausted channels rank last while
// still being available as fallback candidates.
const rateLimitExhaustedScore = -10000

// queueingScoreCeiling caps the score of a hard-mode channel that has spilled
// into its FIFO queue. With a 30% ceiling, a fully-idle peer keeps a clear
// advantage so the load balancer prefers it over the queueing candidate.
const queueingScoreCeiling = 0.3

// RateLimitAwareStrategy adjusts channel scores based on configured RPM/TPM rate
// limits and per-channel concurrency limits. It composes two sub-scores
// (RPM/TPM and concurrency), returning the stricter one. Channels at any hard
// limit are returned as rateLimitExhaustedScore so the load balancer drops them
// to last.
type RateLimitAwareStrategy struct {
	requestTracker *ChannelRequestTracker
	limiterManager *ChannelLimiterManager
	maxScore       float64
	failoverBurst  bool
}

// NewRateLimitAwareStrategy creates a new rate limit aware load balancing strategy.
// limiterManager may be nil for tests that do not exercise the concurrency
// dimension; in that case the concurrency sub-score collapses to maxScore.
func NewRateLimitAwareStrategy(tracker *ChannelRequestTracker, limiterManager *ChannelLimiterManager) *RateLimitAwareStrategy {
	return &RateLimitAwareStrategy{
		requestTracker: tracker,
		limiterManager: limiterManager,
		maxScore:       100.0,
	}
}

// Name returns the strategy name.
func (s *RateLimitAwareStrategy) Name() string {
	return "RateLimitAware"
}

// Score is the production-path scorer with minimal overhead.
func (s *RateLimitAwareStrategy) Score(ctx context.Context, channel *biz.Channel) float64 {
	score, _ := s.score(channel, nil)
	return score
}

// ScoreWithDebug returns the same score as Score along with detailed diagnostic info.
func (s *RateLimitAwareStrategy) ScoreWithDebug(ctx context.Context, channel *biz.Channel) (float64, StrategyScore) {
	startTime := time.Now()

	details := map[string]any{
		"channel_id": channel.ID,
	}

	score, exhaustedBy := s.score(channel, details)

	if exhaustedBy != "" {
		details["exhausted"] = true
		details["exhausted_by"] = exhaustedBy
	}

	details["score"] = score

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "RateLimitAwareStrategy: scoring",
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
			log.Float64("score", score),
			log.Any("details", details),
		)
	}

	return score, StrategyScore{
		StrategyName: s.Name(),
		Score:        score,
		Details:      details,
		Duration:     time.Since(startTime),
	}
}

// score is the unified scorer. When details is nil, no diagnostic info is recorded.
// Returns the final score and, if exhausted, the dimension that exhausted ("cooldown",
// "rpm_or_tpm", or "concurrency"); empty string means not exhausted.
func (s *RateLimitAwareStrategy) score(channel *biz.Channel, details map[string]any) (float64, string) {
	until, cooling := s.requestTracker.GetCooldownUntil(channel.ID)
	var rpm, tpm int64
	if !cooling && channel.Settings != nil && channel.Settings.RateLimit != nil {
		rl := channel.Settings.RateLimit
		if rl.RPM != nil && *rl.RPM > 0 {
			rpm = s.requestTracker.GetRequestCount(channel.ID)
		}
		if rl.TPM != nil && *rl.TPM > 0 {
			tpm = s.requestTracker.GetTokenCount(channel.ID)
		}
	}
	var inFlight, waiting int
	var hasLimiter bool
	if !cooling && s.limiterManager != nil {
		inFlight, waiting, hasLimiter = s.limiterManager.Stats(channel.ID)
	}
	if details != nil && !hasLimiter {
		if s.limiterManager == nil {
			details["concurrency_reason"] = "no_limiter_manager"
		} else {
			details["concurrency_reason"] = "channel_has_no_limiter"
		}
	}
	return s.scoreValues(channel, until, cooling, rpm, tpm, inFlight, waiting, hasLimiter, details)
}

// scoreValues is the native read-only calculation over captured runtime inputs.
func (s *RateLimitAwareStrategy) scoreValues(channel *biz.Channel, until time.Time, cooling bool, rpm, tpm int64, inFlight, waiting int, hasLimiter bool, details map[string]any) (float64, string) {
	if cooling {
		if details != nil {
			details["reason"] = "channel_in_cooldown"
			details["cooldown_until"] = until.Format(time.RFC3339)
		}

		return rateLimitExhaustedScore, "cooldown"
	}

	rpmTpmScore, exhausted := s.scoreRPMTPMValues(channel, rpm, tpm, details)
	if exhausted {
		return rateLimitExhaustedScore, "rpm_or_tpm"
	}

	concurrencyScore := s.maxScore
	if hasLimiter {
		concurrencyScore, exhausted = s.scoreConcurrencyValues(channel, inFlight, waiting, details)
		if exhausted {
			return rateLimitExhaustedScore, "concurrency"
		}
	}

	if details != nil {
		details["score_rpm_tpm"] = rpmTpmScore
		details["score_concurrency"] = concurrencyScore
	}

	return min(rpmTpmScore, concurrencyScore), ""
}

func (s *RateLimitAwareStrategy) scoreRPMTPMValues(channel *biz.Channel, rpm, tpm int64, details map[string]any) (float64, bool) {
	if channel.Settings == nil || channel.Settings.RateLimit == nil {
		if details != nil {
			details["rpm_tpm_reason"] = "no_rpm_tpm_configured"
		}

		return s.maxScore, false
	}

	rl := channel.Settings.RateLimit

	var maxRatio float64

	if rl.RPM != nil && *rl.RPM > 0 {
		if details != nil {
			details["rpm_limit"] = *rl.RPM
			details["rpm_current"] = rpm
		}

		if rpm >= *rl.RPM {
			if details != nil {
				details["rpm_exhausted"] = true
			}

			return 0, true
		}

		ratio := float64(rpm) / float64(*rl.RPM)
		if ratio > maxRatio {
			maxRatio = ratio
		}
	}

	if rl.TPM != nil && *rl.TPM > 0 {
		if details != nil {
			details["tpm_limit"] = *rl.TPM
			details["tpm_current"] = tpm
		}

		if tpm >= *rl.TPM {
			if details != nil {
				details["tpm_exhausted"] = true
			}

			return 0, true
		}

		ratio := float64(tpm) / float64(*rl.TPM)
		if ratio > maxRatio {
			maxRatio = ratio
		}
	}

	if details != nil {
		details["rpm_tpm_max_ratio"] = maxRatio
	}

	return scaleScore(s.maxScore, 1-maxRatio), false
}

func (s *RateLimitAwareStrategy) scoreConcurrencyValues(channel *biz.Channel, inFlight, waiting int, details map[string]any) (float64, bool) {
	// A stale limiter can briefly outlive a disabled rate-limit configuration.
	if channel.Settings == nil || channel.Settings.RateLimit == nil || channel.Settings.RateLimit.MaxConcurrent == nil || *channel.Settings.RateLimit.MaxConcurrent <= 0 {
		if details != nil {
			details["concurrency_reason"] = "channel_limiter_disabled"
		}

		return s.maxScore, false
	}
	rl := channel.Settings.RateLimit

	capacity := int(*rl.MaxConcurrent)

	queueSize := 0
	if rl.QueueSize != nil && *rl.QueueSize > 0 {
		queueSize = int(*rl.QueueSize)
	}

	if details != nil {
		details["concurrent_capacity"] = capacity
		details["concurrent_in_flight"] = inFlight
		details["concurrent_queue_size"] = queueSize
		details["concurrent_waiting"] = waiting
	}

	// Full capacity keeps the native queue penalty. Only failover softens the
	// below-capacity slope; it still drops to this ceiling when a slot must wait.
	// Other strategies retain their original continuous headroom curve.
	queueCeiling := s.maxScore * queueingScoreCeiling

	if inFlight < capacity {
		ratio := float64(inFlight) / float64(capacity)

		if details != nil {
			details["concurrency_mode"] = "below_capacity"
			details["concurrency_inflight_ratio"] = ratio
		}

		if s.failoverBurst {
			if details != nil {
				details["concurrency_pressure_max"] = failoverBurstPressure
			}
			return s.maxScore - min(s.maxScore, failoverBurstPressure)*ratio, false
		}

		return queueCeiling + scaleScore(s.maxScore-queueCeiling, 1-ratio), false
	}

	// At/over capacity: the request must queue.
	if queueSize > 0 {
		// Bounded queue: exhausted once capacity + queue are both full.
		if inFlight+waiting >= capacity+queueSize {
			if details != nil {
				details["concurrent_exhausted"] = "queue_full"
			}

			return 0, true
		}

		waitingRatio := float64(waiting) / float64(queueSize)

		if details != nil {
			details["concurrency_mode"] = "hard_queueing"
			details["concurrency_waiting_ratio"] = waitingRatio
		}

		return scaleScore(queueCeiling, 1-waitingRatio), false
	}

	// Unbounded queue: never exhausted (excess requests block and wait), but
	// down-ranked steeply with queue depth so idle peers are strongly preferred.
	if details != nil {
		details["concurrency_mode"] = "unbounded_queueing"
	}

	return scaleScore(queueCeiling, 1/(1+float64(waiting))), false
}

// scaleScore clamps base * factor to [0, +inf). factor < 0 yields 0.
func scaleScore(base, factor float64) float64 {
	score := base * factor
	if score < 0 {
		score = 0
	}

	return score
}
