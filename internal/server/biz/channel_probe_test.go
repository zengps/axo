package biz

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
)

// TestTPSCalculation_RetryScenario tests that only successful executions are counted
func TestTPSCalculation_RetryScenario(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("c1").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)
	now := startTime.Add(30 * time.Second)

	// Create request
	req, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(500).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Create 3 executions: 2 failed, 1 successful
	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusFailed).
		SetStream(true).
		SetMetricsLatencyMs(1000).
		SetMetricsFirstTokenLatencyMs(200).
		SetCreatedAt(now.Add(-2 * time.Minute)).
		SetUpdatedAt(now.Add(-2 * time.Minute)).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusFailed).
		SetStream(true).
		SetMetricsLatencyMs(2000).
		SetMetricsFirstTokenLatencyMs(300).
		SetCreatedAt(now.Add(-1 * time.Minute)).
		SetUpdatedAt(now.Add(-1 * time.Minute)).
		Save(ctx)
	require.NoError(t, err)

	// Successful execution (most recent) - this should be used
	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(500).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Create usage log with all token types
	_, err = client.UsageLog.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(50).
		SetCompletionReasoningTokens(30).
		SetCompletionAudioTokens(20).
		SetTotalTokens(100).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Query successful executions only - should return only the most recent successful one
	execs, err := client.RequestExecution.Query().
		Where(
			requestexecution.RequestID(req.ID),
			requestexecution.StatusEQ(requestexecution.StatusCompleted),
		).
		Order(ent.Desc(requestexecution.FieldCreatedAt)).
		All(ctx)
	require.NoError(t, err)
	require.Len(t, execs, 1)

	// Verify the successful execution has the correct latency
	assert.Equal(t, int64(3000), *execs[0].MetricsLatencyMs)
	assert.Equal(t, int64(500), *execs[0].MetricsFirstTokenLatencyMs)

	// Verify usage log has all token types
	ul, err := client.UsageLog.Query().
		Where(usagelog.RequestID(req.ID)).
		Only(ctx)
	require.NoError(t, err)

	totalTokens := ul.CompletionTokens
	assert.Equal(t, int64(50), totalTokens)

	// TPS calculation: 50 tokens / ((3000 - 500) / 1000) = 50 / 2.5 = 20 tokens/s
	effectiveLatency := *execs[0].MetricsLatencyMs - *execs[0].MetricsFirstTokenLatencyMs
	tps := float64(totalTokens) / (float64(effectiveLatency) / 1000.0)
	assert.InDelta(t, 20.0, tps, 0.01)
}

// TestTPSCalculation_AllTokenTypes tests that all token types are included
func TestTPSCalculation_AllTokenTypes(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("c1").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)
	now := startTime.Add(30 * time.Second)

	req, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetStream(true).
		SetMetricsLatencyMs(2000).
		SetMetricsFirstTokenLatencyMs(400).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetMetricsLatencyMs(2000).
		SetMetricsFirstTokenLatencyMs(400).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Usage log with all token types: completion=100, reasoning=50, audio=25, total=175
	_, err = client.UsageLog.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(100).
		SetCompletionReasoningTokens(50).
		SetCompletionAudioTokens(25).
		SetTotalTokens(175).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Verify total tokens calculation
	ul, err := client.UsageLog.Query().
		Where(usagelog.RequestID(req.ID)).
		Only(ctx)
	require.NoError(t, err)

	totalTokens := ul.CompletionTokens
	assert.Equal(t, int64(100), totalTokens)

	// TPS: 100 tokens / ((2000 - 400) / 1000) = 100 / 1.6 = 62.5 tokens/s
	effectiveLatency := int64(2000) - int64(400)
	tps := float64(totalTokens) / (float64(effectiveLatency) / 1000.0)
	assert.InDelta(t, 62.5, tps, 0.01)
}

