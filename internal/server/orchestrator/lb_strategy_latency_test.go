package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestLatencyAwareStrategy_Name(t *testing.T) {
	strategy := NewLatencyAwareStrategy(&mockMetricsProvider{
		metrics: make(map[int]*biz.AggregatedMetrics),
	})
	assert.Equal(t, "LatencyAware", strategy.Name())
}

func TestLatencyAwareStrategy_Score_NoMatchingData_ReturnsNeutral(t *testing.T) {
	ctx := contextWithRequestStream(context.Background(), true)

	mockProvider := &mockMetricsProvider{
		metrics: map[int]*biz.AggregatedMetrics{
			1: {NonStreamingLatencyEWMA: 500, NonStreamingSampleCount: 10},
		},
	}
	strategy := NewLatencyAwareStrategy(mockProvider)

	channel := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "ch1"}}
	score := strategy.Score(ctx, channel)
	assert.Equal(t, defaultLatencyMaxScore/2, score)
}

func TestLatencyAwareStrategy_Score_StreamingUsesFirstTokenAndTPS(t *testing.T) {
	ctx := contextWithRequestStream(context.Background(), true)

	mockProvider := &mockMetricsProvider{
		metrics: map[int]*biz.AggregatedMetrics{
			1: {
				StreamingFirstTokenLatencyEWMA: 300,
				StreamingTokensPerSecondEWMA:   60,
				StreamingSampleCount:           10,
			},
		},
	}
	strategy := NewLatencyAwareStrategy(mockProvider)

	channel := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "stream-fast"}}
	score := strategy.Score(ctx, channel)

	// 0.7 * (1 - 300/3000) + 0.3 * ((60 - 5) / (100 - 5)) = 0.803684...
	assert.InDelta(t, 64.29, score, 0.01)
}

func TestLatencyAwareStrategy_Score_StreamingPrefersBetterFTTL(t *testing.T) {
	ctx := contextWithRequestStream(context.Background(), true)

	mockProvider := &mockMetricsProvider{
		metrics: map[int]*biz.AggregatedMetrics{
			1: {
				StreamingFirstTokenLatencyEWMA: 200,
				StreamingTokensPerSecondEWMA:   40,
				StreamingSampleCount:           10,
			},
			2: {
				StreamingFirstTokenLatencyEWMA: 1200,
				StreamingTokensPerSecondEWMA:   70,
				StreamingSampleCount:           10,
			},
		},
	}
	strategy := NewLatencyAwareStrategy(mockProvider)

	fastStart := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "fast-start"}}
	slowStart := &biz.Channel{Channel: &ent.Channel{ID: 2, Name: "slow-start"}}

	assert.Greater(t, strategy.Score(ctx, fastStart), strategy.Score(ctx, slowStart))
}

func TestLatencyAwareStrategy_Score_NonStreamingUsesTotalLatency(t *testing.T) {
	ctx := contextWithRequestStream(context.Background(), false)

	mockProvider := &mockMetricsProvider{
		metrics: map[int]*biz.AggregatedMetrics{
			1: {
				NonStreamingLatencyEWMA: 1200,
				NonStreamingSampleCount: 8,
			},
		},
	}
	strategy := NewLatencyAwareStrategy(mockProvider)

	channel := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "batch"}}
	score := strategy.Score(ctx, channel)

	assert.InDelta(t, 48.0, score, 0.01)
}

func TestLatencyAwareStrategy_ScoreWithDebug_Streaming(t *testing.T) {
	ctx := contextWithRequestStream(context.Background(), true)

	mockProvider := &mockMetricsProvider{
		metrics: map[int]*biz.AggregatedMetrics{
			1: {
				StreamingFirstTokenLatencyEWMA: 500,
				StreamingTokensPerSecondEWMA:   50,
				StreamingSampleCount:           20,
			},
		},
	}
	strategy := NewLatencyAwareStrategy(mockProvider)

	channel := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "ch1"}}
	score, details := strategy.ScoreWithDebug(ctx, channel)

	assert.InDelta(t, 58.04, score, 0.01)
	assert.Equal(t, "LatencyAware", details.StrategyName)
	assert.Equal(t, "streaming", details.Details["request_type"])
	assert.Equal(t, 500.0, details.Details["first_token_latency_ewma_ms"])
	assert.Equal(t, 50.0, details.Details["tokens_per_second_ewma"])
	assert.Equal(t, int64(20), details.Details["streaming_samples"])
}

