package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	egresscodex "github.com/looplj/axonhub/internal/egress/codex"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func groupFailoverObserverFixture() (*PersistentOutboundTransformer, *biz.GroupFailoverHealth) {
	health := &biz.GroupFailoverHealth{}
	state := &PersistenceState{
		ChannelService: &biz.ChannelService{GroupFailover: health},
		RoutingPolicy:  EffectiveRoutingPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyFailover},
		OriginalModel:  "profile-mapped-model",
		Request:        &ent.Request{Source: entrequest.SourceAPI, ModelID: "profile-mapped-model"},
		RequestExec:    &ent.RequestExecution{ChannelID: 7, ModelID: "provider-model-v1"},
	}
	return &PersistentOutboundTransformer{state: state}, health
}

func TestGroupFailoverAttempt_ObserveOnlySelectedAPIFailoverRoute(t *testing.T) {
	outbound, health := groupFailoverObserverFixture()
	ctx := context.Background()
	observe := outbound.ObserveAttempt(ctx)
	require.NotNil(t, observe)

	// Simulate retry mutating the shared state before the callback: the captured
	// outcome must remain attributed to the already-dispatched route.
	outbound.state.RequestExec = &ent.RequestExecution{ChannelID: 8, ModelID: "provider-model-v2"}
	outbound.state.Request.ModelID = "other-client-model"
	observe(nil, pipeline.WrapUpstreamError(&llm.ResponseError{StatusCode: 502}))

	now := time.Now()
	require.Equal(t, 2, health.Debt("profile-mapped-model", 7, "provider-model-v1", now))
	require.Zero(t, health.Debt("other-client-model", 8, "provider-model-v2", now))

	// Transport completion alone only heals the originating route.
	health.Observe("any", 7, "provider-model-v1", false, now)
	outbound.state.RequestExec = &ent.RequestExecution{ChannelID: 7, ModelID: "provider-model-v1"}
	outbound.state.Request.ModelID = "profile-mapped-model"
	observe = outbound.ObserveAttempt(ctx)
	require.NotNil(t, observe)
	observe(&pipeline.Result{Response: &httpclient.Response{}}, nil)
	require.Zero(t, health.Debt("profile-mapped-model", 7, "provider-model-v1", now))
	require.Equal(t, 2, health.Debt("any", 7, "provider-model-v1", now))

	// API key profile mapping has already happened even if persistence did
	// not attach a request model. Never substitute the rewritten outbound name.
	outbound.state.Request.ModelID = ""
	outbound.state.OriginalModel = "mapped-fallback"
	observe = outbound.ObserveAttempt(ctx)
	require.NotNil(t, observe)
	observe(nil, pipeline.ErrStreamFirstEventTimeout)
	require.Equal(t, 2, health.Debt("mapped-fallback", 7, "provider-model-v1", time.Now()))
}

func TestGroupFailoverAttempt_ExcludesNonFailoverProbeAndNonAPI(t *testing.T) {
	outbound, _ := groupFailoverObserverFixture()
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		policy string
		source entrequest.Source
	}{
		{name: "non-failover policy", ctx: context.Background(), policy: biz.LoadBalancerStrategyAdaptive, source: entrequest.SourceAPI},
		{name: "request source test", ctx: contexts.WithSource(context.Background(), entrequest.SourceTest), policy: biz.LoadBalancerStrategyFailover, source: entrequest.SourceTest},
		{name: "playground", ctx: contexts.WithSource(context.Background(), entrequest.SourcePlayground), policy: biz.LoadBalancerStrategyFailover, source: entrequest.SourcePlayground},
		{name: "context source monitor", ctx: contexts.WithSource(context.Background(), entrequest.SourceMonitor), policy: biz.LoadBalancerStrategyFailover, source: entrequest.SourceAPI},
		{name: "single probe", ctx: context.WithValue(context.Background(), singleProbeContextKey{}, true), policy: biz.LoadBalancerStrategyFailover, source: entrequest.SourceAPI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outbound.state.RoutingPolicy.LoadBalancerStrategy = tc.policy
			outbound.state.Request.Source = tc.source
			require.Nil(t, outbound.ObserveAttempt(tc.ctx))
		})
	}
}

func TestGroupFailoverAttempt_ProviderFailureClassification(t *testing.T) {
	upstream := func(err error) error { return pipeline.WrapUpstreamError(err) }
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "provider 5xx", err: upstream(&llm.ResponseError{StatusCode: 503}), want: true},
		{name: "provider 429", err: upstream(&httpclient.Error{StatusCode: 429}), want: true},
		{name: "provider 403 forbidden demotes broken channel", err: upstream(&llm.ResponseError{StatusCode: 403, Detail: llm.ErrorDetail{Type: "permission_error", Message: "forbidden"}}), want: true},
		{name: "provider 401 unauthorized demotes broken channel", err: upstream(&llm.ResponseError{StatusCode: 401, Detail: llm.ErrorDetail{Code: "INVALID_API_KEY"}}), want: true},
		{name: "provider 402 payment demotes broken channel", err: upstream(&httpclient.Error{StatusCode: 402}), want: true},
		{name: "provider 400 bad request demotes broken channel", err: upstream(&llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Type: "invalid_request_error", Message: "unsupported param"}}), want: true},
		{name: "provider 422 unprocessable demotes broken channel", err: upstream(&httpclient.Error{StatusCode: 422}), want: true},
		{name: "provider 404 demotes broken channel", err: upstream(&llm.ResponseError{StatusCode: 404, Detail: llm.ErrorDetail{Code: "model_not_found"}}), want: true},
		{name: "provider policy error demotes channel", err: upstream(&llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Type: "content_policy_violation"}}), want: true},
		{name: "provider timeout", err: pipeline.ErrNonStreamResponseTimeout, want: true},
		{name: "provider first event timeout", err: pipeline.ErrStreamFirstEventTimeout, want: true},
		{name: "provider empty response", err: pipeline.ErrEmptyResponse, want: true},
		{name: "provider transport EOF", err: upstream(io.ErrUnexpectedEOF), want: true},
		{name: "provider helper transport failure", err: upstream(fmt.Errorf("HTTP stream request failed: %w", fakeUpstreamTransportErr{msg: "transport ended before complete HTTP response headers (0 bytes; exit 1)"})), want: true},
		{name: "http 200 sse error", err: upstream(&llm.ResponseError{StatusCode: 502, Detail: llm.ErrorDetail{Type: "api_error", Message: "Upstream HTTP 502: {}"}, Cause: &httpclient.Error{StatusCode: 200, Body: []byte(`{"type":"error","error":{"type":"api_error","message":"Upstream HTTP 502: {}"}}`)}}), want: true},
		{name: "unmarked local error", err: errors.New("local middleware rejected request"), want: false},
		{name: "downstream canceled", err: upstream(context.Canceled), want: false},
		{name: "downstream deadline", err: upstream(context.DeadlineExceeded), want: false},
		{name: "managed route denied", err: upstream(biz.ErrManagedRouteDenied), want: false},
		{name: "local invalid request", err: upstream(transformer.ErrInvalidRequest), want: false},
		{name: "omp turn limit", err: upstream(ompTurnLimit{errors.New("100 turns")}), want: false},
		{name: "provider cooldown skip", err: newProviderCooldown(time.Now().Add(time.Minute)), want: false},
		{name: "local admission 429", err: upstream(&LocalRPMExhaustedError{httpErr: &httpclient.Error{StatusCode: 429}}), want: false},
		{name: "local send admission 503", err: upstream(axo.NewDuduAdmissionError("fixture", "not dispatched", nil)), want: false},
		{name: "pre-commit buffer exceeded", err: pipeline.ErrPreCommitBufferExceeded, want: false},
		{name: "stream event too large", err: httpclient.ErrStreamEventTooLarge, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, groupFailoverProviderFailure(context.Background(), tc.err))
		})
	}
}