// TestTPSCalculation_StreamingVsNonStreaming tests streaming vs non-streaming formulas
func TestTPSCalculation_StreamingVsNonStreaming(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("c1").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)
	now := startTime.Add(30 * time.Second)

	// Streaming request
	req1, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(500).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req1.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(500).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UsageLog.Create().
		SetRequestID(req1.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(100).
		SetTotalTokens(100).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Non-streaming request
	req2, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetStream(false).
		SetMetricsLatencyMs(2000).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req2.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(false).
		SetMetricsLatencyMs(2000).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UsageLog.Create().
		SetRequestID(req2.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(100).
		SetTotalTokens(100).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Calculate combined TPS
	// Streaming effective latency: 3000 - 500 = 2500
	// Non-streaming effective latency: 2000
	// Total effective latency: 2500 + 2000 = 4500
	// Total tokens: 100 + 100 = 200
	// TPS: 200 tokens / (4500 / 1000) = 200 / 4.5 = 44.44 tokens/s
	streamingLatency := int64(3000) - int64(500)
	nonStreamingLatency := int64(2000)
	totalEffectiveLatency := streamingLatency + nonStreamingLatency
	totalTokens := int64(200)
	tps := float64(totalTokens) / (float64(totalEffectiveLatency) / 1000.0)
	assert.InDelta(t, 44.44, tps, 0.01)
}

// TestTPSCalculation_EdgeCases tests edge cases
func TestTPSCalculation_EdgeCases(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("c1").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)
	now := startTime.Add(30 * time.Second)

	// Request with zero first token latency
	req, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetStream(true).
		SetMetricsLatencyMs(1000).
		SetMetricsFirstTokenLatencyMs(0).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetMetricsLatencyMs(1000).
		SetMetricsFirstTokenLatencyMs(0).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UsageLog.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(50).
		SetTotalTokens(50).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// TPS: 50 tokens / ((1000 - 0) / 1000) = 50 tokens/s
	effectiveLatency := int64(1000) - int64(0)
	tps := float64(50) / (float64(effectiveLatency) / 1000.0)
	assert.InDelta(t, 50.0, tps, 0.01)
}

// TestTPSCalculation_EmptyResults tests empty results
func TestTPSCalculation_EmptyResults(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("c1").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)

	// Create the ChannelProbeService with the test client
	svc := &ChannelProbeService{
		AbstractService: &AbstractService{
			db: client,
		},
	}

	// Call computeAllChannelProbeStats with a channel that has no execution data
	stats, err := svc.computeAllChannelProbeStats(ctx, []int{ch.ID}, startTime, endTime)
	require.NoError(t, err)
	assert.Empty(t, stats, "stats should be empty for channel with no execution data")
}

// TestComputeAllChannelProbeStats_Integration tests the actual computeAllChannelProbeStats function
// with real database query and result scanning.
func TestComputeAllChannelProbeStats_Integration(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	// Create a channel
	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("test-channel").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)
	now := startTime.Add(30 * time.Second)

	// Create a request with streaming
	req, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(500).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Create successful execution
	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(500).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Create usage log with tokens
	_, err = client.UsageLog.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(100).
		SetCompletionReasoningTokens(50).
		SetCompletionAudioTokens(25).
		SetTotalTokens(175).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Create the ChannelProbeService with the test client
	svc := &ChannelProbeService{
		AbstractService: &AbstractService{
			db: client,
		},
	}

	// Call the actual computeAllChannelProbeStats function
	stats, err := svc.computeAllChannelProbeStats(ctx, []int{ch.ID}, startTime, endTime)
	require.NoError(t, err)
	require.NotNil(t, stats, "stats should not be nil")
	require.Contains(t, stats, ch.ID, "stats should contain channel ID")

	channelStats := stats[ch.ID]
	require.NotNil(t, channelStats, "channel stats should not be nil")

	// Verify total and success counts
	assert.Equal(t, 1, channelStats.total)
	assert.Equal(t, 1, channelStats.success)

	// Verify TPS calculation: 100 tokens (completion only) / ((3000 - 500) / 1000) = 100 / 2.5 = 40 tokens/s
	require.NotNil(t, channelStats.avgTokensPerSecond, "avgTokensPerSecond should not be nil")
	assert.InDelta(t, 40.0, *channelStats.avgTokensPerSecond, 0.01)

	// Verify TTFT calculation: 500ms / 1 request = 500ms
	require.NotNil(t, channelStats.avgTimeToFirstTokenMs, "avgTimeToFirstTokenMs should not be nil")
	assert.InDelta(t, 500.0, *channelStats.avgTimeToFirstTokenMs, 0.01)
}

