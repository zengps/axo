package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func emptyAttemptAudit(t *testing.T, execution *ent.RequestExecution) map[string]int64 {
	t.Helper()
	parts := strings.Split(execution.ErrorMessage, emptyAttemptUsageMarker)
	if len(parts) == 1 {
		return nil
	}
	require.Len(t, parts, 2, "one audit attachment per execution")
	require.Equal(t, pipeline.ErrEmptyResponse.Error(), parts[0])
	var counts map[string]int64
	require.NoError(t, json.Unmarshal([]byte(parts[1]), &counts))
	return counts
}

func emptyAttemptFixture(t *testing.T, actual transformer.Outbound) (context.Context, *PersistenceState, *PersistentInboundTransformer, *PersistentOutboundTransformer) {
	t.Helper()
	ctx, state, inbound, outbound := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
	require.NoError(t, state.SystemService.SetStoragePolicy(ctx, &biz.StoragePolicy{}))
	return ctx, state, inbound, outbound
}

func TestEmptyAttemptUsage_ExplicitFieldsOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format llm.APIFormat
		body   string
		want   map[string]int64
	}{
		{"chat", llm.APIFormatOpenAIChatCompletion, `{"usage":{"prompt_tokens":7,"completion_tokens":0,"total_tokens":19,"prompt_tokens_details":{"cached_tokens":3},"completion_tokens_details":{"reasoning_tokens":2},"key":"sensitive","cost":12}}`, map[string]int64{"usage.prompt_tokens": 7, "usage.completion_tokens": 0, "usage.total_tokens": 19, "usage.prompt_tokens_details.cached_tokens": 3, "usage.completion_tokens_details.reasoning_tokens": 2}},
		{"responses", llm.APIFormatOpenAIResponse, `{"usage":{"input_tokens":9,"output_tokens":0,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":4}}}`, map[string]int64{"usage.input_tokens": 9, "usage.output_tokens": 0, "usage.input_tokens_details.cached_tokens": 0, "usage.output_tokens_details.reasoning_tokens": 4}},
		{"messages", llm.APIFormatAnthropicMessage, `{"usage":{"input_tokens":2,"output_tokens":0,"cache_creation_input_tokens":5,"cache_read_input_tokens":3,"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":0}}}`, map[string]int64{"usage.input_tokens": 2, "usage.output_tokens": 0, "usage.cache_creation_input_tokens": 5, "usage.cache_read_input_tokens": 3, "usage.cache_creation.ephemeral_5m_input_tokens": 5, "usage.cache_creation.ephemeral_1h_input_tokens": 0}},
		{"messages_signed_net_input", llm.APIFormatAnthropicMessage, `{"usage":{"input_tokens":-4,"output_tokens":0,"cache_read_input_tokens":null,"cache_creation_input_tokens":6}}`, map[string]int64{"usage.input_tokens": -4, "usage.output_tokens": 0, "usage.cache_creation_input_tokens": 6}},
		{"gemini", llm.APIFormatGeminiContents, `{"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":0,"thoughtsTokenCount":8,"totalTokenCount":99,"cachedContentTokenCount":2}}`, map[string]int64{"usageMetadata.promptTokenCount": 4, "usageMetadata.candidatesTokenCount": 0, "usageMetadata.thoughtsTokenCount": 8, "usageMetadata.totalTokenCount": 99, "usageMetadata.cachedContentTokenCount": 2}},
		{"missing", llm.APIFormatOpenAIChatCompletion, `{"usage":{}}`, nil},
		{"null", llm.APIFormatOpenAIChatCompletion, `{"usage":{"prompt_tokens":null}}`, nil},
		{"invalid", llm.APIFormatOpenAIChatCompletion, `{"usage":{"prompt_tokens":"7","completion_tokens":false,"total_tokens":{},"prompt_tokens_details":{"cached_tokens":null}}}`, nil},
		{"not_integer", llm.APIFormatOpenAIChatCompletion, `{"usage":{"prompt_tokens":1.5,"completion_tokens":1e2,"total_tokens":9223372036854775808}}`, nil},
		{"broken_json", llm.APIFormatOpenAIChatCompletion, `{"usage":{"prompt_tokens":7}`, nil},
		{"duplicate_field", llm.APIFormatOpenAIChatCompletion, `{"usage":{"prompt_tokens":1,"prompt_tokens":2,"completion_tokens":0}}`, map[string]int64{"usage.completion_tokens": 0}},
		{"duplicate_usage", llm.APIFormatOpenAIChatCompletion, `{"usage":{"prompt_tokens":1},"usage":{"prompt_tokens":2}}`, nil},
		{"case_ambiguous", llm.APIFormatOpenAIChatCompletion, `{"usage":{"prompt_tokens":1,"Prompt_Tokens":2}}`, nil},
		{"wrong_protocol", llm.APIFormatOpenAIResponse, `{"usage":{"prompt_tokens":7,"completion_tokens":3}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.want, explicitEmptyAttemptTokens([]byte(tc.body), tc.format)) })
	}
}

func TestEmptyAttemptUsage_PipelineOutboundFormats(t *testing.T) {
	chat, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	resp, err := responses.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	messages, err := anthropic.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	contents, err := gemini.NewOutboundTransformer("https://provider.invalid/v1beta", "synthetic-key")
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		actual transformer.Outbound
		body   string
		want   map[string]int64
	}{
		{"chat", chat, `{"id":"private-id","choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":0},"secret":"body-sensitive"}`, map[string]int64{"usage.prompt_tokens": 7, "usage.completion_tokens": 0}},
		{"responses", resp, `{"id":"private-id","status":"completed","output":[],"usage":{"input_tokens":8,"output_tokens":0},"secret":"body-sensitive"}`, map[string]int64{"usage.input_tokens": 8, "usage.output_tokens": 0}},
		{"messages", messages, `{"id":"private-id","type":"message","role":"assistant","content":[],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":0,"cache_read_input_tokens":3},"secret":"body-sensitive"}`, map[string]int64{"usage.input_tokens": 2, "usage.output_tokens": 0, "usage.cache_read_input_tokens": 3}},
		{"messages_signed_net_input", messages, `{"id":"private-id","type":"message","role":"assistant","content":[],"stop_reason":"end_turn","usage":{"input_tokens":-4,"output_tokens":0,"cache_read_input_tokens":null,"cache_creation_input_tokens":6}}`, map[string]int64{"usage.input_tokens": -4, "usage.output_tokens": 0, "usage.cache_creation_input_tokens": 6}},
		{"gemini", contents, `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":0,"thoughtsTokenCount":8},"secret":"body-sensitive"}`, map[string]int64{"usageMetadata.promptTokenCount": 4, "usageMetadata.candidatesTokenCount": 0, "usageMetadata.thoughtsTokenCount": 8}},
		{"no_usage", chat, `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`, nil},
		{"null_usage", chat, `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":null}}`, nil},
		{"duplicate", chat, `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"prompt_tokens":8,"completion_tokens":0}}`, map[string]int64{"usage.completion_tokens": 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, state, inbound, outbound := emptyAttemptFixture(t, tc.actual)
			executor := &groupFailoverAttemptExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
				return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(tc.body)}, nil
			}}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
			_, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", false))
			require.ErrorIs(t, err, pipeline.ErrEmptyResponse)
			require.NotContains(t, err.Error(), emptyAttemptUsageMarker)
			client := ent.FromContext(ctx)
			execution, err := client.RequestExecution.Get(ctx, state.RequestExec.ID)
			require.NoError(t, err)
			require.Equal(t, requestexecution.StatusFailed, execution.Status)
			require.Equal(t, tc.actual.APIFormat().String(), execution.Format)
			require.Equal(t, tc.want, emptyAttemptAudit(t, execution))
			require.Empty(t, execution.ResponseBody)
			require.Empty(t, execution.ResponseChunks)
			require.NotContains(t, execution.ErrorMessage, "private-id")
			require.NotContains(t, execution.ErrorMessage, "sensitive")
			require.Zero(t, client.UsageLog.Query().CountX(ctx))
		})
	}
}

