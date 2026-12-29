package api

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

func TestGroupHealthProjectGroupWindowAndTiming(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:routing_group_health?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	at := time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC)
	project := client.Project.Create().SetName("selected").SaveX(ctx).ID
	other := client.Project.Create().SetName("foreign").SaveX(ctx).ID
	parent := func(proj int, source request.Source, group string) int {
		return client.Request.Create().SetProjectID(proj).SetModelID(group).SetSource(source).
			SetStatus(request.StatusCompleted).SetRequestBody([]byte(`{}`)).SaveX(ctx).ID
	}
	apiRequest := parent(project, request.SourceAPI, "any")
	attempt := func(ch, req, proj int, status requestexecution.Status, stream bool, when time.Time, latency, first *int64) {
		if req == apiRequest {
			req = parent(project, request.SourceAPI, "any")
		}
		client.RequestExecution.Create().SetProjectID(proj).SetChannelID(ch).SetRequestID(req).
			SetModelID("provider-model").SetCreatedAt(when).SetUpdatedAt(when).SetStatus(status).SetStream(stream).
			SetNillableMetricsLatencyMs(latency).SetNillableMetricsFirstTokenLatencyMs(first).
			SetRequestBody([]byte(`{}`)).SaveX(ctx)
	}
	for i := range 49 {
		attempt(11, apiRequest, project, requestexecution.StatusFailed, false, at.Add(time.Duration(i-60)*time.Minute), nil, nil)
	}
	attempt(11, apiRequest, project, requestexecution.StatusCompleted, true, at, new(int64(900)), nil)
	// A quieter, currently excluded channel must still get its own window. Equal
	// timestamps sort by execution ID. Canceled/failed and absent values do not dilute the means.
	when := at.Add(-2 * time.Hour)
	attempt(12, apiRequest, project, requestexecution.StatusCompleted, true, when, new(int64(200)), new(int64(0)))
	attempt(12, apiRequest, project, requestexecution.StatusCanceled, true, when, new(int64(9999)), new(int64(9999)))
	attempt(12, apiRequest, project, requestexecution.StatusCompleted, false, when, new(int64(400)), new(int64(9000)))
	attempt(12, apiRequest, project, requestexecution.StatusCompleted, true, when, nil, nil)
	attempt(12, apiRequest, project, requestexecution.StatusFailed, true, when, new(int64(9999)), new(int64(9999)))
	attempt(12, apiRequest, project, requestexecution.StatusProcessing, false, when, nil, nil)
	attempt(12, apiRequest, project, requestexecution.StatusCompleted, true, at.Add(-25*time.Hour), nil, nil)
	attempt(12, apiRequest, project, requestexecution.StatusCompleted, true, at.Add(time.Hour), nil, nil)
	for _, req := range []int{parent(other, request.SourceAPI, "any"), parent(project, request.SourceAPI, "gpt"), parent(project, request.SourceMonitor, "any"), parent(project, request.SourceTest, "any")} {
		attempt(12, req, project, requestexecution.StatusFailed, false, at, nil, nil)
	}
	attempt(12, apiRequest, other, requestexecution.StatusFailed, false, at, nil, nil)
	preview := &orchestrator.RoutingPreview{InboundModel: "client-alias", MappedModel: "any", CapturedAt: at}
	for _, id := range []int{12, 11, 12, 13} {
		preview.Members = append(preview.Members, orchestrator.RoutingPreviewMember{RoutingGroupMember: orchestrator.RoutingGroupMember{ChannelID: id}, Eligible: id == 11})
	}
	api := &routingGroupsAPI{client: client}
	require.NoError(t, api.attachGroupHealth(ctx, 0, preview))
	require.Nil(t, preview.Members[0].RecentHealth, "no project is not an empty success history")
	require.NoError(t, api.attachGroupHealth(ctx, project, preview))
	quiet := preview.Members[0].RecentHealth
	require.Equal(t, []string{"success", "canceled", "success", "success", "failure"}, quiet.Results)
	require.Equal(t, 300.0, *quiet.AvgResponseMs)
	require.Equal(t, 0.0, *quiet.AvgFirstTokenMs)
	require.Same(t, quiet, preview.Members[2].RecentHealth)
	busy := preview.Members[1].RecentHealth
	require.Len(t, busy.Results, 48)
	require.Equal(t, "success", busy.Results[47])
	require.Equal(t, 900.0, *busy.AvgResponseMs)
	require.Nil(t, busy.AvgFirstTokenMs)
	require.Equal(t, []string{}, preview.Members[3].RecentHealth.Results)
	require.Nil(t, preview.Members[3].RecentHealth.AvgResponseMs)

	health := &biz.GroupFailoverHealth{}
	api.channelService = &biz.ChannelService{GroupFailover: health}
	preview.Members[0].ActualModels = []string{"provider-model"}
	preview.Members[2].ActualModels = []string{"other-model"}
	for _, check := range []biz.ChannelCheck{
		{Project: project, Channel: 12, Model: "provider-model", ID: "execution:1"},
		{Project: project, Channel: 12, Model: "provider-model", ID: "run:2"},
		{Project: other, Channel: 12, Model: "other-model", ID: "run:3"},
		{Project: project, Channel: 13, Model: "other-model", ID: "execution:4"},
	} {
		health.ConfirmCheck(ctx, check, at, at)
	}
	require.NoError(t, api.attachGroupHealth(ctx, project, preview))
	require.Equal(t, 2, preview.Members[0].RecentHealth.CheckSuccesses)
	require.Zero(t, preview.Members[2].RecentHealth.CheckSuccesses)
	require.Equal(t, append(slices.Clone(quiet.Results), "failure"), preview.Members[0].RecentHealth.Results, "the gpt request used this same channel and upstream model")
	require.Empty(t, preview.Members[2].RecentHealth.Results)
	require.Equal(t, quiet.AvgResponseMs, preview.Members[0].RecentHealth.AvgResponseMs)
	keyCtx := contexts.WithAPIKey(ctx, &ent.APIKey{ID: 5, ProjectID: project})
	require.NoError(t, api.attachGroupHealth(keyCtx, project, preview))
	require.Zero(t, preview.Members[0].RecentHealth.CheckSuccesses)
}