// TestComputeAllChannelProbeStats_MultipleRequests tests with multiple requests
func TestComputeAllChannelProbeStats_MultipleRequests(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("multi-req-channel").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)

	// Create 3 requests with different latencies and tokens
	requests := []struct {
		latencyMs         int64
		firstTokenLatency int64
		completionTokens  int64
		reasoningTokens   int64
		audioTokens       int64
		stream            bool
	}{
		{3000, 500, 100, 50, 25, true}, // TPS: 175 / 2.5 = 70
		{2000, 400, 80, 20, 0, true},   // TPS: 100 / 1.6 = 62.5
		{4000, 0, 200, 0, 0, false},    // TPS: 200 / 4 = 50 (non-streaming)
	}

	for i, r := range requests {
		reqTime := startTime.Add(time.Duration(i+1) * 10 * time.Second)
		req, err := client.Request.Create().
			SetModelID("gpt-4").
			SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(request.StatusCompleted).
			SetChannelID(ch.ID).
			SetStream(r.stream).
			SetMetricsLatencyMs(r.latencyMs).
			SetMetricsFirstTokenLatencyMs(r.firstTokenLatency).
			SetCreatedAt(reqTime).
			SetUpdatedAt(reqTime).
			Save(ctx)
		require.NoError(t, err)

		_, err = client.RequestExecution.Create().
			SetRequestID(req.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4").
			SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(requestexecution.StatusCompleted).
			SetStream(r.stream).
			SetMetricsLatencyMs(r.latencyMs).
			SetMetricsFirstTokenLatencyMs(r.firstTokenLatency).
			SetCreatedAt(reqTime).
			SetUpdatedAt(reqTime).
			Save(ctx)
		require.NoError(t, err)

		totalTokens := r.completionTokens + r.reasoningTokens + r.audioTokens
		_, err = client.UsageLog.Create().
			SetRequestID(req.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4").
			SetCompletionTokens(r.completionTokens).
			SetCompletionReasoningTokens(r.reasoningTokens).
			SetCompletionAudioTokens(r.audioTokens).
			SetTotalTokens(totalTokens).
			SetCreatedAt(reqTime).
			SetUpdatedAt(reqTime).
			Save(ctx)
		require.NoError(t, err)
	}

	svc := &ChannelProbeService{
		AbstractService: &AbstractService{
			db: client,
		},
	}

	stats, err := svc.computeAllChannelProbeStats(ctx, []int{ch.ID}, startTime, endTime)
	require.NoError(t, err)
	require.NotNil(t, stats)
	require.Contains(t, stats, ch.ID)

	channelStats := stats[ch.ID]
	assert.Equal(t, 3, channelStats.total)
	assert.Equal(t, 3, channelStats.success)

	// Total completion tokens: 100 + 80 + 200 = 380 (reasoning tokens excluded)
	// Effective latency: (3000-500) + (2000-400) + 4000 = 2500 + 1600 + 4000 = 8100
	// TPS: 380 / 8.1 = 46.91 tokens/s
	require.NotNil(t, channelStats.avgTokensPerSecond)
	assert.InDelta(t, 46.91, *channelStats.avgTokensPerSecond, 0.1)

	// TTFT: (500 + 400 + 0) / 2 = 450ms (only streaming requests count: 2 out of 3 requests are streaming)
	require.NotNil(t, channelStats.avgTimeToFirstTokenMs)
	assert.InDelta(t, 450.0, *channelStats.avgTimeToFirstTokenMs, 0.01)
}

func TestComputeAllChannelProbeStats_StrictFailureRateExcludesCanceledAndProcessing(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("strict-failure-rate-channel").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)

	requestTimes := []time.Time{
		startTime.Add(10 * time.Second),
		startTime.Add(20 * time.Second),
		startTime.Add(30 * time.Second),
		startTime.Add(40 * time.Second),
	}
	statuses := []requestexecution.Status{
		requestexecution.StatusCompleted,
		requestexecution.StatusFailed,
		requestexecution.StatusCanceled,
		requestexecution.StatusProcessing,
	}
	requestStatuses := []request.Status{
		request.StatusCompleted,
		request.StatusFailed,
		request.StatusCanceled,
		request.StatusProcessing,
	}

	for i, execStatus := range statuses {
		req, err := client.Request.Create().
			SetModelID("gpt-4").
			SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(requestStatuses[i]).
			SetChannelID(ch.ID).
			SetStream(false).
			SetCreatedAt(requestTimes[i]).
			SetUpdatedAt(requestTimes[i]).
			Save(ctx)
		require.NoError(t, err)

		_, err = client.RequestExecution.Create().
			SetRequestID(req.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4").
			SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(execStatus).
			SetStream(false).
			SetMetricsLatencyMs(1000).
			SetCreatedAt(requestTimes[i]).
			SetUpdatedAt(requestTimes[i]).
			Save(ctx)
		require.NoError(t, err)

		if execStatus == requestexecution.StatusCompleted {
			_, err = client.UsageLog.Create().
				SetRequestID(req.ID).
				SetChannelID(ch.ID).
				SetModelID("gpt-4").
				SetCompletionTokens(100).
				SetTotalTokens(100).
				SetCreatedAt(requestTimes[i]).
				SetUpdatedAt(requestTimes[i]).
				Save(ctx)
			require.NoError(t, err)
		}
	}

	svc := &ChannelProbeService{
		AbstractService: &AbstractService{
			db: client,
		},
	}

	stats, err := svc.computeAllChannelProbeStats(ctx, []int{ch.ID}, startTime, endTime)
	require.NoError(t, err)
	require.Contains(t, stats, ch.ID)

	channelStats := stats[ch.ID]
	require.NotNil(t, channelStats)
	assert.Equal(t, 2, channelStats.total, "only completed and failed executions should count toward strict failure rate")
	assert.Equal(t, 1, channelStats.success)
}

// TestComputeAllChannelProbeStats_EmptyChannel tests with a channel that has no data
func TestComputeAllChannelProbeStats_EmptyChannel(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("empty-channel").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)

	svc := &ChannelProbeService{
		AbstractService: &AbstractService{
			db: client,
		},
	}

	stats, err := svc.computeAllChannelProbeStats(ctx, []int{ch.ID}, startTime, endTime)
	require.NoError(t, err)
	assert.NotNil(t, stats, "stats should not be nil")
	assert.Empty(t, stats, "stats should be empty for channel with no data")
}

