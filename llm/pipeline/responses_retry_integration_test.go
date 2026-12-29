package pipeline_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	llmpipeline "github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/nanogpt"
	"github.com/looplj/axonhub/llm/transformer/openai"
	openairesponses "github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/openrouter"
)

type retryTestInbound struct{ transformer.Inbound }

func (*retryTestInbound) TransformRequest(context.Context, *httpclient.Request) (*llm.Request, error) {
	stream := true
	return &llm.Request{Stream: &stream}, nil
}
func (*retryTestInbound) TransformStream(_ context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error) {
	return streams.Map(stream, func(resp *llm.Response) *httpclient.StreamEvent {
		if resp == llm.DoneResponse || (resp != nil && resp.Object == "[DONE]") {
			return &httpclient.StreamEvent{Data: []byte("[DONE]")}
		}
		for _, choice := range resp.Choices {
			if choice.Delta == nil {
				continue
			}
			if choice.Delta.Content.Content != nil {
				return &httpclient.StreamEvent{Data: []byte(*choice.Delta.Content.Content)}
			}
			if choice.Delta.ReasoningContent != nil {
				return &httpclient.StreamEvent{Data: []byte(*choice.Delta.ReasoningContent)}
			}
			if len(choice.Delta.ToolCalls) > 0 {
				return &httpclient.StreamEvent{Data: []byte("tool")}
			}
		}
		if resp.ID != "" {
			return &httpclient.StreamEvent{Data: []byte(resp.ID)}
		}
		return &httpclient.StreamEvent{Data: []byte("metadata")}
	}), nil
}

type retryTestOutbound struct {
	transformer.Outbound
	real         transformer.Outbound
	prepareCalls *int
}

func (o *retryTestOutbound) TransformRequest(ctx context.Context, req *llm.Request) (*httpclient.Request, error) {
	return o.real.TransformRequest(ctx, req)
}
func (o *retryTestOutbound) TransformStream(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
	return o.real.TransformStream(ctx, req, stream)
}
func (*retryTestOutbound) CanRetry(err error) bool { return errors.Is(err, llm.ErrStreamIncomplete) }
func (o *retryTestOutbound) PrepareForRetry(context.Context) error {
	*o.prepareCalls++
	return nil
}

type retryTestExecutor struct {
	attempts *int
	streams  [][]*httpclient.StreamEvent
}

func (*retryTestExecutor) Do(context.Context, *httpclient.Request) (*httpclient.Response, error) {
	return nil, errors.New("unexpected non-stream request")
}
func (e *retryTestExecutor) DoStream(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	index := *e.attempts
	*e.attempts++
	return streams.SliceStream(e.streams[index]), nil
}

const chatDeliveryRequest = `{"model":"fixture","messages":[{"role":"user","content":"test"}]}`
const signatureItem = `{"type":"reasoning","id":"rs_one","encrypted_content":"opaque-private","summary":[]}`

