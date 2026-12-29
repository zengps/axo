package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axobench"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

type benchFixture struct {
	ctx      context.Context
	seed     context.Context
	db       *ent.Client
	row      *ent.Channel
	channels *biz.ChannelService
	limiter  *orchestrator.ChannelLimiterManager
	claude   *AnthropicHandlers
	codex    *OpenAIHandlers
}

func newBenchFixture(t *testing.T, serve http.HandlerFunc) *benchFixture {
	t.Helper()
	server := httptest.NewServer(serve)
	t.Cleanup(server.Close)
	db := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { _ = db.Close() })
	seed := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	project := db.Project.Create().SetName("bench").SaveX(seed)
	ctx := contexts.WithUser(t.Context(), &ent.User{ID: 7, IsOwner: true})
	ctx = contexts.WithProjectID(ctx, project.ID)
	cache := xcache.Config{Mode: xcache.ModeMemory}
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: db, CacheConfig: cache})
	require.NoError(t, system.SetRetryPolicy(seed, &biz.RetryPolicy{
		Enabled: true, MaxChannelRetries: 3, MaxSingleChannelRetries: 2, EmptyResponseDetection: true,
		OMPErrorInterception: true, HoldOnTotalFailure: true, HoldMaxWaitSeconds: 3,
	}))
	create := func(name, key string, status channel.Status) *ent.Channel {
		return db.Channel.Create().SetType(channel.TypeDeepseekAnthropic).SetName(name).SetStatus(status).
			SetBaseURL(server.URL + "/v1").SetCredentials(objects.ChannelCredentials{APIKey: key}).
			SetSettings(&objects.ChannelSettings{PassThroughBody: new(true), ModelMappings: []objects.ModelMapping{{From: "group", To: "fixture"}}}).
			SetSupportedModels([]string{"fixture", "other"}).SetDefaultTestModel("other").SaveX(seed)
	}
	create("same site", "other-account", channel.StatusEnabled)
	row := create("selected", "selected-account", channel.StatusDisabled)
	hc := httpclient.NewHttpClientWithClient(server.Client())
	channels := biz.NewChannelService(biz.ChannelServiceParams{Ent: db, CacheConfig: cache, SystemService: system, HttpClient: hc})
	t.Cleanup(channels.Stop)
	usage := biz.NewUsageLogService(db, system, channels)
	storage := biz.NewDataStorageService(biz.DataStorageServiceParams{Client: db, CacheConfig: cache, SystemService: system})
	live := biz.NewLiveStreamRegistry()
	requests := biz.NewRequestService(db, cache, system, usage, storage, live)
	rules := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: db, CacheConfig: cache})
	t.Cleanup(rules.Stop)
	limiter := orchestrator.NewChannelLimiterManager()
	handler := func(inbound transformer.Inbound) *ChatCompletionHandlers {
		return &ChatCompletionHandlers{ChatCompletionOrchestrator: orchestrator.NewChatCompletionOrchestrator(
			channels, nil, requests, hc, inbound, system, usage, nil, nil, rules, live, limiter, nil,
		)}
	}
	return &benchFixture{ctx: ctx, seed: seed, db: db, row: row, channels: channels, limiter: limiter,
		claude: &AnthropicHandlers{ChatCompletionHandlers: handler(anthropic.NewInboundTransformer())},
		codex:  &OpenAIHandlers{ResponseCompletionHandlers: handler(responses.NewInboundTransformer())}}
}

func (f *benchFixture) pin(model, cli string) (*BenchPin, error) {
	gid := fmt.Sprintf("gid://axonhub/%s/%d", ent.TypeChannel, f.row.ID)
	return NewBenchPin(f.ctx, f.db, f.claude, f.codex, f.channels, gid, model, cli)
}