type emptyAttemptStripContent struct {
	pipeline.DummyMiddleware
	calls int
}

func (m *emptyAttemptStripContent) OnOutboundLlmResponse(_ context.Context, response *llm.Response) (*llm.Response, error) {
	m.calls++
	if m.calls == 1 {
		response.Choices = nil
	}
	return response, nil
}

func TestEmptyAttemptUsage_PipelineRetryBillsSuccessOnly(t *testing.T) {
	for _, postCheck := range []bool{false, true} {
		t.Run(map[bool]string{false: "upstream_empty", true: "middleware_empty"}[postCheck], func(t *testing.T) {
			actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
			require.NoError(t, err)
			ctx, state, inbound, outbound := emptyAttemptFixture(t, actual)
			client := ent.FromContext(ctx)
			unit := decimal.NewFromInt(1)
			_, err = client.ChannelModelPrice.Create().SetChannelID(state.ChannelModelsCandidates[0].Channel.ID).SetModelID("provider-model-v1").SetReferenceID("synthetic-price").SetPrice(objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &unit}}, {ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &unit}}}}).Save(ctx)
			require.NoError(t, err)
			channelService := biz.NewChannelServiceForTest(client)
			channel, err := channelService.GetChannel(ctx, state.ChannelModelsCandidates[0].Channel.ID)
			require.NoError(t, err)
			channelService.PreloadModelPricesForTest(ctx, channel)
			channelService.SetEnabledChannelsForTest([]*biz.Channel{channel})
			state.UsageLogService = biz.NewUsageLogService(client, state.SystemService, channelService)
			state.ChannelService = channelService
			dispatches := 0
			executor := &groupFailoverAttemptExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
				dispatches++
				content, input, output := "delivered", 2, 3
				if dispatches == 1 {
					input, output = 77, 19
					content = ""
					if postCheck {
						content = "discarded"
					}
				}
				return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: buildMockOpenAIResponse("r", "provider-model-v1", content, input, output)}, nil
			}}
			middlewares := []pipeline.Middleware{persistRequest(inbound), persistRequestExecution(outbound)}
			if postCheck {
				middlewares = append([]pipeline.Middleware{&emptyAttemptStripContent{}}, middlewares...)
			}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithRetry(0, 1, 0), pipeline.WithMiddlewares(middlewares...))
			result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", false))
			require.NoError(t, err)
			require.Equal(t, 2, dispatches)
			require.Contains(t, string(result.Response.Body), "delivered")
			require.NotContains(t, string(result.Response.Body), "discarded")
			require.NotContains(t, string(result.Response.Body), emptyAttemptUsageMarker)
			executions := client.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(ctx)
			require.Len(t, executions, 2)
			require.Equal(t, requestexecution.StatusFailed, executions[0].Status)
			require.Equal(t, map[string]int64{"usage.prompt_tokens": 77, "usage.completion_tokens": 19, "usage.total_tokens": 96}, emptyAttemptAudit(t, executions[0]))
			require.Equal(t, requestexecution.StatusCompleted, executions[1].Status)
			require.Empty(t, executions[1].ErrorMessage)
			logs := client.UsageLog.Query().AllX(ctx)
			require.Len(t, logs, 1)
			require.Equal(t, int64(5), logs[0].TotalTokens)
			require.NotNil(t, logs[0].TotalCost)
			require.InDelta(t, 0.000005, *logs[0].TotalCost, 1e-12)
			quota, err := biz.NewQuotaService(client, state.SystemService).GetQuota(ctx, state.Request.APIKeyID, &objects.APIKeyQuota{Period: objects.APIKeyQuotaPeriod{Type: objects.APIKeyQuotaPeriodTypePastDuration, PastDuration: &objects.APIKeyQuotaPastDuration{Value: 1, Unit: objects.APIKeyQuotaPastDurationUnitDay}}})
			require.NoError(t, err)
			require.Equal(t, int64(5), quota.Usage.TotalTokens)
			require.InDelta(t, 0.000005, quota.Usage.TotalCost.InexactFloat64(), 1e-12)
		})
	}
}