func TestResponsesSignatureOnlyDelivery(t *testing.T) {
	up, err := openairesponses.NewOutboundTransformer("https://example.invalid", "fixture")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, output, path, want string
	}{
		{"chat_empty", signatureItem, "", ""},
		{"chat_text", signatureItem + `,{"type":"message","role":"assistant","content":[{"type":"output_text","text":"visible"}]}`, "choices.0.message.content", "visible"},
		{"chat_tool", signatureItem + `,{"type":"function_call","call_id":"call","name":"lookup","arguments":"{}"}`, "choices.0.message.tool_calls.0.function.name", "lookup"},
		{"chat_summary", `{"type":"reasoning","encrypted_content":"opaque-private","summary":[{"type":"summary_text","text":"summary"}]}`, "choices.0.message.reasoning_content", "summary"},
		{"chat_refusal", signatureItem + `,{"type":"refusal","refusal":"declined"}`, "choices.0.message.refusal", "declined"},
		{"responses", signatureItem, "output.0.encrypted_content", "opaque-private"},
		{"detection_off", signatureItem, "choices.0.finish_reason", "stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var in transformer.Inbound = openai.NewInboundTransformer()
			req := &httpclient.Request{Headers: map[string][]string{"Content-Type": {"application/json"}}, Body: []byte(chatDeliveryRequest)}
			if tc.name == "responses" {
				in = openairesponses.NewInboundTransformer()
				req.Body = []byte(`{"model":"fixture","input":"test"}`)
			}
			body := `{"id":"resp_test","model":"fixture","object":"response","status":"completed","output":[` + tc.output + `]}`
			exec := &wireFailureExecutor{body: []byte(body)}
			router := &deliveryTestOutbound{Outbound: up, delivered: &llm.Response{}}
			options := []llmpipeline.Option{llmpipeline.WithErrorInterception()}
			if tc.name != "detection_off" {
				options = append(options, llmpipeline.WithEmptyResponseDetection())
			}
			result, err := llmpipeline.NewFactory(exec).Pipeline(in, router, options...).Process(t.Context(), req)
			if tc.name == "chat_empty" {
				require.ErrorIs(t, err, llmpipeline.ErrEmptyResponse)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(result.Response.Body, tc.path).String())
			if tc.name != "responses" {
				require.NotContains(t, string(result.Response.Body), "opaque-private")
			}
			if tc.name == "detection_off" {
				require.Nil(t, router.delivered, "a discarded signature must not establish affinity")
			} else {
				require.NotNil(t, router.delivered)
			}
		})
	}
}

type dropChatText struct{ llmpipeline.DummyMiddleware }

func (*dropChatText) OnOutboundLlmResponse(_ context.Context, r *llm.Response) (*llm.Response, error) {
	if r.ID == "failed" {
		r.Choices[0].Message.Content = llm.MessageContent{}
	}
	return r, nil
}

func TestResponsesChatSignatureRetry(t *testing.T) {
	up, err := openairesponses.NewOutboundTransformer("https://example.invalid", "fixture")
	require.NoError(t, err)
	router := &deliveryTestOutbound{Outbound: up}
	calls, readyAt := 0, 0
	exec := &mockExecutor{doFunc: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
		calls++
		body := `{"id":"failed","status":"completed","output":[` + signatureItem + `,{"type":"output_text","text":"discard"}]}`
		if calls == 2 {
			body = `{"id":"success","status":"completed","output":[{"type":"output_text","text":"recovered"}]}`
		}
		return &httpclient.Response{StatusCode: 200, Body: []byte(body)}, nil
	}}
	p := llmpipeline.NewFactory(exec).Pipeline(openai.NewInboundTransformer(), router, llmpipeline.WithEmptyResponseDetection(),
		llmpipeline.WithMiddlewares(&dropChatText{}), llmpipeline.WithRetry(1, 0, 0),
		llmpipeline.WithOutputReady(func(context.Context) error { readyAt = calls; return nil }))
	result, err := p.Process(t.Context(), &httpclient.Request{Headers: map[string][]string{"Content-Type": {"application/json"}}, Body: []byte(chatDeliveryRequest)})
	require.NoError(t, err)
	require.Equal(t, 1, router.switches)
	require.Equal(t, 2, readyAt)
	require.Equal(t, "recovered", gjson.GetBytes(result.Response.Body, "choices.0.message.content").String())
}

