package geminioai

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// Opaque fixture data in the same wire shape as Google thought signatures.
const fixtureSigA = "CgJBRQ=="
const fixtureSigB = "EgJCRg=="
const fixtureGoogleA = `"extra_content":{"google":{"thought_signature":"` + fixtureSigA + `"}}`
const fixtureGoogleB = `"extra_content":{"google":{"thought_signature":"` + fixtureSigB + `"}}`

type rotatingFixtureKey struct {
	value string
	calls int
}

func (k *rotatingFixtureKey) Get(context.Context) string {
	k.calls++
	return k.value
}

func TestScopedToolSignatureRoundTrip(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "json"
		if streaming {
			name = "sse"
		}
		t.Run(name, func(t *testing.T) {
			key := &rotatingFixtureKey{value: "fixture-credential-one"}
			outbound, err := NewOutboundTransformerWithConfig(&Config{BaseURL: "https://station.invalid/v1#", APIKeyProvider: key})
			require.NoError(t, err)
			adapter := outbound.(*OutboundTransformer)
			caller := WithToolSignatureScope(t.Context(), 11, 12, 13)
			client := openai.NewInboundTransformer()

			first := parseFixtureChat(t, client, []byte(`{"model":"a-client-alias","messages":[{"role":"user","content":"Compare the weather in Paris and Berlin."}],`+
				`"tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`))
			require.Equal(t, "a-client-alias", first.Model)
			// The orchestrator resolves the client alias before invoking the adapter.
			const actualModel = "gemini-3-pro-preview"
			first.Model = actualModel
			first.Stream = &streaming
			httpFirst, err := adapter.TransformRequest(caller, first)
			require.NoError(t, err)
			require.Equal(t, 1, key.calls)
			require.Equal(t, "https://station.invalid/v1/chat/completions", httpFirst.URL)
			require.False(t, adapter.AllowPassThroughBody(caller, first, httpFirst))
			httpFirst, err = httpclient.FinalizeAuthHeaders(httpFirst)
			require.NoError(t, err)
			require.NoError(t, adapter.ValidateToolSignatureTransport(httpFirst))

			body := fixtureToolReply(t, adapter, client, httpFirst, streaming)
			var reply openai.Response
			require.NoError(t, json.Unmarshal(body, &reply))
			require.Len(t, reply.Choices, 1)
			assistant := reply.Choices[0].Message
			require.NotNil(t, assistant)
			require.Len(t, assistant.ToolCalls, 2)
			firstID, secondID := assistant.ToolCalls[0].ID, assistant.ToolCalls[1].ID
			require.True(t, IsToolSignatureReference(firstID))
			require.True(t, IsToolSignatureReference(secondID))
			require.NotEqual(t, firstID, secondID)
			require.Contains(t, string(body), fixtureSigA)
			require.Contains(t, string(body), fixtureSigB)

			resultA, resultB := "18 C", "20 C"
			follow := openai.Request{Model: "a-different-alias", Messages: []openai.Message{
				openai.MessageFromLLMWithConfig(first.Messages[0], openai.ReasoningFieldContent), *assistant,
				{Role: "tool", ToolCallID: &firstID, Content: openai.MessageContent{Content: &resultA}},
				{Role: "tool", ToolCallID: &secondID, Content: openai.MessageContent{Content: &resultB}},
			}}
			parseFollow := func() *llm.Request {
				t.Helper()
				wire, err := json.Marshal(follow)
				require.NoError(t, err)
				parsed := parseFixtureChat(t, client, wire)
				parsed.Model = actualModel
				return parsed
			}

			// An extension-preserving caller echoes exactly the same bytes.
			changedSignature := parseFollow()
			changedSignature.Messages[1].ToolCalls[0].TransformerMetadata[openai.TransformerMetadataKeyGoogleThoughtSignature] = fixtureSigB
			_, err = adapter.TransformRequest(caller, changedSignature)
			require.ErrorIs(t, err, ErrToolSignatureHistory)
			preserved, err := adapter.TransformRequest(caller, parseFollow())
			require.NoError(t, err)
			for i := range follow.Messages[1].ToolCalls {
				call := &follow.Messages[1].ToolCalls[i]
				call.ExtraContent = nil
				call.ExtraFields = nil
			}
			dropped := parseFollow()
			require.Nil(t, dropped.Messages[1].ToolCalls[0].TransformerMetadata)
			require.Nil(t, dropped.Messages[1].ToolCalls[1].TransformerMetadata)
			httpNext, err := adapter.TransformRequest(caller, dropped)
			require.NoError(t, err)
			require.Equal(t, preserved.Body, httpNext.Body)
			require.NoError(t, adapter.ValidateToolSignatureTransport(httpNext))
			var next openai.Request
			require.NoError(t, json.Unmarshal(httpNext.Body, &next))
			require.Equal(t, actualModel, next.Model)
			require.Equal(t, []string{"call_station_a", "call_station_b"}, []string{*next.Messages[2].ToolCallID, *next.Messages[3].ToolCallID})
			for i, sig := range []string{fixtureSigA, fixtureSigB} {
				call := next.Messages[1].ToolCalls[i]
				require.Equal(t, *next.Messages[i+2].ToolCallID, call.ID)
				require.Equal(t, sig, call.ExtraContent.Google.ThoughtSignature)
			}
			require.Equal(t, firstID, dropped.Messages[1].ToolCalls[0].ID, "request replay must not mutate normalized history")

			assertRejected := func(ctx context.Context, req *llm.Request) {
				t.Helper()
				wire, err := adapter.TransformRequest(ctx, req)
				require.ErrorIs(t, err, ErrToolSignatureHistory)
				require.Nil(t, wire)
			}
			key.value = "fixture-credential-rotated"
			assertRejected(caller, dropped)
			// It is not safe to pass through a known foreign signature just
			// because someone replaced the AXO references with station IDs.
			assertRejected(caller, parseFixtureChat(t, client, preserved.Body))
			key.value = "fixture-credential-one"
			assertRejected(WithToolSignatureScope(t.Context(), 11, 12, 99), dropped)
			assertRejected(WithToolSignatureScope(t.Context(), 11, 99, 13), dropped)
			assertRejected(WithToolSignatureScope(t.Context(), 99, 12, 13), dropped)
			wrongModel := *dropped
			wrongModel.Model = actualModel + "-other"
			assertRejected(caller, &wrongModel)
			otherConversation := parseFollow()
			changedOpening := "A different conversation"
			otherConversation.Messages[0].Content.Content = &changedOpening
			assertRejected(caller, otherConversation)
			assertRejected(t.Context(), dropped)
			httpNext, err = httpclient.FinalizeAuthHeaders(httpNext)
			require.NoError(t, err)
			httpNext.Headers.Set("Authorization", "Bearer changed-by-override")
			require.ErrorIs(t, adapter.ValidateToolSignatureTransport(httpNext), ErrToolSignatureHistory)
			httpNext.Headers.Set("Authorization", "Bearer "+key.value)
			next.Model = actualModel + "-overridden"
			httpNext.Body, err = json.Marshal(next)
			require.NoError(t, err)
			require.ErrorIs(t, adapter.ValidateToolSignatureTransport(httpNext), ErrToolSignatureHistory)
			next.Model = actualModel
			next.Messages[1].ToolCalls[0].ExtraContent = nil
			httpNext.Body, err = json.Marshal(next)
			require.NoError(t, err)
			require.ErrorIs(t, adapter.ValidateToolSignatureTransport(httpNext), ErrToolSignatureHistory)
			adapter.toolRefs.mu.Lock()
			expired := adapter.toolRefs.refs[firstID]
			expired.expires = time.Now().Add(-time.Minute)
			adapter.toolRefs.refs[firstID] = expired
			adapter.toolRefs.mu.Unlock()
			assertRejected(caller, dropped)
		})
	}
}