func TestEmptyAttemptUsage_PipelineRetryDoesNotInheritEvidence(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	ctx, state, inbound, outbound := emptyAttemptFixture(t, actual)
	calls := 0
	executor := &groupFailoverAttemptExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
		calls++
		body := `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":42}}`
		if calls > 1 {
			body = `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`
		}
		return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)}, nil
	}}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithRetry(0, 1, 0), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
	_, err = pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", false))
	require.ErrorIs(t, err, pipeline.ErrEmptyResponse)
	client := ent.FromContext(ctx)
	executions := client.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(ctx)
	require.Len(t, executions, 2)
	require.Equal(t, map[string]int64{"usage.prompt_tokens": 42}, emptyAttemptAudit(t, executions[0]))
	require.Nil(t, emptyAttemptAudit(t, executions[1]))
	require.Equal(t, state.RequestExec.ID, executions[1].ID)
	require.Zero(t, client.UsageLog.Query().CountX(ctx))
}

func TestEmptyAttemptUsage_OtherErrorUnchanged(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	ctx, _, inbound, outbound := emptyAttemptFixture(t, actual)
	localErr := errors.New("synthetic middleware failure")
	executor := &groupFailoverAttemptExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
		return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: buildMockOpenAIResponse("r", "m", "content", 3, 2)}, nil
	}}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound), pipeline.OnRawResponse("reject", func(context.Context, *httpclient.Response) (*httpclient.Response, error) { return nil, localErr })))
	_, err = pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", false))
	require.ErrorIs(t, err, localErr)
	execution := ent.FromContext(ctx).RequestExecution.Query().OnlyX(ctx)
	require.Equal(t, localErr.Error(), execution.ErrorMessage)
}

