package orchestrator

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

// Create an ordinary API-key session in the isolated fixture; the request
// itself has no owner or test bypass. The profile is also used by preview.
func affinityTestSession(t *testing.T, fixture context.Context, projectID int, channelIDs ...int) (context.Context, *ent.APIKey, *ent.Trace) {
	t.Helper()
	db := ent.FromContext(fixture)
	project := db.Project.GetX(fixture, projectID)
	user := db.User.Create().SetEmail("affinity@example.invalid").SetPassword("fixture").SaveX(fixture)
	key := db.APIKey.Create().SetUserID(user.ID).SetProjectID(projectID).SetName("affinity").SetKey("affinity-fixture").
		SetProfiles(&objects.APIKeyProfiles{ActiveProfile: "allowed", Profiles: []objects.APIKeyProfile{{Name: "allowed", ChannelIDs: channelIDs}}}).SaveX(fixture)
	key.Edges.Project = project
	thread := db.Thread.Create().SetProjectID(projectID).SetThreadID("affinity-thread").SaveX(fixture)
	trace := db.Trace.Create().SetProjectID(projectID).SetTraceID("affinity-trace").SetThreadID(thread.ID).SaveX(fixture)
	ctx := contexts.WithAPIKey(contexts.WithProjectID(ent.NewContext(t.Context(), db), projectID), key)
	return contexts.WithTrace(contexts.WithThread(ctx, thread), trace), key, trace
}

func requireFailoverAffinity(t *testing.T, ctx context.Context, service *biz.RequestService, trace *ent.Trace, want int) {
	t.Helper()
	id, err := service.GetPreviousChannelID(ctx, trace.ID, biz.LoadBalancerStrategyFailover)
	require.NoError(t, err)
	require.Equal(t, want, id, "trace affinity")
	id, err = service.GetPreviousChannelIDByThread(ctx, trace.ThreadID, biz.LoadBalancerStrategyFailover)
	require.NoError(t, err)
	require.Equal(t, want, id, "thread affinity")
}

func TestFailoverAffinitySuccess_SnapshotsDispatchedSession(t *testing.T) {
	service := biz.NewRequestService(nil, xcache.Config{Mode: xcache.ModeMemory}, nil, nil, nil, nil)
	trace := &ent.Trace{ID: 3, ThreadID: 4, ProjectID: 1}
	ctx := contexts.WithTrace(t.Context(), trace)
	s := &PersistenceState{RequestService: service, APIKey: &ent.APIKey{ID: 2},
		RoutingPolicy: EffectiveRoutingPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyFailover},
		Request:       &ent.Request{ID: 5, TraceID: trace.ID, ProjectID: 1, APIKeyID: 2},
		RequestExec:   &ent.RequestExecution{RequestID: 5, ChannelID: 6},
	}
	commit := failoverAffinitySuccess(ctx, s)
	require.NotNil(t, commit)
	requireFailoverAffinity(t, ctx, service, trace, 0)
	// A later selection in the same request, or a new trace on a shared
	// connection, cannot change which execution the captured success describes.
	other := &ent.Trace{ID: 7, ThreadID: 8, ProjectID: 1}
	ctx = contexts.WithTrace(ctx, other)
	s.Request.TraceID, s.Request.ChannelID, s.RequestExec.ChannelID = other.ID, 9, 9
	commit()
	requireFailoverAffinity(t, ctx, service, trace, 6)
	requireFailoverAffinity(t, ctx, service, other, 0)
	s.APIKey = nil
	require.Nil(t, failoverAffinitySuccess(ctx, s))
}