func TestGroupFailoverAttempt_StreamTerminalLateErrorAndCancellation(t *testing.T) {
	t.Run("genuine provider terminal heals", func(t *testing.T) {
		_, health := groupFailoverObserverFixture()
		health.Observe("profile-mapped-model", 7, "provider-model-v1", false, time.Now())
		attempt := &groupFailoverAttempt{ctx: context.Background(), health: health, group: "profile-mapped-model", channelID: 7, actual: "provider-model-v1"}
		attempt.providerEvent(&httpclient.StreamEvent{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed"}}`)}, llm.APIFormatOpenAIResponse, false)
		attempt.decoderDone, attempt.consumerDone, attempt.consumerTerminal = true, true, true
		attempt.finishStream()
		require.Zero(t, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
	})

	t.Run("drained upstream failure after terminal fails", func(t *testing.T) {
		_, health := groupFailoverObserverFixture()
		attempt := &groupFailoverAttempt{ctx: context.Background(), health: health, group: "profile-mapped-model", channelID: 7, actual: "provider-model-v1"}
		attempt.providerEvent(&httpclient.StreamEvent{Type: "response.completed", Data: []byte(`{"type":"response.completed"}`)}, llm.APIFormatOpenAIResponse, false)
		attempt.providerErr = pipeline.WrapUpstreamError(io.ErrUnexpectedEOF)
		attempt.decoderDone, attempt.consumerDone = true, true
		attempt.finishStream()
		require.Equal(t, 2, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
	})

	t.Run("consumer abandonment and client cancellation are neutral", func(t *testing.T) {
		_, health := groupFailoverObserverFixture()
		attempt := &groupFailoverAttempt{ctx: context.Background(), health: health, group: "profile-mapped-model", channelID: 7, actual: "provider-model-v1"}
		attempt.consumerFinished(context.Canceled)
		attempt.finish(nil, false)
		require.Zero(t, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
	})
}

func TestGroupFailoverAttempt_RecoveryRequiresObservedClientTerminal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event *httpclient.StreamEvent
		heals bool
	}{
		{"metadata only", &httpclient.StreamEvent{Data: []byte(`{"type":"response.in_progress"}`)}, false},
		{"responses length", &httpclient.StreamEvent{Type: "response.incomplete", Data: []byte(`{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`)}, true},
		{"gemini", &httpclient.StreamEvent{Data: []byte(`{"candidates":[{"finishReason":"MAX_TOKENS"}]}`)}, true},
		{"messages delta", &httpclient.StreamEvent{Data: []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)}, true},
		{"messages stop", &httpclient.StreamEvent{Type: "message_stop"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, health := groupFailoverObserverFixture()
			health.Observe("profile-mapped-model", 7, "provider-model-v1", false, time.Now())
			observe := out.ObserveAttempt(t.Context())
			a := out.groupFailoverAttempt
			a.streaming, a.independentDrain, a.providerTerminal = true, true, true
			a.hasContent, a.deliveredStreamContent = true, true
			result := &pipeline.Result{Stream: true, EventStream: streams.SliceStream([]*httpclient.StreamEvent{tc.event})}
			observe(result, nil)
			s := result.EventStream
			require.True(t, s.Next())
			require.Same(t, tc.event, s.Current())
			require.False(t, s.Next())
			require.NoError(t, s.Err())
			require.Equal(t, 2, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()), "decoder is still draining")
			a.decoderDone = true
			a.finishStream()
			require.NoError(t, s.Close())
			want := 2
			if tc.heals {
				want = 0
			}
			require.Equal(t, want, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
		})
	}
}

func TestGroupFailoverAggregatedCompletion_RequiresRealCompleteEvidence(t *testing.T) {
	usage := llm.ResponseMeta{Usage: &llm.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}}
	require.True(t, groupFailoverAggregatedComplete([]byte(`{"id":"r","status":"completed"}`), usage))
	require.False(t, groupFailoverAggregatedComplete([]byte(`{"id":"r","status":"incomplete"}`), usage))
	require.False(t, groupFailoverAggregatedComplete([]byte(`{"id":"r","status":"in_progress"}`), llm.ResponseMeta{Completed: true}))
	require.True(t, groupFailoverAggregatedComplete([]byte(`{"id":"r"}`), usage), "existing accepted final-usage aggregation")
	require.True(t, groupFailoverAggregatedComplete([]byte(`{"id":"r"}`), llm.ResponseMeta{Completed: true}))
}

type groupFailoverAttemptExecutor struct {
	do       func(context.Context, *httpclient.Request) (*httpclient.Response, error)
	doStream func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error)
}

func (e *groupFailoverAttemptExecutor) Do(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
	return e.do(ctx, req)
}

func (e *groupFailoverAttemptExecutor) DoStream(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return e.doStream(ctx, req)
}

// Err is deliberately hidden until Next reaches EOF, as in the HTTP decoder.
type groupFailoverLateStream struct {
	streams.Stream[*httpclient.StreamEvent]
	failure error
	drained bool
}

func (s *groupFailoverLateStream) Next() bool {
	if s.Stream.Next() {
		return true
	}
	s.drained = true
	return false
}

func (s *groupFailoverLateStream) Err() error {
	if s.drained {
		return s.failure
	}
	return nil
}