func TestLatencyAwareStrategy_ScoreWithDebug_MetricsError(t *testing.T) {
	ctx := context.Background()

	mockProvider := &mockMetricsProvider{
		err: assert.AnError,
	}
	strategy := NewLatencyAwareStrategy(mockProvider)

	channel := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "ch1"}}
	score, details := strategy.ScoreWithDebug(ctx, channel)

	assert.Equal(t, defaultLatencyMaxScore/2, score)
	assert.Contains(t, details.Details, "error")
}

func TestLatencyAwareStrategy_PureScoreMatchesLive(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	metrics := &biz.AggregatedMetrics{
		StreamingFirstTokenLatencyEWMA: 450,
		StreamingTokensPerSecondEWMA:   62,
		StreamingSampleCount:           17,
		NonStreamingLatencyEWMA:        875,
		NonStreamingSampleCount:        11,
	}
	missingThroughput := metrics.Clone()
	missingThroughput.StreamingTokensPerSecondEWMA = 0

	tests := []struct {
		name          string
		metrics       *biz.AggregatedMetrics
		stream        bool
		err           error
		hasSignal     bool
		expectedScore float64
	}{
		{name: "nil streaming metrics", stream: true, expectedScore: 48},
		{name: "nil non-streaming metrics", expectedScore: 48},
		{name: "empty metrics", metrics: &biz.AggregatedMetrics{}, stream: true, expectedScore: 48},
		{name: "no matching streaming samples", metrics: &biz.AggregatedMetrics{NonStreamingSampleCount: 3}, stream: true, expectedScore: 48},
		{name: "no matching non-streaming samples", metrics: &biz.AggregatedMetrics{StreamingSampleCount: 3}, expectedScore: 48},
		{name: "streaming latency and throughput", metrics: metrics, stream: true, hasSignal: true, expectedScore: 74.4},
		{name: "streaming throughput fallback", metrics: missingThroughput, stream: true, hasSignal: true, expectedScore: 71.52},
		{name: "non-streaming latency", metrics: metrics, hasSignal: true, expectedScore: 68},
		{name: "metrics error", metrics: metrics, stream: true, err: assert.AnError, hasSignal: true, expectedScore: 48},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := contextWithRequestStream(contextWithRoutingNow(context.Background(), now), tt.stream)
			provider := &mockMetricsProvider{
				metrics: map[int]*biz.AggregatedMetrics{1: tt.metrics},
				err:     tt.err,
			}
			strategy := NewLatencyAwareStrategy(provider)
			strategy.maxScore = 96
			channel := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "frozen-latency"}}

			var frozenMetrics *biz.AggregatedMetrics
			if tt.metrics != nil {
				frozenMetrics = tt.metrics.Clone()
			}
			expected, hasSignal := strategy.calculateScoreWithDetails(frozenMetrics, tt.stream, nil)
			details := make(map[string]any)
			detailedScore, detailedHasSignal := strategy.calculateScoreWithDetails(frozenMetrics, tt.stream, details)
			assert.Equal(t, tt.hasSignal, hasSignal)
			assert.Equal(t, expected, detailedScore)
			assert.Equal(t, hasSignal, detailedHasSignal)
			if !hasSignal || tt.err != nil {
				expected = strategy.maxScore / 2
			}

			score := strategy.Score(ctx, channel)
			debugScore, debug := strategy.ScoreWithDebug(ctx, channel)
			assert.InDelta(t, tt.expectedScore, expected, 1e-12)
			assert.Equal(t, expected, score)
			assert.Equal(t, expected, strategy.scoreMetricsAt(frozenMetrics, tt.err, tt.stream))
			assert.Equal(t, expected, debugScore)
			assert.Equal(t, expected, debug.Score)
			if tt.err != nil {
				assert.Equal(t, tt.err.Error(), debug.Details["error"])
			} else if !hasSignal {
				assert.Equal(t, "no_matching_latency_data", debug.Details["reason"])
			}
		})
	}
}