func parseFixtureChat(t *testing.T, client *openai.InboundTransformer, body []byte) *llm.Request {
	t.Helper()
	req, err := client.TransformRequest(t.Context(), &httpclient.Request{Body: body, Headers: http.Header{"Content-Type": {"application/json"}}})
	require.NoError(t, err)
	return req
}

func fixtureToolReply(t *testing.T, adapter *OutboundTransformer, client transformer.Inbound, req *httpclient.Request, streaming bool) []byte {
	t.Helper()
	if !streaming {
		const body = `{"id":"chat_turn1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[` +
			`{"id":"call_station_a","index":0,"type":"function","function":{"name":"weather","arguments":"{\"city\":\"Paris\"}"},` + fixtureGoogleA + `},` +
			`{"id":"call_station_b","index":1,"type":"function","function":{"name":"weather","arguments":"{\"city\":\"Berlin\"}"},` + fixtureGoogleB + `}]},"finish_reason":"tool_calls"}]}`
		neutral, err := adapter.TransformResponse(t.Context(), &httpclient.Response{Request: req, Body: []byte(body), StatusCode: http.StatusOK})
		require.NoError(t, err)
		wire, err := client.TransformResponse(t.Context(), neutral)
		require.NoError(t, err)
		return wire.Body
	}

	frames := []string{
		`{"id":"chat_turn1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_station_a","type":"function","function":{"name":"weather","arguments":"{\"city\":"}}]}}]}`,
		`{"id":"chat_turn1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_station_b","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Berlin\"}"},` + fixtureGoogleB + `}]}}]}`,
		`{"id":"chat_turn1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"chat_turn1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{},` + fixtureGoogleA + `}]}}]}`,
		`[DONE]`,
	}
	var events []*httpclient.StreamEvent
	for _, frame := range frames {
		events = append(events, &httpclient.StreamEvent{Data: []byte(frame)})
	}
	neutral, err := adapter.TransformStream(t.Context(), req, streams.SliceStream(events))
	require.NoError(t, err)
	wire, err := client.TransformStream(t.Context(), neutral)
	require.NoError(t, err)
	defer wire.Close()
	events = nil
	for wire.Next() {
		events = append(events, wire.Current())
	}
	require.NoError(t, wire.Err())
	body, _, err := client.AggregateStreamChunks(t.Context(), events)
	require.NoError(t, err)
	if _, chat := client.(*openai.InboundTransformer); !chat {
		return body
	}
	// The shared aggregator emits the neutral form; wire the result back
	// through Chat conversion to exercise the same client-visible fields.
	var aggregate llm.Response
	require.NoError(t, json.Unmarshal(body, &aggregate))
	reply, err := client.TransformResponse(t.Context(), &aggregate)
	require.NoError(t, err)
	return reply.Body
}

