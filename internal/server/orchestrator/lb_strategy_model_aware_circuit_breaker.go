//nolint:gosec // Checked.
package orchestrator

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
)

// ModelCircuitBreakerProvider provides model circuit breaker information.
type ModelCircuitBreakerProvider interface {
	GetEffectiveWeight(ctx context.Context, channelID int, modelID string, baseWeight float64) float64
	GetModelCircuitBreakerStats(ctx context.Context, channelID int, modelID string) *biz.ModelCircuitBreakerStats
}

// ModelAwareCircuitBreakerStrategy implements a load balancing strategy that considers model circuit breaker status.
// It adjusts channel scores based on the state of the requested model on each channel.
type ModelAwareCircuitBreakerStrategy struct {
	cbProvider ModelCircuitBreakerProvider
	maxScore   float64
}

// NewModelAwareCircuitBreakerStrategy creates a new circuit breaker load balancing strategy.
func NewModelAwareCircuitBreakerStrategy(cbProvider ModelCircuitBreakerProvider) *ModelAwareCircuitBreakerStrategy {
	return &ModelAwareCircuitBreakerStrategy{
		cbProvider: cbProvider,
		maxScore:   200.0, // Higher than other strategies to prioritize health
	}
}

// Name returns the strategy name.
func (s *ModelAwareCircuitBreakerStrategy) Name() string {
	return "ModelAwareCircuitBreaker"
}

// Score calculates the score based on model circuit breaker status.
// This is the production path with minimal overhead.
func (s *ModelAwareCircuitBreakerStrategy) Score(ctx context.Context, channel *biz.Channel) float64 {
	// Get the requested model from context
	modelID := requestedModelFromContext(ctx)
	if modelID == "" {
		// If no specific model is requested, return neutral score
		score, _ := s.scoreBounds(modelID, 0)
		return score
	}

	// Get effective weight based on model circuit breaker state
	effectiveWeight := s.cbProvider.GetEffectiveWeight(ctx, channel.ID, modelID, 1.0)

	score, upper := s.scoreBounds(modelID, effectiveWeight)
	if upper > score {
		score += rand.Float64() * (upper - score)
	}

	return score
}

// scoreBounds shares the native weight conversion without drawing jitter.
func (s *ModelAwareCircuitBreakerStrategy) scoreBounds(modelID string, effectiveWeight float64) (float64, float64) {
	if modelID == "" {
		return s.maxScore * 0.5, s.maxScore * 0.5
	}
	score := effectiveWeight * s.maxScore
	if effectiveWeight > 0 {
		return score, score + 0.5
	}
	return score, score
}

// ScoreWithDebug calculates the score with detailed debug information.
func (s *ModelAwareCircuitBreakerStrategy) ScoreWithDebug(ctx context.Context, channel *biz.Channel) (float64, StrategyScore) {
	startTime := time.Now()

	// Get the requested model from context
	modelID := requestedModelFromContext(ctx)

	details := map[string]any{
		"channel_id": channel.ID,
		"model_id":   modelID,
	}

	var (
		score   float64
		cbState string
	)

	if modelID == "" {
		// If no specific model is requested, return neutral score
		score, _ = s.scoreBounds(modelID, 0)
		cbState = "unknown"
		details["reason"] = "no_model_specified"
	} else {
		// Get model circuit breaker information
		stats := s.cbProvider.GetModelCircuitBreakerStats(ctx, channel.ID, modelID)
		cbState = string(stats.State)

		// Get effective weight based on model health
		effectiveWeight := s.cbProvider.GetEffectiveWeight(ctx, channel.ID, modelID, 1.0)

		var upper float64
		score, upper = s.scoreBounds(modelID, effectiveWeight)
		if upper > score {
			randomFactor := rand.Float64() * (upper - score)
			score += randomFactor
			details["random_factor"] = randomFactor
		}

		details["cb_state"] = cbState
		details["consecutive_failures"] = stats.ConsecutiveFailures
		details["effective_weight"] = effectiveWeight
		details["last_success_at"] = stats.LastSuccessAt
		details["last_failure_at"] = stats.LastFailureAt

		if stats.State == biz.StateOpen && !stats.NextProbeAt.IsZero() {
			details["next_probe_at"] = stats.NextProbeAt
			details["can_probe"] = time.Now().After(stats.NextProbeAt)
		}
	}

	strategyScore := StrategyScore{
		StrategyName: s.Name(),
		Score:        score,
		Details:      details,
		Duration:     time.Since(startTime),
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "CircuitBreaker strategy scoring",
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
			log.String("model_id", modelID),
			log.String("cb_state", cbState),
			log.Float64("score", score),
			log.Int("ordering_weight", channel.OrderingWeight),
		)
	}

	return score, strategyScore
}