func TestEmptyAttemptUsage_PrivateAggregateRetriesAndBillsOnce(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	ctx, state, in, out := emptyAttemptFixture(t, actual)
	state.ChannelModelsCandidates[0].Channel.Policies.Stream = objects.CapabilityPolicyRequire
	calls := 0
	executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		calls++
		return streams.SliceStream([]*httpclient.StreamEvent{
			{Data: []byte(`{"id":"r","choices":[{"index":0,"delta":{"role":"assistant","content":"delivered"},"finish_reason":"stop"}]}`)},
			{Data: []byte(`{"id":"r","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`)},
			{Data: []byte("[DONE]")},
		}), nil
	}}
	strip := pipeline.OnInboundRawStream("drop-first-content", func(_ context.Context, s streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
		if calls > 1 {
			return s, nil
		}
		return streams.Map(s, func(event *httpclient.StreamEvent) *httpclient.StreamEvent {
			if strings.Contains(string(event.Data), "delivered") {
				return &httpclient.StreamEvent{Data: []byte(`{"id":"r","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)}
			}
			return event
		}), nil
	})
	pipe := pipeline.NewFactory(executor).Pipeline(in, out, pipeline.WithEmptyResponseDetection(), pipeline.WithRetry(0, 1, 0), pipeline.WithMiddlewares(persistRequest(in), persistRequestExecution(out), strip))
	result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", false))
	require.NoError(t, err)
	require.False(t, result.Stream)
	require.Contains(t, string(result.Response.Body), "delivered")
	client := ent.FromContext(ctx)
	executions := client.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(ctx)
	require.Len(t, executions, 2)
	require.Equal(t, requestexecution.StatusFailed, executions[0].Status)
	require.Equal(t, int64(5), emptyAttemptAudit(t, executions[0])["usage.total_tokens"])
	require.Equal(t, requestexecution.StatusCompleted, executions[1].Status)
	require.Equal(t, int64(5), client.UsageLog.Query().OnlyX(ctx).TotalTokens)
}

func TestEmptyAttemptUsage_StreamTerminalAuditNotBill(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	ctx, state, inbound, outbound := emptyAttemptFixture(t, actual)
	calls := 0
	executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		calls++
		if calls == 1 {
			return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte(`{"id":"private-id","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":0},"private":"sensitive"}`)}, {Data: []byte("[DONE]")}}), nil
		}
		return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte(`{"id":"r","choices":[{"delta":{"role":"assistant","content":"delivered"}}]}`)}, {Data: []byte(`{"id":"r","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`)}, {Data: []byte("[DONE]")}}), nil
	}}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithRetry(0, 1, 0), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
	result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", true))
	require.NoError(t, err)
	var clientText strings.Builder
	for result.EventStream.Next() {
		if event := result.EventStream.Current(); event != nil {
			clientText.Write(event.Data)
		}
	}
	require.NoError(t, result.EventStream.Err())
	require.NoError(t, result.EventStream.Close())
	require.Contains(t, clientText.String(), "delivered")
	require.NotContains(t, clientText.String(), "private-id")
	client := ent.FromContext(ctx)
	executions := client.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(ctx)
	require.Len(t, executions, 2)
	require.Equal(t, requestexecution.StatusFailed, executions[0].Status)
	require.Equal(t, map[string]int64{"usage.prompt_tokens": 9, "usage.completion_tokens": 0}, emptyAttemptAudit(t, executions[0]))
	require.Empty(t, executions[0].ResponseChunks)
	require.Empty(t, executions[0].ResponseBody)
	require.Equal(t, requestexecution.StatusCompleted, executions[1].Status)
	logs := client.UsageLog.Query().AllX(ctx)
	require.Len(t, logs, 1)
	require.Equal(t, int64(5), logs[0].TotalTokens)
	require.Equal(t, state.RequestExec.ID, executions[1].ID)
}

func TestEmptyAttemptUsage_PipelineProtocolSwitchDoesNotInherit(t *testing.T) {
	chat, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	resp, err := responses.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	messages, err := anthropic.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	ctx, state, inbound, outbound := emptyAttemptFixture(t, chat)
	channel := state.ChannelModelsCandidates[0].Channel.Channel
	for _, actual := range []transformer.Outbound{resp, messages} {
		state.ChannelModelsCandidates = append(state.ChannelModelsCandidates, &ChannelModelsCandidate{
			Channel: &biz.Channel{Channel: channel, Outbound: actual}, APIFormat: actual.APIFormat().String(),
			Models: []biz.ChannelModelEntry{{RequestModel: "profile-mapped-model", ActualModel: "provider-model-v1"}},
		})
	}
	calls := 0
	executor := &groupFailoverAttemptExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
		bodies := []string{
			`{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"input_tokens":99}}`,
			`{"id":"r","status":"completed","output":[],"usage":{"input_tokens":0,"prompt_tokens":42}}`,
			`{"id":"r","type":"message","role":"assistant","content":[{"type":"text","text":"delivered"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`,
		}
		body := bodies[calls]
		calls++
		return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)}, nil
	}}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithRetry(2, 0, 0), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
	result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", false))
	require.NoError(t, err)
	require.Contains(t, string(result.Response.Body), "delivered")
	client := ent.FromContext(ctx)
	executions := client.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(ctx)
	require.Len(t, executions, 3)
	require.Equal(t, map[string]int64{"usage.prompt_tokens": 7}, emptyAttemptAudit(t, executions[0]))
	require.Equal(t, map[string]int64{"usage.input_tokens": 0}, emptyAttemptAudit(t, executions[1]))
	require.Equal(t, requestexecution.StatusCompleted, executions[2].Status)
	logs := client.UsageLog.Query().AllX(ctx)
	require.Len(t, logs, 1)
	require.Equal(t, int64(5), logs[0].TotalTokens)
}

