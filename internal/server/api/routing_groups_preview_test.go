package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
)

// Only the marked history SELECT or Key lookup can fault. Other reads and
// the native scorer use the real fixture. Service startup and cache refresh
// don't carry the marker, so aren't included in request query counts.
type previewHistoryFaultKey struct{}
type previewHistoryFault struct {
	beforeRead func(context.Context, int) error
	batches    int
	queries    []string
	keyError   error
}
type previewHistoryDriver struct{ dialect.Driver }

func (d previewHistoryDriver) Query(ctx context.Context, query string, args, v any) error {
	if f, _ := ctx.Value(previewHistoryFaultKey{}).(*previewHistoryFault); f != nil {
		f.queries = append(f.queries, query)
		if f.keyError != nil && strings.Contains(query, "FROM `api_keys`") {
			return f.keyError
		}
		if strings.Contains(query, "FROM request_executions AS e") {
			f.batches++
			if f.beforeRead != nil {
				if err := f.beforeRead(ctx, f.batches); err != nil {
					return err
				}
			}
		}
	}
	return d.Driver.Query(ctx, query, args, v)
}

func TestGroupPreviewHTTPCandidateOrderWithOptionalHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	base := enttest.NewEntClient(t, "sqlite3", "file:preview_http_optional?mode=memory&_fk=0")
	t.Cleanup(func() { _ = base.Close() })
	client := ent.NewClient(ent.Driver(previewHistoryDriver{base.Driver()})) // shares base's in-memory connection
	seed := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	project := client.Project.Create().SetName("preview project").SaveX(seed).ID
	foreign := client.Project.Create().SetName("other project").SaveX(seed).ID
	var outbound atomic.Int32
	hc := httpclient.NewHttpClientWithClient(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		outbound.Add(1)
		return nil, errors.New("preview fixture forbids outbound HTTP")
	})})
	cache := xcache.Config{Mode: xcache.ModeMemory}
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: client, CacheConfig: cache})
	require.NoError(t, system.SetModelSettings(seed, biz.SystemModelSettings{FallbackToChannelsOnModelNotFound: true}))
	channels := biz.NewChannelService(biz.ChannelServiceParams{Ent: client, CacheConfig: cache, SystemService: system, HttpClient: hc})
	t.Cleanup(channels.Stop)
	const group = "mapped-test-group"
	makeChannel := func(name string, weight int, status channel.Status) *ent.Channel {
		return client.Channel.Create().SetName(name).SetType(channel.TypeOpenai).SetStatus(status).SetOrderingWeight(weight).
			SetBaseURL("https://unused.invalid/v1").SetCredentials(objects.ChannelCredentials{APIKey: "fixture-only-secret"}).
			SetSupportedModels([]string{group}).SetDefaultTestModel(group).SaveX(seed)
	}
	high := makeChannel("high weight with live debt", 99, channel.StatusEnabled)
	low := makeChannel("lower weight without debt", 30, channel.StatusEnabled)
	disabled := makeChannel("disabled reference", 100, channel.StatusDisabled)
	channels.SetEnabledChannelsForTest([]*biz.Channel{{Channel: high}, {Channel: low}})
	channels.GroupFailover.Observe(group, high.ID, group, false, time.Now())
	key := client.APIKey.Create().SetProjectID(project).SetName("selected").SetKey("fixture-selected").
		SetProfiles(&objects.APIKeyProfiles{ActiveProfile: "test", Profiles: []objects.APIKeyProfile{{
			Name: "test", ModelIDs: []string{"client-alias"}, ModelMappings: []objects.ModelMapping{{From: "client-alias", To: group}},
		}}}).SaveX(seed)
	otherKey := client.APIKey.Create().SetProjectID(project).SetName("same project other key").SetKey("fixture-other").SaveX(seed)
	foreignKey := client.APIKey.Create().SetProjectID(foreign).SetName("foreign key").SetKey("fixture-foreign").SaveX(seed)
	streams := biz.NewLiveStreamRegistry()
	requests := biz.NewRequestService(client, cache, system, nil, nil, streams)
	o := orchestrator.NewChatCompletionOrchestrator(channels, nil, requests, hc, nil, system, nil, nil, nil, nil, streams, orchestrator.NewChannelLimiterManager(), nil)
	router := gin.New()
	RegisterRoutingGroups(router.Group("/admin"), RoutingGroupsParams{Client: client,
		OpenAI: &OpenAIHandlers{ChatCompletionHandlers: &ChatCompletionHandlers{ChatCompletionOrchestrator: o}},
	})
	owner := &ent.User{IsOwner: true, Status: user.StatusActivated}
	post := func(owner *ent.User, projectID, keyID int, name string, f *previewHistoryFault) *httptest.ResponseRecorder {
		// Fresh, non-bypassed context on every HTTP request.
		ctx := contexts.WithUser(context.Background(), owner)
		if projectID > 0 {
			ctx = contexts.WithProjectID(ctx, projectID)
		}
		if f != nil {
			ctx = context.WithValue(ctx, previewHistoryFaultKey{}, f)
		}
		body := fmt.Sprintf(`{"api_path":"openai_chat","inbound_model":%q,"strategy":"failover","stream":false,"prompt_tokens":1`, name)
		if keyID > 0 {
			body += fmt.Sprintf(`,"api_key_id":%d`, keyID)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/admin/axo/groups/preview", strings.NewReader(body+"}")))
		return w
	}
	decode := func(w *httptest.ResponseRecorder) orchestrator.RoutingPreview {
		t.Helper()
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "fixture-")
		var preview orchestrator.RoutingPreview
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &preview))
		require.Equal(t, group, preview.MappedModel)
		require.Equal(t, "failover", preview.EffectivePolicy.Strategy)
		require.Len(t, preview.Members, 3)
		return preview
	}
	empty := post(owner, project, key.ID, "client-alias", nil)
	baseline := decode(empty)
	require.NotContains(t, empty.Body.String(), "recent_health_unavailable")
	for _, m := range baseline.Members {
		require.Equal(t, &orchestrator.RoutingPreviewHealth{Results: []string{}}, m.RecentHealth)
	}
	// Configured order is disabled, high, low. The live failover debt moves
	// high below low, and disabled never gets a rank or score.
	for i, id := range []int{low.ID, high.ID, disabled.ID} {
		m := baseline.Members[i]
		require.Equal(t, id, m.ChannelID)
		require.Equal(t, 3-i, m.ConfiguredOrder)
		if i < 2 {
			require.True(t, m.Eligible)
			require.Equal(t, i+1, *m.RankMin)
			require.Equal(t, i+1, *m.RankMax)
			require.NotNil(t, m.Score)
		} else {
			require.False(t, m.Eligible)
			require.Nil(t, m.RankMin)
			require.Nil(t, m.Score)
		}
		baseline.Members[i].RecentHealth = nil
	}
	addSample := func(parentProject, execProject, parentKey int, status requestexecution.Status, ms int64) {
		r := client.Request.Create().SetProjectID(parentProject).SetAPIKeyID(parentKey).SetModelID(group).SetSource(request.SourceAPI).
			SetStatus(request.StatusCompleted).SetRequestBody([]byte(`{}`)).SaveX(seed)
		client.RequestExecution.Create().SetProjectID(execProject).SetRequestID(r.ID).SetChannelID(low.ID).SetModelID(group).
			SetStatus(status).SetStream(true).SetMetricsLatencyMs(ms).SetMetricsFirstTokenLatencyMs(ms / 2).
			SetRequestBody([]byte(`{}`)).SaveX(seed)
	}
	addSample(project, project, key.ID, requestexecution.StatusCompleted, 400)
	addSample(project, project, key.ID, requestexecution.StatusFailed, 9999)
	addSample(project, project, otherKey.ID, requestexecution.StatusCanceled, 9999)
	addSample(foreign, foreign, foreignKey.ID, requestexecution.StatusFailed, 9999)
	addSample(foreign, project, key.ID, requestexecution.StatusFailed, 9999) // corrupt parent/project edge
	normal := decode(post(owner, project, key.ID, "client-alias", nil))
	require.False(t, normal.RecentHealthUnavailable)
	require.Equal(t, []string{"success", "failure"}, normal.Members[0].RecentHealth.Results)
	require.Equal(t, 400.0, *normal.Members[0].RecentHealth.AvgResponseMs)
	require.Equal(t, 200.0, *normal.Members[0].RecentHealth.AvgFirstTokenMs)
	reads := &previewHistoryFault{}
	projectWide := decode(post(owner, project, 0, group, reads))
	require.Equal(t, []string{"success", "failure", "canceled"}, projectWide.Members[0].RecentHealth.Results)
	require.Equal(t, 1, reads.batches)
	// No Key was selected: a single-group preview should not fetch the Key picker
	// or query every enabled model. Only the requested model is needed, once.
	var models int
	for _, q := range reads.queries {
		require.NotContains(t, q, "`api_keys`")
		if strings.Contains(q, "FROM `models`") {
			models++
			require.Contains(t, q, "`model_id` = ?")
			require.NotContains(t, q, "model_card")
		}
	}
	require.Equal(t, 1, models)

	failure := &previewHistoryFault{beforeRead: func(context.Context, int) error { return errors.New("synthetic history read failure") }}
	assertUnavailable := func(w *httptest.ResponseRecorder) {
		t.Helper()
		got := decode(w)
		require.True(t, got.RecentHealthUnavailable)
		require.NotContains(t, w.Body.String(), `"recent_health":`)
		require.NotContains(t, w.Body.String(), "synthetic history read failure")
		require.Equal(t, baseline.Members, got.Members, "a missing display metric must not change any live score or rank")
	}
	assertUnavailable(post(owner, project, key.ID, "client-alias", failure))
	require.Equal(t, 1, failure.batches)
	for _, tc := range []struct {
		owner   *ent.User
		project int
		key     int
		model   string
		status  int
	}{
		{nil, project, key.ID, "client-alias", http.StatusUnauthorized},
		{&ent.User{Status: user.StatusActivated}, project, key.ID, "client-alias", http.StatusForbidden},
		{owner, project, foreignKey.ID, "client-alias", http.StatusBadRequest},
		{owner, 0, key.ID, "client-alias", http.StatusBadRequest},
		{owner, project, key.ID, "not-on-profile", http.StatusBadRequest},
	} {
		w := post(tc.owner, tc.project, tc.key, tc.model, failure)
		require.Equal(t, tc.status, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "members")
	}
	require.Equal(t, 1, failure.batches, "validation failures must not even attempt history")
	brokenAuth := &previewHistoryFault{keyError: errors.New("synthetic key lookup failure")}
	w := post(owner, project, key.ID, "client-alias", brokenAuth)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), "members")
	require.NotContains(t, w.Body.String(), "synthetic key lookup failure")
	require.Zero(t, brokenAuth.batches)

	// Hold just the optional read in one handler until its real context expires.
	// The competing request still returns its own native order without queuing
	// another history query; both handlers finish before the test exits.
	var concurrent *httptest.ResponseRecorder
	busy := &previewHistoryFault{}
	slow := &previewHistoryFault{beforeRead: func(ctx context.Context, _ int) error {
		concurrent = post(owner, project, key.ID, "client-alias", busy)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
			t.Fatal("optional query did not receive the preview deadline")
			return nil
		}
	}}
	assertUnavailable(post(owner, project, key.ID, "client-alias", slow))
	assertUnavailable(concurrent)
	require.Zero(t, busy.batches)
	require.Equal(t, 1, slow.batches)
	restored := decode(post(owner, project, key.ID, "client-alias", nil))
	require.Equal(t, normal.Members, restored.Members)
	require.False(t, restored.RecentHealthUnavailable)
	require.Zero(t, outbound.Load())
	require.Equal(t, 5, client.Request.Query().CountX(seed))
	require.Equal(t, 5, client.RequestExecution.Query().CountX(seed))
}