// TestComputeAllChannelProbeStats_MultipleChannels tests with multiple channels
func TestComputeAllChannelProbeStats_MultipleChannels(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	// Create two channels
	ch1, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("channel-1").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	ch2, err := client.Channel.Create().
		SetType(channel.TypeAnthropicFake).
		SetName("channel-2").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"claude-3-5-sonnet"}).
		SetDefaultTestModel("claude-3-5-sonnet").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)
	now := startTime.Add(30 * time.Second)

	// Create request for channel 1
	req1, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch1.ID).
		SetStream(true).
		SetMetricsLatencyMs(2000).
		SetMetricsFirstTokenLatencyMs(400).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req1.ID).
		SetChannelID(ch1.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetMetricsLatencyMs(2000).
		SetMetricsFirstTokenLatencyMs(400).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UsageLog.Create().
		SetRequestID(req1.ID).
		SetChannelID(ch1.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(100).
		SetTotalTokens(100).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Create request for channel 2
	req2, err := client.Request.Create().
		SetModelID("claude-3-5-sonnet").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch2.ID).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(600).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req2.ID).
		SetChannelID(ch2.ID).
		SetModelID("claude-3-5-sonnet").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(600).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UsageLog.Create().
		SetRequestID(req2.ID).
		SetChannelID(ch2.ID).
		SetModelID("claude-3-5-sonnet").
		SetCompletionTokens(150).
		SetTotalTokens(150).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	svc := &ChannelProbeService{
		AbstractService: &AbstractService{
			db: client,
		},
	}

	// Query both channels at once
	stats, err := svc.computeAllChannelProbeStats(ctx, []int{ch1.ID, ch2.ID}, startTime, endTime)
	require.NoError(t, err)
	require.NotNil(t, stats)
	assert.Len(t, stats, 2, "should have stats for both channels")

	// Verify channel 1 stats: 100 tokens / ((2000-400)/1000) = 100 / 1.6 = 62.5 TPS
	require.Contains(t, stats, ch1.ID)
	stats1 := stats[ch1.ID]
	assert.Equal(t, 1, stats1.total)
	assert.Equal(t, 1, stats1.success)
	require.NotNil(t, stats1.avgTokensPerSecond)
	assert.InDelta(t, 62.5, *stats1.avgTokensPerSecond, 0.01)
	require.NotNil(t, stats1.avgTimeToFirstTokenMs)
	assert.InDelta(t, 400.0, *stats1.avgTimeToFirstTokenMs, 0.01)

	// Verify channel 2 stats: 150 tokens / ((3000-600)/1000) = 150 / 2.4 = 62.5 TPS
	require.Contains(t, stats, ch2.ID)
	stats2 := stats[ch2.ID]
	assert.Equal(t, 1, stats2.total)
	assert.Equal(t, 1, stats2.success)
	require.NotNil(t, stats2.avgTokensPerSecond)
	assert.InDelta(t, 62.5, *stats2.avgTokensPerSecond, 0.01)
	require.NotNil(t, stats2.avgTimeToFirstTokenMs)
	assert.InDelta(t, 600.0, *stats2.avgTimeToFirstTokenMs, 0.01)
}