func TestEmptyAttemptUsage_PipelineSuccessFormatsStillBillOnce(t *testing.T) {
	chat, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	resp, err := responses.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	messages, err := anthropic.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	contents, err := gemini.NewOutboundTransformer("https://provider.invalid/v1beta", "synthetic-key")
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		actual transformer.Outbound
		body   string
	}{
		{"chat", chat, `{"id":"r","choices":[{"message":{"role":"assistant","content":"delivered"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`},
		{"responses", resp, `{"id":"r","status":"completed","output":[{"id":"m","type":"message","role":"assistant","content":[{"type":"output_text","text":"delivered"}]}],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`},
		{"messages", messages, `{"id":"r","type":"message","role":"assistant","content":[{"type":"text","text":"delivered"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`},
		{"gemini", contents, `{"candidates":[{"content":{"role":"model","parts":[{"text":"delivered"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, state, inbound, outbound := emptyAttemptFixture(t, tc.actual)
			executor := &groupFailoverAttemptExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
				return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(tc.body)}, nil
			}}
			requestMiddleware := persistRequest(inbound)
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithMiddlewares(requestMiddleware, persistRequestExecution(outbound)))
			result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", false))
			require.NoError(t, err)
			require.Contains(t, string(result.Response.Body), "delivered")
			// Repeated completion notification cannot create another formal bill.
			_, err = requestMiddleware.OnInboundRawResponse(ctx, result.Response)
			require.NoError(t, err)
			client := ent.FromContext(ctx)
			require.Equal(t, requestexecution.StatusCompleted, client.RequestExecution.GetX(ctx, state.RequestExec.ID).Status)
			logs := client.UsageLog.Query().AllX(ctx)
			require.Len(t, logs, 1)
			require.Equal(t, int64(5), logs[0].TotalTokens)
		})
	}
}

func TestEmptyAttemptUsage_StreamOutboundFormats(t *testing.T) {
	resp, err := responses.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	messages, err := anthropic.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	contents, err := gemini.NewOutboundTransformer("https://provider.invalid/v1beta", "synthetic-key")
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		actual transformer.Outbound
		events []*httpclient.StreamEvent
		want   map[string]int64
	}{
		{"responses", resp, []*httpclient.StreamEvent{{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"r","status":"completed","output":[],"usage":{"input_tokens":8,"output_tokens":0}}}`)}}, map[string]int64{"usage.input_tokens": 8, "usage.output_tokens": 0}},
		{"messages", messages, []*httpclient.StreamEvent{{Type: "message_start", Data: []byte(`{"type":"message_start","message":{"id":"r","type":"message","role":"assistant","content":[],"usage":{"input_tokens":7,"output_tokens":0}}}`)}, {Type: "message_delta", Data: []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}`)}, {Type: "message_stop", Data: []byte(`{"type":"message_stop"}`)}}, map[string]int64{"usage.input_tokens": 7, "usage.output_tokens": 0}},
		{"gemini", contents, []*httpclient.StreamEvent{{Data: []byte(`{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":6,"candidatesTokenCount":0,"thoughtsTokenCount":9}}`)}}, map[string]int64{"usageMetadata.promptTokenCount": 6, "usageMetadata.candidatesTokenCount": 0, "usageMetadata.thoughtsTokenCount": 9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, state, inbound, outbound := emptyAttemptFixture(t, tc.actual)
			executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				return streams.SliceStream(tc.events), nil
			}}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
			_, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", true))
			require.ErrorIs(t, err, pipeline.ErrEmptyResponse)
			client := ent.FromContext(ctx)
			execution := client.RequestExecution.GetX(ctx, state.RequestExec.ID)
			require.Equal(t, requestexecution.StatusFailed, execution.Status)
			require.Equal(t, tc.want, emptyAttemptAudit(t, execution))
			require.Zero(t, client.UsageLog.Query().CountX(ctx))
			require.Empty(t, execution.ResponseBody)
			require.Empty(t, execution.ResponseChunks)
		})
	}
}