func TestFailoverAffinity_AuthorizedRetryAuditAndPreview(t *testing.T) {
	fixture, db := setupTest(t)
	project := createTestProject(t, fixture, db)
	add := func(name string, weight int) *biz.Channel {
		t.Helper()
		row := db.Channel.Create().SetName(name).SetType(channel.TypeOpenai).SetStatus(channel.StatusEnabled).
			SetBaseURL("https://" + name + ".invalid/v1").SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).
			SetOrderingWeight(weight).SetSupportedModels([]string{"both", name}).SetDefaultTestModel("both").SaveX(fixture)
		out, err := openai.NewOutboundTransformer(row.BaseURL, "fixture")
		require.NoError(t, err)
		return &biz.Channel{Channel: row, Outbound: out}
	}
	a, b, denied := add("route-a", 10), add("route-b", 80), add("not-granted", 100)
	ctx, key, trace := affinityTestSession(t, fixture, project.ID, a.ID, b.ID)
	o := routingTestOrchestrator(t, db)
	o.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{denied, b, a})
	o.failoverLoadBalancer.WithGroupFailover(o.ChannelService.GroupFailover)
	_, o.RequestService, _, o.UsageLogService = setupTestServices(t, db)
	o.Inbound, o.PromptProvider, o.channelLimiterManager = openai.NewInboundTransformer(), &stubPromptProvider{}, NewChannelLimiterManager()
	require.NoError(t, o.SystemService.SetRetryPolicy(fixture, &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 1, EmptyResponseDetection: true, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: biz.TraceStickyPreferPreviousChannel}))

	// The injected executor is the only transport, including on retries. Assert
	// the previous success before each response as well as after finalization.
	type attempt struct {
		channel *biz.Channel
		outcome string
	}
	run := func(model string, before int, attempts ...attempt) {
		t.Helper()
		calls := 0
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		o.PipelineFactory = pipeline.NewFactory(&groupFailoverAttemptExecutor{do: func(_ context.Context, wire *httpclient.Request) (*httpclient.Response, error) {
			require.Less(t, calls, len(attempts), "unexpected extra dispatch")
			a := attempts[calls]
			calls++
			require.Equal(t, a.channel.BaseURL+"/chat/completions", wire.URL)
			requireFailoverAffinity(t, ctx, o.RequestService, trace, before)
			text := "answer"
			switch a.outcome {
			case "failed":
				return nil, &httpclient.Error{StatusCode: 503, Status: "503 Service Unavailable", Body: []byte(`{"error":{"type":"overloaded_error","message":"busy"}}`)}
			case "canceled":
				cancel()
				return nil, context.Canceled
			case "empty":
				text = ""
			}
			return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: buildMockOpenAIResponse("r", model, text, 1, 1)}, nil
		}})
		_, err := o.Process(callCtx, buildTestRequest(model, "test", false))
		last := attempts[len(attempts)-1]
		if last.outcome == "completed" {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
		require.Equal(t, len(attempts), calls)
		req := db.Request.Query().Where(request.TraceIDEQ(trace.ID)).Order(ent.Desc(request.FieldID)).FirstX(fixture)
		require.Equal(t, key.ID, req.APIKeyID)
		require.Equal(t, last.channel.ID, req.ChannelID, "request records its actual last attempt, not the sticky winner")
		execs := db.RequestExecution.Query().Where(requestexecution.RequestIDEQ(req.ID)).Order(ent.Asc(requestexecution.FieldID)).AllX(fixture)
		require.Len(t, execs, len(attempts))
		for i, a := range attempts {
			want := a.outcome
			if want == "empty" {
				want = "failed"
			}
			require.Equal(t, a.channel.ID, execs[i].ChannelID)
			require.Equal(t, want, string(execs[i].Status))
		}
		require.Equal(t, string(execs[len(execs)-1].Status), string(req.Status))
	}
	previewWinner := func(want int, source string) {
		t.Helper()
		n := db.RequestExecution.Query().CountX(fixture)
		preview, err := o.PreviewRouting(authz.WithTestBypass(ctx), RoutingPreviewRequest{InboundModel: "both", APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat, Stream: lo.ToPtr(false), TraceID: &trace.TraceID})
		require.NoError(t, err)
		require.Equal(t, n, db.RequestExecution.Query().CountX(fixture), "preview never dispatches")
		require.Len(t, preview.Members, 3)
		require.Equal(t, want, preview.Members[0].ChannelID)
		require.Equal(t, source, preview.Members[0].StickySource)
		require.Equal(t, 1, *preview.Members[0].RankMax)
		require.Equal(t, denied.ID, preview.Members[len(preview.Members)-1].ChannelID)
		require.False(t, preview.Members[len(preview.Members)-1].Eligible)
	}

	run(a.Name, 0, attempt{a, "completed"})
	for _, outcome := range []string{"failed", "canceled", "empty"} {
		run(b.Name, a.ID, attempt{b, outcome})
		requireFailoverAffinity(t, ctx, o.RequestService, trace, a.ID)
		previewWinner(a.ID, "trace")
		run("both", a.ID, attempt{a, "completed"})
	}
	run("both", a.ID, attempt{a, "failed"}, attempt{b, "completed"})
	requireFailoverAffinity(t, ctx, o.RequestService, trace, b.ID)
	previewWinner(b.ID, "trace")
	trace = db.Trace.Create().SetProjectID(project.ID).SetTraceID("next-trace").SetThreadID(trace.ThreadID).SaveX(fixture)
	ctx = contexts.WithTrace(ctx, trace)
	previewWinner(b.ID, "thread")
	// This trace has no entry before its first success; only its thread prefers B.
	o.PipelineFactory = pipeline.NewFactory(&groupFailoverAttemptExecutor{do: func(_ context.Context, wire *httpclient.Request) (*httpclient.Response, error) {
		require.Equal(t, b.BaseURL+"/chat/completions", wire.URL)
		return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: buildMockOpenAIResponse("next", "both", "ok", 1, 1)}, nil
	}})
	_, err := o.Process(ctx, buildTestRequest("both", "test", false))
	require.NoError(t, err)
	requireFailoverAffinity(t, ctx, o.RequestService, trace, b.ID)
}