func TestResponsesIncompleteStreamRetriesBeforeCommit(t *testing.T) {
	realResponses, err := openairesponses.NewOutboundTransformer("https://api.openai.com", "test-api-key")
	require.NoError(t, err)

	attempts, prepareCalls := 0, 0
	executor := &retryTestExecutor{
		attempts: &attempts,
		streams: [][]*httpclient.StreamEvent{
			{{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_first","object":"response","created_at":1700000000,"model":"gpt-5","status":"in_progress","output":[]}}`)}},
			{
				{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_second","object":"response","created_at":1700000000,"model":"gpt-5","status":"in_progress","output":[]}}`)},
				{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","item_id":"msg_second","output_index":0,"content_index":0,"delta":"ok"}`)},
				{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_second","object":"response","created_at":1700000000,"model":"gpt-5","status":"completed","output":[]}}`)},
			},
		},
	}
	outbound := &retryTestOutbound{real: realResponses, prepareCalls: &prepareCalls}
	p := llmpipeline.NewFactory(executor).Pipeline(&retryTestInbound{}, outbound, llmpipeline.WithRetry(0, 1, 0))

	res, err := p.Process(context.Background(), &httpclient.Request{})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
	require.Equal(t, 1, prepareCalls)
	events, err := streams.All(res.EventStream)
	require.NoError(t, err)
	var payloads []string
	for _, event := range events {
		payloads = append(payloads, string(event.Data))
	}
	require.NotContains(t, payloads, "resp_first", "failed-attempt metadata must not leak")
	require.Equal(t, 1, countPayload(payloads, "ok"))
	require.Equal(t, 1, countPayload(payloads, "[DONE]"))
}

func TestResponsesIncompleteStreamRetriesAfterManyMetadataEvents(t *testing.T) {
	realResponses, err := openairesponses.NewOutboundTransformer("https://api.openai.com", "test-api-key")
	require.NoError(t, err)

	firstAttempt := make([]*httpclient.StreamEvent, 0, 17)
	for i := 0; i < 17; i++ {
		firstAttempt = append(firstAttempt, &httpclient.StreamEvent{
			Type: "response.created",
			Data: []byte(`{"type":"response.created","response":{"id":"resp_first","object":"response","created_at":1700000000,"model":"gpt-5","status":"in_progress","output":[]}}`),
		})
	}

	attempts, prepareCalls := 0, 0
	executor := &retryTestExecutor{
		attempts: &attempts,
		streams: [][]*httpclient.StreamEvent{
			firstAttempt,
			{
				{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_second","object":"response","created_at":1700000000,"model":"gpt-5","status":"in_progress","output":[]}}`)},
				{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","item_id":"msg_second","output_index":0,"content_index":0,"delta":"ok"}`)},
				{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_second","object":"response","created_at":1700000000,"model":"gpt-5","status":"completed","output":[]}}`)},
			},
		},
	}
	outbound := &retryTestOutbound{real: realResponses, prepareCalls: &prepareCalls}
	p := llmpipeline.NewFactory(executor).Pipeline(&retryTestInbound{}, outbound, llmpipeline.WithRetry(0, 1, 0))

	res, err := p.Process(context.Background(), &httpclient.Request{})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
	require.Equal(t, 1, prepareCalls)
	events, err := streams.All(res.EventStream)
	require.NoError(t, err)
	var payloads []string
	for _, event := range events {
		payloads = append(payloads, string(event.Data))
	}
	require.NotContains(t, payloads, "resp_first", "failed-attempt metadata must not leak")
	require.Equal(t, 1, countPayload(payloads, "ok"))
	require.Equal(t, 1, countPayload(payloads, "[DONE]"))
}

func countPayload(payloads []string, wanted string) int {
	count := 0
	for _, payload := range payloads {
		if payload == wanted {
			count++
		}
	}
	return count
}

func TestResponsesIncompleteStreamDoesNotRetryAfterMeaningfulOutput(t *testing.T) {
	realResponses, err := openairesponses.NewOutboundTransformer("https://api.openai.com", "test-api-key")
	require.NoError(t, err)

	tests := []struct {
		name   string
		events []*httpclient.StreamEvent
	}{
		{name: "text", events: []*httpclient.StreamEvent{
			{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","item_id":"msg_partial","output_index":0,"content_index":0,"delta":"partial"}`)},
		}},
		{name: "reasoning", events: []*httpclient.StreamEvent{
			{Type: "response.reasoning_summary_text.delta", Data: []byte(`{"type":"response.reasoning_summary_text.delta","item_id":"rs_partial","output_index":0,"summary_index":0,"delta":"partial reasoning"}`)},
		}},
		{name: "function call", events: []*httpclient.StreamEvent{
			{Type: "response.output_item.added", Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_partial","type":"function_call","call_id":"call_partial","name":"write_file","arguments":""}}`)},
			{Type: "response.function_call_arguments.delta", Data: []byte(`{"type":"response.function_call_arguments.delta","item_id":"fc_partial","output_index":0,"delta":"{\"path\":\"/tmp/x\"}"}`)},
		}},
		{name: "custom tool call", events: []*httpclient.StreamEvent{
			{Type: "response.output_item.added", Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"id":"ct_partial","type":"custom_tool_call","call_id":"custom_partial","name":"shell","input":""}}`)},
			{Type: "response.custom_tool_call_input.delta", Data: []byte(`{"type":"response.custom_tool_call_input.delta","item_id":"ct_partial","output_index":0,"delta":"pwd"}`)},
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attempts, prepareCalls := 0, 0
			executor := &retryTestExecutor{attempts: &attempts, streams: [][]*httpclient.StreamEvent{tt.events}}
			outbound := &retryTestOutbound{real: realResponses, prepareCalls: &prepareCalls}
			p := llmpipeline.NewFactory(executor).Pipeline(&retryTestInbound{}, outbound, llmpipeline.WithRetry(0, 1, 0))

			res, err := p.Process(context.Background(), &httpclient.Request{})
			require.NoError(t, err)
			require.Equal(t, 1, attempts)
			require.Equal(t, 0, prepareCalls)
			events, streamErr := streams.All(res.EventStream)
			require.ErrorIs(t, streamErr, llm.ErrStreamIncomplete)
			require.NotEmpty(t, events)
		})
	}
}

type wireFailureInbound struct {
	transformer.Inbound
	stream bool
}

func (i *wireFailureInbound) TransformRequest(context.Context, *httpclient.Request) (*llm.Request, error) {
	return &llm.Request{Stream: new(i.stream)}, nil
}

type wireFailureOutbound struct {
	transformer.Outbound
	aggregate bool
}

func (o *wireFailureOutbound) TransformRequest(_ context.Context, req *llm.Request) (*httpclient.Request, error) {
	if o.aggregate {
		req.Stream = new(true)
	}
	return &httpclient.Request{}, nil
}

type wireFailureExecutor struct {
	body     []byte
	attempts int
}

func (e *wireFailureExecutor) Do(context.Context, *httpclient.Request) (*httpclient.Response, error) {
	e.attempts++
	return &httpclient.Response{StatusCode: 200, Body: e.body}, nil
}

func (e *wireFailureExecutor) DoStream(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	e.attempts++
	return streams.SliceStream([]*httpclient.StreamEvent{{Data: e.body}}), nil
}

type wireFailureAudit struct {
	llmpipeline.DummyMiddleware
	errors int
}

func (m *wireFailureAudit) OnOutboundRawError(context.Context, error) { m.errors++ }

func TestInterceptedWireFailuresKeepUpstreamDiagnostic(t *testing.T) {
	chat, err := openai.NewOutboundTransformer("https://provider.invalid", "fixture")
	require.NoError(t, err)
	messages, err := anthropic.NewOutboundTransformer("https://provider.invalid", "fixture")
	require.NoError(t, err)
	native, err := gemini.NewOutboundTransformer("https://provider.invalid", "fixture")
	require.NoError(t, err)
	responseAPI, err := openairesponses.NewOutboundTransformer("https://provider.invalid", "fixture")
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		out  transformer.Outbound
		body string
	}{
		{"chat", chat, `{"error":{"code":"insufficient_quota","message":"quota exhausted"}}`},
		{"messages", messages, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`},
		{"native", native, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota exhausted"}}`},
		{"native_failed_terminal", native, `{"candidates":[{"content":{"parts":[{"text":"must not escape"}]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}`},
		{"responses", responseAPI, `{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"busy"}}}`},
	} {
		for _, mode := range []string{"nonstream", "stream", "aggregate"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				audit := &wireFailureAudit{}
				executor := &wireFailureExecutor{body: []byte(tc.body)}
				inbound := &wireFailureInbound{stream: mode == "stream"}
				outbound := &wireFailureOutbound{Outbound: tc.out, aggregate: mode == "aggregate"}
				p := llmpipeline.NewFactory(executor).Pipeline(inbound, outbound, llmpipeline.WithErrorInterception(), llmpipeline.WithMiddlewares(audit))
				result, err := p.Process(t.Context(), &httpclient.Request{})
				require.Nil(t, result)
				require.True(t, llmpipeline.IsUpstreamError(err))
				var wire *httpclient.Error
				require.ErrorAs(t, err, &wire)
				require.Equal(t, tc.body, string(wire.Body))
				require.Equal(t, 1, executor.attempts)
				require.Positive(t, audit.errors)
			})
		}
	}
}

func TestInterceptedNativeTruncationNeverCompletesAnyClient(t *testing.T) {
	native, err := gemini.NewOutboundTransformer("https://provider.invalid", "fixture")
	require.NoError(t, err)
	for _, client := range []struct {
		name    string
		inbound transformer.Inbound
	}{
		{"chat", openai.NewInboundTransformer()},
		{"responses", openairesponses.NewInboundTransformer()},
		{"messages", anthropic.NewInboundTransformer()},
		{"native", gemini.NewInboundTransformer()},
	} {
		for _, aggregate := range []bool{false, true} {
			for _, body := range []string{`{"responseId":"prelude"}`, `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"partial"}]}}]}`} {
				t.Run(client.name, func(t *testing.T) {
					executor := &wireFailureExecutor{body: []byte(body)}
					inbound := &wireFailureInbound{Inbound: client.inbound, stream: !aggregate}
					outbound := &wireFailureOutbound{Outbound: native, aggregate: aggregate}
					p := llmpipeline.NewFactory(executor).Pipeline(inbound, outbound, llmpipeline.WithErrorInterception())
					result, err := p.Process(t.Context(), &httpclient.Request{})
					if result != nil {
						require.False(t, aggregate, "forced streaming cannot make a nonstream partial success")
						require.NoError(t, err)
						_, err = streams.All(result.EventStream)
						require.NoError(t, result.EventStream.Close())
					}
					require.ErrorIs(t, err, llm.ErrStreamIncomplete)
					require.True(t, llmpipeline.IsUpstreamError(err))
					require.Equal(t, 1, executor.attempts, "no replay after partial data")
				})
			}
		}
	}
}

func TestInterceptedForcedChatStreamRejectsTruncatedAggregate(t *testing.T) {
	chat, err := openai.NewOutboundTransformer("https://provider.invalid", "fixture")
	require.NoError(t, err)
	executor := &wireFailureExecutor{body: []byte(`{"choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}`)}
	inbound := &wireFailureInbound{Inbound: openai.NewInboundTransformer()}
	outbound := &wireFailureOutbound{Outbound: chat, aggregate: true}
	p := llmpipeline.NewFactory(executor).Pipeline(inbound, outbound, llmpipeline.WithErrorInterception())
	result, err := p.Process(t.Context(), &httpclient.Request{})
	require.Nil(t, result)
	require.ErrorIs(t, err, llm.ErrStreamIncomplete)
	require.True(t, llmpipeline.IsUpstreamError(err))
	require.Equal(t, 1, executor.attempts)
}

func TestSyntheticDoneAdaptersRejectTruncatedSource(t *testing.T) {
	for _, create := range []func(string, string) (transformer.Outbound, error){nanogpt.NewOutboundTransformer, openrouter.NewOutboundTransformer} {
		outbound, err := create("https://provider.invalid", "fixture")
		require.NoError(t, err)
		for _, terminal := range []bool{false, true} {
			events := []*httpclient.StreamEvent{{Data: []byte(`{"choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}`)}}
			if terminal {
				events = append(events, &httpclient.StreamEvent{Data: []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`)})
			}
			stream, err := outbound.TransformStream(t.Context(), nil, streams.SliceStream(events))
			require.NoError(t, err)
			chunks, err := streams.All(stream)
			if terminal {
				require.NoError(t, err)
				require.Same(t, llm.DoneResponse, chunks[len(chunks)-1])
			} else {
				require.ErrorIs(t, err, llm.ErrStreamIncomplete)
				for _, chunk := range chunks {
					require.NotSame(t, llm.DoneResponse, chunk)
				}
			}
			require.NoError(t, stream.Close())
		}
	}
}
