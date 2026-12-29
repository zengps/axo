package gql

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
)

// setupPerformanceStatsResolver returns a query resolver on an empty SQLite database whose
// system timezone is the default UTC.
func setupPerformanceStatsResolver(t *testing.T) (*queryResolver, context.Context, *ent.Client) {
	t.Helper()

	resolver, ctx, client := setupTestQueryResolver(t)
	t.Cleanup(func() { _ = client.Close() })
	resolver.systemService = biz.NewSystemService(biz.SystemServiceParams{
		Ent:         client,
		CacheConfig: xcache.Config{Mode: xcache.ModeMemory},
	})

	return resolver, ctx, client
}

// Performance charts take one sample per request: its latest completed attempt with a positive
// latency, the higher id winning when two attempts share created_at. Failed and unmeasured attempts
// never count, a retried request bills its tokens once, streams exclude the time to first token, and
// the 30-day window opens at UTC midnight 29 days before today. Without probes, channel charts are
// built from executions.
func TestPerformanceStats_SampleLatestValidExecutionPerRequest(t *testing.T) {
	resolver, ctx, client := setupPerformanceStatsResolver(t)

	// The fixture and the resolvers must agree on the UTC day.
	if left := time.Until(time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)); left < 5*time.Second {
		time.Sleep(left)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	windowStart := today.AddDate(0, 0, -29)

	project := client.Project.Create().SetName("performance-stats").SaveX(ctx)
	newChannel := func(name, modelID string) int {
		return client.Channel.Create().
			SetType(channel.TypeOpenai).
			SetName(name).
			SetCredentials(objects.ChannelCredentials{APIKey: "key-" + name}).
			SetSupportedModels([]string{modelID}).
			SetDefaultTestModel(modelID).
			SetStatus(channel.StatusEnabled).
			SaveX(ctx).ID
	}
	fastChannel := newChannel("perf-fast-channel", "perf-fast")
	edgeChannel := newChannel("perf-edge-channel", "perf-edge")
	for modelID, name := range map[string]string{"perf-fast": "Perf Fast", "perf-edge": "Perf Edge"} {
		client.Model.Create().
			SetDeveloper("fixture").
			SetModelID(modelID).
			SetName(name).
			SetIcon("").
			SetGroup("").
			SetModelCard(&objects.ModelCard{}).
			SetSettings(&objects.ModelSettings{}).
			SaveX(ctx)
	}

	type attempt struct {
		status  requestexecution.Status
		at      time.Time
		stream  bool
		latency *int64
		ttft    *int64
	}
	// seed records one request with a single usage log, then its attempts in insertion (id) order.
	seed := func(modelID string, channelID int, completionTokens int64, attempts ...attempt) {
		last := attempts[len(attempts)-1]
		req := client.Request.Create().
			SetProjectID(project.ID).
			SetChannelID(channelID).
			SetModelID(modelID).
			SetCreatedAt(attempts[0].at).
			SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(request.Status(last.status)).
			SaveX(ctx)
		client.UsageLog.Create().
			SetRequestID(req.ID).
			SetProjectID(project.ID).
			SetChannelID(channelID).
			SetModelID(modelID).
			SetCreatedAt(last.at).
			SetCompletionTokens(completionTokens).
			SaveX(ctx)
		for _, a := range attempts {
			client.RequestExecution.Create().
				SetRequestID(req.ID).
				SetProjectID(project.ID).
				SetChannelID(channelID).
				SetModelID(modelID).
				SetCreatedAt(a.at).
				SetRequestBody(objects.JSONRawMessage(`{}`)).
				SetStatus(a.status).
				SetStream(a.stream).
				SetNillableMetricsLatencyMs(a.latency).
				SetNillableMetricsFirstTokenLatencyMs(a.ttft).
				SaveX(ctx)
		}
	}
	const completed, failed = requestexecution.StatusCompleted, requestexecution.StatusFailed
	ms := lo.ToPtr[int64]

	// Today, perf-fast, 100 tokens each: a retried stream request sampled from the later-inserted attempt
	// of a same-instant pair (1500ms - 500ms TTFT = 1000ms output), and a non-stream request (1000ms output).
	// Sampling the other attempt of the pair, or both, changes throughput, TTFT, tokens and latency.
	tie := today.Add(2 * time.Second)
	seed("perf-fast", fastChannel, 100,
		attempt{status: failed, at: today.Add(time.Second), stream: true, latency: ms(800), ttft: ms(200)},
		attempt{status: completed, at: tie, stream: true, latency: ms(3000), ttft: ms(1000)},
		attempt{status: completed, at: tie, stream: true, latency: ms(1500), ttft: ms(500)},
	)
	seed("perf-fast", fastChannel, 100, attempt{status: completed, at: today.Add(3 * time.Second), latency: ms(1000)})
	// Requests without a completed attempt that has a positive latency contribute nothing, tokens included.
	seed("perf-fast", fastChannel, 1000,
		attempt{status: completed, at: today.Add(4 * time.Second), latency: ms(0)},
		attempt{status: completed, at: today.Add(5 * time.Second)},
	)
	seed("perf-fast", fastChannel, 1000, attempt{status: failed, at: today.Add(6 * time.Second), latency: ms(100)})
	// perf-edge, 100 tokens over 500ms: the first instant of the window is in, one second earlier is out.
	seed("perf-edge", edgeChannel, 100, attempt{status: completed, at: windowStart, latency: ms(500)})
	seed("perf-edge", edgeChannel, 100, attempt{status: completed, at: windowStart.Add(-time.Second), latency: ms(500)})

	todayDate, edgeDate := today.Format(time.DateOnly), windowStart.Format(time.DateOnly)

	models, err := resolver.ModelPerformanceStats(ctx, nil)
	require.NoError(t, err)
	require.ElementsMatch(t, []*ModelPerformanceStat{
		{Date: todayDate, ModelID: "perf-fast", Throughput: lo.ToPtr(100.0), TtftMs: lo.ToPtr(500.0), RequestCount: 2},
		{Date: edgeDate, ModelID: "perf-edge", Throughput: lo.ToPtr(200.0), RequestCount: 1},
	}, models)

	channels, err := resolver.ChannelPerformanceStats(ctx, nil)
	require.NoError(t, err)
	require.ElementsMatch(t, []*ChannelPerformanceStat{
		{
			Date: todayDate, ChannelID: strconv.Itoa(fastChannel), ChannelName: "perf-fast-channel",
			Throughput: lo.ToPtr(100.0), TtftMs: lo.ToPtr(500.0), RequestCount: 2,
		},
		{
			Date: edgeDate, ChannelID: strconv.Itoa(edgeChannel), ChannelName: "perf-edge-channel",
			Throughput: lo.ToPtr(200.0), RequestCount: 1,
		},
	}, channels)

	for window, wantCount := range map[string]int{"day": 2, "allTime": 4} {
		modelHistory, err := resolver.ModelPerformanceStats(ctx, &window)
		require.NoError(t, err)
		channelHistory, err := resolver.ChannelPerformanceStats(ctx, &window)
		require.NoError(t, err)
		require.Equal(t, wantCount, lo.SumBy(modelHistory, func(s *ModelPerformanceStat) int { return s.RequestCount }), window)
		require.Equal(t, wantCount, lo.SumBy(channelHistory, func(s *ChannelPerformanceStat) int { return s.RequestCount }), window)
		rankedModels, err := resolver.FastestModels(ctx, FastestChannelsInput{TimeWindow: window})
		require.NoError(t, err)
		rankedChannels, err := resolver.FastestChannels(ctx, FastestChannelsInput{TimeWindow: window})
		require.NoError(t, err)
		require.Equal(t, wantCount, lo.SumBy(rankedModels, func(s *FastestModel) int { return s.RequestCount }), window)
		require.Equal(t, wantCount, lo.SumBy(rankedChannels, func(s *FastestChannel) int { return s.RequestCount }), window)
	}

	// Today's window holds only perf-fast: 200 tokens over 2000ms of output, 2500ms of total latency.
	type sample struct {
		Throughput   float64
		TokensCount  int
		LatencyMs    int
		RequestCount int
	}
	want := sample{Throughput: 100, TokensCount: 200, LatencyMs: 2500, RequestCount: 2}

	fastestChannels, err := resolver.FastestChannels(ctx, FastestChannelsInput{TimeWindow: "day"})
	require.NoError(t, err)
	require.Len(t, fastestChannels, 1)
	fc := fastestChannels[0]
	require.Equal(t, objects.GUID{Type: "Channel", ID: fastChannel}, fc.ChannelID)
	require.Equal(t, want, sample{fc.Throughput, fc.TokensCount, fc.LatencyMs, fc.RequestCount})

	fastestModels, err := resolver.FastestModels(ctx, FastestChannelsInput{TimeWindow: "day"})
	require.NoError(t, err)
	require.Len(t, fastestModels, 1)
	fm := fastestModels[0]
	require.Equal(t, "perf-fast", fm.ModelID)
	require.Equal(t, "Perf Fast", fm.ModelName)
	require.Equal(t, want, sample{fm.Throughput, fm.TokensCount, fm.LatencyMs, fm.RequestCount})
}