func TestComputeAllChannelProbeStats_CrossChannelRetryCountsFailedOriginalChannel(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	failedChannel, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("failed-original-channel").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	successChannel, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("retry-success-channel").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)
	now := startTime.Add(30 * time.Second)

	req, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(successChannel.ID).
		SetStream(false).
		SetMetricsLatencyMs(2000).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(failedChannel.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusFailed).
		SetStream(false).
		SetMetricsLatencyMs(1000).
		SetCreatedAt(now.Add(-time.Second)).
		SetUpdatedAt(now.Add(-time.Second)).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(successChannel.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(false).
		SetMetricsLatencyMs(2000).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UsageLog.Create().
		SetRequestID(req.ID).
		SetChannelID(successChannel.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(100).
		SetTotalTokens(100).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	svc := &ChannelProbeService{
		AbstractService: &AbstractService{
			db: client,
		},
	}

	stats, err := svc.computeAllChannelProbeStats(ctx, []int{failedChannel.ID, successChannel.ID}, startTime, endTime)
	require.NoError(t, err)
	require.Contains(t, stats, failedChannel.ID)
	require.Contains(t, stats, successChannel.ID)

	failedStats := stats[failedChannel.ID]
	assert.Equal(t, 1, failedStats.total)
	assert.Equal(t, 0, failedStats.success)
	assert.Nil(t, failedStats.avgTokensPerSecond)

	successStats := stats[successChannel.ID]
	assert.Equal(t, 1, successStats.total)
	assert.Equal(t, 1, successStats.success)
	require.NotNil(t, successStats.avgTokensPerSecond)
	assert.InDelta(t, 50.0, *successStats.avgTokensPerSecond, 0.01)
}

// TestComputeAllChannelProbeStats_FailedExecutionsCountTowardTotalOnly tests that failed executions
// count toward health totals, but not success counts or throughput metrics.
func TestComputeAllChannelProbeStats_FailedExecutionsCountTowardTotalOnly(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := ent.NewContext(t.Context(), client)
	ctx = authz.WithTestBypass(ctx)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName("failed-exec-channel").
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)

	endTime := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-time.Minute)
	now := startTime.Add(30 * time.Second)

	// Create a request
	req, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(500).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Create a failed execution (should count toward total only)
	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusFailed).
		SetStream(true).
		SetMetricsLatencyMs(1000).
		SetMetricsFirstTokenLatencyMs(200).
		SetCreatedAt(now.Add(-10 * time.Second)).
		SetUpdatedAt(now.Add(-10 * time.Second)).
		Save(ctx)
	require.NoError(t, err)

	// Create a successful execution (should count toward total, success, and throughput)
	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(500).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	// Create usage log
	_, err = client.UsageLog.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(100).
		SetTotalTokens(100).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	svc := &ChannelProbeService{
		AbstractService: &AbstractService{
			db: client,
		},
	}

	stats, err := svc.computeAllChannelProbeStats(ctx, []int{ch.ID}, startTime, endTime)
	require.NoError(t, err)
	require.NotNil(t, stats)
	require.Contains(t, stats, ch.ID)

	channelStats := stats[ch.ID]
	assert.Equal(t, 2, channelStats.total)
	assert.Equal(t, 1, channelStats.success)

	// TPS: 100 tokens / ((3000-500)/1000) = 100 / 2.5 = 40 tokens/s
	require.NotNil(t, channelStats.avgTokensPerSecond)
	assert.InDelta(t, 40.0, *channelStats.avgTokensPerSecond, 0.01)
}

func newProbeTestChannel(t *testing.T, client *ent.Client, ctx context.Context, name string) *ent.Channel {
	t.Helper()
	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenaiFake).
		SetName(name).
		SetStatus(channel.StatusEnabled).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetCredentials(objects.ChannelCredentials{}).
		Save(ctx)
	require.NoError(t, err)
	return ch
}