func newGroupFailoverAttemptPipeline(t *testing.T, actual transformer.Outbound, clientTransformer transformer.Inbound) (context.Context, *PersistenceState, *PersistentInboundTransformer, *PersistentOutboundTransformer) {
	t.Helper()
	ctx, client := setupTest(t)
	project := createTestProject(t, ctx, client)
	channel := createTestChannel(t, ctx, client)
	_, requestService, systemService, usageLogService := setupTestServices(t, client)
	ctx = contexts.WithProjectID(ctx, project.ID)
	ctx = contexts.WithSource(ctx, entrequest.SourceAPI)
	state := &PersistenceState{
		RequestService:  requestService,
		UsageLogService: usageLogService,
		SystemService:   systemService,
		ChannelService:  &biz.ChannelService{GroupFailover: &biz.GroupFailoverHealth{}},
		RoutingPolicy:   EffectiveRoutingPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyFailover},
		OriginalModel:   "profile-mapped-model",
		ChannelModelsCandidates: []*ChannelModelsCandidate{{
			Channel:   &biz.Channel{Channel: channel, Outbound: actual},
			APIFormat: actual.APIFormat().String(),
			Models:    []biz.ChannelModelEntry{{RequestModel: "profile-mapped-model", ActualModel: "provider-model-v1"}},
		}},
	}
	inbound, outbound := NewPersistentTransformers(state, clientTransformer)
	return ctx, state, inbound, outbound
}

func TestGroupFailoverAttempt_PipelineStreamRealLateIncompleteAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name        string
		terminal    bool
		lateErr     error
		closeEarly  bool
		cancelEarly bool
		wantDebt    int
	}{
		{name: "genuine completed exchange", terminal: true, wantDebt: 2},
		{name: "late transport error after terminal", terminal: true, lateErr: io.ErrUnexpectedEOF, wantDebt: 6},
		{name: "clean EOF without terminal", wantDebt: 6},
		{name: "consumer closes before terminal without cancel", terminal: true, closeEarly: true, wantDebt: 4},
		{name: "client cancels before terminal", terminal: true, closeEarly: true, cancelEarly: true, wantDebt: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actual, err := openai.NewOutboundTransformer("https://api.example.invalid/v1", "fixture-key")
			require.NoError(t, err)
			events := []*httpclient.StreamEvent{{Data: []byte(`{"id":"r","model":"provider-model-v1","choices":[{"index":0,"delta":{"content":"hello"}}]}`)}}
			if tc.terminal {
				events = append(events,
					&httpclient.StreamEvent{Data: []byte(`{"id":"r","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)},
					&httpclient.StreamEvent{Data: []byte("[DONE]")},
				)
			}
			dispatches := 0
			executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				dispatches++
				return &groupFailoverLateStream{Stream: streams.SliceStream(events), failure: tc.lateErr}, nil
			}}
			ctx, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			health := state.ChannelService.GroupFailover
			channelID := state.ChannelModelsCandidates[0].Channel.ID
			now := time.Now()
			health.Observe("profile-mapped-model", channelID, "provider-model-v1", false, now)
			health.Observe("profile-mapped-model", channelID, "provider-model-v1", false, now)
			health.Observe("any", channelID, "provider-model-v1", false, now)
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
			result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "hello", true))
			require.NoError(t, err)
			require.NotNil(t, result.EventStream)
			require.Equal(t, 4, health.Debt("profile-mapped-model", channelID, "provider-model-v1", time.Now()), "stream open is not a success")
			if tc.closeEarly {
				require.True(t, result.EventStream.Next())
				event := result.EventStream.Current()
				require.Equal(t, "hello", gjson.GetBytes(event.Data, "choices.0.delta.content").String())
				if tc.cancelEarly {
					cancel()
				}
			} else {
				var received [][]byte
				for result.EventStream.Next() {
					received = append(received, result.EventStream.Current().Data)
				}
				require.Len(t, received, len(events))
				require.Equal(t, "hello", gjson.GetBytes(received[0], "choices.0.delta.content").String())
				if tc.terminal {
					require.Equal(t, []byte("[DONE]"), received[len(received)-1])
				}
				if tc.lateErr != nil {
					require.ErrorIs(t, result.EventStream.Err(), tc.lateErr)
				} else {
					require.NoError(t, result.EventStream.Err(), "health reporting does not rewrite public clean EOF")
				}
			}
			require.NoError(t, result.EventStream.Close())
			require.NoError(t, result.EventStream.Close())
			_ = result.EventStream.Err()
			require.Equal(t, 1, dispatches)
			peerDebt := 2
			if tc.terminal && !tc.closeEarly && tc.lateErr == nil {
				peerDebt = 1
			}
			require.Equal(t, peerDebt, health.Debt("any", channelID, "provider-model-v1", time.Now()))
			require.Equal(t, tc.wantDebt, health.Debt("profile-mapped-model", channelID, "provider-model-v1", time.Now()))
			require.Zero(t, health.Debt("another-group", channelID, "provider-model-v1", time.Now()))
			require.Zero(t, health.Debt("profile-mapped-model", channelID, "provider-model-v2", time.Now()))
		})
	}
}

func TestGroupFailoverAttempt_SameRouteRetriesAreOneFailurePerRequest(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://api.example.invalid/v1", "fixture-key")
	require.NoError(t, err)
	h := &biz.GroupFailoverHealth{}
	for turn := 1; turn <= 2; turn++ {
		ctx, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
		state.ChannelService.GroupFailover = h
		id := state.ChannelModelsCandidates[0].Channel.ID
		calls := 0
		executor := &groupFailoverAttemptExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
			calls++
			return nil, &httpclient.Error{StatusCode: 502, Status: "502 Bad Gateway", Body: []byte(`{"error":{"type":"api_error","message":"Service unavailable"}}`)}
		}}
		pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(0, 2, 0), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
		_, err = pipe.Process(ctx, buildTestRequest("profile-mapped-model", "Calculate stock after subtracting 18 from 96.", false))
		require.Error(t, err)
		require.Equal(t, 3, calls, "all configured retries still run")
		require.Equal(t, 3, ent.FromContext(ctx).RequestExecution.Query().CountX(ctx))
		require.Equal(t, 2*turn, h.Debt("profile-mapped-model", id, "provider-model-v1", time.Now()))
	}
}

func TestGroupFailoverAttempt_PipelineRetriesUseDispatchedExecutionAndModel(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://api.example.invalid/v1", "fixture-key")
	require.NoError(t, err)
	var state *PersistenceState
	var channelIDs []int
	var upstreamModels []string
	executor := &groupFailoverAttemptExecutor{do: func(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
		httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
		channelIDs = append(channelIDs, state.RequestExec.ChannelID)
		model := gjson.GetBytes(req.Body, "model").String()
		upstreamModels = append(upstreamModels, model)
		if len(upstreamModels) < 3 {
			time.Sleep(time.Minute)
			return nil, &httpclient.Error{StatusCode: 503, Status: "503 Service Unavailable", Body: []byte(`{"error":{"type":"overloaded_error","message":"busy"}}`)}
		}
		time.Sleep(time.Second)
		return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: buildMockOpenAIResponse("r", model, "complete", 1, 1)}, nil
	}}
	ctx, selectedState, inbound, outbound := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
	state = selectedState
	state.OriginalModel = ""
	state.ModelMapper = NewModelMapper()
	state.APIKey = &ent.APIKey{Profiles: &objects.APIKeyProfiles{ActiveProfile: "fixture", Profiles: []objects.APIKeyProfile{{
		Name: "fixture", ModelMappings: []objects.ModelMapping{{From: "client-alias", To: "profile-mapped-model"}},
	}}}}
	first := state.ChannelModelsCandidates[0]
	first.Models = append(first.Models, biz.ChannelModelEntry{RequestModel: "profile-mapped-model", ActualModel: "provider-model-v2"})
	client := ent.FromContext(ctx)
	secondRow := createTestChannels(t, ctx, client)[1]
	state.ChannelModelsCandidates = append(state.ChannelModelsCandidates, &ChannelModelsCandidate{Channel: &biz.Channel{Channel: secondRow, Outbound: actual}, APIFormat: actual.APIFormat().String(), Models: []biz.ChannelModelEntry{{RequestModel: "profile-mapped-model", ActualModel: "provider-model-v3"}}})
	health := state.ChannelService.GroupFailover
	var now time.Time
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 1, 0), pipeline.WithMiddlewares(applyModelMapping(inbound), persistRequest(inbound), persistRequestExecution(outbound)))
	synctest.Test(t, func(t *testing.T) {
		health.Observe("profile-mapped-model", secondRow.ID, "provider-model-v3", false, time.Now())
		before := seedAttemptSpeed(health, secondRow.ID, "provider-model-v3")
		failed := seedAttemptSpeed(health, first.Channel.ID, "provider-model-v1")
		require.Positive(t, before)
		result, err := pipe.Process(ctx, buildTestRequest("client-alias", "hello", false))
		require.NoError(t, err)
		require.NotNil(t, result.Response)
		require.Equal(t, failed, health.SpeedPenalty("profile-mapped-model", first.Channel.ID, "provider-model-v1", time.Now()))
		require.Equal(t, before-3, health.SpeedPenalty("profile-mapped-model", secondRow.ID, "provider-model-v3", time.Now()))
		now = time.Now()
	})
	require.Equal(t, []string{"provider-model-v1", "provider-model-v2", "provider-model-v3"}, upstreamModels)
	require.Equal(t, []int{first.Channel.ID, first.Channel.ID, secondRow.ID}, channelIDs)
	require.Equal(t, "profile-mapped-model", state.OriginalModel)
	require.Equal(t, "profile-mapped-model", state.Request.ModelID)
	require.Equal(t, 2, health.Debt("profile-mapped-model", first.Channel.ID, "provider-model-v1", now))
	require.Equal(t, 2, health.Debt("profile-mapped-model", first.Channel.ID, "provider-model-v2", now))
	require.Zero(t, health.Debt("profile-mapped-model", secondRow.ID, "provider-model-v3", now))
	require.Zero(t, health.Debt("profile-mapped-model", secondRow.ID, "provider-model-v1", now))
	require.Zero(t, health.Debt("client-alias", first.Channel.ID, "provider-model-v1", now))
	require.Zero(t, health.Debt("client-alias", first.Channel.ID, "provider-model-v2", now))
}

func TestGroupFailoverAttempt_PipelineAggregatesOnlyCompletedProviderStreams(t *testing.T) {
	for _, complete := range []bool{false, true} {
		name := "truncated aggregate"
		if complete {
			name = "complete aggregate"
		}
		t.Run(name, func(t *testing.T) {
			actual, err := openai.NewOutboundTransformer("https://api.example.invalid/v1", "fixture-key")
			require.NoError(t, err)
			ctx, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
			channel := state.ChannelModelsCandidates[0].Channel
			channel.Policies.Stream = objects.CapabilityPolicyRequire
			events := []*httpclient.StreamEvent{{Data: []byte(`{"id":"r","model":"provider-model-v1","choices":[{"index":0,"delta":{"content":"hello"}}]}`)}}
			if complete {
				events = append(events, &httpclient.StreamEvent{Data: []byte(`{"id":"r","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)})
			}
			executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				return streams.SliceStream(events), nil
			}}
			health := state.ChannelService.GroupFailover
			health.Observe("profile-mapped-model", channel.ID, "provider-model-v1", false, time.Now())
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
			result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "hello", false))
			require.NoError(t, err)
			require.False(t, result.Stream)
			require.NotNil(t, result.Response)
			want := 4
			if complete {
				want = 0
			}
			require.Equal(t, want, health.Debt("profile-mapped-model", channel.ID, "provider-model-v1", time.Now()))
		})
	}
}

