package orchestrator

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/pipeline/stream"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// TestChatCompletionOrchestrator_Process_ErrorHandling tests error handling.
func TestChatCompletionOrchestrator_Process_ErrorHandling(t *testing.T) {
	ctx := context.Background()
	ctx = authz.WithTestBypass(ctx)

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx = ent.NewContext(ctx, client)

	// Setup
	project := createTestProject(t, ctx, client)
	ch := createTestChannel(t, ctx, client)
	channelService, requestService, systemService, usageLogService := setupTestServices(t, client)

	// Create mock executor that returns an error
	executor := &mockExecutor{
		err: &httpclient.Error{
			StatusCode: 401,
			Body:       []byte(`{"error":{"message":"Invalid API key","type":"invalid_request_error"}}`),
		},
	}

	// Create outbound transformer
	outbound, err := openai.NewOutboundTransformer(ch.BaseURL, ch.Credentials.APIKey)
	require.NoError(t, err)

	bizChannel := &biz.Channel{
		Channel:  ch,
		Outbound: outbound,
	}

	channelSelector := &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{bizChannel}, "gpt-4")}

	orchestrator := &ChatCompletionOrchestrator{
		channelSelector:       channelSelector,
		Inbound:               openai.NewInboundTransformer(),
		RequestService:        requestService,
		ChannelService:        channelService,
		PromptProvider:        &stubPromptProvider{},
		SystemService:         systemService,
		UsageLogService:       usageLogService,
		PipelineFactory:       pipeline.NewFactory(executor),
		ModelMapper:           NewModelMapper(),
		channelLimiterManager: NewChannelLimiterManager(),
		Middlewares: []pipeline.Middleware{
			stream.EnsureUsage(),
		},
	}

	// Build request
	httpRequest := buildTestRequest("gpt-4", "This will fail", false)

	// Set project ID in context
	ctx = contexts.WithProjectID(ctx, project.ID)

	// Execute
	result, err := orchestrator.Process(ctx, httpRequest)

	// Assert - should return error
	require.Error(t, err)
	assert.Empty(t, result)

	// Verify request was created but marked as failed
	requests, err := client.Request.Query().All(ctx)
	require.NoError(t, err)
	require.Len(t, requests, 1)

	dbRequest := requests[0]
	assert.Equal(t, request.StatusFailed, dbRequest.Status)

	// Verify request execution was created and marked as failed
	executions, err := client.RequestExecution.Query().All(ctx)
	require.NoError(t, err)
	require.Len(t, executions, 1)

	dbExec := executions[0]
	assert.NotEmpty(t, dbExec.ErrorMessage)
}

func TestExecutionIsClosedWhenChannelUpdateFails(t *testing.T) {
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(failure.Error(), func(t *testing.T) {
			ctx, client := setupTest(t)
			project, ch := createTestProject(t, ctx, client), createTestChannel(t, ctx, client)
			channels, requests, system, usage := setupTestServices(t, client)
			provider, err := openai.NewOutboundTransformer("https://fixture.invalid/v1", "fixture")
			require.NoError(t, err)
			exec := &mockExecutor{}
			processor := &ChatCompletionOrchestrator{
				channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{{Channel: ch, Outbound: provider}}, "gpt-4")},
				Inbound:         openai.NewInboundTransformer(), PipelineFactory: pipeline.NewFactory(exec), ModelMapper: NewModelMapper(),
				ChannelService: channels, RequestService: requests, SystemService: system, UsageLogService: usage,
				PromptProvider: &stubPromptProvider{}, channelLimiterManager: NewChannelLimiterManager(),
			}
			client.Request.Use(func(next ent.Mutator) ent.Mutator {
				return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
					if m, ok := mutation.(*ent.RequestMutation); ok && m.Op().Is(ent.OpUpdateOne) {
						if _, set := m.ChannelID(); set {
							return nil, failure
						}
					}
					return next.Mutate(ctx, mutation)
				})
			})
			_, err = processor.Process(contexts.WithProjectID(ctx, project.ID), buildTestRequest("gpt-4", "channel update failure", false))
			require.ErrorIs(t, err, failure)
			require.Zero(t, exec.requestCalls.Load())
			row := client.RequestExecution.Query().OnlyX(ctx)
			require.NotEqual(t, requestexecution.StatusProcessing, row.Status)
			require.Equal(t, string(client.Request.GetX(ctx, row.RequestID).Status), string(row.Status))
			require.Zero(t, client.UsageLog.Query().CountX(ctx))
		})
	}
}

