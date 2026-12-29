package pipeline_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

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

type deliveryTestOutbound struct {
	transformer.Outbound
	switches  int
	delivered *llm.Response
}

func (o *deliveryTestOutbound) HasMoreChannels() bool { return o.switches == 0 }
func (o *deliveryTestOutbound) NextChannel(context.Context) error {
	o.switches++
	return nil
}
func (o *deliveryTestOutbound) ObserveDeliveredResponse(r *llm.Response) { o.delivered = r }

func geminiDeliveryRequest() *httpclient.Request {
	return &httpclient.Request{
		Method:  http.MethodPost,
		Path:    "/v1beta/models/fixture:streamGenerateContent",
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    []byte(`{"contents":[{"role":"user","parts":[{"text":"lookup"}]}]}`),
	}
}

func TestGeminiWaitsForFirstDeliverableTool(t *testing.T) {
	const start = `{"id":"failed","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"private-call","function":{"name":"private"},"extra_content":{"google":{"thought_signature":"private-signature"}}}]}}]}`
	const failure = `{"error":{"type":"fixture","message":"private-failure"}}`
	const partial = `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"nested\":{}"}}]}}]}`
	const ok = `{"id":"success","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call-good","function":{"name":"lookup","arguments":"{\"q\":1}"}}]},"finish_reason":"tool_calls"}]}`
	for _, tc := range []struct {
		name string
		tail []string
	}{
		{"name_then_error", []string{failure}},
		{"partial_then_error", []string{partial, failure}},
		{"partial_then_eof", []string{partial}},
		{"partial_then_done", []string{partial, `[DONE]`}},
		{"partial_then_stop", []string{partial, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`}},
		{"invalid_object", []string{`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"q\":}"}}]}}]}`, failure}},
		{"non_object", []string{`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"[]"}}]}}]}`, failure}},
		{"other_tool", []string{`{"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"arguments":"{}"}}]}}]}`, failure}},
		{"other_choice", []string{`{"choices":[{"index":1,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{}"}}]}}]}`, failure}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, err := openai.NewOutboundTransformer("https://example.invalid", "fixture")
			require.NoError(t, err)
			router := &deliveryTestOutbound{Outbound: up}
			first := []*httpclient.StreamEvent{{Data: []byte(start)}}
			for _, data := range tc.tail {
				first = append(first, &httpclient.StreamEvent{Data: []byte(data)})
			}
			attempts, readyAt := 0, 0
			exec := &retryTestExecutor{attempts: &attempts, streams: [][]*httpclient.StreamEvent{first, {{Data: []byte(ok)}, {Data: []byte("[DONE]")}}}}
			p := pipeline.NewFactory(exec).Pipeline(gemini.NewInboundTransformer(), router, pipeline.WithRetry(1, 0, 0),
				pipeline.WithEmptyResponseDetection(), pipeline.WithOutputReady(func(context.Context) error { readyAt = attempts; return nil }))
			result, err := p.Process(t.Context(), geminiDeliveryRequest())
			require.NoError(t, err)
			defer result.EventStream.Close()
			require.Equal(t, 2, readyAt)
			require.Equal(t, 1, router.switches)
			wire, err := streams.All(result.EventStream)
			require.NoError(t, err)
			require.Len(t, wire, 1)
			require.NotContains(t, string(wire[0].Data), "private")
			require.JSONEq(t, `{"name":"lookup","id":"call-good","args":{"q":1}}`, gjson.GetBytes(wire[0].Data, "candidates.0.content.parts.0.functionCall").Raw)
			require.Equal(t, "STOP", gjson.GetBytes(wire[0].Data, "candidates.0.finishReason").String())
		})
	}
}