func TestGroupFailoverAttempt_PipelineObservesSerializedLateProviderFailure(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://api.example.invalid/v1", "fixture-key")
	require.NoError(t, err)
	ctx, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, actual, responses.NewInboundTransformer())
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"r","model":"provider-model-v1","choices":[{"index":0,"delta":{"content":"hello"}}]}`)},
		{Type: "error", Data: []byte(`{"error":{"type":"overloaded_error","message":"provider unavailable"}}`)},
	}
	executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		return streams.SliceStream(events), nil
	}}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
	result, err := pipe.Process(ctx, &httpclient.Request{
		Method:  http.MethodPost,
		URL:     "/v1/responses",
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    []byte(`{"model":"profile-mapped-model","input":"hello","stream":true}`),
	})
	require.NoError(t, err)
	var delivered strings.Builder
	for result.EventStream.Next() {
		event := result.EventStream.Current()
		// The provider serialized the error after its text. The client keeps
		// the text; the classified failure belongs to Err(), not a reply frame.
		require.Nil(t, responses.DetectStreamError(event))
		kind := gjson.GetBytes(event.Data, "type").Str
		require.NotEqual(t, "response.completed", kind)
		if kind == "response.output_text.delta" {
			delivered.WriteString(gjson.GetBytes(event.Data, "delta").Str)
		}
	}
	require.Equal(t, "hello", delivered.String())
	var failure *llm.ResponseError
	require.ErrorAs(t, result.EventStream.Err(), &failure)
	require.Equal(t, "provider unavailable", failure.Detail.Message)
	require.Equal(t, http.StatusServiceUnavailable, failure.StatusCode)
	require.NoError(t, result.EventStream.Close())
	channelID := state.ChannelModelsCandidates[0].Channel.ID
	require.Equal(t, 2, state.ChannelService.GroupFailover.Debt("profile-mapped-model", channelID, "provider-model-v1", time.Now()))
}

func TestGroupFailoverAttempt_CancelAndLocalErrorsStayNeutral(t *testing.T) {
	for _, failure := range []error{
		context.Canceled,
		pipeline.WrapUpstreamError(&llm.ResponseError{StatusCode: 503}),
	} {
		outbound, health := groupFailoverObserverFixture()
		health.Observe("profile-mapped-model", 7, "provider-model-v1", false, time.Now())
		ctx, cancel := context.WithCancel(context.Background())
		observe := outbound.ObserveAttempt(ctx)
		cancel()
		observe(nil, failure)
		require.Equal(t, 2, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
	}

	outbound, health := groupFailoverObserverFixture()
	ctx := context.Background()
	observe := outbound.ObserveAttempt(ctx)
	observe(nil, pipeline.WrapUpstreamError(transformer.ErrInvalidRequest))
	require.Zero(t, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
}

func TestGroupFailoverAttempt_PassThroughDrainAndConsumerFinishInEitherOrder(t *testing.T) {
	for _, decoderFirst := range []bool{false, true} {
		outbound, health := groupFailoverObserverFixture()
		observe := outbound.ObserveAttempt(context.Background())
		attempt := outbound.groupFailoverAttempt
		attempt.independentDrain = true
		attempt.streaming = true
		attempt.providerErr = pipeline.WrapUpstreamError(io.ErrUnexpectedEOF)
		result := &pipeline.Result{Stream: true, EventStream: streams.SliceStream([]*httpclient.StreamEvent{})}
		observe(result, nil)
		if decoderFirst {
			attempt.decoderDone = true
			attempt.finishStream()
		} else {
			require.False(t, result.EventStream.Next())
		}
		require.Zero(t, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()), "partial drain cannot report prematurely")
		if decoderFirst {
			require.False(t, result.EventStream.Next())
		} else {
			attempt.decoderDone = true
			attempt.finishStream()
		}
		require.NoError(t, result.EventStream.Close())
		require.NoError(t, result.EventStream.Close())
		require.Equal(t, 2, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
	}
}

func TestGroupFailoverAttempt_PassThroughAbandonmentRemainsNeutralAfterDrain(t *testing.T) {
	outbound, health := groupFailoverObserverFixture()
	observe := outbound.ObserveAttempt(context.Background())
	attempt := outbound.groupFailoverAttempt
	attempt.independentDrain = true
	attempt.streaming = true
	result := &pipeline.Result{Stream: true, EventStream: streams.SliceStream([]*httpclient.StreamEvent{})}
	observe(result, nil)
	require.NoError(t, result.EventStream.Close())
	attempt.mu.Lock()
	attempt.providerErr = pipeline.WrapUpstreamError(io.ErrUnexpectedEOF)
	attempt.decoderDone = true
	attempt.mu.Unlock()
	attempt.consumerFinished(nil)
	require.Zero(t, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
}

func TestGroupFailoverAttempt_PipelineResponsesTokenLimitIsNotProviderFailure(t *testing.T) {
	for _, aggregate := range []bool{false, true} {
		mode := "stream"
		if aggregate {
			mode = "aggregate"
		}
		for _, tc := range []struct {
			name     string
			kind     string
			status   string
			reason   string
			content  string
			wantDebt int
		}{
			{name: "token limit", kind: "response.incomplete", status: "incomplete", reason: "max_output_tokens", content: "partial", wantDebt: 2},
			{name: "token limit in completed snapshot", kind: "response.completed", status: "incomplete", reason: "max_output_tokens", content: "partial", wantDebt: 2},
			{name: "unexplained incomplete", kind: "response.incomplete", status: "incomplete", content: "partial", wantDebt: 6},
			{name: "cancellation is not a token limit", kind: "response.cancelled", status: "cancelled", reason: "max_output_tokens", content: "partial", wantDebt: 6},
			{name: "policy rejection stays neutral", kind: "response.incomplete", status: "incomplete", reason: "content_filter", content: "partial", wantDebt: 4},
			{name: "empty token limit still fails", kind: "response.incomplete", status: "incomplete", reason: "max_output_tokens", wantDebt: 6},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				actual, err := responses.NewOutboundTransformer("https://api.example.invalid/v1", "fixture-key")
				require.NoError(t, err)
				ctx, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
				channel := state.ChannelModelsCandidates[0].Channel
				if aggregate {
					channel.Policies.Stream = objects.CapabilityPolicyRequire
				}
				events := []*httpclient.StreamEvent{{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"r","model":"provider-model-v1","status":"in_progress","output":[]}}`)}}
				if tc.content != "" {
					events = append(events, &httpclient.StreamEvent{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","item_id":"m","output_index":0,"content_index":0,"delta":"partial"}`)})
				}
				events = append(events, &httpclient.StreamEvent{Type: tc.kind, Data: []byte(`{"type":"` + tc.kind + `","response":{"id":"r","status":"` + tc.status + `","incomplete_details":{"reason":"` + tc.reason + `"}}}`)})
				dispatches := 0
				executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
					dispatches++
					return streams.SliceStream(events), nil
				}}
				health := state.ChannelService.GroupFailover
				for range 2 {
					health.Observe("profile-mapped-model", channel.ID, "provider-model-v1", false, time.Now())
				}
				pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
				result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "hello", !aggregate))
				canceled := tc.kind == "response.cancelled"
				var cancellation error
				if tc.content == "" {
					require.ErrorIs(t, err, pipeline.ErrEmptyResponse)
				} else if aggregate && canceled {
					require.Nil(t, result, "no successful non-streaming body on provider cancellation")
					cancellation = err
				} else {
					require.NoError(t, err)
					if aggregate {
						require.Equal(t, "partial", gjson.GetBytes(result.Response.Body, "choices.0.message.content").String())
					} else {
						var content string
						for result.EventStream.Next() {
							event := result.EventStream.Current()
							if canceled {
								require.False(t, IsTerminalStreamEvent(event), "no success marker after cancellation")
							}
							content += gjson.GetBytes(event.Data, "choices.0.delta.content").String()
						}
						require.Equal(t, "partial", content)
						if canceled {
							cancellation = result.EventStream.Err()
						} else {
							require.NoError(t, result.EventStream.Err())
						}
						require.NoError(t, result.EventStream.Close())
					}
				}
				if canceled {
					var failure *llm.ResponseError
					require.ErrorAs(t, cancellation, &failure)
					require.Equal(t, "response_cancelled", failure.Detail.Code)
				}
				require.Equal(t, 1, dispatches)
				require.Equal(t, tc.wantDebt, health.Debt("profile-mapped-model", channel.ID, "provider-model-v1", time.Now()))
				require.Zero(t, health.Debt("other-group", channel.ID, "provider-model-v1", time.Now()))
			})
		}
	}
}

