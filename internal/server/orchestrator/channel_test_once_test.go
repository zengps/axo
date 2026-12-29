package orchestrator

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

const (
	panelKeyA         = "local-fixture-key-A"
	panelAnswer       = `{"id":"resp_local","object":"response","status":"completed","model":"fixture","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"local answer"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`
	panelHTML         = "<!doctype html><html>private fixture page</html>"
	panelGatewayError = `{"error":{"message":"fixture gateway unavailable","type":"server_error"}}`
)

// Use the real tester, HTTP transport and request/execution ledger. No retry
// setting is disabled in the fixture: two extra sends would be available to an
// ordinary request. Give the selected model a different name from the default.
type panelFixture struct {
	ctx       context.Context
	db        *ent.Client
	projectID int
	id        objects.GUID
	tester    *TestChannelOrchestrator
}

func newPanelFixture(t *testing.T, kind channel.Type, stream bool, creds objects.ChannelCredentials, serve http.HandlerFunc) panelFixture {
	t.Helper()
	path := "/v1/responses"
	if kind == channel.TypeOpenai {
		path = "/v1/chat/completions"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil || r.Method != http.MethodPost || r.URL.Path != path || wire.Model != "fixture" || wire.Stream != stream {
			t.Errorf("unexpected fixture request: %s %s model=%q stream=%v decode=%v", r.Method, r.URL.Path, wire.Model, wire.Stream, err)
			http.Error(w, "bad fixture request", http.StatusBadRequest)
			return
		}
		serve(w, r)
	}))
	t.Cleanup(server.Close)
	ctx, db := setupTest(t)
	projectID := createTestProject(t, ctx, db).ID
	create := db.Channel.Create().SetType(kind).SetName("Local panel fixture").SetStatus(channel.StatusEnabled).
		SetBaseURL(server.URL + "/v1").SetCredentials(creds).SetSupportedModels([]string{"fixture", "default"}).SetDefaultTestModel("default")
	if stream {
		create.SetPolicies(objects.ChannelPolicies{Stream: objects.CapabilityPolicyRequire})
	}
	row := create.SaveX(ctx)
	channels, requests, system, usage := setupTestServices(t, db)
	t.Cleanup(channels.Stop)
	require.NoError(t, system.SetRetryPolicy(ctx, &biz.RetryPolicy{
		Enabled: true, MaxChannelRetries: 3, MaxSingleChannelRetries: 2, EmptyResponseDetection: true,
		OMPErrorInterception: true, HoldOnTotalFailure: true, HoldMaxWaitSeconds: 3,
	}))
	rules := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: db})
	t.Cleanup(rules.Stop)
	return panelFixture{ctx: ctx, db: db, projectID: projectID, id: objects.GUID{Type: ent.TypeChannel, ID: row.ID},
		tester: NewTestChannelOrchestrator(channels, requests, system, usage, rules, httpclient.NewHttpClientWithClient(server.Client()))}
}

func (f panelFixture) panelContext() context.Context {
	return contexts.WithSource(contexts.WithProjectID(f.ctx, f.projectID), request.SourceTest)
}

