package orchestrator

import (
	"context"
	"time"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
)

// ErrorAwareStrategy deprioritizes channels based on their recent error history.
// It calculates a health score by applying time-decayed penalties for failures.
//
// This strategy only applies PENALTIES for errors and does not provide boosts for
// successful requests. This design prevents the "Matthew effect" where high-performing
// channels dominate the distribution at the expense of others.
//
// Historical success rate is intentionally excluded to allow channels to recover
// quickly after a period of instability, as long as they are currently working.
//
// Penalties applied:
//   - Consecutive failures: -30 per failure, decaying linearly over the cooldown period.
//   - Recent failure: A base penalty of -40 that decays linearly over the cooldown period.
type ErrorAwareStrategy struct {
	metricsProvider ChannelMetricsProvider
	// maxScore is the maximum score for a perfectly healthy channel (default: 200)
	maxScore float64
	// basePenalty is the base penalty for any recent failure (default: 40)
	basePenalty float64
	// penaltyPerConsecutiveFailure is the score penalty per consecutive failure (default: 30)
	penaltyPerConsecutiveFailure float64
	// errorCooldownMinutes is how long to remember errors (default: 5 minutes)
	errorCooldownMinutes int
}

// NewErrorAwareStrategy creates a new error-aware strategy.
func NewErrorAwareStrategy(metricsProvider ChannelMetricsProvider) *ErrorAwareStrategy {
	return &ErrorAwareStrategy{
		metricsProvider:              metricsProvider,
		maxScore:                     200.0,
		basePenalty:                  40.0,
		penaltyPerConsecutiveFailure: 30.0,
		errorCooldownMinutes:         5,
	}
}

// Score returns a health score based on recent errors.
// Production path without debug logging.
func (s *ErrorAwareStrategy) Score(ctx context.Context, channel *biz.Channel) float64 {
	metrics, err := s.metricsProvider.GetChannelMetrics(ctx, channel.ID)
	return s.scoreMetricsAt(metrics, err, routingNow(ctx))
}

func (s *ErrorAwareStrategy) scoreMetricsAt(metrics *biz.AggregatedMetrics, metricsErr error, now time.Time) float64 {
	if metricsErr != nil {
		return s.maxScore / 2
	}

	return s.scoreAt(metrics, now)
}