type groupFailoverDrainOnCloseStream struct {
	streams.Stream[*httpclient.StreamEvent]
	drain func()
}

func (s *groupFailoverDrainOnCloseStream) Close() error {
	s.drain()
	return s.Stream.Close()
}

func TestGroupFailoverAttempt_PassThroughTerminalCloseWaitsForLateProviderFailure(t *testing.T) {
	for _, lateErr := range []error{nil, io.ErrUnexpectedEOF} {
		name := "completed drain"
		wantDebt := 2
		if lateErr != nil {
			name, wantDebt = "late upstream error", 6
		}
		t.Run(name, func(t *testing.T) {
			outbound, health := groupFailoverObserverFixture()
			for range 2 {
				health.Observe("profile-mapped-model", 7, "provider-model-v1", false, time.Now())
			}
			observe := outbound.ObserveAttempt(context.Background())
			attempt := outbound.groupFailoverAttempt
			attempt.streaming, attempt.independentDrain = true, true
			prior := seedAttemptSpeed(health, 7, "provider-model-v1")
			attempt.hasContent, attempt.deliveredStreamContent = true, true
			attempt.speed = &groupSpeedEvidence{elapsed: time.Second, at: time.Now(), input: 100, output: 50}
			terminal := &httpclient.StreamEvent{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed"}}`)}
			attempt.providerEvent(terminal, llm.APIFormatOpenAIResponse, false)
			result := &pipeline.Result{Stream: true, EventStream: &groupFailoverDrainOnCloseStream{
				Stream: streams.SliceStream([]*httpclient.StreamEvent{terminal}),
				drain: func() {
					attempt.mu.Lock()
					attempt.providerErr = pipeline.WrapUpstreamError(lateErr)
					attempt.decoderDone = true
					attempt.mu.Unlock()
					attempt.finishStream()
				},
			}}
			observe(result, nil)
			require.True(t, result.EventStream.Next())
			require.Same(t, terminal, result.EventStream.Current())
			require.Equal(t, 4, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
			require.Equal(t, prior, health.SpeedPenalty("profile-mapped-model", 7, "provider-model-v1", time.Now()))
			require.NoError(t, result.EventStream.Close())
			require.NoError(t, result.EventStream.Close())
			require.Equal(t, wantDebt, health.Debt("profile-mapped-model", 7, "provider-model-v1", time.Now()))
			if lateErr == nil {
				prior -= 3
			}
			require.Equal(t, prior, health.SpeedPenalty("profile-mapped-model", 7, "provider-model-v1", time.Now()))
		})
	}
}

// Give each case existing speed debt. No evidence must leave it alone, not
// masquerade as a quick recovery. The existing biz tests own score thresholds.
func seedAttemptSpeed(h *biz.GroupFailoverHealth, ch int, actual string) int {
	now := time.Now()
	for _, ago := range []time.Duration{3 * time.Second, 2 * time.Second, time.Second} {
		h.ObserveSpeed("profile-mapped-model", ch, actual, 3*time.Minute, 100, 50, now.Add(-ago))
	}
	return h.SpeedPenalty("profile-mapped-model", ch, actual, now)
}

func TestGroupSpeedEvidence_ResponsesWire(t *testing.T) {
	const final = `{"id":"resp_fixture","model":"provider-model-v1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":50,"output_tokens":8,"total_tokens":58}}`
	const delta = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","item_id":"m","output_index":0,"content_index":0,"delta":"OK"}` + "\n\n"
	for _, tc := range []struct {
		name              string
		stream, aggregate bool
		body              string
		dispatch, pause   time.Duration
		wantChange        int
	}{
		{name: "slow small JSON", body: final, dispatch: 151 * time.Second, wantChange: 2},
		{name: "large reasoning already included", body: strings.Replace(final, `"output_tokens":8,"total_tokens":58`, `"output_tokens":3000,"output_tokens_details":{"reasoning_tokens":2000},"total_tokens":3050`, 1), dispatch: 240 * time.Second, wantChange: -3},
		{name: "reasoning not added twice", body: strings.Replace(final, `"output_tokens":8,"total_tokens":58`, `"output_tokens":1000,"output_tokens_details":{"reasoning_tokens":800},"total_tokens":1050`, 1), dispatch: 190 * time.Second, wantChange: 1},
		{name: "queue and late local transform excluded", body: final, dispatch: time.Second, wantChange: -3},
		{name: "provider ran a hosted tool", body: strings.Replace(final, `"output":[`, `"output":[{"type":"code_interpreter_call"},`, 1), dispatch: 151 * time.Second},
		{name: "slow small SSE", stream: true, body: final, dispatch: 151 * time.Second, wantChange: 2},
		{name: "hosted tool in final SSE snapshot", stream: true, body: strings.Replace(final, `"output":[`, `"output":[{"type":"web_search_call"},`, 1), dispatch: 151 * time.Second},
		{name: "fast aggregate from SSE", stream: true, aggregate: true, body: final, dispatch: time.Second, wantChange: -3},
		{name: "consumer stops pulling", stream: true, body: final, dispatch: time.Second, pause: 150 * time.Second},
		{name: "slow SSE lacking final usage", stream: true, body: strings.Replace(final, `"usage":`, `"no_usage":`, 1), dispatch: 151 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create SQLite/services outside the virtual-time bubble. This is
			// real net/http (including write traces) over net.Pipe, never TCP.
			provider, err := responses.NewOutboundTransformer("http://fixture.invalid/v1", "fixture")
			require.NoError(t, err)
			ctx, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, provider, openai.NewInboundTransformer())
			ch := state.ChannelModelsCandidates[0].Channel
			if tc.aggregate {
				ch.Policies.Stream = objects.CapabilityPolicyRequire
			}
			synctest.Test(t, func(t *testing.T) {
				h := state.ChannelService.GroupFailover
				before := seedAttemptSpeed(h, ch.ID, "provider-model-v1")
				require.Positive(t, before)
				wire, done := holdPipeClient(t, func(peer net.Conn) {
					time.Sleep(tc.dispatch)
					if tc.stream {
						_, _ = io.WriteString(peer, delta)
						_, _ = io.WriteString(peer, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":"+tc.body+"}\n\n")
					} else {
						_, _ = io.WriteString(peer, tc.body)
					}
				})
				queue := pipeline.OnRawRequest("fixture-admission", func(_ context.Context, req *httpclient.Request) (*httpclient.Request, error) {
					time.Sleep(100 * time.Second)
					return req, nil
				})
				local := pipeline.OnRawResponse("fixture-local-work", func(_ context.Context, r *httpclient.Response) (*httpclient.Response, error) {
					time.Sleep(100 * time.Second)
					return r, nil
				})
				p := pipeline.NewFactory(wire).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithMiddlewares(queue, persistRequest(inbound), persistRequestExecution(outbound), local))
				result, err := p.Process(ctx, buildTestRequest("profile-mapped-model", "hello", tc.stream && !tc.aggregate))
				require.NoError(t, err)
				if result.Stream {
					require.Equal(t, before, h.SpeedPenalty("profile-mapped-model", ch.ID, "provider-model-v1", time.Now()), "opening isn't delivery")
					var answer string
					for result.EventStream.Next() {
						answer += gjson.GetBytes(result.EventStream.Current().Data, "choices.0.delta.content").String()
						if answer == "OK" && tc.pause != 0 {
							time.Sleep(tc.pause)
							tc.pause = 0
						}
					}
					require.Equal(t, "OK", answer)
					require.NoError(t, result.EventStream.Err())
					require.NoError(t, result.EventStream.Close())
					require.NoError(t, result.EventStream.Close())
				} else {
					require.Equal(t, "OK", gjson.GetBytes(result.Response.Body, "choices.0.message.content").String())
				}
				<-done
				require.Equal(t, before+tc.wantChange, h.SpeedPenalty("profile-mapped-model", ch.ID, "provider-model-v1", time.Now()))
			})
		})
	}
}