func TestEmptyAttemptUsage_OrchestratorFinalFailurePreservesAudit(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "nonstream", true: "stream"}[stream], func(t *testing.T) {
			ctx, client := setupTest(t)
			project := createTestProject(t, ctx, client)
			ch := createTestChannel(t, ctx, client)
			channelService, requestService, systemService, usageLogService := setupTestServices(t, client)
			require.NoError(t, systemService.SetStoragePolicy(ctx, &biz.StoragePolicy{}))
			require.NoError(t, systemService.SetRetryPolicy(ctx, &biz.RetryPolicy{Enabled: true, EmptyResponseDetection: true}))
			actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
			require.NoError(t, err)
			executor := &groupFailoverAttemptExecutor{
				do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
					return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":0},"secret":"sensitive"}`)}, nil
				},
				doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
					return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte(`{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":0},"secret":"sensitive"}`)}, {Data: []byte("[DONE]")}}), nil
				},
			}
			processor := &ChatCompletionOrchestrator{
				channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{{Channel: ch, Outbound: actual}}, "gpt-4")},
				Inbound:         openai.NewInboundTransformer(), RequestService: requestService, ChannelService: channelService,
				PromptProvider: &stubPromptProvider{}, SystemService: systemService, UsageLogService: usageLogService,
				PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager(),
			}
			ctx = contexts.WithProjectID(ctx, project.ID)
			_, err = processor.Process(ctx, buildTestRequest("gpt-4", "normal input", stream))
			require.ErrorIs(t, err, pipeline.ErrEmptyResponse)
			require.NotContains(t, err.Error(), emptyAttemptUsageMarker)
			execution := client.RequestExecution.Query().OnlyX(ctx)
			require.Equal(t, requestexecution.StatusFailed, execution.Status)
			parts := strings.Split(execution.ErrorMessage, emptyAttemptUsageMarker)
			require.Len(t, parts, 2)
			require.Contains(t, parts[0], pipeline.ErrEmptyResponse.Error())
			var counts map[string]int64
			require.NoError(t, json.Unmarshal([]byte(parts[1]), &counts))
			require.Equal(t, map[string]int64{"usage.prompt_tokens": 7, "usage.completion_tokens": 0}, counts)
			require.Empty(t, execution.ResponseBody)
			require.Empty(t, execution.ResponseChunks)
			require.NotContains(t, execution.ErrorMessage, "sensitive")
			require.Empty(t, client.Request.Query().OnlyX(ctx).ResponseBody)
			require.Zero(t, client.UsageLog.Query().CountX(ctx))
		})
	}
}