func TestGeminiCommitsAtFirstOutput(t *testing.T) {
	const name = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","function":{"name":"lookup"}}]}}]}`
	const partial = `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}}]}}]}`
	const complete = `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"error\"}"}}]}}]}`
	const failure = `{"error":{"type":"fixture","message":"after-output"}}`
	for _, tc := range []struct {
		name string
		data []string
		path string
		want string
	}{
		{"split_tool", []string{name, partial, complete}, "candidates.0.content.parts.0.functionCall.args.q", "error"},
		{"nested_and_quoted_braces", []string{name, partial, `{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"inner\":\"}"}}]}}]}`, `{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"\"}"}}]}}]}`, `{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"} "}}]}}]}`}, "candidates.0.content.parts.0.functionCall.args.q.inner", "}"},
		{"args_before_name", []string{partial, complete, name}, "candidates.0.content.parts.0.functionCall.id", "call"},
		{"parallel", []string{name, partial, `{"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"name":"other","arguments":"{}"}}]}}]}`}, "candidates.0.content.parts.0.functionCall.name", "other"},
		{"text", []string{name, `{"choices":[{"delta":{"content":"visible"}}]}`}, "candidates.0.content.parts.0.text", "visible"},
		{"thinking", []string{`{"choices":[{"delta":{"reasoning_content":"summary","tool_calls":[{"function":{"name":"pending"}}]}}]}`}, "candidates.0.content.parts.0.text", "summary"},
		{"refusal", []string{name, `{"choices":[{"delta":{"refusal":"declined"}}]}`}, "candidates.0.content.parts.0.text", "declined"},
		{"no_args", []string{name, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`}, "candidates.0.content.parts.0.functionCall.name", "lookup"},
		{"no_delta", []string{name, `{"choices":[{"finish_reason":"tool_calls"}]}`}, "candidates.0.content.parts.0.functionCall.name", "lookup"},
		{"safety", []string{name, `{"choices":[{"finish_reason":"content_filter"}]}`}, "candidates.0.finishReason", "SAFETY"},
		{"chat_partial", []string{name}, "choices.0.delta.tool_calls.0.function.name", "lookup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, err := openai.NewOutboundTransformer("https://example.invalid", "fixture")
			require.NoError(t, err)
			router := &deliveryTestOutbound{Outbound: up}
			var in transformer.Inbound = gemini.NewInboundTransformer()
			req := geminiDeliveryRequest()
			if tc.name == "chat_partial" {
				in = openai.NewInboundTransformer()
				req.Path = "/v1/chat/completions"
				req.Body = []byte(`{"model":"fixture","stream":true,"messages":[{"role":"user","content":"lookup"}]}`)
			}
			var raw []*httpclient.StreamEvent
			for _, data := range append(tc.data, failure) {
				raw = append(raw, &httpclient.StreamEvent{Data: []byte(data)})
			}
			reads, readyAt := 0, 0
			exec := &mockExecutor{doStreamFunc: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				return streams.Map(streams.SliceStream(raw), func(e *httpclient.StreamEvent) *httpclient.StreamEvent { reads++; return e }), nil
			}}
			p := pipeline.NewFactory(exec).Pipeline(in, router, pipeline.WithRetry(1, 0, 0), pipeline.WithEmptyResponseDetection(),
				pipeline.WithOutputReady(func(context.Context) error { readyAt = reads; return nil }))
			result, err := p.Process(t.Context(), req)
			require.NoError(t, err)
			defer result.EventStream.Close()
			require.Equal(t, len(tc.data), readyAt, "do not read past the first deliverable event")
			require.True(t, result.EventStream.Next())
			require.Equal(t, tc.want, gjson.GetBytes(result.EventStream.Current().Data, tc.path).String())
			require.False(t, result.EventStream.Next())
			require.True(t, pipeline.IsUpstreamError(result.EventStream.Err()))
			require.Zero(t, router.switches)
		})
	}
}

func TestGeminiPendingToolsSurviveCommit(t *testing.T) {
	up, err := openai.NewOutboundTransformer("https://example.invalid", "fixture")
	require.NoError(t, err)
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"choices":[{"index":1,"delta":{"role":"assistant"}},{"index":0,"delta":{"tool_calls":[{"index":0,"id":"first","function":{"name":"lookup","arguments":"{\"q\":"},"extra_content":{"google":{"thought_signature":"signed-call"}}},{"index":1,"id":"second","function":{"name":"next","arguments":"{\"n\":"}}]}}]}`)},
		{Data: []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`)},
		{Data: []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}`)},
		{Data: []byte(`[DONE]`)},
	}
	exec := pipeline.NewMockExecutor(t)
	exec.EXPECT().DoStream(mock.Anything, mock.Anything).Return(streams.SliceStream(events), nil).Once()
	p := pipeline.NewFactory(exec).Pipeline(gemini.NewInboundTransformer(), up, pipeline.WithEmptyResponseDetection(), pipeline.WithErrorInterception())
	result, err := p.Process(t.Context(), geminiDeliveryRequest())
	require.NoError(t, err)
	defer result.EventStream.Close()
	wire, err := streams.All(result.EventStream)
	require.NoError(t, err)
	require.Len(t, wire, 2)
	const part = "candidates.0.content.parts.0"
	require.JSONEq(t, `{"name":"lookup","args":{"q":1},"id":"first"}`, gjson.GetBytes(wire[0].Data, part+".functionCall").Raw)
	require.Equal(t, "signed-call", gjson.GetBytes(wire[0].Data, part+".thoughtSignature").String())
	require.JSONEq(t, `{"name":"next","args":{"n":2},"id":"second"}`, gjson.GetBytes(wire[1].Data, part+".functionCall").Raw)
	require.False(t, gjson.GetBytes(wire[1].Data, part+".thoughtSignature").Exists())
	require.Equal(t, "STOP", gjson.GetBytes(wire[1].Data, "candidates.0.finishReason").String())
}