func TestGroupSpeedEvidence_IneligibleOrUnprovenDelivery(t *testing.T) {
	for _, tc := range []struct {
		name         string
		alter        func(*llm.Request, *llm.Response)
		writes       int
		veto, cancel bool
		failure      error
	}{
		{name: "missing usage", writes: 1, alter: func(_ *llm.Request, r *llm.Response) { r.Usage = nil }},
		{name: "missing input", writes: 1, alter: func(_ *llm.Request, r *llm.Response) { r.Usage.PromptTokens = 0 }},
		{name: "zero output", writes: 1, alter: func(_ *llm.Request, r *llm.Response) { r.Usage.CompletionTokens = 0 }},
		{name: "reasoning outside reported completion", writes: 1, alter: func(_ *llm.Request, r *llm.Response) {
			r.Usage.CompletionTokensDetails = &llm.CompletionTokensDetails{ReasoningTokens: 99}
		}},
		{name: "no delivered content", writes: 1, veto: true},
		{name: "refusal", writes: 1, alter: func(_ *llm.Request, r *llm.Response) { r.Choices[0].Message.Refusal = "refused" }},
		{name: "failed execution", writes: 1, failure: pipeline.WrapUpstreamError(io.ErrUnexpectedEOF)},
		{name: "canceled", writes: 1, cancel: true},
		{name: "no write (replay or opaque lease)"},
		{name: "two transport sends", writes: 2},
		{name: "hosted tools", writes: 1, alter: func(q *llm.Request, _ *llm.Response) { q.Tools = []llm.Tool{{Type: llm.ToolTypeGoogleCodeExecution}} }},
		{name: "image generation", writes: 1, alter: func(q *llm.Request, _ *llm.Response) { q.Modalities = []string{"text", "image"} }},
		{name: "embeddings", writes: 1, alter: func(q *llm.Request, _ *llm.Response) { q.RequestType = llm.RequestTypeEmbedding }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, h := groupFailoverObserverFixture()
				before := seedAttemptSpeed(h, 7, "provider-model-v1")
				q := &llm.Request{RequestType: llm.RequestTypeChat}
				r := &llm.Response{Choices: []llm.Choice{{Message: &llm.Message{Content: llm.MessageContent{Content: new("OK")}}, FinishReason: new("stop")}}, Usage: &llm.Usage{PromptTokens: 100, CompletionTokens: 8}}
				if tc.alter != nil {
					tc.alter(q, r)
				}
				p.state.LlmRequest = q
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				finish := p.ObserveAttempt(ctx)
				wire := &groupFailoverAttemptExecutor{do: func(ctx context.Context, _ *httpclient.Request) (*httpclient.Response, error) {
					if tr := httptrace.ContextClientTrace(ctx); tr != nil {
						for range tc.writes {
							tr.WroteRequest(httptrace.WroteRequestInfo{})
						}
					}
					time.Sleep(151 * time.Second)
					return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte("ok")}, nil
				}}
				result, err := p.observeSpeedExecutor(wire).Do(ctx, &httpclient.Request{})
				require.NoError(t, err)
				p.groupFailoverAttempt.decodedResponse(r)
				if tc.veto {
					r = nil
				}
				p.ObserveDeliveredResponse(r)
				if tc.cancel {
					cancel()
				}
				finish(&pipeline.Result{Response: result}, tc.failure)
				require.Equal(t, before, h.SpeedPenalty("profile-mapped-model", 7, "provider-model-v1", time.Now()))
			})
		})
	}
}