func TestEmptyAttemptUsage_PipelineMalformedUsageIsNotAudited(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	for _, usage := range []string{`{"prompt_tokens":"7"}`, `{"prompt_tokens":true}`, `{"completion_tokens":1.5}`} {
		t.Run(usage, func(t *testing.T) {
			ctx, _, inbound, outbound := emptyAttemptFixture(t, actual)
			executor := &groupFailoverAttemptExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
				body := `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":` + usage + `}`
				return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)}, nil
			}}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
			_, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", false))
			require.Error(t, err)
			require.NotErrorIs(t, err, pipeline.ErrEmptyResponse)
			client := ent.FromContext(ctx)
			require.NotContains(t, client.RequestExecution.Query().OnlyX(ctx).ErrorMessage, emptyAttemptUsageMarker)
			require.Zero(t, client.UsageLog.Query().CountX(ctx))
		})
	}
}

func TestEmptyAttemptUsage_PipelineTransportRetryClearsOldRawResponse(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	ctx, _, inbound, outbound := emptyAttemptFixture(t, actual)
	calls := 0
	executor := &groupFailoverAttemptExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
		calls++
		if calls > 1 {
			return nil, &httpclient.Error{StatusCode: 503, Body: []byte(`{"error":{"message":"synthetic unavailable"}}`)}
		}
		return &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":42}}`)}, nil
	}}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithRetry(0, 1, 0), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
	_, err = pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", false))
	require.Error(t, err)
	require.NotErrorIs(t, err, pipeline.ErrEmptyResponse)
	client := ent.FromContext(ctx)
	executions := client.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(ctx)
	require.Len(t, executions, 2)
	require.Equal(t, map[string]int64{"usage.prompt_tokens": 42}, emptyAttemptAudit(t, executions[0]))
	require.Nil(t, emptyAttemptAudit(t, executions[1]))
	require.Nil(t, outbound.emptyAttemptUsageFor(executions[1].ID))
	require.Nil(t, outbound.emptyAttemptUsageFor(executions[0].ID))
}

