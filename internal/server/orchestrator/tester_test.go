package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// TestBuildTestRequestUsesConfiguredPrompts verifies ordinary channel tests retain their configured prompts.
func TestBuildTestRequestUsesConfiguredPrompts(t *testing.T) {
	req := buildChannelTestRequest("test-model", true, "system prompt", "user prompt", false)

	require.Equal(t, "test-model", req.Model)
	require.Len(t, req.Messages, 2)
	require.Equal(t, "system", req.Messages[0].Role)
	require.Equal(t, "system prompt", *req.Messages[0].Content.Content)
	require.Equal(t, "user", req.Messages[1].Role)
	require.Equal(t, "user prompt", *req.Messages[1].Content.Content)
	require.Equal(t, channelTestMaxTokens, *req.MaxCompletionTokens)
	require.True(t, *req.Stream)
}

func TestBuildTestRequestPreservesPromptForResponsesWebSocket(t *testing.T) {
	const greeting = "你好，我是 AxonHub。\n请用一句话简单介绍一下自己。"
	req := buildChannelTestRequest("test-model", false, "system prompt", greeting, true)

	require.Equal(t, "test-model", req.Model)
	require.Len(t, req.Messages, 1)
	require.Equal(t, "user", req.Messages[0].Role)
	require.Equal(t, greeting, *req.Messages[0].Content.Content)
	require.Nil(t, req.MaxCompletionTokens)
	require.True(t, *req.Stream)
}

// TestUsesResponsesWebSocket verifies explicit and URL-inferred WebSocket transports.
func TestUsesResponsesWebSocket(t *testing.T) {
	t.Run("inferred from channel base URL", func(t *testing.T) {
		ch := &biz.Channel{Channel: &ent.Channel{
			Type:    channel.TypeOpenaiResponses,
			BaseURL: "wss://api.openai.com/v1",
		}}

		require.True(t, usesResponsesWebSocket(ch))
	})

	t.Run("explicit transport", func(t *testing.T) {
		ch := &biz.Channel{Channel: &ent.Channel{
			Type:    channel.TypeOpenai,
			BaseURL: "https://api.example.com/v1",
			Endpoints: []objects.ChannelEndpoint{{
				APIFormat: llm.APIFormatOpenAIResponse.String(),
				Transport: objects.ChannelEndpointTransportWebSocket,
			}},
		}}

		require.True(t, usesResponsesWebSocket(ch))
	})

	t.Run("HTTP transport", func(t *testing.T) {
		ch := &biz.Channel{Channel: &ent.Channel{
			Type:    channel.TypeOpenaiResponses,
			BaseURL: "https://api.openai.com/v1",
		}}

		require.False(t, usesResponsesWebSocket(ch))
	})
}

func TestChannelTestStreamNoticeSurvivesModelRemapping(t *testing.T) {
	verdict := &channelTestVerdict{}
	// A Responses envelope carries the provider's model before the client-side
	// Chat stream replaces it. A later ordinary attempt must not inherit it.
	for _, model := range []string{"notice", "actual-model"} {
		event := &httpclient.StreamEvent{Data: []byte(`{"type":"response.created","response":{"model":"` + model + `"}}`)}
		raw, err := verdict.OnOutboundRawStream(t.Context(), streams.SliceStream([]*httpclient.StreamEvent{event}))
		require.NoError(t, err)
		require.True(t, raw.Next())
		require.Same(t, event, raw.Current())
		require.NoError(t, raw.Close())
		result := verdict.result(t.Context(), ChatCompletionResult{ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{
			{Data: []byte(`{"model":"requested","choices":[{"delta":{"content":"仅限指定客户端，"}}]}`)},
			{Data: []byte(`{"model":"requested","choices":[{"delta":{"content":"不支持其他客户端。"},"finish_reason":"stop"}]}`)},
			{Data: []byte("[DONE]")},
		})}, time.Now())
		if model == "notice" {
			require.False(t, result.Success)
			require.NotNil(t, result.Error)
			require.True(t, strings.HasPrefix(*result.Error, "probe_not_applicable:"))
		} else {
			require.True(t, result.Success)
			require.Equal(t, "仅限指定客户端，不支持其他客户端。", *result.Message)
		}
	}
}

// Simulate finalization reaching its deadline after the transport returned a
// response. The pipeline sees the unchanged HTTP error; nothing sleeps or dials.
type cancelOnTestHTTPError struct {
	pipeline.DummyMiddleware
	finish func()
}

func (m *cancelOnTestHTTPError) OnOutboundRawError(context.Context, error) { m.finish() }

func TestChannelTestPreservesHTTPErrorOnFinalizationTimeout(t *testing.T) {
	ctx := t.Context()
	inbound := openai.NewInboundTransformer()
	outbound, err := openai.NewOutboundTransformer("https://upstream.invalid", "fixture-key")
	require.NoError(t, err)
	v := &channelTestVerdict{}
	begin := func() {
		t.Helper()
		r := &llm.Request{Model: "fixture"}
		out, err := v.OnOutboundLlmRequest(ctx, r, llm.APIFormatOpenAIResponse)
		require.NoError(t, err)
		require.Same(t, r, out)
	}
	raw := &httpclient.Error{
		StatusCode: 400, Method: http.MethodPost, URL: "https://upstream.invalid/?key=fixture-secret",
		Headers: http.Header{"X-Fixture": {"fixture-secret"}},
		Body:    []byte(`{"error":{"message":"Invalid request","private":"fixture-secret"}}`),
	}
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
		begin()
		runCtx, cancel := context.WithCancelCause(ctx)
		executor := &mockExecutor{err: raw}
		pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithMiddlewares(v, &cancelOnTestHTTPError{finish: func() { cancel(cause) }}))
		_, err := pipe.Process(runCtx, buildTestRequest("fixture", "fixture question", false))
		cancel(nil)
		require.ErrorIs(t, err, cause)
		require.EqualValues(t, 1, executor.requestCalls.Load())
		message := v.processError(err, err.Error())
		require.Equal(t, "Upstream returned HTTP 400 Invalid request; local test finalization: "+cause.Error(), message)
	}
	require.Equal(t, "Invalid request", v.processError(raw, "Invalid request"), "ordinary provider errors keep their original handling")
	begin()
	raw.Body = []byte(`{"error":{"message":"Invalid request: credential fixture-secret"}}`)
	v.OnOutboundRawError(ctx, fmt.Errorf("transport: %w", raw))
	require.Equal(t, "Upstream returned HTTP 400 Bad Request; local test finalization: context deadline exceeded", v.processError(context.DeadlineExceeded, "context deadline exceeded"))
	v.OnOutboundRawError(ctx, &httpclient.Error{StatusCode: 503, Method: http.MethodPost, URL: "https://upstream.invalid"})
	require.Equal(t, "Upstream returned HTTP 503 Service Unavailable; local test finalization: context canceled", v.processError(context.Canceled, "context canceled"), "retain the last actual HTTP response, not the first one")
	begin()
	v.OnOutboundRawError(ctx, &httpclient.Error{StatusCode: 429}) // synthetic, no HTTP exchange
	v.OnOutboundRawError(ctx, errors.New("transport unavailable"))
	require.Zero(t, v.lastStatus, "synthetic admission and transport failures are not upstream HTTP responses")
	require.Equal(t, "context canceled", v.processError(context.Canceled, "context canceled"), "a later attempt without an HTTP reply must not inherit a previous 400")
	result := v.result(ctx, ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"choices":[{"message":{"content":"ok"}}]}`)}}, time.Now())
	require.True(t, result.Success)
	require.Nil(t, result.Error)
}
