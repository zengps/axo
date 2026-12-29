package biz

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/pkg/xredis"
)

func newRequestStickyTestService(
	t *testing.T,
	systemCacheConfig xcache.Config,
	requestCacheConfig xcache.Config,
) (context.Context, *ent.Client, *RequestService) {
	t.Helper()

	client := enttest.NewEntClient(t, "sqlite3", "file:request_sticky_"+time.Now().Format("20060102150405.000000000")+"?mode=memory&_fk=1")
	t.Cleanup(func() { client.Close() })

	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	systemService := NewSystemService(SystemServiceParams{
		CacheConfig: systemCacheConfig,
		Ent:         client,
	})
	channelService := NewChannelServiceForTest(client)
	usageLogService := NewUsageLogService(client, systemService, channelService)
	dataStorageService := NewDataStorageService(DataStorageServiceParams{
		SystemService: systemService,
		CacheConfig:   systemCacheConfig,
		Client:        client,
	})

	return ctx, client, NewRequestService(client, requestCacheConfig, systemService, usageLogService, dataStorageService, NewLiveStreamRegistry())
}

func createRequestStickyScope(t *testing.T, ctx context.Context, client *ent.Client) (*ent.Thread, *ent.Trace, *ent.Channel) {
	t.Helper()

	projectEntity, err := client.Project.Create().
		SetName("request-sticky-project").
		SetStatus(project.StatusActive).
		Save(ctx)
	require.NoError(t, err)

	threadEntity, err := client.Thread.Create().
		SetProjectID(projectEntity.ID).
		SetThreadID("request-sticky-thread").
		Save(ctx)
	require.NoError(t, err)

	traceEntity, err := client.Trace.Create().
		SetProjectID(projectEntity.ID).
		SetThreadID(threadEntity.ID).
		SetTraceID("request-sticky-trace").
		Save(ctx)
	require.NoError(t, err)

	channelEntity, err := client.Channel.Create().
		SetName("request-sticky-channel").
		SetType(channel.TypeOpenai).
		SetBaseURL("https://example.com/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "test-key"}).
		SetSupportedModels([]string{"gpt-4"}).
		SetDefaultTestModel("gpt-4").
		SetStatus(channel.StatusEnabled).
		Save(ctx)
	require.NoError(t, err)

	return threadEntity, traceEntity, channelEntity
}

func createStickyRequest(
	t *testing.T,
	ctx context.Context,
	client *ent.Client,
	traceID int,
	channelID int,
	status request.Status,
	createdAt time.Time,
) *ent.Request {
	t.Helper()

	req, err := client.Request.Create().
		SetProjectID(1).
		SetTraceID(traceID).
		SetChannelID(channelID).
		SetModelID("gpt-4").
		SetFormat("openai/chat_completions").
		SetRequestBody([]byte(`{"model":"gpt-4"}`)).
		SetStatus(status).
		SetStream(false).
		SetCreatedAt(createdAt).
		Save(ctx)
	require.NoError(t, err)

	return req
}

func TestRequestService_ChannelAuditDoesNotCommitFailoverAffinity(t *testing.T) {
	cacheConfig := xcache.Config{Mode: xcache.ModeMemory}
	ctx, client, service := newRequestStickyTestService(t, cacheConfig, cacheConfig)
	threadEntity, traceEntity, channelEntity := createRequestStickyScope(t, ctx, client)
	req := createStickyRequest(t, ctx, client, traceEntity.ID, channelEntity.ID, request.StatusProcessing, time.Now())

	ctx = contexts.WithTrace(ctx, traceEntity)
	require.NoError(t, service.UpdateRequestChannelID(ctx, req.ID, channelEntity.ID))

	require.Equal(t, channelEntity.ID, client.Request.GetX(ctx, req.ID).ChannelID)
	assertAffinity := func(strategy string, want int) {
		t.Helper()
		traceID, err := service.GetPreviousChannelID(ctx, traceEntity.ID, strategy)
		require.NoError(t, err)
		threadID, err := service.GetPreviousChannelIDByThread(ctx, threadEntity.ID, strategy)
		require.NoError(t, err)
		require.Equal(t, want, traceID)
		require.Equal(t, want, threadID)
	}
	assertAffinity(LoadBalancerStrategyAdaptive, 0)
	assertAffinity(LoadBalancerStrategyFailover, 0)
	service.RememberSelectedChannel(ctx, req)
	assertAffinity(LoadBalancerStrategyAdaptive, channelEntity.ID)
	assertAffinity(LoadBalancerStrategyRoundRobin, channelEntity.ID)
	assertAffinity(LoadBalancerStrategyCircuitBreaker, channelEntity.ID)
	assertAffinity(LoadBalancerStrategyFailover, 0)
}

func TestRequestService_PreviousChannelCacheMissDoesNotQueryHistoricalRequests(t *testing.T) {
	cacheConfig := xcache.Config{Mode: xcache.ModeMemory}
	ctx, client, service := newRequestStickyTestService(t, cacheConfig, cacheConfig)
	threadEntity, traceEntity, channelEntity := createRequestStickyScope(t, ctx, client)
	createStickyRequest(t, ctx, client, traceEntity.ID, channelEntity.ID, request.StatusCompleted, time.Now())
	// Reads must not even try a DB fallback (including for completed history).
	cacheOnly := &RequestService{previousChannelCache: service.previousChannelCache}
	for _, strategy := range []string{LoadBalancerStrategyAdaptive, LoadBalancerStrategyFailover} {
		channelID, err := cacheOnly.GetPreviousChannelID(context.Background(), traceEntity.ID, strategy)
		require.NoError(t, err)
		require.Zero(t, channelID)
		channelID, err = cacheOnly.GetPreviousChannelIDByThread(context.Background(), threadEntity.ID, strategy)
		require.NoError(t, err)
		require.Zero(t, channelID)
	}
}

func TestRequestService_RedisSeparatesSelectedAndSuccessfulChannelAffinity(t *testing.T) {
	mr := miniredis.RunT(t)
	systemCacheConfig := xcache.Config{Mode: xcache.ModeMemory}
	requestCacheConfig := xcache.Config{
		Mode: xcache.ModeRedis,
		Redis: xredis.Config{
			Addr: mr.Addr(),
		},
	}
	ctx, client, service := newRequestStickyTestService(t, systemCacheConfig, requestCacheConfig)
	threadEntity, traceEntity, channelEntity := createRequestStickyScope(t, ctx, client)
	req := createStickyRequest(t, ctx, client, traceEntity.ID, channelEntity.ID, request.StatusProcessing, time.Now())

	require.NoError(t, service.UpdateRequestChannelID(ctx, req.ID, channelEntity.ID))
	require.Empty(t, mr.Keys())
	// Simulate a selection entry left behind by an old process. It remains
	// usable by non-failover strategies, but cannot establish a failover success.
	service.RememberSelectedChannel(contexts.WithTrace(ctx, traceEntity), req)
	legacyTrace := channelAffinityKey("axonhub:routing:previous-channel:v1", "trace", traceEntity.ID)
	legacyThread := channelAffinityKey("axonhub:routing:previous-channel:v1", "thread", threadEntity.ID)
	require.ElementsMatch(t, []string{legacyTrace, legacyThread}, mr.Keys())
	read, err := service.GetPreviousChannelID(ctx, traceEntity.ID, LoadBalancerStrategyFailover)
	require.NoError(t, err)
	require.Zero(t, read)
	mr.FastForward(10 * time.Minute)
	const successful = 12
	service.RememberSuccessfulFailoverChannel(ctx, traceEntity.ID, threadEntity.ID, successful)
	require.Equal(t, 20*time.Minute, mr.TTL(legacyTrace), "a failover success does not refresh legacy selection TTL")
	require.Equal(t, 20*time.Minute, mr.TTL(legacyThread))
	for _, scope := range []struct {
		id   int
		name string
		get  func(context.Context, int, string) (int, error)
	}{{traceEntity.ID, "trace", service.GetPreviousChannelID}, {threadEntity.ID, "thread", service.GetPreviousChannelIDByThread}} {
		id, err := scope.get(ctx, scope.id, LoadBalancerStrategyFailover)
		require.NoError(t, err)
		require.Equal(t, successful, id)
		id, err = scope.get(ctx, scope.id, LoadBalancerStrategyAdaptive)
		require.NoError(t, err)
		require.Equal(t, channelEntity.ID, id)
		require.Equal(t, 30*time.Minute, mr.TTL(channelAffinityKey(successfulFailoverChannelPrefix, scope.name, scope.id)))
	}
	continuity := OMPContinuity{ProjectID: 1, TraceID: traceEntity.ID, KeyID: 2, Group: "any", Model: "model"}
	service.RememberOMPChannel(ctx, continuity, successful)
	mr.FastForward(30 * time.Minute)
	read, err = service.GetPreviousChannelID(ctx, traceEntity.ID, LoadBalancerStrategyFailover)
	require.NoError(t, err)
	require.Zero(t, read)
	mr.FastForward(14 * time.Minute)
	require.Equal(t, successful, service.PreviousOMPChannel(ctx, continuity))
	other := continuity
	other.KeyID++
	require.Zero(t, service.PreviousOMPChannel(ctx, other))
	mr.FastForward(47 * time.Minute)
	require.Zero(t, service.PreviousOMPChannel(ctx, continuity))
}