func TestBenchPinCodexToMessagesSingleDispatch(t *testing.T) {
	var calls atomic.Int32
	f := newBenchFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != "/v1/messages" || r.URL.RawQuery != "" ||
			gjson.GetBytes(body, "model").Str != "fixture" || !gjson.GetBytes(body, "messages").IsArray() ||
			r.Header.Get("X-Api-Key") != "selected-account" || r.Header.Get("Authorization") != "" ||
			r.Header.Get("X-Forged") != "" || r.Header.Get("User-Agent") == "forged" {
			t.Error("unexpected route, credential, protocol or client header")
		}
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 2 {
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"fixture rate limit"}}`)
			return
		}
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"fixture","content":[{"type":"text","text":"answer"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	})
	// Simulate a detached admin request retaining a finished transaction, a
	// trace and a mutable credential container. None belongs to a CLI turn.
	tx, err := f.db.Tx(f.seed)
	require.NoError(t, err)
	f.ctx = ent.NewTxContext(ent.NewContext(f.ctx, tx.Client()), tx)
	f.ctx = contexts.WithSource(f.ctx, request.SourceAPI)
	f.ctx = contexts.WithChannelAPIKey(f.ctx, "outer-key")
	f.ctx = contexts.WithTrace(f.ctx, &ent.Trace{ID: 99})
	require.NoError(t, tx.Rollback())
	f.row.Update().SetStatus(channel.StatusEnabled).SaveX(f.seed)
	pin, err := f.pin("fixture", "codex")
	require.NoError(t, err)
	require.Equal(t, "selected", pin.ChannelName)
	for i, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
		if i == 1 {
			f.row.Update().SetStatus(channel.StatusDisabled).SaveX(f.seed)
			require.NoError(t, f.channels.ReloadEnabledChannelsCache(f.seed))
			require.Nil(t, f.channels.GetEnabledChannel(f.row.ID))
		}
		w := httptest.NewRecorder()
		pin.Serve(f.ctx, w, http.Header{"Authorization": {"Bearer local"}, "X-Api-Key": {"local"}, "User-Agent": {"forged"}, "X-Forged": {"yes"}},
			[]byte(`{"model":"fixture","input":"question","max_output_tokens":128,"stream":false}`))
		require.Equal(t, status, w.Code, w.Body.String())
		require.EqualValues(t, i+1, calls.Load())
		require.Zero(t, f.limiter.ActiveAttempts(f.row.ID))
		if status == http.StatusOK {
			require.Contains(t, w.Body.String(), "answer")
		} else {
			require.Equal(t, "false", w.Header().Get("X-Should-Retry"))
			require.Equal(t, "12", w.Header().Get("Retry-After"))
			require.True(t, gjson.Get(w.Body.String(), "error").Exists())
		}
	}
	projectID, _ := contexts.GetProjectID(f.ctx)
	requests := f.db.Request.Query().AllX(f.seed)
	require.Len(t, requests, 2)
	for _, req := range requests {
		require.Equal(t, request.SourceTest, req.Source)
		require.Equal(t, projectID, req.ProjectID)
		require.Equal(t, f.row.ID, req.ChannelID)
		require.Zero(t, req.TraceID)
	}
	execs := f.db.RequestExecution.Query().AllX(f.seed)
	require.Len(t, execs, 2)
	for _, exec := range execs {
		require.Equal(t, f.row.ID, exec.ChannelID)
		require.Equal(t, "fixture", exec.ModelID)
	}
	require.Equal(t, channel.StatusDisabled, f.db.Channel.GetX(f.seed, f.row.ID).Status)
	require.Nil(t, f.channels.ChannelMetricsSnapshots([]int{f.row.ID})[f.row.ID])
	source, _ := contexts.GetSource(f.ctx)
	key, _ := contexts.GetChannelAPIKey(f.ctx)
	require.Equal(t, request.SourceAPI, source)
	require.Equal(t, "outer-key", key)
}

type benchFlushWriter struct {
	*httptest.ResponseRecorder
	onDelta func()
}

func (w *benchFlushWriter) Flush() {
	w.ResponseRecorder.Flush()
	if w.onDelta != nil && strings.Contains(w.Body.String(), "early answer") {
		w.onDelta()
		w.onDelta = nil
	}
}

func TestBenchPinMessagesLiveStreamAndAlias(t *testing.T) {
	delta := make(chan struct{}, 1)
	f := newBenchFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(body, "model").Str != "fixture" || r.Header.Get("Anthropic-Beta") != "context-1m-2025-08-07" {
			t.Error("local alias leaked upstream or feature negotiation lost")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"fixture","content":[],"usage":{"input_tokens":3,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"early answer"}}

`)
		w.(http.Flusher).Flush()
		select {
		case <-delta:
		case <-time.After(3 * time.Second):
			t.Error("client never saw the delta before upstream completion")
		}
		io.WriteString(w, `event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}

event: message_stop
data: {"type":"message_stop"}

`)
	})
	pin, err := f.pin("fixture", "claude")
	require.NoError(t, err)
	project, _ := contexts.GetProjectID(f.ctx)
	require.Zero(t, f.limiter.ActiveAttempts(f.row.ID))
	w := &benchFlushWriter{httptest.NewRecorder(), func() {
		defer close(delta)
		require.Equal(t, 1, f.limiter.ActiveAttempts(f.row.ID))
		parent := f.db.Request.Query().OnlyX(f.seed)
		require.Equal(t, request.StatusProcessing, parent.Status)
		require.Equal(t, []int{parent.ID}, orchestrator.RequestActivity(project).BenchRequestIDs)
	}}
	pin.Serve(f.ctx, w, http.Header{"Anthropic-Beta": {"context-1m-2025-08-07"}},
		[]byte(`{"model":"fixture[1m]","messages":[{"role":"user","content":"question"}],"max_tokens":128,"stream":true,"safeguards":{}}`))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Header().Get("Content-Type"), "text/event-stream")
	require.Empty(t, w.Header().Get("Access-Control-Allow-Origin"))
	require.Contains(t, w.Body.String(), "message_stop")
	require.NotContains(t, w.Body.String(), "event: error")
	require.Zero(t, f.limiter.ActiveAttempts(f.row.ID))
	require.Empty(t, orchestrator.RequestActivity(project).BenchRequestIDs)
	require.Equal(t, request.SourceTest, f.db.Request.Query().OnlyX(f.seed).Source)
}

