package axomonitor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/datastorage"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/stretchr/testify/require"
)

func TestScheduledProbeSurvivesColdStorageCacheWithoutHTTPContext(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"local-fixture","object":"chat.completion","model":"fixture","choices":[{"index":0,"message":{"role":"assistant","content":"21"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))
	}))
	defer upstream.Close()
	client := enttest.NewEntClient(t, "sqlite3", "file:monitor_cold_storage?mode=memory&_fk=0")
	defer client.Close()
	seed := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	_, err := client.Project.Create().SetName("local monitor fixture").Save(seed)
	require.NoError(t, err)
	storage, err := client.DataStorage.Create().SetName("local database").SetDescription("local fixture storage").SetPrimary(true).SetType(datastorage.TypeDatabase).
		SetSettings(&objects.DataStorageSettings{}).SetStatus(datastorage.StatusActive).Save(seed)
	require.NoError(t, err)
	ch, err := client.Channel.Create().SetName("local channel").SetType(channel.TypeOpenai).SetStatus(channel.StatusDisabled).SetBaseURL(upstream.URL).
		SetCredentials(objects.ChannelCredentials{APIKey: "fixture-key"}).SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").Save(seed)
	require.NoError(t, err)
	cacheConfig := xcache.Config{Mode: xcache.ModeMemory}
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: client, CacheConfig: cacheConfig})
	require.NoError(t, system.SetDefaultDataStorageID(seed, storage.ID))
	channels := biz.NewChannelServiceForTest(client)
	defer channels.Stop()
	require.NoError(t, channels.ReloadEnabledChannelsCache(seed))
	require.Nil(t, channels.GetEnabledChannel(ch.ID), "disabled routes remain excluded from ordinary traffic")
	dataStorage := &biz.DataStorageService{AbstractService: &biz.AbstractService{}, SystemService: system, Cache: xcache.NewFromConfig[ent.DataStorage](cacheConfig)}
	usage := biz.NewUsageLogService(client, system, channels)
	requests := biz.NewRequestService(client, cacheConfig, system, usage, dataStorage, biz.NewLiveStreamRegistry())
	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: client, CacheConfig: cacheConfig})
	defer protection.Stop()
	tester := orchestrator.NewTestChannelOrchestrator(channels, requests, system, usage, protection, httpclient.NewHttpClient())
	store, err := openStore(filepath.Join(t.TempDir(), "monitor.json"))
	require.NoError(t, err)
	input := TaskInput{Name: "cold cache", Targets: []Target{{ChannelID: ch.ID, Model: "fixture", CredentialID: axo.CredentialID("fixture-key")}}, IntervalMinutes: 10, Mode: ModeBasic}
	task, err := store.put("", input)
	require.NoError(t, err)
	input.Enabled = true
	_, err = store.put(task.ID, input)
	require.NoError(t, err)
	service := &Service{ctx: context.Background(), deps: Dependencies{Client: client, ChannelService: channels, Tester: tester}, store: store, gate: make(chan struct{}, 1), schedules: make(map[string]*schedule)}
	channels.GroupFailover = &biz.GroupFailoverHealth{}
	before := time.Now().Add(-time.Second)
	channels.GroupFailover.Observe("any", ch.ID, "fixture", false, before)
	channels.GroupFailover.Observe("any", ch.ID, "different-model", false, before)
	for _, source := range []string{"manual", "scheduled"} {
		// Each attempt must read the real storage row instead of borrowing a
		// client or a warm cache left by a prior authenticated browser request.
		dataStorage.Cache = xcache.NewFromConfig[ent.DataStorage](cacheConfig)
		sample, err := service.run(context.Background(), task.ID, RunInput{}, source)
		require.NoError(t, err)
		require.True(t, sample.OK, sample.Error)
		require.Equal(t, "21", sample.Reply)
		require.Equal(t, source, sample.Source)
		wantDebt := 1
		if source == "scheduled" {
			wantDebt = 0
		}
		require.Equal(t, wantDebt, channels.GroupFailover.Debt("any", ch.ID, "fixture", time.Now()))
		require.Equal(t, 2, channels.GroupFailover.Debt("any", ch.ID, "different-model", time.Now()))
	}
	require.EqualValues(t, 2, calls.Load())
	records, err := client.Request.Query().All(seed)
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.Equal(t, 2, channels.GroupFailover.RecentChecks(records[0].ProjectID, time.Now())[ch.ID]["fixture"].Count)
	require.Equal(t, storage.ID, records[0].DataStorageID)
	require.Equal(t, storage.ID, records[1].DataStorageID)
	for _, record := range records {
		require.Equal(t, request.SourceMonitor, record.Source)
		usage, err := client.UsageLog.Query().Where(usagelog.RequestIDEQ(record.ID)).Only(seed)
		require.NoError(t, err)
		require.Equal(t, usagelog.SourceMonitor, usage.Source)
	}
}