type affinityStripContent struct{ pipeline.DummyMiddleware }

func (affinityStripContent) OnOutboundLlmResponse(_ context.Context, resp *llm.Response) (*llm.Response, error) {
	copy := *resp
	copy.Choices = nil
	return &copy, nil
}

func (affinityStripContent) OnOutboundLlmStream(_ context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	return streams.Map(stream, func(resp *llm.Response) *llm.Response {
		if resp == nil || !pipeline.HasResponseContent(resp) {
			return resp
		}
		copy := *resp
		copy.Choices = nil
		return &copy
	}), nil
}

func TestFailoverAffinity_OnlyCompleteNonemptyResponses(t *testing.T) {
	const (
		content = `{"id":"r","choices":[{"index":0,"delta":{"content":"answer"}}]}`
		finish  = `{"id":"r","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
		usage   = `{"id":"r","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`
	)
	for _, tc := range []struct {
		name, mode, body string
		events           []string
		late             error
		cancelEarly      bool
		stripContent     bool
		wantSuccess      bool
	}{
		{name: "json_complete", mode: "json", body: `{"id":"r","choices":[{"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`, wantSuccess: true},
		{name: "json_empty", mode: "json", body: `{"id":"r","choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`},
		{name: "json_refusal", mode: "json", body: `{"id":"r","choices":[{"message":{"role":"assistant","refusal":"not allowed"},"finish_reason":"stop"}]}`},
		{name: "json_no_finish", mode: "json", body: `{"id":"r","choices":[{"message":{"role":"assistant","content":"partial"}}]}`},
		{name: "json_middleware_empty", mode: "json", body: `{"id":"r","choices":[{"message":{"role":"assistant","content":"discarded"},"finish_reason":"stop"}]}`, stripContent: true},
		{name: "sse_complete", mode: "sse", events: []string{content, finish, "[DONE]"}, wantSuccess: true},
		{name: "sse_empty", mode: "sse", events: []string{usage, finish, "[DONE]"}},
		{name: "sse_middleware_empty", mode: "sse", events: []string{content, finish, "[DONE]"}, stripContent: true},
		{name: "sse_refusal", mode: "sse", events: []string{content, `{"id":"r","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`, "[DONE]"}},
		{name: "sse_partial_with_usage", mode: "sse", events: []string{content, usage}},
		{name: "sse_error_after_terminal", mode: "sse", events: []string{content, finish, "[DONE]"}, late: io.ErrUnexpectedEOF},
		{name: "sse_canceled_after_content", mode: "sse", events: []string{content, finish, "[DONE]"}, cancelEarly: true},
		{name: "aggregate_complete", mode: "aggregate", events: []string{content, finish, "[DONE]"}, wantSuccess: true},
		{name: "aggregate_partial_with_usage", mode: "aggregate", events: []string{content, usage}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "fixture")
			require.NoError(t, err)
			fixture, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
			ch := state.ChannelModelsCandidates[0].Channel
			projectID, _ := contexts.GetProjectID(fixture)
			ctx, key, trace := affinityTestSession(t, fixture, projectID, ch.ID)
			state.APIKey = key
			// Direct pipeline entry has the same internal DB scope as Process.
			ctx, cancel := context.WithCancel(authz.WithSystemBypass(ctx, "process-chat-completion"))
			defer cancel()
			if tc.mode == "aggregate" {
				ch.Policies.Stream = objects.CapabilityPolicyRequire
			}
			calls := 0
			executor := &groupFailoverAttemptExecutor{
				do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
					calls++
					require.Equal(t, "json", tc.mode)
					return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(tc.body)}, nil
				},
				doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
					calls++
					require.NotEqual(t, "json", tc.mode)
					events := make([]*httpclient.StreamEvent, 0, len(tc.events))
					for _, data := range tc.events {
						events = append(events, &httpclient.StreamEvent{Data: []byte(data)})
					}
					return &groupFailoverLateStream{Stream: streams.SliceStream(events), failure: tc.late}, nil
				},
			}
			health := state.ChannelService.GroupFailover
			health.Observe("any", ch.ID, "provider-model-v1", false, time.Now())
			// Empty detection is deliberately off: an HTTP 200 or a persisted
			// 'completed' response alone is never evidence for failover affinity.
			middlewares := []pipeline.Middleware{persistRequest(inbound), persistRequestExecution(outbound)}
			if tc.stripContent {
				middlewares = append(middlewares, &affinityStripContent{})
			}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithMiddlewares(middlewares...))
			result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "test", tc.mode == "sse"))
			require.NoError(t, err)
			require.Equal(t, tc.mode == "sse", result.Stream)
			if result.Stream {
				requireFailoverAffinity(t, ctx, state.RequestService, trace, 0)
				stream := result.EventStream
				for stream.Next() {
					_ = stream.Current()
					if tc.cancelEarly {
						cancel()
						break
					}
				}
				if tc.late != nil {
					require.ErrorIs(t, stream.Err(), tc.late)
				}
				require.NoError(t, stream.Close())
			} else {
				require.NotNil(t, result.Response)
			}
			require.Equal(t, 1, calls)
			want := 0
			if tc.wantSuccess {
				want = ch.ID
			}
			requireFailoverAffinity(t, fixture, state.RequestService, trace, want)
			peerDebt := 2
			if tc.wantSuccess {
				peerDebt = 1
			}
			require.Equal(t, peerDebt, health.Debt("any", ch.ID, "provider-model-v1", time.Now()))
			// None of these failover outcomes populates the legacy selection key.
			legacy, err := state.RequestService.GetPreviousChannelID(fixture, trace.ID, biz.LoadBalancerStrategyAdaptive)
			require.NoError(t, err)
			require.Zero(t, legacy)
		})
	}
}