func TestPerformanceStats_EmptyDatabase(t *testing.T) {
	resolver, ctx, _ := setupPerformanceStatsResolver(t)

	models, err := resolver.ModelPerformanceStats(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, models)

	channels, err := resolver.ChannelPerformanceStats(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, channels)

	fastestChannels, err := resolver.FastestChannels(ctx, FastestChannelsInput{TimeWindow: "day"})
	require.NoError(t, err)
	require.Empty(t, fastestChannels)

	fastestModels, err := resolver.FastestModels(ctx, FastestChannelsInput{TimeWindow: "day"})
	require.NoError(t, err)
	require.Empty(t, fastestModels)
}

// The model catalog is optional display metadata: passthrough names, aliases and
// deleted model entries must neither discard real samples nor duplicate them.
func TestPerformanceStats_FastestModelsWithoutCatalogEntry(t *testing.T) {
	resolver, ctx, client := setupPerformanceStatsResolver(t)
	project := client.Project.Create().SetName("unregistered-models").SaveX(ctx)
	ch := client.Channel.Create().SetType(channel.TypeOpenai).SetName("passthrough").
		SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).
		SetSupportedModels([]string{"opus", "removed", "registered"}).SetDefaultTestModel("opus").SaveX(ctx)
	for _, entry := range []struct {
		id, name string
		deleted  int
	}{
		{"removed", "Old removed", 1},
		{"removed", "Older removed", 2},
		{"registered", "Old registered", 3},
		{"registered", "Registered model", 0},
	} {
		client.Model.Create().SetDeveloper("fixture").SetModelID(entry.id).SetName(entry.name).
			SetIcon("").SetGroup("").SetModelCard(&objects.ModelCard{}).
			SetSettings(&objects.ModelSettings{}).SetDeletedAt(entry.deleted).SaveX(ctx)
	}
	for _, modelID := range []string{"opus", "removed", "registered"} {
		req := client.Request.Create().SetProjectID(project.ID).SetChannelID(ch.ID).
			SetModelID(modelID).SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(request.StatusCompleted).SaveX(ctx)
		client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(project.ID).
			SetChannelID(ch.ID).SetModelID(modelID).SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(requestexecution.StatusCompleted).SetMetricsLatencyMs(1500).
			SetStream(true).SetMetricsFirstTokenLatencyMs(500).SaveX(ctx)
		client.UsageLog.Create().SetRequestID(req.ID).SetProjectID(project.ID).
			SetChannelID(ch.ID).SetModelID(modelID).SetCompletionTokens(100).SaveX(ctx)
	}
	for _, window := range []string{"day", "week", "month"} {
		t.Run(window, func(t *testing.T) {
			rows, err := resolver.FastestModels(ctx, FastestChannelsInput{TimeWindow: window})
			require.NoError(t, err)
			wantNames := map[string]string{"opus": "opus", "removed": "removed", "registered": "Registered model"}
			require.Len(t, rows, len(wantNames))
			for _, row := range rows {
				require.Equal(t, wantNames[row.ModelID], row.ModelName)
				require.Equal(t, 1, row.RequestCount)
				require.Equal(t, 100, row.TokensCount)
				require.Equal(t, 1500, row.LatencyMs)
				require.InDelta(t, 100.0, row.Throughput, 0.001)
			}
		})
	}
}