type emptyAttemptReadCounter struct {
	streams.Stream[*httpclient.StreamEvent]
	read int
}

func (s *emptyAttemptReadCounter) Next() bool {
	s.read++
	return s.Stream.Next()
}

func TestEmptyAttemptUsage_StreamDoesNotReadTrailingUsageForAudit(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	ctx, _, inbound, outbound := emptyAttemptFixture(t, actual)
	source := &emptyAttemptReadCounter{Stream: streams.SliceStream([]*httpclient.StreamEvent{
		{Data: []byte(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)},
		{Data: []byte(`{"choices":[],"usage":{"prompt_tokens":99,"completion_tokens":0}}`)},
		{Data: []byte("[DONE]")},
	})}
	executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		return source, nil
	}}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
	_, err = pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", true))
	require.ErrorIs(t, err, pipeline.ErrEmptyResponse)
	require.Equal(t, 1, source.read)
	client := ent.FromContext(ctx)
	require.Nil(t, emptyAttemptAudit(t, client.RequestExecution.Query().OnlyX(ctx)))
	require.Zero(t, client.UsageLog.Query().CountX(ctx))
}

func TestEmptyAttemptUsage_StreamCommittedFailureKeepsExistingOutcome(t *testing.T) {
	actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "synthetic-key")
	require.NoError(t, err)
	ctx, _, inbound, outbound := emptyAttemptFixture(t, actual)
	upstreamErr := errors.New("synthetic late provider failure")
	dispatches := 0
	executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		dispatches++
		return &groupFailoverLateStream{Stream: streams.SliceStream([]*httpclient.StreamEvent{
			{Data: []byte(`{"choices":[{"delta":{"content":"delivered"}}]}`)},
			{Data: []byte(`{"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":2}}`)},
		}), failure: upstreamErr}, nil
	}}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithEmptyResponseDetection(), pipeline.WithRetry(0, 1, 0), pipeline.WithMiddlewares(persistRequest(inbound), persistRequestExecution(outbound)))
	result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "normal input", true))
	require.NoError(t, err)
	var text strings.Builder
	for result.EventStream.Next() {
		if event := result.EventStream.Current(); event != nil {
			text.Write(event.Data)
		}
	}
	require.ErrorIs(t, result.EventStream.Err(), upstreamErr)
	require.NoError(t, result.EventStream.Close())
	require.Equal(t, 1, dispatches)
	require.Contains(t, text.String(), "delivered")
	client := ent.FromContext(ctx)
	execution := client.RequestExecution.Query().OnlyX(ctx)
	require.Equal(t, requestexecution.StatusFailed, execution.Status)
	require.NotContains(t, execution.ErrorMessage, emptyAttemptUsageMarker)
	require.Zero(t, client.UsageLog.Query().CountX(ctx))
}