func TestPanelClientOnlyRefusal(t *testing.T) {
	var calls atomic.Int32
	f := newPanelFixture(t, channel.TypeOpenaiResponses, false, objects.ChannelCredentials{APIKey: panelKeyA}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		if calls.Add(1) <= 3 {
			io.WriteString(w, `{"error":{"type":"forbidden","message":"本站 Claude 模型仅支持 Claude Code 客户端使用"}}`)
		} else {
			io.WriteString(w, `{"error":{"type":"forbidden","message":"invalid key"}}`)
		}
	})
	ctx := f.panelContext()
	row, err := f.tester.TestChannel(ctx, f.id, new("fixture"), nil)
	require.NoError(t, err)
	require.False(t, row.Success)
	require.NotNil(t, row.Error)
	require.True(t, strings.HasPrefix(*row.Error, "probe_not_applicable: HTTP 403"))
	key, err := f.tester.TestSingleAPIKey(ctx, f.id, panelKeyA, new("fixture"), nil)
	require.NoError(t, err)
	require.False(t, key.Success)
	require.Equal(t, row.Error, key.Error)
	monitor, err := f.tester.Probe(ctx, ProbeRequest{ChannelID: f.id, Model: "fixture", APIKey: panelKeyA})
	require.NoError(t, err)
	require.False(t, monitor.Success)
	require.Equal(t, row.Error, monitor.Error)
	denied, err := f.tester.TestChannel(ctx, f.id, new("fixture"), nil)
	require.NoError(t, err)
	require.False(t, denied.Success)
	require.NotContains(t, *denied.Error, "probe_not_applicable:")
	require.EqualValues(t, 4, calls.Load())
}

func TestPanelLatestClientOnlyRefusal(t *testing.T) {
	const reason = "本站 Claude 模型仅支持最新 Claude Code 客户端使用，请升级客户端至最新版本后重试"
	var calls atomic.Int32
	f := newPanelFixture(t, channel.TypeOpenaiResponses, false, objects.ChannelCredentials{APIKey: panelKeyA}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		status, message := http.StatusForbidden, reason
		switch calls.Add(1) {
		case 2:
			message += "。"
		case 4:
			status = http.StatusUnauthorized
		case 5:
			message = "invalid credential: " + reason
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"type": "forbidden", "message": message}})
	})
	ctx := f.panelContext()
	row, err := f.tester.TestChannel(ctx, f.id, new("fixture"), nil)
	require.NoError(t, err)
	require.False(t, row.Success)
	require.NotNil(t, row.Error)
	require.Contains(t, *row.Error, "probe_not_applicable: HTTP 403")
	require.Contains(t, *row.Error, "最新版 Claude Code")
	key, err := f.tester.TestSingleAPIKey(ctx, f.id, panelKeyA, new("fixture"), nil)
	require.NoError(t, err)
	require.Equal(t, row.Error, key.Error)
	probe, err := f.tester.Probe(ctx, ProbeRequest{ChannelID: f.id, Model: "fixture", APIKey: panelKeyA})
	require.NoError(t, err)
	require.Equal(t, row.Error, probe.Error)
	for range 2 {
		other, err := f.tester.TestChannel(ctx, f.id, new("fixture"), nil)
		require.NoError(t, err)
		require.False(t, other.Success)
		require.NotNil(t, other.Error)
		require.NotContains(t, *other.Error, "probe_not_applicable:")
	}
	require.EqualValues(t, 5, calls.Load())
}