func TestGroupHealthRecentCrossGroupSuccessAndRetry(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:group_recovery?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	at := time.Date(2026, 12, 26, 9, 11, 0, 0, time.UTC)
	pid := client.Project.Create().SetName("selected").SaveX(ctx).ID
	parent := func(group string, key int) int {
		return client.Request.Create().SetProjectID(pid).SetAPIKeyID(key).SetModelID(group).SetSource(request.SourceAPI).
			SetStatus(request.StatusCompleted).SetRequestBody([]byte(`{}`)).SaveX(ctx).ID
	}
	add := func(id int, status requestexecution.Status, ago time.Duration) {
		client.RequestExecution.Create().SetChannelID(76).SetRequestID(id).SetModelID("gpt-6.3-astra").SetProjectID(pid).
			SetStatus(status).SetCreatedAt(at.Add(-3 * time.Hour)).SetUpdatedAt(at.Add(-ago)).SetRequestBody([]byte(`{}`)).SaveX(ctx)
	}
	id := parent("glm", 5)
	add(id, requestexecution.StatusFailed, 2*time.Hour)
	add(id, requestexecution.StatusCompleted, 0)
	add(parent("any", 5), requestexecution.StatusFailed, 2*time.Hour)
	add(parent("ds", 8), requestexecution.StatusFailed, time.Hour)
	p := &orchestrator.RoutingPreview{MappedModel: "any", CapturedAt: at, Members: []orchestrator.RoutingPreviewMember{
		{RoutingGroupMember: orchestrator.RoutingGroupMember{ChannelID: 76, ActualModels: []string{"gpt-6.3-astra"}}},
	}}
	api := &routingGroupsAPI{client: client}
	require.NoError(t, api.attachGroupHealth(contexts.WithAPIKey(ctx, &ent.APIKey{ID: 5, ProjectID: pid}), pid, p))
	h := p.Members[0].RecentHealth
	require.Equal(t, []string{"failure", "success"}, h.Results)
	require.InDelta(t, 0.8, *h.WeightedRate, 1e-8)
	require.NoError(t, api.attachGroupHealth(ctx, pid, p))
	require.InDelta(t, 1/1.75, *p.Members[0].RecentHealth.WeightedRate, 1e-8)
	for _, tc := range []struct{ wins, decided, probes, want float64 }{
		{2, 3, 2, 2.5 / 3.5}, {0, 1, 200, .2}, {0, 9, 200, .1}, {0.25, 1.25, 0, .2},
	} {
		sample := groupHealthSamples{wins: tc.wins, decided: tc.decided}
		sample.finish(map[string]biz.CheckSummary{"m": {Weight: tc.probes}}, []string{"m"})
		require.InDelta(t, tc.want, *sample.WeightedRate, 1e-8)
	}
}