func TestScopedToolSignatureNativeAndText(t *testing.T) {
	outbound, err := NewOutboundTransformer("https://station.invalid/v1#", "fixture-credential")
	require.NoError(t, err)
	adapter := outbound.(*OutboundTransformer)
	caller := WithToolSignatureScope(t.Context(), 11, 12, 13)
	client := openai.NewInboundTransformer()
	const history = `{"model":"gemini-3-pro-preview","messages":[{"role":"assistant","tool_calls":[` +
		`{"id":"ordinary_signed","type":"function","function":{"name":"weather","arguments":"{}"},` + fixtureGoogleA + `},` +
		`{"id":"ordinary_unsigned","type":"function","function":{"name":"weather","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"ordinary_signed","content":"18 C"},` +
		`{"role":"tool","tool_call_id":"ordinary_unsigned","content":"20 C"}]}`
	parsed := parseFixtureChat(t, client, []byte(history))
	wire, err := adapter.TransformRequest(caller, parsed)
	require.NoError(t, err)
	var req openai.Request
	require.NoError(t, json.Unmarshal(wire.Body, &req))
	require.Equal(t, fixtureSigA, req.Messages[0].ToolCalls[0].ExtraContent.Google.ThoughtSignature)
	require.Nil(t, req.Messages[0].ToolCalls[1].ExtraContent)
	parsed.Messages[0].ToolCalls[0].ID += "__tsk16__stale"
	_, err = adapter.TransformRequest(caller, parsed)
	require.ErrorIs(t, err, ErrToolSignatureHistory)

	text := parseFixtureChat(t, client, []byte(`{"model":"gemini-3-pro-preview","messages":[{"role":"user","content":"The words thought_signature are just text."}]}`))
	withoutScope, err := adapter.TransformRequest(t.Context(), text)
	require.NoError(t, err)
	withScope, err := adapter.TransformRequest(caller, text)
	require.NoError(t, err)
	require.Equal(t, withoutScope.Body, withScope.Body)
	require.True(t, adapter.AllowPassThroughBody(caller, text, withScope))
}