// Opt-in: the Windows helper is a separately built artifact. This uses the
// real one-send persona transport and a local TLS peer, not a production
// channel, account, identity store, database or proxy.
func TestGroupSpeedEvidence_WindowsSChannelResponses(t *testing.T) {
	helper := os.Getenv("AXO_TEST_CODEX_XPORT")
	if runtime.GOOS != "windows" || helper == "" {
		t.Skip("set AXO_TEST_CODEX_XPORT to the candidate Windows helper")
	}
	const order = `{"body_order":["model","instructions","input","tools","tool_choice","parallel_tool_calls","reasoning","store","stream","include","prompt_cache_key","text","client_metadata"]}`
	profile, err := egresscodex.LoadProfile("../../egress/codex/testdata/codex-cli-0.156.1-profile.json", []byte(order))
	require.NoError(t, err)
	store, err := egresscodex.OpenState(t.TempDir())
	require.NoError(t, err)
	transport, err := egresscodex.New(egresscodex.Options{Profile: profile, State: store, Namespace: "speed-fixture", HelperPath: helper, Insecure: true, TotalTimeout: 15 * time.Second})
	require.NoError(t, err)
	t.Cleanup(transport.Close)
	const terminal = `{"type":"response.completed","response":{"id":"r","status":"completed","model":"provider-model-v1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`
	wrote := make(chan struct{}, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		// A zero-duration sample is deliberately neutral. On Windows a buffered
		// loopback response can arrive in the very same clock tick as the write.
		// Wait for the real write notification, then do measurable upstream work.
		select {
		case <-wrote:
		case <-r.Context().Done():
			return
		case <-time.After(3 * time.Second):
			http.Error(w, "missing dispatch signal", http.StatusGatewayTimeout)
			return
		}
		time.Sleep(25 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\nevent: response.completed\ndata: "+terminal+"\n\n")
	}))
	t.Cleanup(server.Close)
	provider, err := responses.NewOutboundTransformer(server.URL+"/v1", "fixture-credential")
	require.NoError(t, err)
	ctx, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, provider, openai.NewInboundTransformer())
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			select {
			case wrote <- struct{}{}:
			default:
			}
		}
	}})
	wire := httpclient.NewHttpClientWithClient(&http.Client{Transport: transport})
	for _, stream := range []bool{false, true} {
		state.Request, state.RequestExec = nil, nil
		state.ChannelService.GroupFailover = &biz.GroupFailoverHealth{}
		h, id := state.ChannelService.GroupFailover, state.ChannelModelsCandidates[0].Channel.ID
		before := seedAttemptSpeed(h, id, "provider-model-v1")
		p := pipeline.NewFactory(wire).Pipeline(inbound, outbound, pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
		result, err := p.Process(ctx, buildTestRequest("profile-mapped-model", "hello", stream))
		require.NoError(t, err)
		if stream {
			var answer string
			for result.EventStream.Next() {
				answer += gjson.GetBytes(result.EventStream.Current().Data, "choices.0.delta.content").String()
			}
			require.Equal(t, "OK", answer)
			require.NoError(t, result.EventStream.Err())
			require.NoError(t, result.EventStream.Close())
		} else {
			require.Equal(t, "OK", gjson.GetBytes(result.Response.Body, "choices.0.message.content").String())
		}
		require.Equal(t, before-3, h.SpeedPenalty("profile-mapped-model", id, "provider-model-v1", time.Now()), "stream=%t: socket-write marker, measurable time, confirmed output and reported usage required", stream)
	}
}