func TestPanelSingleDispatchHTMLVersusBusiness(t *testing.T) {
	var calls atomic.Int32
	f := newPanelFixture(t, channel.TypeOpenaiResponses, false, objects.ChannelCredentials{APIKey: panelKeyA}, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+panelKeyA {
			t.Error("changed fixture credential")
		}
		switch calls.Add(1) {
		case 1, 2: // Same first failure for the panel and the ordinary caller.
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, panelHTML)
		case 3:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, panelGatewayError)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, panelAnswer)
		}
	})
	result, err := f.tester.TestChannel(f.panelContext(), f.id, new("fixture"), nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load())
	require.False(t, result.Success)
	require.NotNil(t, result.Error)
	require.Contains(t, *result.Error, "HTML page")
	require.NotContains(t, *result.Error, "private fixture page")
	panel := f.db.Request.Query().OnlyX(f.ctx)
	require.Equal(t, request.SourceTest, panel.Source)
	require.Equal(t, request.StatusFailed, panel.Status)
	exec := f.db.RequestExecution.Query().OnlyX(f.ctx)
	require.Equal(t, panel.ID, exec.RequestID)
	require.Equal(t, requestexecution.StatusFailed, exec.Status)
	require.Equal(t, new(http.StatusBadGateway), exec.ResponseStatusCode)
	require.Zero(t, f.db.UsageLog.Query().CountX(f.ctx))

	// Same services, channel, model, key and policy; only the entry point changes.
	x := f.tester
	ch, err := x.channelService.GetChannel(f.ctx, f.id.ID)
	require.NoError(t, err)
	x.channelService.SetEnabledChannelsForTest([]*biz.Channel{ch})
	caller, _, _ := affinityTestSession(t, f.ctx, f.projectID, f.id.ID)
	normal := NewChatCompletionOrchestrator(x.channelService, NewDefaultSelector(x.channelService, newTestModelService(f.db), x.systemService), x.requestService, x.httpClient,
		openai.NewInboundTransformer(), x.systemService, x.usageLogService, biz.NewPromptService(biz.PromptServiceParams{Ent: f.db}), nil, x.promptProtectionRuleService, nil, NewChannelLimiterManager(), nil)
	req := buildTestRequest("fixture", "local question", false)
	req.Path = "/v1/chat/completions"
	raw, err := normal.Process(caller, req)
	require.NoError(t, err)
	require.NotNil(t, raw.ChatCompletion)
	require.Equal(t, "local answer", gjson.GetBytes(raw.ChatCompletion.Body, "choices.0.message.content").String())
	require.EqualValues(t, 4, calls.Load(), "one panel send plus three business sends")
	business := f.db.Request.Query().Where(request.SourceEQ(request.SourceAPI)).OnlyX(f.ctx)
	require.Equal(t, request.StatusCompleted, business.Status)
	execs := f.db.RequestExecution.Query().Where(requestexecution.RequestIDEQ(business.ID)).Order(ent.Asc(requestexecution.FieldID)).AllX(f.ctx)
	require.Len(t, execs, 3)
	require.Equal(t, requestexecution.StatusFailed, execs[0].Status)
	require.Equal(t, requestexecution.StatusFailed, execs[1].Status)
	require.Equal(t, requestexecution.StatusCompleted, execs[2].Status)
	require.Equal(t, 1, f.db.UsageLog.Query().CountX(f.ctx))
}