func TestScopedToolSignatureAbortedStream(t *testing.T) {
	const call = `{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"station_id","index":0,"type":"function","function":{"name":"weather","arguments":"{}"},` + fixtureGoogleA + `}]},"finish_reason":"tool_calls"}]}`
	for _, mode := range []string{"truncated", "client-close", "client-cancel", "native-close"} {
		t.Run(mode, func(t *testing.T) {
			out, err := NewOutboundTransformer("https://station.invalid/v1#", "fixture-credential")
			require.NoError(t, err)
			adapter := out.(*OutboundTransformer)
			caller := WithToolSignatureScope(t.Context(), 11, 12, 13)
			first := parseFixtureChat(t, openai.NewInboundTransformer(), []byte(`{"model":"gemini-3-pro-preview","messages":[{"role":"user","content":"Weather?"}],"tools":[{"type":"function","function":{"name":"weather"}}]}`))
			if mode == "native-close" {
				first.APIFormat = llm.APIFormatAnthropicMessage
			}
			req, err := adapter.TransformRequest(caller, first)
			require.NoError(t, err)
			events := []*httpclient.StreamEvent{{Data: []byte(call)}}
			if mode != "truncated" {
				events = append(events, &httpclient.StreamEvent{Data: []byte("[DONE]")})
			}
			ctx, cancel := context.WithCancel(caller)
			defer cancel()
			stream, err := adapter.TransformStream(ctx, req, streams.SliceStream(events))
			require.NoError(t, err)
			var id string
			for stream.Next() {
				for _, choice := range stream.Current().Choices {
					if choice.Delta != nil && len(choice.Delta.ToolCalls) > 0 {
						id = choice.Delta.ToolCalls[0].ID
					}
				}
				if id != "" {
					break
				}
			}
			require.True(t, IsToolSignatureReference(id))
			switch mode {
			case "truncated":
				_, err = streams.All(stream)
				require.Error(t, err)
			case "client-cancel":
				cancel()
				_, err = streams.All(stream)
				require.ErrorIs(t, err, context.Canceled)
			}
			require.NoError(t, stream.Close())
			first.Messages = append(first.Messages, llm.Message{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.FunctionCall{Name: "weather", Arguments: "{}"}}},
			})
			first.Messages = append(first.Messages, llm.Message{Role: "tool", ToolCallID: &id, Content: llm.MessageContent{Content: new("18 C")}})
			wire, err := adapter.TransformRequest(caller, first)
			require.ErrorIs(t, err, ErrToolSignatureHistory)
			require.Nil(t, wire)
		})
	}
}

func TestScopedToolSignatureParallelChoices(t *testing.T) {
	out, err := NewOutboundTransformer("https://station.invalid/v1#", "fixture-credential")
	require.NoError(t, err)
	adapter := out.(*OutboundTransformer)
	caller := WithToolSignatureScope(t.Context(), 11, 12, 13)
	client := openai.NewInboundTransformer()
	first := parseFixtureChat(t, client, []byte(`{"model":"gemini-3-pro-preview","messages":[{"role":"user","content":"Weather?"}],"tools":[{"type":"function","function":{"name":"weather"}}]}`))
	req, err := adapter.TransformRequest(caller, first)
	require.NoError(t, err)
	frame := `{"choices":[` +
		`{"index":0,"delta":{"tool_calls":[{"id":"same_provider_id","index":0,"type":"function","function":{"name":"weather","arguments":"{}"},` + fixtureGoogleA + `}]},"finish_reason":"tool_calls"},` +
		`{"index":1,"delta":{"tool_calls":[{"id":"same_provider_id","index":0,"type":"function","function":{"name":"weather","arguments":"{}"},` + fixtureGoogleB + `}]},"finish_reason":"tool_calls"}]}`
	stream, err := adapter.TransformStream(caller, req, streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte(frame)}, {Data: []byte("[DONE]")}}))
	require.NoError(t, err)
	chunks, err := streams.All(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	firstRef := chunks[0].Choices[0].Delta.ToolCalls[0].ID
	secondRef := chunks[0].Choices[1].Delta.ToolCalls[0].ID
	require.NotEqual(t, firstRef, secondRef)
	for i, id := range []string{firstRef, secondRef} {
		next := *first
		next.Messages = append([]llm.Message(nil), first.Messages...)
		next.Messages = append(next.Messages, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.FunctionCall{Name: "weather", Arguments: "{}"}}}})
		next.Messages = append(next.Messages, llm.Message{Role: "tool", ToolCallID: &id, Content: llm.MessageContent{Content: new("18 C")}})
		wire, err := adapter.TransformRequest(caller, &next)
		require.NoError(t, err)
		var sent openai.Request
		require.NoError(t, json.Unmarshal(wire.Body, &sent))
		require.Equal(t, []string{fixtureSigA, fixtureSigB}[i], sent.Messages[1].ToolCalls[0].ExtraContent.Google.ThoughtSignature)
	}
}