func TestGroupHealthBatchesAtomicAndBounded(t *testing.T) {
	base := enttest.NewEntClient(t, "sqlite3", "file:preview_health_batches?mode=memory&_fk=0")
	t.Cleanup(func() { _ = base.Close() })
	api := &routingGroupsAPI{client: ent.NewClient(ent.Driver(previewHistoryDriver{base.Driver()}))}
	preview := &orchestrator.RoutingPreview{MappedModel: "group", CapturedAt: time.Now().UTC()}
	for i := 1; i <= recentHealthBatch+1; i++ {
		preview.Members = append(preview.Members, orchestrator.RoutingPreviewMember{RoutingGroupMember: orchestrator.RoutingGroupMember{ChannelID: i}})
	}
	fault := &previewHistoryFault{beforeRead: func(_ context.Context, batch int) error {
		if batch == 2 {
			return errors.New("second batch failed")
		}
		return nil
	}}
	ctx := context.WithValue(t.Context(), previewHistoryFaultKey{}, fault)
	require.ErrorContains(t, api.attachGroupHealth(ctx, 1, preview), "second batch failed")
	require.Equal(t, 2, fault.batches)
	for _, member := range preview.Members {
		require.Nil(t, member.RecentHealth, "an earlier empty batch must not be passed off as complete")
	}
	for i := len(preview.Members) + 1; i <= recentHealthMaxChannels+1; i++ {
		preview.Members = append(preview.Members, orchestrator.RoutingPreviewMember{RoutingGroupMember: orchestrator.RoutingGroupMember{ChannelID: i}})
	}
	require.ErrorContains(t, api.attachGroupHealth(ctx, 1, preview), "exceeds the preview read budget")
	require.Equal(t, 2, fault.batches, "oversized groups must not queue more batches")
}

func TestGroupHealthTerminalUpdateWindowAndLastAttempt(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:group_health_boundary?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	pid := client.Project.Create().SetName("selected").SaveX(ctx).ID
	other := client.Project.Create().SetName("foreign").SaveX(ctx).ID
	parent := func(project int) int {
		return client.Request.Create().SetProjectID(project).SetModelID("group").SetSource(request.SourceAPI).
			SetStatus(request.StatusCompleted).SetRequestBody([]byte(`{}`)).SaveX(ctx).ID
	}
	add := func(req, project int, model string, status requestexecution.Status, created, ended time.Time, latency *int64) {
		client.RequestExecution.Create().SetChannelID(31).SetRequestID(req).SetProjectID(project).SetModelID(model).
			SetStatus(status).SetCreatedAt(created).SetUpdatedAt(ended).SetNillableMetricsLatencyMs(latency).
			SetRequestBody([]byte(`{}`)).SaveX(ctx)
	}
	// Started before the 24h window, finished inside it: the terminal update time
	// decides inclusion, so this long request is still sampled.
	add(parent(pid), pid, "actual", requestexecution.StatusCompleted, at.Add(-30*time.Hour), at.Add(-3*time.Hour), new(int64(100)))
	// Finished before the window opens, or after the preview snapshot: excluded.
	add(parent(pid), pid, "actual", requestexecution.StatusFailed, at.Add(-25*time.Hour), at.Add(-25*time.Hour), nil)
	add(parent(pid), pid, "actual", requestexecution.StatusFailed, at.Add(-time.Hour), at.Add(time.Hour), nil)
	// Failed retry followed by success: one recovered request, success only.
	recovered := parent(pid)
	add(recovered, pid, "actual", requestexecution.StatusFailed, at.Add(-2*time.Hour), at.Add(-2*time.Hour), nil)
	add(recovered, pid, "actual", requestexecution.StatusCompleted, at.Add(-2*time.Hour), at.Add(-70*time.Minute), new(int64(200)))
	// Success followed by a failed retry: the last terminal attempt is the failure.
	relapsed := parent(pid)
	add(relapsed, pid, "actual", requestexecution.StatusCompleted, at.Add(-2*time.Hour), at.Add(-2*time.Hour), new(int64(999)))
	add(relapsed, pid, "actual", requestexecution.StatusFailed, at.Add(-2*time.Hour), at.Add(-65*time.Minute), nil)
	// Equal terminal timestamps: the higher execution ID is the last attempt.
	tied := parent(pid)
	add(tied, pid, "actual", requestexecution.StatusFailed, at.Add(-time.Hour), at.Add(-30*time.Minute), nil)
	add(tied, pid, "actual", requestexecution.StatusCompleted, at.Add(-time.Hour), at.Add(-30*time.Minute), new(int64(300)))
	// A later attempt for a different actual model is outside this target's scope.
	otherModel := parent(pid)
	add(otherModel, pid, "actual", requestexecution.StatusCompleted, at.Add(-time.Hour), at.Add(-25*time.Minute), new(int64(400)))
	add(otherModel, pid, "different", requestexecution.StatusCompleted, at.Add(-time.Hour), at.Add(-20*time.Minute), new(int64(500)))
	// Non-terminal and foreign-project rows never vote.
	add(parent(pid), pid, "actual", requestexecution.StatusProcessing, at.Add(-time.Hour), at.Add(-time.Hour), nil)
	add(parent(other), other, "actual", requestexecution.StatusFailed, at.Add(-time.Hour), at.Add(-time.Hour), nil)

	p := &orchestrator.RoutingPreview{MappedModel: "group", CapturedAt: at, Members: []orchestrator.RoutingPreviewMember{
		{RoutingGroupMember: orchestrator.RoutingGroupMember{ChannelID: 31, ActualModels: []string{"actual"}}},
	}}
	api := &routingGroupsAPI{client: client}
	require.NoError(t, api.attachGroupHealth(ctx, pid, p))
	h := p.Members[0].RecentHealth
	require.Equal(t, []string{"success", "success", "failure", "success", "success"}, h.Results)
	require.Equal(t, 250.0, *h.AvgResponseMs)
	require.Nil(t, h.AvgFirstTokenMs)
	// Display weight follows terminal update age with a one-hour half-life.
	wins := biz.RecentHealthWeight(3*time.Hour) + biz.RecentHealthWeight(70*time.Minute) +
		biz.RecentHealthWeight(30*time.Minute) + biz.RecentHealthWeight(25*time.Minute)
	decided := wins + biz.RecentHealthWeight(65*time.Minute)
	require.InDelta(t, wins/decided, *h.WeightedRate, 1e-9)
}