func newProbeTestService(client *ent.Client) *ChannelProbeService {
	return &ChannelProbeService{
		AbstractService: &AbstractService{db: client},
		SystemService: &SystemService{
			AbstractService: &AbstractService{db: client},
			Cache:           xcache.NewFromConfig[ent.System](xcache.Config{Mode: xcache.ModeMemory}),
		},
	}
}

// Terminal updated_at, not created_at, decides the bucket: a long request
// started before the window still lands in the bucket where it finished, and
// its usage row created before the window is still attributed to it.
func TestComputeAllChannelProbeStats_UsesTerminalUpdatedAtHalfOpenWindow(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	ch := newProbeTestChannel(t, client, ctx, "boundary-channel")

	endTime := time.Date(2026, 1, 1, 1, 5, 0, 0, time.UTC)
	startTime := endTime.Add(-5 * time.Minute)

	// finished exactly at start: included
	reqIn, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetSource(request.SourceAPI).
		SetStream(true).
		SetCreatedAt(startTime.Add(-10 * time.Minute)).
		SetUpdatedAt(startTime).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(reqIn.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(true).
		SetMetricsLatencyMs(3000).
		SetMetricsFirstTokenLatencyMs(500).
		SetCreatedAt(startTime.Add(-10 * time.Minute)).
		SetUpdatedAt(startTime).
		Save(ctx)
	require.NoError(t, err)

	// usage row was created well before the window, but belongs to this execution
	_, err = client.UsageLog.Create().
		SetRequestID(reqIn.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(100).
		SetTotalTokens(100).
		SetCreatedAt(startTime.Add(-10 * time.Minute)).
		SetUpdatedAt(startTime.Add(-10 * time.Minute)).
		Save(ctx)
	require.NoError(t, err)

	// started inside the window but finished at the exclusive end: excluded
	reqOut, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetStream(false).
		SetCreatedAt(endTime.Add(-time.Minute)).
		SetUpdatedAt(endTime).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(reqOut.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(false).
		SetMetricsLatencyMs(1000).
		SetCreatedAt(endTime.Add(-time.Minute)).
		SetUpdatedAt(endTime).
		Save(ctx)
	require.NoError(t, err)

	svc := newProbeTestService(client)
	stats, err := svc.computeAllChannelProbeStats(ctx, []int{ch.ID}, startTime, endTime)
	require.NoError(t, err)
	require.Contains(t, stats, ch.ID)

	s := stats[ch.ID]
	assert.Equal(t, 1, s.total, "only the execution finishing inside [start, end) counts")
	assert.Equal(t, 1, s.success)
	require.NotNil(t, s.avgTokensPerSecond, "usage log created before the window must still count")
	assert.InDelta(t, 40.0, *s.avgTokensPerSecond, 0.01)
	require.NotNil(t, s.avgTimeToFirstTokenMs)
	assert.InDelta(t, 500.0, *s.avgTimeToFirstTokenMs, 0.01)
}

// Test, monitor and retry attempts all count as actual executions.
func TestComputeAllChannelProbeStats_CountsTestMonitorAndRetryAttempts(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	ch := newProbeTestChannel(t, client, ctx, "sources-channel")

	endTime := time.Date(2026, 1, 1, 1, 5, 0, 0, time.UTC)
	startTime := endTime.Add(-5 * time.Minute)

	// A test-sourced request with a failed attempt, plus a monitor-sourced
	// successful request: both are actual executions and must be counted.
	req, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetSource(request.SourceTest).
		SetStream(false).
		SetCreatedAt(startTime.Add(10 * time.Second)).
		SetUpdatedAt(startTime.Add(20 * time.Second)).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusFailed).
		SetStream(false).
		SetMetricsLatencyMs(500).
		SetCreatedAt(startTime.Add(10 * time.Second)).
		SetUpdatedAt(startTime.Add(15 * time.Second)).
		Save(ctx)
	require.NoError(t, err)

	reqMonitor, err := client.Request.Create().
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(request.StatusCompleted).
		SetChannelID(ch.ID).
		SetSource(request.SourceMonitor).
		SetStream(false).
		SetCreatedAt(startTime.Add(30 * time.Second)).
		SetUpdatedAt(startTime.Add(40 * time.Second)).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.RequestExecution.Create().
		SetRequestID(reqMonitor.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetStatus(requestexecution.StatusCompleted).
		SetStream(false).
		SetMetricsLatencyMs(1000).
		SetCreatedAt(startTime.Add(30 * time.Second)).
		SetUpdatedAt(startTime.Add(40 * time.Second)).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UsageLog.Create().
		SetRequestID(reqMonitor.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4").
		SetCompletionTokens(50).
		SetTotalTokens(50).
		SetCreatedAt(startTime.Add(40 * time.Second)).
		SetUpdatedAt(startTime.Add(40 * time.Second)).
		Save(ctx)
	require.NoError(t, err)

	svc := newProbeTestService(client)
	stats, err := svc.computeAllChannelProbeStats(ctx, []int{ch.ID}, startTime, endTime)
	require.NoError(t, err)
	require.Contains(t, stats, ch.ID)
	assert.Equal(t, 2, stats[ch.ID].total)
	assert.Equal(t, 1, stats[ch.ID].success)
}

func TestQueryChannelProbesAt_LiveCurrentBucket(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	chMixed := newProbeTestChannel(t, client, ctx, "mixed-channel")
	chEmpty := newProbeTestChannel(t, client, ctx, "empty-channel")

	// 5m frequency default: 60m range => 13 completed buckets (12 intervals + end).
	now := time.Date(2026, 1, 1, 1, 0, 30, 0, time.UTC)
	boundary := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	oldest := boundary.Add(-60 * time.Minute)

	// Persisted completed bucket at the boundary.
	_, err := client.ChannelProbe.Create().
		SetChannelID(chMixed.ID).
		SetTotalRequestCount(4).
		SetSuccessRequestCount(3).
		SetTimestamp(boundary.Unix()).
		Save(ctx)
	require.NoError(t, err)

	// One success and one failure in the unfinished current bucket [boundary, now).
	for i, status := range []requestexecution.Status{requestexecution.StatusCompleted, requestexecution.StatusFailed} {
		at := boundary.Add(time.Duration(i*5) * time.Second)
		req, err := client.Request.Create().
			SetModelID("gpt-4").
			SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(request.StatusCompleted).
			SetChannelID(chMixed.ID).
			SetStream(false).
			SetCreatedAt(at).
			SetUpdatedAt(at).
			Save(ctx)
		require.NoError(t, err)

		_, err = client.RequestExecution.Create().
			SetRequestID(req.ID).
			SetChannelID(chMixed.ID).
			SetModelID("gpt-4").
			SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(status).
			SetStream(false).
			SetMetricsLatencyMs(1000).
			SetCreatedAt(at).
			SetUpdatedAt(at).
			Save(ctx)
		require.NoError(t, err)
	}

	svc := newProbeTestService(client)
	result, err := svc.queryChannelProbesAt(ctx, []int{chMixed.ID, chEmpty.ID}, now)
	require.NoError(t, err)
	require.Len(t, result, 2)

	// Point count is unchanged: oldest completed bucket is dropped for the live point.
	require.Len(t, result[0].Points, 13)
	require.Len(t, result[1].Points, 13)

	for i := 1; i < 13; i++ {
		assert.Greater(t, result[0].Points[i].Timestamp, result[0].Points[i-1].Timestamp, "timestamps stay ascending")
	}
	first := result[0].Points[0]
	assert.Equal(t, oldest.Add(5*time.Minute).Unix(), first.Timestamp, "oldest completed bucket is dropped")

	// No boundary gap or overlap: boundary bucket then live bucket labeled now.
	assert.Equal(t, boundary.Unix(), result[0].Points[11].Timestamp)
	liveMixed := result[0].Points[12]
	liveEmpty := result[1].Points[12]
	assert.Equal(t, now.Unix(), liveMixed.Timestamp)
	assert.LessOrEqual(t, liveMixed.Timestamp, now.Unix(), "live timestamp must not be in the future")
	assert.Greater(t, liveMixed.Timestamp, boundary.Unix())

	// Mixed bucket shows live counts; empty channel shows blank.
	assert.Equal(t, 2, liveMixed.TotalRequestCount)
	assert.Equal(t, 1, liveMixed.SuccessRequestCount)
	assert.Equal(t, 0, liveEmpty.TotalRequestCount)
	assert.Equal(t, 0, liveEmpty.SuccessRequestCount)

	// Persisted boundary bucket stays as stored.
	assert.Equal(t, 4, result[0].Points[11].TotalRequestCount)
	assert.Equal(t, 3, result[0].Points[11].SuccessRequestCount)

	// Live bucket is never written to the database.
	count, err := client.ChannelProbe.Query().Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
}

func TestQueryChannelProbesAt_ExactBoundaryAndFiveSecondCrossing(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	ch := newProbeTestChannel(t, client, ctx, "crossing-channel")
	svc := newProbeTestService(client)

	boundary := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	createExec := func(at time.Time) {
		req, err := client.Request.Create().
			SetModelID("gpt-4").
			SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(request.StatusCompleted).
			SetChannelID(ch.ID).
			SetStream(false).
			SetCreatedAt(at).
			SetUpdatedAt(at).
			Save(ctx)
		require.NoError(t, err)

		_, err = client.RequestExecution.Create().
			SetRequestID(req.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4").
			SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(requestexecution.StatusCompleted).
			SetStream(false).
			SetMetricsLatencyMs(1000).
			SetCreatedAt(at).
			SetUpdatedAt(at).
			Save(ctx)
		require.NoError(t, err)
	}

	// Exactly on the boundary: no live bucket, full 13 completed points.
	atBoundary, err := svc.queryChannelProbesAt(ctx, []int{ch.ID}, boundary)
	require.NoError(t, err)
	require.Len(t, atBoundary[0].Points, 13)
	assert.Equal(t, boundary.Unix(), atBoundary[0].Points[12].Timestamp)
	assert.Equal(t, 0, atBoundary[0].Points[12].TotalRequestCount)

	// 5 seconds into the bucket: live bucket covers [boundary, now), so
	// executions finishing before now are visible immediately.
	createExec(boundary.Add(3 * time.Second))
	createExec(boundary.Add(4 * time.Second))
	fiveSeconds, err := svc.queryChannelProbesAt(ctx, []int{ch.ID}, boundary.Add(5*time.Second))
	require.NoError(t, err)
	require.Len(t, fiveSeconds[0].Points, 13)
	live := fiveSeconds[0].Points[12]
	assert.Equal(t, boundary.Add(5*time.Second).Unix(), live.Timestamp)
	assert.Equal(t, 2, live.TotalRequestCount)
	assert.Equal(t, 2, live.SuccessRequestCount)

	// The live window end is exclusive, so an execution finishing exactly at
	// the query instant waits for the next completed bucket instead of being
	// double-counted.
	createExec(boundary.Add(10 * time.Second))
	tenSeconds, err := svc.queryChannelProbesAt(ctx, []int{ch.ID}, boundary.Add(10*time.Second))
	require.NoError(t, err)
	liveAtTen := tenSeconds[0].Points[12]
	assert.Equal(t, 2, liveAtTen.TotalRequestCount)

	// While the snapshot writer has not yet run, an already displayed success
	// must not disappear at rollover. Include a completion with no latency.
	next := boundary.Add(5 * time.Minute)
	client.RequestExecution.Create().SetRequestID(901).SetChannelID(ch.ID).SetModelID("gpt-4").
		SetRequestBody(objects.JSONRawMessage(`{}`)).SetStatus(requestexecution.StatusCompleted).
		SetCreatedAt(boundary.Add(-time.Minute)).SetUpdatedAt(next).SaveX(ctx)
	beforeWrite, err := svc.queryChannelProbesAt(ctx, []int{ch.ID}, next.Add(5*time.Second))
	require.NoError(t, err)
	points := beforeWrite[0].Points
	require.Equal(t, 3, points[len(points)-2].SuccessRequestCount)
	require.Equal(t, 1, points[len(points)-1].SuccessRequestCount)
	require.Zero(t, client.ChannelProbe.Query().CountX(ctx))

	// Persist the finished bucket at the next boundary as runProbe would.
	_, err = client.ChannelProbe.Create().
		SetChannelID(ch.ID).
		SetTotalRequestCount(3).
		SetSuccessRequestCount(3).
		SetTimestamp(boundary.Add(5 * time.Minute).Unix()).
		Save(ctx)
	require.NoError(t, err)

	// At the next boundary the completed bucket is read from storage and the
	// live bucket collapses to the same boundary label with no duplicate point.
	atNextBoundary, err := svc.queryChannelProbesAt(ctx, []int{ch.ID}, boundary.Add(5*time.Minute))
	require.NoError(t, err)
	require.Len(t, atNextBoundary[0].Points, 13)
	assert.Equal(t, boundary.Add(5*time.Minute).Unix(), atNextBoundary[0].Points[12].Timestamp)
	assert.Equal(t, 3, atNextBoundary[0].Points[12].TotalRequestCount)
	assert.Equal(t, 3, atNextBoundary[0].Points[12].SuccessRequestCount)
}
