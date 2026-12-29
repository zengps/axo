package geminioai

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestScopedToolSignatureAlternateClients(t *testing.T) {
	tests := []struct {
		name string
		client transformer.Inbound
		first string
		follow func(*testing.T, []byte) []byte
	}{
		{
			name: "responses", client: responses.NewInboundTransformer(),
			first: `{"model":"client-alias","input":[{"role":"user","content":"Compare Paris and Berlin"}],"tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}]}`,
			follow: func(t *testing.T, body []byte) []byte {
				var response responses.Response
				require.NoError(t, json.Unmarshal(body, &response))
				require.Len(t, response.Output, 2, "no fabricated encrypted reasoning item")
				input := []json.RawMessage{json.RawMessage(`{"role":"user","content":"Compare Paris and Berlin"}`)}
				for _, item := range response.Output {
					require.Equal(t, "function_call", item.Type)
					require.True(t, IsToolSignatureReference(item.CallID))
					wire, err := json.Marshal(item)
					require.NoError(t, err)
					input = append(input, wire)
				}
				for _, item := range response.Output {
					wire, err := json.Marshal(map[string]any{"type":"function_call_output", "call_id":item.CallID, "output":"18 C"})
					require.NoError(t, err)
					input = append(input, wire)
				}
				wire, err := json.Marshal(map[string]any{"model":"a-different-alias", "input":input})
				require.NoError(t, err)
				return wire
			},
		},
		{
			name: "messages", client: anthropic.NewInboundTransformer(),
			first: `{"model":"client-alias","max_tokens":100,"messages":[{"role":"user","content":"Compare Paris and Berlin"}],"tools":[{"name":"weather","input_schema":{"type":"object"}}]}`,
			follow: func(t *testing.T, body []byte) []byte {
				var response anthropic.Message
				require.NoError(t, json.Unmarshal(body, &response))
				require.Len(t, response.Content, 2, "no fabricated or misclassified Anthropic thinking block")
				var results []map[string]any
				for _, block := range response.Content {
					require.Equal(t, "tool_use", block.Type)
					require.True(t, IsToolSignatureReference(block.ID))
					results = append(results, map[string]any{"type":"tool_result", "tool_use_id":block.ID, "content":"18 C"})
				}
				wire, err := json.Marshal(map[string]any{
					"model":"a-different-alias", "max_tokens":100,
					"messages":[]map[string]any{
						{"role":"user", "content":"Compare Paris and Berlin"},
						{"role":"assistant", "content":response.Content},
						{"role":"user", "content":results},
					},
				})
				require.NoError(t, err)
				return wire
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, streaming := range []bool{false, true} {
				name := "json"
				if streaming {
					name = "sse"
				}
				t.Run(name, func(t *testing.T) {
					out, err := NewOutboundTransformer("https://station.invalid/v1#", "credential-one")
					require.NoError(t, err)
					adapter := out.(*OutboundTransformer)
					caller := WithToolSignatureScope(shared.WithSessionID(t.Context(), "fixture-session"), 11, 12, 13)
					first, err := tc.client.TransformRequest(caller, &httpclient.Request{Headers:http.Header{"Content-Type":{"application/json"}}, Body:[]byte(tc.first)})
					require.NoError(t, err)
					first.Model = "gemini-3-pro-preview"
					first.Stream = &streaming
					httpFirst, err := adapter.TransformRequest(caller, first)
					require.NoError(t, err)
					body := fixtureToolReply(t, adapter, tc.client, httpFirst, streaming)
					require.NotContains(t, string(body), fixtureSigA, "native client has no Google extension")
					require.NotContains(t, string(body), fixtureSigB)
					nextBody := tc.follow(t, body)
					next, err := tc.client.TransformRequest(caller, &httpclient.Request{Headers:http.Header{"Content-Type":{"application/json"}}, Body:nextBody})
					require.NoError(t, err)
					next.Model = first.Model
					for _, msg := range next.Messages {
						for _, call := range msg.ToolCalls {
							require.NotContains(t, call.TransformerMetadata, openai.TransformerMetadataKeyGoogleThoughtSignature)
						}
					}
					httpNext, err := adapter.TransformRequest(caller, next)
					require.NoError(t, err)
					var sent openai.Request
					require.NoError(t, json.Unmarshal(httpNext.Body, &sent))
					var calls []openai.ToolCall
					var resultIDs []string
					for _, msg := range sent.Messages {
						calls = append(calls, msg.ToolCalls...)
						if msg.ToolCallID != nil {
							resultIDs = append(resultIDs, *msg.ToolCallID)
						}
					}
					require.Len(t, calls, 2)
					require.Equal(t, []string{"call_station_a","call_station_b"}, resultIDs)
					for i, sig := range []string{fixtureSigA, fixtureSigB} {
						require.Equal(t, resultIDs[i], calls[i].ID)
						require.Equal(t, sig, calls[i].ExtraContent.Google.ThoughtSignature)
					}
					wrongSession := WithToolSignatureScope(shared.WithSessionID(t.Context(), "another-session"), 11, 12, 13)
					_, err = adapter.TransformRequest(wrongSession, next)
					require.ErrorIs(t, err, ErrToolSignatureHistory)
					adapter.APIKeyProvider = &rotatingFixtureKey{value:"credential-two"}
					_, err = adapter.TransformRequest(caller, next)
					require.ErrorIs(t, err, ErrToolSignatureHistory)
					// A known local reference cannot survive into another format
					// merely by presenting identical credential and call IDs.
					adapter.APIKeyProvider = &rotatingFixtureKey{value: "credential-one"}
					wrongFormat := *next
					wrongFormat.APIFormat = llm.APIFormatOpenAIChatCompletion
					_, err = adapter.TransformRequest(caller, &wrongFormat)
					require.ErrorIs(t, err, ErrToolSignatureHistory)
				})
			}
		})
	}
}

func TestScopedToolSignatureForeignThinking(t *testing.T) {
	out, err := NewOutboundTransformer("https://station.invalid/v1#", "credential-one")
	require.NoError(t, err)
	adapter := out.(*OutboundTransformer)
	caller := WithToolSignatureScope(t.Context(), 11, 12, 13)
	messageClient := anthropic.NewInboundTransformer()
	req, err := messageClient.TransformRequest(caller, &httpclient.Request{
		Headers: http.Header{"Content-Type":{"application/json"}},
		Body:[]byte(`{"model":"gemini-3-pro-preview","max_tokens":100,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"Earlier reasoning","signature":"gAAA_foreign"},{"type":"tool_use","id":"ordinary_id","name":"weather","input":{}}]}]}`),
	})
	require.NoError(t, err)
	_, err = adapter.TransformRequest(caller, req)
	require.ErrorIs(t, err, ErrToolSignatureHistory)
	text := "fixture"
	first := &llm.Request{APIFormat:llm.APIFormatAnthropicMessage, Model:"gemini-3-pro-preview", Messages:[]llm.Message{{Role:"user",Content:llm.MessageContent{Content:&text}}}, Tools:[]llm.Tool{{Type:llm.ToolTypeFunction}}}
	wire, err := adapter.TransformRequest(caller, first)
	require.NoError(t, err)
	_, err = adapter.TransformResponse(caller, &httpclient.Response{Request:wire, Body:[]byte(`{"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"Google summary","tool_calls":[{"id":"station","type":"function","function":{"name":"weather","arguments":"{}"}}]}}]}`)})
	require.ErrorIs(t, err, ErrToolSignatureHistory, "Anthropic encoder would otherwise fabricate a thinking signature")
}