func TestDisabledChannelKeepsMonitoringIndependentOfRegularRouting(t *testing.T) {
	if err := axobench.CheckClient("codex"); err != nil {
		t.Skip("local Codex CLI required to validate that scheduled probes can be configured")
	}
	var upstreamCalls atomic.Int32
	f := newBenchFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg_fixture","type":"message","role":"assistant","model":"fixture","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
	})
	svc := axobench.New(t.TempDir())
	t.Cleanup(svc.Close)
	keepalive := svc.Keepalive()
	router := gin.New()
	registerBenchRuns(router.Group("/admin/axo/bench"), f.db, f.channels, f.claude, f.codex, svc, keepalive)
	registerBenchRuns(router.Group("/admin/axo/bench/keepalive"), f.db, f.channels, f.claude, f.codex, keepalive, nil)

	projectID, ok := contexts.GetProjectID(f.ctx)
	require.True(t, ok)
	channelID := fmt.Sprintf("gid://axonhub/%s/%d", ent.TypeChannel, f.row.ID)
	const local = "http://127.0.0.1:18892"
	post := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, local+"/admin/axo/bench"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:40132"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", local)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(f.ctx))
		return w
	}

	group := fmt.Sprintf(`{"name":"Disabled route","enabled":true,"interval_minutes":10080,"targets":[{"channel_id":%q,"model":"fixture","cli":"codex"}]}`, channelID)
	w := post("/groups", group)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"enabled":true`)
	require.Len(t, svc.Groups(projectID), 1)

	schedule := fmt.Sprintf(`{"channel_id":%q,"model":"fixture","cli":"codex","interval_minutes":10080}`, channelID)
	w = post("/keepalive/schedules", schedule)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), channelID)
	readingSchedules, err := keepalive.Schedules(projectID)
	require.NoError(t, err)
	require.Len(t, readingSchedules, 1)

	w = post("/keepalive/groups", group)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	readingGroup := keepalive.Groups(projectID)[0]
	require.NotEqual(t, svc.Groups(projectID)[0].ID, readingGroup.ID)
	require.True(t, readingGroup.Enabled)
	require.NoError(t, keepalive.SetTasks(projectID, []string{"读论文"}))
	// No papers: still allow pausing, but never start a client or a new timer.
	paused := strings.Replace(group, `"enabled":true`, `"id":"`+readingGroup.ID+`","enabled":false`, 1)
	w = post("/keepalive/groups", paused)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.False(t, keepalive.Groups(projectID)[0].Enabled)
	for _, w := range []*httptest.ResponseRecorder{post("/keepalive/groups", group), post("/keepalive/groups/"+readingGroup.ID+"/next", "")} {
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), "论文")
	}
	require.Len(t, keepalive.Groups(projectID), 1)
	require.True(t, svc.Groups(projectID)[0].Enabled)
	unchanged, err := keepalive.Schedules(projectID)
	require.NoError(t, err)
	require.Equal(t, readingSchedules, unchanged)
	require.Equal(t, channel.StatusDisabled, f.db.Channel.GetX(f.seed, f.row.ID).Status)
	require.Zero(t, upstreamCalls.Load(), "saving a monitoring plan does not start a client or an upstream request")
	require.Zero(t, f.db.RequestExecution.Query().CountX(f.seed))
}
func TestBenchPinRejectsAmbiguityAndChangesBeforeSending(t *testing.T) {
	f := newBenchFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("rejected request reached upstream")
		w.WriteHeader(http.StatusBadRequest)
	})
	_, err := f.pin("group", "codex")
	require.Error(t, err)
	_, err = f.pin("fixture", "other")
	require.Error(t, err)
	_, err = NewBenchPin(f.ctx, f.db, f.claude, f.codex, f.channels, "gid://axonhub/Project/1", "fixture", "codex")
	require.Error(t, err)
	pin, err := f.pin("fixture", "codex")
	require.NoError(t, err)
	for _, body := range []string{
		`{"model":"other","input":"q"}`, `{"model":"other","model":"fixture","input":"q"}`,
		`{"model":"fixture","mo\u0064el":"other","input":"q"}`, `{"model":"fixture","MODEL":"other","input":"q"}`,
		`{"model":"fixture","messages":[]}`, `{"model":"fixture","input":"q","url":"https://example.invalid"}`,
		`{"model":"fixture","input":"q","tools":[{"type":"mcp","server_url":"https://example.invalid"}]}`,
		`{"model":"fixture","input":"q","previous_response_id":"outside-this-run"}`,
	} {
		w := httptest.NewRecorder()
		pin.Serve(f.ctx, w, nil, []byte(body))
		require.Equal(t, 4, w.Code/100, body)
	}
	valid := []byte(`{"model":"fixture","input":"q"}`)
	other := contexts.WithProjectID(contexts.WithUser(t.Context(), &ent.User{ID: 7}), 999)
	w := httptest.NewRecorder()
	pin.Serve(other, w, nil, valid)
	require.Equal(t, http.StatusForbidden, w.Code)
	f.row.Update().SetCredentials(objects.ChannelCredentials{APIKey: "replacement-account"}).SaveX(f.seed)
	w = httptest.NewRecorder()
	pin.Serve(f.ctx, w, nil, valid)
	require.Equal(t, http.StatusConflict, w.Code)
	for _, settings := range []*objects.ChannelSettings{
		{BodyOverrideOperations: []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "model", Value: "other"}}},
		{OverrideHeaders: []objects.HeaderEntry{{Key: "X-Api-Key", Value: "other-account"}}},
	} {
		f.row.Update().SetSettings(settings).SaveX(f.seed)
		pin, err = f.pin("fixture", "codex")
		require.NoError(t, err)
		w = httptest.NewRecorder()
		pin.Serve(f.ctx, w, nil, valid)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	}
	f.row.Update().SetCredentials(objects.ChannelCredentials{APIKeys: []string{"one", "two"}}).SaveX(f.seed)
	_, err = f.pin("fixture", "codex")
	require.Error(t, err)
	f.row.Update().SetCredentials(objects.ChannelCredentials{APIKey: "one"}).SetStatus(channel.StatusArchived).SaveX(f.seed)
	_, err = f.pin("fixture", "codex")
	require.Error(t, err)
	require.Zero(t, f.db.RequestExecution.Query().CountX(f.seed))
}