func TestGroupSpeedEvidence_WebSocketHandshakeIsNotGeneration(t *testing.T) {
	p, _ := groupFailoverObserverFixture()
	provider, err := responses.NewOutboundTransformer("https://fixture.invalid/v1", "fixture")
	require.NoError(t, err)
	p.wrapped = provider
	p.state.CurrentCandidate = &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{
		Type: channel.TypeOpenaiResponses, Endpoints: []objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String(), Transport: objects.ChannelEndpointTransportWebSocket}},
	}}}
	p.state.LlmRequest = &llm.Request{RequestType: llm.RequestTypeChat}
	finish := p.ObserveAttempt(t.Context())
	wire := &groupFailoverAttemptExecutor{do: func(ctx context.Context, _ *httpclient.Request) (*httpclient.Response, error) {
		if tr := httptrace.ContextClientTrace(ctx); tr != nil && tr.WroteRequest != nil {
			tr.WroteRequest(httptrace.WroteRequestInfo{}) // HTTP Upgrade, NOT response.create
		}
		return &httpclient.Response{StatusCode: http.StatusOK}, nil
	}}
	_, err = p.observeSpeedExecutor(wire).Do(t.Context(), &httpclient.Request{})
	require.NoError(t, err)
	require.Nil(t, p.groupFailoverAttempt.speed, "handshake/lease time is not a model sample")
	finish(nil, nil)
}

func TestGroupSpeedEvidence_FinalUsageIsCopied(t *testing.T) {
	u := &llm.Usage{PromptTokens: 32, CompletionTokens: 1}
	s := &groupSpeedEvidence{anthropicStream: true}
	s.observeDecoded(&llm.Response{Usage: u}, false)
	s.observeDecoded(&llm.Response{Usage: u}, true)
	require.Zero(t, s.output, "message_stop repeating message_start usage does not prove a final count")
	s.anthropicFinalOutput = 700
	u.CompletionTokens, u.CompletionTokensDetails = 700, &llm.CompletionTokensDetails{ReasoningTokens: 600}
	s.observeDecoded(&llm.Response{Usage: u}, true)
	u.PromptTokens, u.CompletionTokens, u.CompletionTokensDetails.ReasoningTokens = 999, 999, 999
	require.EqualValues(t, 32, s.input)
	require.EqualValues(t, 700, s.output)
}

func TestGroupFailoverAttempt_Upstream403And429DemoteAndFailOverAcrossRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"403_forbidden", http.StatusForbidden, `{"error":{"type":"permission_error","message":"forbidden"}}`},
		{"403_accounts_exhausted", http.StatusForbidden, `{"error":{"code":"server_error","message":"All available accounts exhausted"}}`},
		{"429_openai_error", http.StatusTooManyRequests, `{"error":{"message":"openai_error","type":"bad_response_status_code","code":"bad_response_status_code"}}`},
		{"400_policy", http.StatusBadRequest, `{"error":{"code":"content_policy_violation","message":"blocked by our safety systems"}}`},
		{"422_unprocessable", http.StatusUnprocessableEntity, `{"error":{"type":"invalid_request_error","message":"bad parameter"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			health := &biz.GroupFailoverHealth{}
			policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 10, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover}}
			lb := NewLoadBalancer(policy, nil, NewWeightStrategy()).WithGroupFailover(health)

			makeRoute := func(id, weight int, url string) *ChannelModelsCandidate {
				c := duduFailoverCandidate(t, id, url, channel.TypeOpenai)
				c.Channel.OrderingWeight = weight
				c.Models[0].RequestModel = "any"
				c.Models[0].ActualModel = "gpt-6.3"
				return c
			}
			pool := []*ChannelModelsCandidate{
				makeRoute(1, 95, "https://same-site.invalid/v1"),
				makeRoute(2, 90, "https://same-site.invalid/v1"),
				makeRoute(3, 85, "https://other-site.invalid/v1"),
			}

			runRequest := func(ordered []*ChannelModelsCandidate) ([]int, string) {
				state, inbound, outbound, executor := newDuduFailoverFixture(t, ordered...)
				state.OriginalModel = "any"
				state.ChannelService = &biz.ChannelService{GroupFailover: health}
				state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
				state.preOutput = &preOutputRoutes{}
				state.Request = &ent.Request{Source: entrequest.SourceAPI, ModelID: "any"}
				attachExec := pipeline.OnRawRequest("attach-exec", func(_ context.Context, req *httpclient.Request) (*httpclient.Request, error) {
					state.RequestExec = &ent.RequestExecution{
						ChannelID: state.CurrentCandidate.Channel.ID,
						ModelID:   state.CurrentCandidate.Models[0].ActualModel,
					}
					return req, nil
				})
				executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
					if id == 1 {
						return nil, &httpclient.Error{StatusCode: tc.status, Body: []byte(tc.body)}
					}
					return duduFailoverResponse(req, buildMockOpenAIResponse("ok", "gpt-6.3", fmt.Sprintf("answer from %d", id), 1, 1)), nil
				}
				pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound,
					pipeline.WithErrorInterception(), pipeline.WithRetry(10, 2, 0), pipeline.WithMiddlewares(attachExec))
				res, err := pipe.Process(t.Context(), buildTestRequest("any", "hello", false))
				require.NoError(t, err)
				return executor.calls, string(res.Response.Body)
			}

			// Request 1 preserves the configured two same-channel retries, then switches to Ch 2.
			order1 := lb.SortWithoutTracking(t.Context(), pool, "any", false)
			require.Equal(t, []int{1, 2, 3}, candidateChannelIDs(order1))
			calls1, body1 := runRequest(order1)
			require.Equal(t, []int{1, 1, 1, 2}, calls1)
			require.Contains(t, body1, "answer from 2")
			require.Equal(t, 2, health.Debt("any", 1, "gpt-6.3", time.Now()))
			require.False(t, lb.StickyCandidateHealthy(t.Context(), pool[0], "any", false))

			// Request 2: broken Ch 1 is demoted behind healthy peers so traffic does not loop on Ch 1.
			order2 := lb.SortWithoutTracking(t.Context(), pool, "any", false)
			require.Equal(t, []int{2, 3, 1}, candidateChannelIDs(order2))
			calls2, body2 := runRequest(order2)
			require.Equal(t, []int{2}, calls2)
			require.Contains(t, body2, "answer from 2")

			// Recovery: once Ch 1 pays off debt, session stickiness is restored immediately.
			health.Observe("any", 1, "gpt-6.3", true, time.Now())
			require.Zero(t, health.Debt("any", 1, "gpt-6.3", time.Now()))
			require.True(t, lb.StickyCandidateHealthy(t.Context(), pool[0], "any", false))
		})
	}
}