func TestPrivateStreamFailureEndsRequestWhenRetriesAreOver(t *testing.T) {
	ctx, db := setupTest(t)
	project, ch := createTestProject(t, ctx, db), createTestChannel(t, ctx, db)
	ch.Policies.Stream = objects.CapabilityPolicyRequire
	caller, _, _ := affinityTestSession(t, ctx, project.ID, ch.ID)
	provider, err := openai.NewOutboundTransformer("https://fixture.invalid/v1", "fixture")
	require.NoError(t, err)
	channels, requests, system, usage := setupTestServices(t, db)
	require.NoError(t, system.SetRetryPolicy(ctx, &biz.RetryPolicy{Enabled: true, OMPErrorInterception: true}))
	executor := &mockExecutor{streamEvents: []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"lost","choices":[{"index":0,"delta":{"content":"private"}}]}`)},
	}}
	processor := &ChatCompletionOrchestrator{
		channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{{Channel: ch, Outbound: provider}}, "gpt-4")},
		Inbound:         openai.NewInboundTransformer(), PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(),
		ChannelService: channels, RequestService: requests, SystemService: system, UsageLogService: usage,
		PromptProvider: &stubPromptProvider{}, channelLimiterManager: NewChannelLimiterManager(),
	}
	req := buildTestRequest("gpt-4", "check an incomplete private stream", false)
	req.Path = "/v1/chat/completions"
	_, err = processor.Process(caller, req)
	require.Error(t, err)
	require.EqualValues(t, 1, executor.requestCalls.Load())
	require.Equal(t, request.StatusFailed, db.Request.Query().OnlyX(ctx).Status)
	require.Equal(t, requestexecution.StatusFailed, db.RequestExecution.Query().OnlyX(ctx).Status)
	require.Zero(t, db.UsageLog.Query().CountX(ctx))
}

func TestProtectedGeneration403EndsImmediatelyWithoutReplayAndKeepsAudit(t *testing.T) {
	fixture, client := setupTest(t)
	project := createTestProject(t, fixture, client)
	channel := createTestChannel(t, fixture, client)
	caller, key, _ := affinityTestSession(t, fixture, project.ID, channel.ID)
	channels, requests, system, usage := setupTestServices(t, client)
	policy := &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 3, MaxSingleChannelRetries: 2,
		OMPErrorInterception: true, HoldOnTotalFailure: true, HoldMaxWaitSeconds: 600,
		UpstreamErrorPolicy: biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden}}
	require.NoError(t, system.SetRetryPolicy(fixture, policy))
	const diagnostic = "Not enough quota to pre-consume for this request: ＄0.10 remaining, ＄1 required"
	wire := &httpclient.Error{StatusCode: 403, Body: []byte(`{"error":{"type":"new_api_error","message":"` + diagnostic + `"}}`)}
	exec := &mockExecutor{err: wire}
	provider, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "fixture")
	require.NoError(t, err)
	processor := &ChatCompletionOrchestrator{
		channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{{Channel: channel, Outbound: provider}}, "gpt-4")},
		Inbound:         openai.NewInboundTransformer(), PipelineFactory: pipeline.NewFactory(exec), ModelMapper: NewModelMapper(),
		ChannelService: channels, RequestService: requests, SystemService: system, UsageLogService: usage,
		PromptProvider: &stubPromptProvider{}, channelLimiterManager: NewChannelLimiterManager(),
	}
	req := buildTestRequest("gpt-4", "fixture", true)
	req.Path = "/v1/chat/completions"
	ctx, cleanup := BeginRequestHold(caller, req.Path, system)
	require.NotNil(t, cleanup)
	defer cleanup()
	h := requestHoldFromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := processor.Process(ctx, req)
	require.True(t, result.Intercepted)
	require.Nil(t, result.ChatCompletionStream)
	require.Nil(t, result.ChatCompletion)
	require.ErrorIs(t, err, ErrClientTransportOnly)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, wire)
	require.NoError(t, ctx.Err())
	require.EqualValues(t, 1, exec.requestCalls.Load())
	_, stillWaiting := holdRecoveryActiveWait(h.id)
	require.False(t, stillWaiting)
	record := client.RequestExecution.Query().OnlyX(fixture)
	require.Equal(t, requestexecution.StatusFailed, record.Status)
	require.Equal(t, diagnostic, record.ErrorMessage)
	require.Equal(t, new(403), record.ResponseStatusCode)
	require.Equal(t, request.StatusFailed, client.Request.Query().OnlyX(fixture).Status)
	require.Zero(t, client.UsageLog.Query().CountX(fixture))

	// Same endpoint, switches and model, but a local key model grant now denies
	// the request. It must retain the ordinary diagnostic and never dispatch.
	key.Profiles = &objects.APIKeyProfiles{ActiveProfile: "local", Profiles: []objects.APIKeyProfile{{Name: "local", ModelIDs: []string{"other"}}}}
	result, err = processor.Process(caller, req)
	require.True(t, result.Intercepted)
	require.ErrorIs(t, err, biz.ErrInvalidModel)
	require.NotErrorIs(t, err, ErrClientTransportOnly)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 1, exec.requestCalls.Load())
}

func TestProtectedGenerationStaysProcessingDuringBackoffAndMarksCanceled(t *testing.T) {
	for _, stop := range []string{"client_cancel", "owner_cancel"} {
		t.Run(stop, func(t *testing.T) {
			fixture, client := setupTest(t)
			project := createTestProject(t, fixture, client)
			ch := createTestChannel(t, fixture, client)
			caller, _, _ := affinityTestSession(t, fixture, project.ID, ch.ID)
			channels, requests, system, usage := setupTestServices(t, client)
			policy := &biz.RetryPolicy{Enabled: true,
				OMPErrorInterception: true, HoldOnTotalFailure: true, HoldMaxWaitSeconds: 60,
				UpstreamErrorPolicy: biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden}}
			require.NoError(t, system.SetRetryPolicy(fixture, policy))
			wire := &httpclient.Error{StatusCode: 503, Body: []byte(`{"error":{"type":"overloaded_error","message":"busy"}}`)}
			exec := &mockExecutor{err: wire}
			provider, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "fixture")
			require.NoError(t, err)
			processor := &ChatCompletionOrchestrator{
				channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{{Channel: ch, Outbound: provider}}, "gpt-4")},
				Inbound:         openai.NewInboundTransformer(), PipelineFactory: pipeline.NewFactory(exec), ModelMapper: NewModelMapper(),
				ChannelService: channels, RequestService: requests, SystemService: system, UsageLogService: usage,
				PromptProvider: &stubPromptProvider{}, channelLimiterManager: NewChannelLimiterManager(),
			}
			req := buildTestRequest("gpt-4", "fixture", true)
			req.Path = "/v1/chat/completions"
			parent, cancelParent := context.WithCancel(caller)
			defer cancelParent()
			ctx, cleanup := BeginRequestHold(parent, req.Path, system)
			require.NotNil(t, cleanup)
			defer cleanup()
			h := requestHoldFromContext(ctx)
			done := make(chan error, 1)
			go func() {
				_, procErr := processor.Process(ctx, req)
				done <- procErr
			}()
			require.Eventually(t, func() bool {
				wait, found := holdRecoveryActiveWait(h.id)
				return found && wait.NextRetryAt.After(time.Now())
			}, 2*time.Second, 10*time.Millisecond, "recoverable failure should schedule another attempt")

			// The failed attempt is recorded while the request is waiting to retry.
			record := client.RequestExecution.Query().OnlyX(fixture)
			require.Equal(t, requestexecution.StatusFailed, record.Status)
			require.Equal(t, new(503), record.ResponseStatusCode)
			require.Equal(t, request.StatusProcessing, client.Request.Query().OnlyX(fixture).Status)

			if stop == "client_cancel" {
				cancelParent()
			} else {
				require.True(t, CancelActiveWait(h.id))
			}
			procErr := <-done
			require.ErrorIs(t, procErr, ErrClientTransportOnly)
			require.Equal(t, request.StatusCanceled, client.Request.Query().OnlyX(fixture).Status)
		})
	}
}

// TestChatCompletionOrchestrator_Process_NoChannelsAvailable tests error when no channels are available.
func TestChatCompletionOrchestrator_Process_NoChannelsAvailable(t *testing.T) {
	ctx := context.Background()
	ctx = authz.WithTestBypass(ctx)

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx = ent.NewContext(ctx, client)

	// Setup
	project := createTestProject(t, ctx, client)
	channelService, requestService, systemService, usageLogService := setupTestServices(t, client)

	executor := &mockExecutor{}

	// Empty channel selector
	channelSelector := &staticChannelSelector{candidates: []*ChannelModelsCandidate{}}

	orchestrator := &ChatCompletionOrchestrator{
		channelSelector:       channelSelector,
		Inbound:               openai.NewInboundTransformer(),
		RequestService:        requestService,
		ChannelService:        channelService,
		PromptProvider:        &stubPromptProvider{},
		SystemService:         systemService,
		UsageLogService:       usageLogService,
		PipelineFactory:       pipeline.NewFactory(executor),
		ModelMapper:           NewModelMapper(),
		channelLimiterManager: NewChannelLimiterManager(),
		Middlewares: []pipeline.Middleware{
			stream.EnsureUsage(),
		},
	}

	// Build request
	httpRequest := buildTestRequest("gpt-4", "No channels", false)
	ctx = contexts.WithProjectID(ctx, project.ID)

	// Execute
	_, err := orchestrator.Process(ctx, httpRequest)
	require.ErrorIs(t, err, biz.ErrInvalidModel)
}

// TestChatCompletionOrchestrator_Process_InvalidRequest tests invalid request handling.
func TestChatCompletionOrchestrator_Process_InvalidRequest(t *testing.T) {
	ctx := context.Background()
	ctx = authz.WithTestBypass(ctx)

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx = ent.NewContext(ctx, client)

	// Setup
	project := createTestProject(t, ctx, client)
	ch := createTestChannel(t, ctx, client)
	channelService, requestService, systemService, usageLogService := setupTestServices(t, client)

	executor := &mockExecutor{}

	outbound, err := openai.NewOutboundTransformer(ch.BaseURL, ch.Credentials.APIKey)
	require.NoError(t, err)

	bizChannel := &biz.Channel{
		Channel:  ch,
		Outbound: outbound,
	}

	channelSelector := &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{bizChannel}, "gpt-4")}

	orchestrator := &ChatCompletionOrchestrator{
		channelSelector:       channelSelector,
		Inbound:               openai.NewInboundTransformer(),
		RequestService:        requestService,
		ChannelService:        channelService,
		PromptProvider:        &stubPromptProvider{},
		SystemService:         systemService,
		UsageLogService:       usageLogService,
		PipelineFactory:       pipeline.NewFactory(executor),
		ModelMapper:           NewModelMapper(),
		channelLimiterManager: NewChannelLimiterManager(),
		Middlewares: []pipeline.Middleware{
			stream.EnsureUsage(),
		},
	}

	// Build invalid request (missing model)
	invalidReq := &httpclient.Request{
		Method: "POST",
		URL:    "/v1/chat/completions",
		Headers: http.Header{
			"Content-Type": []string{"application/json"},
		},
		Body: []byte(`{"messages":[{"role":"user","content":"test"}]}`),
	}

	ctx = contexts.WithProjectID(ctx, project.ID)

	// Execute
	_, err = orchestrator.Process(ctx, invalidReq)

	// Assert - should return error about missing model
	require.Error(t, err)
	assert.Contains(t, err.Error(), "model")
}