func TestFailoverAffinity_ChatDoneRequiresResponsesTerminal(t *testing.T) {
	for _, finish := range []string{"done_only", "length"} {
		t.Run(finish, func(t *testing.T) {
			actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "fixture")
			require.NoError(t, err)
			fixture, state, in, out := newGroupFailoverAttemptPipeline(t, actual, responses.NewInboundTransformer())
			ch := state.ChannelModelsCandidates[0].Channel
			projectID, _ := contexts.GetProjectID(fixture)
			ctx, key, trace := affinityTestSession(t, fixture, projectID, ch.ID)
			state.APIKey = key
			ctx = authz.WithSystemBypass(ctx, "process-chat-completion")
			health := state.ChannelService.GroupFailover
			for _, group := range []string{"profile-mapped-model", "peer"} {
				health.Observe(group, ch.ID, "provider-model-v1", false, time.Now())
			}
			events := []*httpclient.StreamEvent{{Data: []byte(`{"id":"r","choices":[{"index":0,"delta":{"content":"answer"}}]}`)}}
			if finish == "length" {
				events = append(events, &httpclient.StreamEvent{Data: []byte(`{"id":"r","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`)})
			}
			events = append(events, &llm.DoneStreamEvent)
			exec := &mockExecutor{streamEvents: events}
			pipe := pipeline.NewFactory(exec).Pipeline(in, out, pipeline.WithErrorInterception(), pipeline.WithMiddlewares(persistRequest(in), persistRequestExecution(out)))
			result, err := pipe.Process(ctx, &httpclient.Request{Method: http.MethodPost, URL: "/v1/responses",
				Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"model":"profile-mapped-model","input":"test","stream":true}`)})
			require.NoError(t, err)
			s := result.EventStream
			var answer, terminal bool
			for s.Next() {
				event := s.Current()
				var frame struct {
					Type  string `json:"type"`
					Delta string `json:"delta"`
				}
				require.NoError(t, json.Unmarshal(event.Data, &frame))
				answer = answer || frame.Type == "response.output_text.delta" && frame.Delta == "answer"
				terminal = terminal || frame.Type == "response.completed" || frame.Type == "response.incomplete"
			}
			require.True(t, answer)
			require.Equal(t, finish == "length", terminal)
			require.NoError(t, s.Err(), "observation must not rewrite the public iterator")
			require.NoError(t, s.Close())
			require.EqualValues(t, 1, exec.requestCalls.Load())
			winner, localDebt, peerDebt := 0, 2, 2
			if terminal {
				winner, localDebt, peerDebt = ch.ID, 0, 1
			}
			requireFailoverAffinity(t, ctx, state.RequestService, trace, winner)
			require.Equal(t, localDebt, health.Debt("profile-mapped-model", ch.ID, "provider-model-v1", time.Now()))
			require.Equal(t, peerDebt, health.Debt("peer", ch.ID, "provider-model-v1", time.Now()))
		})
	}
}

func TestChatSignatureBeforeFailureDoesNotCommit(t *testing.T) {
	actual, err := anthropic.NewOutboundTransformer("https://provider.invalid/v1", "fixture")
	require.NoError(t, err)
	ctx, state, in, out := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
	backup := createTestChannels(t, ctx, ent.FromContext(ctx))[1]
	state.ChannelModelsCandidates = append(state.ChannelModelsCandidates, &ChannelModelsCandidate{
		Channel: &biz.Channel{Channel: backup, Outbound: actual}, APIFormat: actual.APIFormat().String(),
		Models: []biz.ChannelModelEntry{{RequestModel: "profile-mapped-model", ActualModel: "provider-model-v1"}},
	})
	state.preOutput = &preOutputRoutes{}
	calls, committedAt := 0, 0
	exec := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		calls++
		if calls == 1 {
			return streams.SliceStream([]*httpclient.StreamEvent{
				{Type: "message_start", Data: []byte(`{"type":"message_start","message":{"id":"failed","model":"provider-model-v1","role":"assistant","content":[]}}`)},
				{Type: "content_block_start", Data: []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)},
				{Type: "content_block_delta", Data: []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"private-signature"}}`)},
				{Type: "error", Data: []byte(`{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`)},
			}), nil
		}
		return streams.SliceStream([]*httpclient.StreamEvent{
			{Type: "message_start", Data: []byte(`{"type":"message_start","message":{"id":"ok","model":"provider-model-v1","role":"assistant","content":[]}}`)},
			{Type: "content_block_start", Data: []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)},
			{Type: "content_block_delta", Data: []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"recovered"}}`)},
			{Type: "content_block_stop", Data: []byte(`{"type":"content_block_stop","index":0}`)},
			{Type: "message_delta", Data: []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)},
			{Type: "message_stop", Data: []byte(`{"type":"message_stop"}`)},
		}), nil
	}}
	pipe := pipeline.NewFactory(exec).Pipeline(in, out, pipeline.WithErrorInterception(), pipeline.WithEmptyResponseDetection(), pipeline.WithRetry(1, 0, 0),
		pipeline.WithOutputReady(func(context.Context) error { committedAt = calls; return nil }), pipeline.WithMiddlewares(persistRequest(in), persistRequestExecution(out)))
	result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "test", true))
	require.NoError(t, err)
	var delivered []byte
	for result.EventStream.Next() {
		delivered = append(delivered, result.EventStream.Current().Data...)
	}
	require.NoError(t, result.EventStream.Err())
	require.NoError(t, result.EventStream.Close())
	require.Equal(t, 2, committedAt)
	require.Contains(t, string(delivered), "recovered")
	require.NotContains(t, string(delivered), "private-signature")
	require.NotContains(t, string(delivered), "overloaded")
}

func TestFailoverAffinity_ChatDropsPureSignatureWithoutRememberingChannel(t *testing.T) {
	actual, err := anthropic.NewOutboundTransformer("https://provider.invalid/v1", "fixture")
	require.NoError(t, err)
	fixture, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
	projectID, _ := contexts.GetProjectID(fixture)
	ctx, key, trace := affinityTestSession(t, fixture, projectID, state.ChannelModelsCandidates[0].Channel.ID)
	state.APIKey = key
	ctx = authz.WithSystemBypass(ctx, "process-chat-completion")
	events := []*httpclient.StreamEvent{
		{Type: "message_start", Data: []byte(`{"type":"message_start","message":{"id":"r","model":"provider-model-v1","role":"assistant","content":[]}}`)},
		{Type: "content_block_start", Data: []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)},
		{Type: "content_block_delta", Data: []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"opaque-fixture-signature"}}`)},
		{Type: "content_block_stop", Data: []byte(`{"type":"content_block_stop","index":0}`)},
		{Type: "message_delta", Data: []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}}`)},
		{Type: "message_stop", Data: []byte(`{"type":"message_stop"}`)},
	}
	executor := &mockExecutor{streamEvents: events}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
	result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "test", true))
	require.NoError(t, err)
	s := result.EventStream
	var terminal bool
	for s.Next() {
		event := s.Current()
		terminal = terminal || IsTerminalStreamEvent(event)
		if string(event.Data) != "[DONE]" {
			var resp llm.Response
			require.NoError(t, json.Unmarshal(event.Data, &resp))
			require.False(t, pipeline.HasResponseContent(&resp), "Chat delivered only metadata, not the upstream signature")
		}
	}
	require.NoError(t, s.Err())
	require.NoError(t, s.Close())
	require.True(t, terminal)
	require.EqualValues(t, 1, executor.requestCalls.Load())
	requireFailoverAffinity(t, ctx, state.RequestService, trace, 0)
}