func TestGroupHealthSparseExecutionPlan(t *testing.T) {
	// Only narrow metadata, two projects, four channels. No real DB, bodies
	// or credentials. Use the actual query and the application's SQLite driver.
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	at := time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC)
	_, err = db.ExecContext(ctx, `CREATE TABLE requests(id INTEGER PRIMARY KEY,project_id INTEGER,source TEXT,model_id TEXT,api_key_id INTEGER);
		CREATE TABLE request_executions(id INTEGER PRIMARY KEY,channel_id INTEGER,created_at DATETIME,request_id INTEGER,project_id INTEGER,status TEXT,stream BOOLEAN,metrics_latency_ms INTEGER,metrics_first_token_latency_ms INTEGER,updated_at DATETIME,model_id TEXT);
		CREATE INDEX request_executions_by_channel_id_created_at ON request_executions(channel_id,created_at);
		CREATE INDEX request_executions_by_channel_id_updated_at_id ON request_executions(channel_id,updated_at,id);
		CREATE INDEX request_executions_by_request_id_created_at ON request_executions(request_id,created_at);
		CREATE INDEX request_executions_by_status_created_at_metrics ON request_executions(status,created_at,request_id,id,channel_id,stream,metrics_latency_ms,metrics_first_token_latency_ms);
		WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<2048)
		INSERT INTO requests SELECT x,1+x%2,'api',CASE WHEN x IN (2,4) THEN 'rare' ELSE 'common' END,1+x%2 FROM n`)
	require.NoError(t, err)
	// Two attempts per request. The earlier failures started before the
	// window but finished inside it. Count only the later terminal results.
	_, err = db.ExecContext(ctx, `INSERT INTO request_executions SELECT id,1+id%4,?,id,project_id,'failed',1,300,100,?,model_id FROM requests`, at.Add(-30*time.Hour), at.Add(-time.Hour))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO request_executions SELECT id+100000,1+id%4,?,id,project_id,'completed',1,300,100,?,model_id FROM requests`, at.Add(-time.Minute), at.Add(-time.Second))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "ANALYZE")
	require.NoError(t, err)
	for _, tc := range []struct {
		group string
		count int
	}{{"common", 96}, {"rare", 2}, {"none", 0}} {
		targets := []groupHealthTarget{{0, 1, []string{tc.group}}, {1, 3, []string{tc.group}}}
		q, args := groupHealthQuery(dialect.SQLite, targets, 1, new(1), "alias", at)
		plan, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		require.NoError(t, err)
		var detail []string
		for plan.Next() {
			var a, b, c int
			var step string
			require.NoError(t, plan.Scan(&a, &b, &c, &step))
			detail = append(detail, step)
		}
		require.NoError(t, plan.Err())
		require.NoError(t, plan.Close())
		steps := strings.Join(detail, "; ")
		require.Contains(t, steps, "request_executions_by_channel_id_updated_at_id", "must drive from the terminal-update index")
		require.NotContains(t, steps, "request_executions_by_channel_id_created_at", "must not scan by creation time")
		require.NotContains(t, steps, "SCAN e")
		require.NotContains(t, q, "request_body")
		require.NotContains(t, q, "response_body")
		require.NotContains(t, q, "ROW_NUMBER")
		start := time.Now()
		for range 8 {
			rows, err := db.QueryContext(ctx, q, args...)
			require.NoError(t, err)
			count := 0
			for rows.Next() {
				count++
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
			require.Equal(t, tc.count, count)
		}
		t.Logf("2048 narrow rows, 2 channels, group=%s returned=%d; 8 SELECTs=%s; plan=%s", tc.group, tc.count, time.Since(start), steps)
	}
}