func TestPerformanceStats_FastestRankingsExcludeUnmeasurableSamples(t *testing.T) {
	resolver, ctx, client := setupPerformanceStatsResolver(t)
	project := client.Project.Create().SetName("valid-throughput-samples").SaveX(ctx)
	newChannel := func(name, modelID string) int {
		return client.Channel.Create().SetType(channel.TypeOpenai).SetName(name).
			SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).
			SetSupportedModels([]string{modelID}).SetDefaultTestModel(modelID).SaveX(ctx).ID
	}
	mixedChannel := newChannel("Mixed samples", "unregistered-mixed")
	fastChannel := newChannel("Fast samples", "registered-fast")
	invalidChannel := newChannel("No measurable samples", "unregistered-invalid")
	client.Model.Create().SetDeveloper("fixture").SetModelID("registered-fast").SetName("Fast model").
		SetIcon("").SetGroup("").SetModelCard(&objects.ModelCard{}).
		SetSettings(&objects.ModelSettings{}).SaveX(ctx)

	type attempt struct {
		stream  bool
		latency int64
		ttft    *int64
	}
	// A bounded synthetic fixture stays in all supported calendar windows.
	at := time.Now().UTC()
	seed := func(modelID string, channelID int, attempts ...attempt) {
		req := client.Request.Create().SetProjectID(project.ID).SetChannelID(channelID).
			SetModelID(modelID).SetRequestBody(objects.JSONRawMessage(`{}`)).
			SetStatus(request.StatusCompleted).SetCreatedAt(at).SaveX(ctx)
		client.UsageLog.Create().SetRequestID(req.ID).SetProjectID(project.ID).
			SetChannelID(channelID).SetModelID(modelID).SetCompletionTokens(100).
			SetCreatedAt(at).SaveX(ctx)
		for _, a := range attempts {
			client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(project.ID).
				SetChannelID(channelID).SetModelID(modelID).SetRequestBody(objects.JSONRawMessage(`{}`)).
				SetStatus(requestexecution.StatusCompleted).SetStream(a.stream).
				SetMetricsLatencyMs(a.latency).SetNillableMetricsFirstTokenLatencyMs(a.ttft).
				SetCreatedAt(at).SaveX(ctx)
		}
	}
	ms := lo.ToPtr[int64]
	seed("unregistered-mixed", mixedChannel, attempt{true, 1500, ms(500)})
	seed("unregistered-mixed", mixedChannel, attempt{true, 500, ms(500)})
	seed("unregistered-mixed", mixedChannel, attempt{true, 500, ms(600)})
	seed("registered-fast", fastChannel, attempt{false, 500, ms(1000)})
	seed("unregistered-invalid", invalidChannel, attempt{true, 500, ms(500)})
	// A later successful but unmeasurable attempt must not resurrect the earlier retry.
	seed("unregistered-invalid", invalidChannel, attempt{false, 500, nil}, attempt{true, 500, ms(600)})
	seed("unregistered-invalid", invalidChannel, attempt{false, 500, nil}, attempt{false, 0, nil})

	for _, window := range []string{"day", "week", "month"} {
		t.Run(window, func(t *testing.T) {
			channels, err := resolver.FastestChannels(ctx, FastestChannelsInput{TimeWindow: window})
			require.NoError(t, err)
			require.Equal(t, []*FastestChannel{
				{
					ChannelID: objects.GUID{Type: "Channel", ID: fastChannel}, ChannelName: "Fast samples",
					ChannelType: "openai", Throughput: 200, TokensCount: 100, LatencyMs: 500,
					RequestCount: 1, ConfidenceLevel: "low",
				},
				{
					ChannelID: objects.GUID{Type: "Channel", ID: mixedChannel}, ChannelName: "Mixed samples",
					ChannelType: "openai", Throughput: 100, TokensCount: 100, LatencyMs: 1500,
					RequestCount: 1, ConfidenceLevel: "low",
				},
			}, channels)

			models, err := resolver.FastestModels(ctx, FastestChannelsInput{TimeWindow: window})
			require.NoError(t, err)
			require.Equal(t, []*FastestModel{
				{
					ModelID: "registered-fast", ModelName: "Fast model", Throughput: 200,
					TokensCount: 100, LatencyMs: 500, RequestCount: 1, ConfidenceLevel: "low",
				},
				{
					ModelID: "unregistered-mixed", ModelName: "unregistered-mixed", Throughput: 100,
					TokensCount: 100, LatencyMs: 1500, RequestCount: 1, ConfidenceLevel: "low",
				},
			}, models)
		})
	}
}