func TestPanelSingleDispatchVerdict(t *testing.T) {
	const created = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_local\",\"model\":\"fixture\",\"status\":\"in_progress\"}}\n\n"
	const delta = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"local answer\"}\n\n"
	const failed = "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"fixture SSE failure\"}}}\n\n"
	const completed = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + panelAnswer + "}\n\n"
	const rejected = `{"id":"resp_local","object":"response","status":"completed","model":"fixture","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"【RelayFor】err.too_short_request\n请求过短，本次未扣费。"}]}],"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}`
	noticeDelta := strings.Replace(delta, "local answer", "【RelayFor】err.too_short_request", 1)
	noticeEnd := strings.Replace(completed, panelAnswer, rejected, 1)
	const explicitFailure = `"error":{"code":"server_error","message":"fixture upstream failure"},`
	const zeroPrelude = `data: {"type":"response.created","response":{"object":"response","model":"fixture","status":"in_progress","usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}` + "\n\n"
	const role = "data: {\"id\":\"chat\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"
	const partial = "data: {\"id\":\"chat\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"
	for _, tc := range []struct {
		name            string
		kind            channel.Type
		stream          bool
		body, wantError string
	}{
		{"failed SSE before content", channel.TypeOpenaiResponses, true, created + failed + completed, "fixture SSE failure"},
		{"failed SSE after content", channel.TypeOpenaiResponses, true, created + delta + failed + completed, "fixture SSE failure"},
		{"successful SSE", channel.TypeOpenaiResponses, true, created + delta + completed, ""},
		{"unmetered real answer", channel.TypeOpenaiResponses, false, strings.NewReplacer(`"input_tokens":3`, `"input_tokens":0`, `"output_tokens":2`, `"output_tokens":0`, `"total_tokens":5`, `"total_tokens":0`).Replace(panelAnswer), ""},
		{"zero prelude then answer", channel.TypeOpenaiResponses, true, zeroPrelude + delta + completed, ""},
		{"short request notice", channel.TypeOpenaiResponses, false, rejected, "err.too_short_request"},
		{"short request notice SSE", channel.TypeOpenaiResponses, true, zeroPrelude + noticeEnd, "err.too_short_request"},
		{"notice after visible delta", channel.TypeOpenaiResponses, true, zeroPrelude + noticeDelta + strings.TrimPrefix(noticeEnd, "event: response.completed\n"), "err.too_short_request"},
		{"notice text before upstream error", channel.TypeOpenaiResponses, true, created + noticeDelta + failed, "fixture SSE failure"},
		{"response error overrides notice", channel.TypeOpenaiResponses, false, strings.Replace(rejected, `{`, `{`+explicitFailure, 1), "fixture upstream failure"},
		{"event error overrides notice", channel.TypeOpenaiResponses, true, created + strings.Replace(noticeEnd, `{`, `{`+explicitFailure, 1), "fixture upstream failure"},
		{"partial Chat SSE then clean EOF", channel.TypeOpenai, true, role + partial, "without terminal"},
		{"empty JSON", channel.TypeOpenaiResponses, false, `{"id":"resp_empty","model":"fixture","status":"completed","output":[],"usage":{"input_tokens":7,"output_tokens":0}}`, "empty response detected"},
		{"empty SSE after long prelude", channel.TypeOpenai, true, strings.Repeat(role, 5) + "data: {\"id\":\"chat\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":0}}\n\ndata: [DONE]\n\n", "empty response detected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			f := newPanelFixture(t, tc.kind, tc.stream, objects.ChannelCredentials{APIKey: panelKeyA}, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				io.WriteString(w, tc.body)
			})
			health := f.tester.channelService.GroupFailover
			health.Observe("any", f.id.ID, "fixture", false, time.Now())
			health.Observe("any", f.id.ID, "default", false, time.Now())
			result, err := f.tester.TestChannel(f.panelContext(), f.id, new("fixture"), nil)
			require.NoError(t, err)
			require.EqualValues(t, 1, calls.Load())
			credit := 0
			if tc.wantError == "" {
				credit = 1
			}
			require.Equal(t, 2-credit, health.Debt("any", f.id.ID, "fixture", time.Now()))
			require.Equal(t, 2, health.Debt("any", f.id.ID, "default", time.Now()))
			require.Equal(t, credit, health.RecentChecks(f.projectID, time.Now())[f.id.ID]["fixture"].Count)
			parent := f.db.Request.Query().OnlyX(f.ctx)
			exec := f.db.RequestExecution.Query().OnlyX(f.ctx)
			require.Equal(t, parent.ID, exec.RequestID)
			if tc.wantError == "" {
				require.True(t, result.Success)
				require.Equal(t, new("local answer"), result.Message)
				require.Nil(t, result.Error)
				require.Equal(t, request.StatusCompleted, parent.Status)
				require.Equal(t, requestexecution.StatusCompleted, exec.Status)
				return
			}
			require.False(t, result.Success)
			require.Empty(t, result.Message)
			require.NotNil(t, result.Error)
			require.Contains(t, *result.Error, tc.wantError)
			require.Equal(t, request.StatusFailed, parent.Status)
			require.Equal(t, requestexecution.StatusFailed, exec.Status)
			require.Contains(t, exec.ErrorMessage, tc.wantError)
			require.Zero(t, f.db.UsageLog.Query().CountX(f.ctx))
		})
	}
}