// ScoreWithDebug returns a health score with detailed debug information.
// Debug path with comprehensive logging.
func (s *ErrorAwareStrategy) ScoreWithDebug(ctx context.Context, channel *biz.Channel) (float64, StrategyScore) {
	log.Info(ctx, "ErrorAwareStrategy: starting score calculation",
		log.Int("channel_id", channel.ID),
		log.String("channel_name", channel.Name),
	)

	metrics, err := s.metricsProvider.GetChannelMetrics(ctx, channel.ID)
	if err != nil {
		// If we can't get metrics, give neutral score
		neutralScore := s.scoreMetricsAt(metrics, err, routingNow(ctx))
		log.Warn(ctx, "ErrorAwareStrategy: failed to get metrics, using neutral score",
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
			log.Cause(err),
			log.Float64("neutral_score", neutralScore),
		)

		return neutralScore, StrategyScore{
			StrategyName: s.Name(),
			Score:        neutralScore,
			Details: map[string]any{
				"error": err.Error(),
			},
		}
	}

	components := s.scoreComponentsAt(metrics, routingNow(ctx))
	score := components.score
	consecutiveFailures, requestCount := int64(0), int64(0)
	if metrics != nil {
		consecutiveFailures = metrics.ConsecutiveFailures
		requestCount = metrics.RequestCount
	}
	details := map[string]any{
		"consecutive_failures": consecutiveFailures,
		"request_count":        requestCount,
	}
	cooldownRatio := components.cooldownRatio
	timeSinceFailure := components.timeSinceFailure

	// Penalize for consecutive failures with time-based decay
	if consecutiveFailures > 0 && cooldownRatio > 0 {
		penalty := components.consecutiveFailuresPenalty
		details["consecutive_failures_penalty"] = penalty
		log.Info(ctx, "ErrorAwareStrategy: applying consecutive failures penalty (with decay)",
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
			log.Int64("consecutive_failures", consecutiveFailures),
			log.Float64("penalty", penalty),
			log.Float64("decay_ratio", cooldownRatio),
		)
	}

	// Apply recent failure penalty (also time-based)
	if cooldownRatio > 0 {
		penalty := components.recentFailurePenalty
		details["recent_failure_penalty"] = penalty

		details["decay_ratio"] = cooldownRatio
		if metrics != nil && metrics.LastFailureAt != nil {
			details["time_since_failure_minutes"] = timeSinceFailure.Minutes()
			log.Info(ctx, "ErrorAwareStrategy: applying recent failure penalty",
				log.Int("channel_id", channel.ID),
				log.String("channel_name", channel.Name),
				log.Duration("time_since_failure", timeSinceFailure),
				log.Float64("penalty", penalty),
			)
		}
	} else if metrics != nil && metrics.LastFailureAt != nil {
		log.Info(ctx, "ErrorAwareStrategy: failure outside cooldown period",
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
			log.Duration("time_since_failure", timeSinceFailure),
		)
	}

	// Ensure score doesn't go below 0
	if components.rawScore < 0 {
		log.Info(ctx, "ErrorAwareStrategy: score clamped to 0",
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
			log.Float64("original_score", components.rawScore),
		)
	}

	log.Info(ctx, "ErrorAwareStrategy: calculated final score",
		log.Int("channel_id", channel.ID),
		log.String("channel_name", channel.Name),
		log.Float64("final_score", score),
		log.Any("calculation_details", details),
	)

	return score, StrategyScore{
		StrategyName: s.Name(),
		Score:        score,
		Details:      details,
	}
}

type errorAwareScoreComponents struct {
	score                      float64
	rawScore                   float64
	cooldownRatio              float64
	timeSinceFailure           time.Duration
	consecutiveFailuresPenalty float64
	recentFailurePenalty       float64
}

// scoreAt calculates the native health score without fetching metrics or reading the clock.
func (s *ErrorAwareStrategy) scoreAt(metrics *biz.AggregatedMetrics, now time.Time) float64 {
	return s.scoreComponentsAt(metrics, now).score
}

func (s *ErrorAwareStrategy) scoreComponentsAt(metrics *biz.AggregatedMetrics, now time.Time) errorAwareScoreComponents {
	components := errorAwareScoreComponents{rawScore: s.maxScore}
	if metrics != nil {
		// Decay all failure penalties so channels can recover after the cooldown.
		if metrics.LastFailureAt != nil {
			components.timeSinceFailure = now.Sub(*metrics.LastFailureAt)
			if components.timeSinceFailure < time.Duration(s.errorCooldownMinutes)*time.Minute {
				components.cooldownRatio = 1.0 - (components.timeSinceFailure.Minutes() / float64(s.errorCooldownMinutes))
			}
		} else if metrics.ConsecutiveFailures > 0 {
			// Without a failure timestamp, assume consecutive failures just happened.
			components.cooldownRatio = 1.0
		}

		if metrics.ConsecutiveFailures > 0 && components.cooldownRatio > 0 {
			components.consecutiveFailuresPenalty = float64(metrics.ConsecutiveFailures) * s.penaltyPerConsecutiveFailure * components.cooldownRatio
			components.rawScore -= components.consecutiveFailuresPenalty
		}

		if components.cooldownRatio > 0 {
			components.recentFailurePenalty = s.basePenalty * components.cooldownRatio
			components.rawScore -= components.recentFailurePenalty
		}
	}

	components.score = components.rawScore
	if components.score < 0 {
		components.score = 0
	}

	return components
}

// Name returns the strategy name.
func (s *ErrorAwareStrategy) Name() string {
	return "ErrorAware"
}