func TestGeminiSignedIncompleteCallStaysBeforeClientOutput(t *testing.T) {
	const start = `{"candidates":[{"index":0,"content":{"parts":[{"functionCall":{"id":"stable-call","name":"lookup"},"thoughtSignature":"c3ludGhldGljLXNpZ25hdHVyZQ=="}]}}]}`
	const args = `{"candidates":[{"index":0,"content":{"parts":[{"functionCall":{"id":"stable-call","args":{}}}]},"finishReason":"STOP"}]}`
	for _, client := range []struct {
		name, path, body string
		in               transformer.Inbound
	}{
		{"messages", "/v1/messages", `{"model":"fixture","stream":true,"messages":[{"role":"user","content":"lookup"}],"max_tokens":64}`, anthropic.NewInboundTransformer()},
		{"responses", "/v1/responses", `{"model":"fixture","stream":true,"input":"lookup"}`, responses.NewInboundTransformer()},
	} {
		for _, complete := range []bool{false, true} {
			name := client.name + "/truncated"
			if complete {
				name = client.name + "/completed"
			}
			t.Run(name, func(t *testing.T) {
				up, err := gemini.NewOutboundTransformerWithConfig(gemini.Config{BaseURL: "https://example.invalid", ToolCallCompatibility: true})
				require.NoError(t, err)
				events := []*httpclient.StreamEvent{{Data: []byte(start)}}
				if complete {
					events = append(events, &httpclient.StreamEvent{Data: []byte(args)})
				}
				exec := pipeline.NewMockExecutor(t)
				exec.EXPECT().DoStream(mock.Anything, mock.Anything).Return(streams.SliceStream(events), nil).Once()
				p := pipeline.NewFactory(exec).Pipeline(client.in, up, pipeline.WithEmptyResponseDetection(), pipeline.WithErrorInterception())
				result, err := p.Process(t.Context(), &httpclient.Request{Method: http.MethodPost, Path: client.path, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(client.body)})
				if !complete {
					require.Error(t, err)
					require.Nil(t, result, "neither a signature item nor a message prelude may reach the client")
					return
				}
				require.NoError(t, err)
				defer result.EventStream.Close()
				out, err := streams.All(result.EventStream)
				require.NoError(t, err)
				var wire strings.Builder
				for _, event := range out {
					wire.Write(event.Data)
				}
				require.Contains(t, wire.String(), "lookup")
				require.Contains(t, wire.String(), "stable-call")
			})
		}
	}
}