func TestPanelRelayForNoticeBoundaries(t *testing.T) {
	const code = "【RelayFor】err.too_short_request"
	billed := strings.Replace(panelAnswer, "local answer", code, 1)
	unbilled := strings.NewReplacer(`"input_tokens":3`, `"input_tokens":0`, `"output_tokens":2`, `"output_tokens":0`, `"total_tokens":5`, `"total_tokens":0`).Replace(billed)
	for _, tc := range []struct {
		name, body, answer string
	}{
		{"billed quotation", billed, code},
		{"quoted in prose", strings.Replace(unbilled, code, "Example: "+code, 1), "Example: " + code},
		{"unknown total", strings.Replace(unbilled, `,"total_tokens":0`, "", 1), code},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			f := newPanelFixture(t, channel.TypeOpenaiResponses, false, objects.ChannelCredentials{APIKey: panelKeyA}, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, tc.body)
			})
			result, err := f.tester.TestChannel(f.panelContext(), f.id, new("fixture"), nil)
			require.NoError(t, err)
			require.EqualValues(t, 1, calls.Load())
			require.True(t, result.Success)
			require.Equal(t, new(tc.answer), result.Message)
			require.Nil(t, result.Error)
		})
	}
}

func TestPanelSingleDispatchPassThroughTerminal(t *testing.T) {
	// With the optional pre-read off, the verdict must distinguish an actual
	// terminal from clean EOF on the raw stream. A finish alone is sufficient.
	var calls atomic.Int32
	f := newPanelFixture(t, channel.TypeOpenai, true, objects.ChannelCredentials{APIKey: panelKeyA}, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: "+`{"id":"c","choices":[{"delta":{"content":"wire text"}}]}`+"\n\n")
		if n == 2 {
			io.WriteString(w, "data: "+`{"id":"c","choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		}
	})
	system := f.tester.systemService
	require.NoError(t, system.SetPassThrough(f.ctx, true))
	require.NoError(t, system.SetRetryPolicy(f.ctx, &biz.RetryPolicy{Enabled: false}))
	partial, err := f.tester.TestChannel(f.panelContext(), f.id, new("fixture"), nil)
	require.NoError(t, err)
	require.False(t, partial.Success)
	require.NotNil(t, partial.Error)
	require.Contains(t, *partial.Error, "without terminal")
	require.EqualValues(t, 1, calls.Load())
	complete, err := f.tester.TestChannel(f.panelContext(), f.id, new("fixture"), nil)
	require.NoError(t, err)
	require.True(t, complete.Success)
	require.Equal(t, new("wire text"), complete.Message)
	require.EqualValues(t, 2, calls.Load())
}

func TestPanelSingleDispatchCanceledInFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	disconnected := make(chan struct{})
	f := newPanelFixture(t, channel.TypeOpenaiResponses, false, objects.ChannelCredentials{APIKey: panelKeyA}, func(_ http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			cancel() // only after this request actually reached the HTTP handler
			select {
			case <-r.Context().Done():
				close(disconnected)
			case <-time.After(3 * time.Second):
				t.Error("upstream did not observe cancellation")
			}
		}
	})
	ctx = contexts.WithSource(contexts.WithProjectID(ent.NewContext(ctx, f.db), f.projectID), request.SourceTest)
	// Fixture seeding is privileged; the normal caller of this entry is an admin.
	ctx = contexts.WithUser(ctx, &ent.User{ID: 1, IsOwner: true})
	result, err := f.tester.TestChannel(ctx, f.id, new("fixture"), nil)
	require.NoError(t, err)
	require.False(t, result.Success)
	require.NotNil(t, result.Error)
	require.Contains(t, *result.Error, "canceled")
	select {
	case <-disconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not reach upstream")
	}
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, request.StatusCanceled, f.db.Request.Query().OnlyX(f.ctx).Status)
	require.Equal(t, requestexecution.StatusCanceled, f.db.RequestExecution.Query().OnlyX(f.ctx).Status)
	require.Zero(t, f.db.UsageLog.Query().CountX(f.ctx))
}
