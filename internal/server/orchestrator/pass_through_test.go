package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai"
	responsestransformer "github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/opencode"
)

func testHTTPStream(events []*httpclient.StreamEvent) streams.Stream[*httpclient.StreamEvent] {
	return streams.SliceStream(events)
}

func TestGeminiToolCompatibilityResponsePassThrough(t *testing.T) {
	ctx := context.Background()
	state := &PersistenceState{}
	wrap := &PersistentOutboundTransformer{state: state}
	for _, enabled := range []bool{true, false} {
		out, err := gemini.NewOutboundTransformerWithConfig(gemini.Config{ToolCallCompatibility: enabled})
		require.NoError(t, err)
		wrap.wrapped = out
		state.CurrentCandidate = &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{
			Settings: &objects.ChannelSettings{PassThroughBody: lo.ToPtr(true), AxoEgress: &objects.ChannelEgressSettings{
				Config: objects.ChannelEgressConfig{GeminiToolCallCompatibility: enabled},
			}},
		}}}
		state.LlmRequest = &llm.Request{APIFormat: llm.APIFormatGeminiContents}
		state.RawProviderRequest = &httpclient.Request{APIFormat: llm.APIFormatGeminiContents.String()}
		require.True(t, wrap.isPassThroughEnabled(ctx, nil), "request body pass-through must remain independent")
		require.Equal(t, !enabled, wrap.isResponsePassThroughEnabled(ctx, nil))
		wrap.wrapped = opencode.WithSessionHeader(out)
		state.CurrentCandidate.Channel.Endpoints = []objects.ChannelEndpoint{{APIFormat: llm.APIFormatGeminiContents.String()}}
		require.Equal(t, !enabled, wrap.isResponsePassThroughEnabled(ctx, nil), "decorated native endpoints must also deliver repaired output")
		state.CurrentCandidate.Channel.Endpoints = nil
		wrap.wrapped = &mockTransformer{apiFormat: llm.APIFormatGeminiContents}
		require.True(t, wrap.isResponsePassThroughEnabled(ctx, nil), "non-native wrappers do not inherit Gemini repair")
		wrap.wrapped = out
		raw := &httpclient.Response{StatusCode: 200, Body: []byte(`{"responseId":"fixture","candidates":[{"index":0,"content":{"role":"model","parts":[{"thoughtSignature":"opaque-signature","functionCall":{"id":"call-1","name":"lookup"}},{"functionCall":{"id":"call-1","args":{"q":"value"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}`)}
		decoded, err := out.TransformResponse(ctx, raw)
		require.NoError(t, err)
		transformed, err := gemini.NewInboundTransformer().TransformResponse(ctx, decoded)
		require.NoError(t, err)
		state.RawProviderResponse = nil
		_, err = captureRawProviderResponse(wrap, nil).OnOutboundRawResponse(ctx, raw)
		require.NoError(t, err)
		response, err := applyPassThroughResponse(wrap, nil).OnInboundRawResponse(ctx, transformed)
		require.NoError(t, err)
		if enabled {
			require.Same(t, transformed, response)
			parts := gjson.GetBytes(response.Body, "candidates.0.content.parts").Array()
			require.Len(t, parts, 1)
			require.Equal(t, "lookup", parts[0].Get("functionCall.name").String())
			require.JSONEq(t, `{"q":"value"}`, parts[0].Get("functionCall.args").Raw)
			require.Equal(t, "opaque-signature", parts[0].Get("thoughtSignature").String())
			require.Equal(t, "STOP", gjson.GetBytes(response.Body, "candidates.0.finishReason").String())
			require.Equal(t, int64(5), gjson.GetBytes(response.Body, "usageMetadata.totalTokenCount").Int())
			require.Nil(t, state.RawProviderResponse)
			original := testHTTPStream(nil)
			captured, err := captureRawProviderStream(wrap, nil).OnOutboundRawStream(ctx, original)
			require.NoError(t, err)
			require.Same(t, original, captured)
			require.Nil(t, state.RawStreamCh)
			result, err := applyPassThroughStream(wrap, nil).OnInboundRawStream(ctx, original)
			require.NoError(t, err)
			require.Same(t, original, result)
			require.NoError(t, result.Close())
		} else {
			require.Same(t, raw, response, "next candidate must not inherit the previous repair switch")
		}
		state.RawProviderRequest.APIFormat = llm.APIFormatGeminiEmbedding.String()
		state.LlmRequest.APIFormat = llm.APIFormatGeminiEmbedding
		require.True(t, wrap.isResponsePassThroughEnabled(ctx, nil), "embedding remains unchanged")
		wrap.wrapped = &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion}
		state.RawProviderRequest.APIFormat = llm.APIFormatOpenAIChatCompletion.String()
		state.LlmRequest.APIFormat = llm.APIFormatOpenAIChatCompletion
		require.True(t, wrap.isResponsePassThroughEnabled(ctx, nil), "other protocols remain unchanged")
	}
}

func TestGeminiToolCompatibilityClientStream(t *testing.T) {
	ctx, client := setupTest(t)
	systemService := newTestSystemService(client)
	require.NoError(t, systemService.SetPassThrough(ctx, true))
	for _, scenario := range []struct{ enabled, inherit bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		enabled := scenario.enabled
		out, err := gemini.NewOutboundTransformerWithConfig(gemini.Config{ToolCallCompatibility: enabled})
		require.NoError(t, err)
		state := &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{
				Settings: &objects.ChannelSettings{PassThroughBody: lo.ToPtr(true), AxoEgress: &objects.ChannelEgressSettings{
					Config: objects.ChannelEgressConfig{GeminiToolCallCompatibility: enabled},
				}},
			}}},
			LlmRequest:            &llm.Request{APIFormat: llm.APIFormatGeminiContents, Stream: lo.ToPtr(true)},
			OriginalRequestStream: lo.ToPtr(true),
			RawProviderRequest:    &httpclient.Request{APIFormat: llm.APIFormatGeminiContents.String()},
		}
		if scenario.inherit {
			state.CurrentCandidate.Channel.Settings.PassThroughBody = nil
		}
		wrap := &PersistentOutboundTransformer{wrapped: out, state: state}
		events := []*httpclient.StreamEvent{
			{Data: []byte(`{"responseId":"fixture","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"checking"}]}}]}`)},
			{Data: []byte(`{"responseId":"fixture","candidates":[{"index":0,"content":{"role":"model","parts":[{"thoughtSignature":"opaque-signature","functionCall":{"id":"call-1","name":"lookup"}}]}}]}`)},
			{Data: []byte(`{"responseId":"fixture","candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"call-1","args":{"q":"value"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}`)},
		}
		provider, err := captureRawProviderStream(wrap, systemService).OnOutboundRawStream(ctx, testHTTPStream(events))
		require.NoError(t, err)
		decoded, err := out.TransformStream(ctx, state.RawProviderRequest, provider)
		require.NoError(t, err)
		encoded, err := gemini.NewInboundTransformer().TransformStream(ctx, decoded)
		require.NoError(t, err)
		consumer, err := applyPassThroughStream(wrap, systemService).OnInboundRawStream(ctx, encoded)
		require.NoError(t, err)
		var received []*httpclient.StreamEvent
		var calls []gjson.Result
		var signature, finish bool
		var totalTokens int64
		for consumer.Next() {
			event := consumer.Current()
			received = append(received, event)
			root := gjson.ParseBytes(event.Data)
			if len(received) == 1 {
				require.Equal(t, "checking", root.Get("candidates.0.content.parts.0.text").String(), "text must stream before tool fragments complete")
			}
			for _, candidate := range root.Get("candidates").Array() {
				finish = finish || candidate.Get("finishReason").String() == "STOP"
				for _, part := range candidate.Get("content.parts").Array() {
					if call := part.Get("functionCall"); call.Exists() {
						calls = append(calls, call)
					}
					signature = signature || part.Get("thoughtSignature").String() == "opaque-signature"
				}
			}
			if count := root.Get("usageMetadata.totalTokenCount"); count.Exists() {
				totalTokens = count.Int()
			}
		}
		require.NoError(t, consumer.Err())
		require.NoError(t, consumer.Close())
		if enabled {
			require.Len(t, calls, 1)
			require.Equal(t, "lookup", calls[0].Get("name").String())
			require.JSONEq(t, `{"q":"value"}`, calls[0].Get("args").Raw)
		} else {
			require.Equal(t, events, received, "OFF preserves the provider's exact stream")
		}
		require.True(t, signature)
		require.True(t, finish)
		require.Equal(t, int64(5), totalTokens)
	}
	// Repair cannot turn a failed upstream stream into a successful empty stream.
	out, err := gemini.NewOutboundTransformerWithConfig(gemini.Config{ToolCallCompatibility: true})
	require.NoError(t, err)
	upstreamErr := errors.New("upstream stream failed")
	decoded, err := out.TransformStream(ctx, nil, &errorStream{err: upstreamErr})
	require.NoError(t, err)
	consumer, err := gemini.NewInboundTransformer().TransformStream(ctx, decoded)
	require.NoError(t, err)
	for consumer.Next() {
	}
	require.ErrorIs(t, consumer.Err(), upstreamErr)
	require.NoError(t, consumer.Close())
}

// === captureRawProviderResponse tests ===

func TestCaptureRawProviderResponse_StoresResponse(t *testing.T) {
	ctx := context.Background()
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{
			Channel: &biz.Channel{
				Channel: &ent.Channel{
					ID:   1,
					Name: "test",
					Settings: &objects.ChannelSettings{
						PassThroughBody: lo.ToPtr(true),
					},
				},
			},
		},
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	mw := captureRawProviderResponse(outbound, nil)
	resp := &httpclient.Response{StatusCode: 200, Body: []byte("ok")}

	result, err := mw.OnOutboundRawResponse(ctx, resp)
	require.NoError(t, err)
	assert.Equal(t, resp, result)
	assert.Equal(t, resp, state.RawProviderResponse)
}

// === applyPassThroughResponse tests ===

func TestApplyPassThroughResponse_Disabled(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{ID: 1, Name: "test"},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	mw := applyPassThroughResponse(outbound, nil)
	transformed := &httpclient.Response{StatusCode: 200, Body: []byte("transformed")}
	state.RawProviderResponse = &httpclient.Response{StatusCode: 200, Body: []byte("raw")}

	result, err := mw.OnInboundRawResponse(ctx, transformed)
	require.NoError(t, err)
	assert.Equal(t, transformed, result)
}

func TestApplyPassThroughResponse_Enabled_ReturnsRaw(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: nil,
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion},
		state:   state,
	}

	mw := applyPassThroughResponse(outbound, nil)
	transformed := &httpclient.Response{StatusCode: 200, Body: []byte("transformed")}
	rawResp := &httpclient.Response{
		StatusCode: 200,
		Body:       []byte("raw"),
	}
	state.RawProviderResponse = rawResp

	result, err := mw.OnInboundRawResponse(ctx, transformed)
	require.NoError(t, err)
	assert.Equal(t, rawResp, result)
}

func TestApplyPassThroughResponse_MismatchedAPIFormat(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
		LlmRequest:       &llm.Request{APIFormat: llm.APIFormatOpenAIChatCompletion},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatAnthropicMessage),
		},
	}
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion},
		state:   state,
	}

	mw := applyPassThroughResponse(outbound, nil)
	transformed := &httpclient.Response{StatusCode: 200, Body: []byte("transformed")}
	rawResp := &httpclient.Response{
		StatusCode: 200,
		Body:       []byte("raw"),
	}
	state.RawProviderResponse = rawResp

	result, err := mw.OnInboundRawResponse(ctx, transformed)
	require.NoError(t, err)
	assert.Equal(t, transformed, result, "return transformed when formats mismatch")
}

func TestApplyPassThroughResponse_NilLlmRequest(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	mw := applyPassThroughResponse(outbound, nil)
	transformed := &httpclient.Response{StatusCode: 200, Body: []byte("transformed")}
	state.RawProviderResponse = &httpclient.Response{
		StatusCode: 200,
		Body:       []byte("raw"),
	}

	result, err := mw.OnInboundRawResponse(ctx, transformed)
	require.NoError(t, err)
	assert.Equal(t, transformed, result)
}

func TestApplyPassThroughResponse_UsesRawProviderRequestAPIFormat(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: nil,
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{apiFormat: llm.APIFormatAnthropicMessage},
		state:   state,
	}

	mw := applyPassThroughResponse(outbound, nil)
	transformed := &httpclient.Response{StatusCode: 200, Body: []byte("transformed")}
	rawResp := &httpclient.Response{
		StatusCode: 200,
		Body:       []byte("raw"),
		Request:    &httpclient.Request{APIFormat: string(llm.APIFormatAnthropicMessage)},
	}
	state.RawProviderResponse = rawResp

	result, err := mw.OnInboundRawResponse(ctx, transformed)
	require.NoError(t, err)
	assert.Equal(t, rawResp, result)
}

func TestIsPassThroughEnabled_DisablesWhenSupportedStreamParameterChanges(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"my-alias","stream":false,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	assert.False(t, outbound.isPassThroughEnabled(ctx, nil))
}

func TestIsPassThroughEnabled_DisablesWhenSupportedStreamParameterMissingButStreamingRequested(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"my-alias","messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	assert.False(t, outbound.isPassThroughEnabled(ctx, nil))
}

func TestIsPassThroughEnabled_AllowsNilAndFalseStreamToAlign(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: nil,
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			Stream:    lo.ToPtr(false),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"my-alias","stream":false,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	assert.True(t, outbound.isPassThroughEnabled(ctx, nil))
}

func TestIsPassThroughEnabled_DisablesWhenRequestStreamSemanticsDoNotMatchCurrentRequirement(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatGeminiContents,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatGeminiContents),
				Body:      []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatGeminiContents),
		},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	assert.False(t, outbound.isPassThroughEnabled(ctx, nil))
}

func TestIsPassThroughEnabled_DisablesWhenOriginalRequestWasNonStreamingButExecutionIsForcedStreaming(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: lo.ToPtr(false),
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"my-alias","messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	assert.False(t, outbound.isPassThroughEnabled(ctx, nil))
}

func TestApplyPassThroughResponse_NilSettings(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:       1,
			Name:     "test",
			Settings: nil,
		},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	mw := applyPassThroughResponse(outbound, nil)
	transformed := &httpclient.Response{StatusCode: 200, Body: []byte("transformed")}

	result, err := mw.OnInboundRawResponse(ctx, transformed)
	require.NoError(t, err)
	assert.Equal(t, transformed, result)
}

// === captureRawProviderStream tests ===

func TestCaptureRawProviderStream_Disabled(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{ID: 1, Name: "test"},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	mw := captureRawProviderStream(outbound, nil)
	original := testHTTPStream(nil)

	result, err := mw.OnOutboundRawStream(ctx, original)
	require.NoError(t, err)
	assert.Equal(t, original, result)
}

func TestCaptureRawProviderStream_NilLlmRequest(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
	}
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion},
		state:   state,
	}

	mw := captureRawProviderStream(outbound, nil)
	original := testHTTPStream(nil)

	result, err := mw.OnOutboundRawStream(ctx, original)
	require.NoError(t, err)
	assert.Equal(t, original, result)
}

func TestCaptureRawProviderStream_FansOut(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: lo.ToPtr(true),
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion},
		state:   state,
	}

	events := []*httpclient.StreamEvent{
		{Data: json.RawMessage(`{"id":"evt1"}`)},
		{Data: json.RawMessage(`{"id":"evt2"}`)},
		{Data: json.RawMessage(`{"id":"evt3"}`)},
	}
	src := testHTTPStream(events)

	mw := captureRawProviderStream(outbound, nil)
	result, err := mw.OnOutboundRawStream(ctx, src)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.NotNil(t, state.RawStreamCh)

	var (
		wg                sync.WaitGroup
		pipelineEvents    []*httpclient.StreamEvent
		passthroughEvents []*httpclient.StreamEvent
	)

	wg.Add(2)

	go func() {
		defer wg.Done()

		for result.Next() {
			pipelineEvents = append(pipelineEvents, result.Current())
		}
	}()

	go func() {
		defer wg.Done()

		for ev := range state.RawStreamCh {
			passthroughEvents = append(passthroughEvents, ev)
		}
	}()

	wg.Wait()

	assert.Len(t, pipelineEvents, 3)
	assert.Len(t, passthroughEvents, 3)
	assert.Equal(t, events, pipelineEvents)
	assert.Equal(t, events, passthroughEvents)
}

func TestCaptureRawProviderStream_PropagatesError(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: lo.ToPtr(true),
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion},
		state:   state,
	}

	errTest := errors.New("stream error")
	src := &errorStream{err: errTest}

	mw := captureRawProviderStream(outbound, nil)
	result, err := mw.OnOutboundRawStream(ctx, src)
	require.NoError(t, err)

	// Drain the stream until the producer goroutine closes the channel.
	// The channel close is the happens-before barrier that makes the
	// goroutine's write to rawStreamErr visible to Err() / RawStreamErrRef.
	for result.Next() { //nolint:revive // intentional drain
	}

	assert.Equal(t, errTest, result.Err())
	assert.Equal(t, errTest, *state.RawStreamErrRef)
}

func TestCaptureRawProviderStream_CloseStopsBlockedUpstream(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
		LlmRequest:       &llm.Request{APIFormat: llm.APIFormatOpenAIChatCompletion},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion},
		state:   state,
	}

	src := newBlockingStream()
	mw := captureRawProviderStream(outbound, nil)
	result, err := mw.OnOutboundRawStream(ctx, src)
	require.NoError(t, err)

	select {
	case <-src.started:
	case <-time.After(time.Second):
		t.Fatal("upstream stream was not read")
	}

	require.NoError(t, result.Close())

	select {
	case <-src.closed:
	case <-time.After(time.Second):
		t.Fatal("upstream stream was not closed")
	}

	select {
	case _, ok := <-state.RawStreamCh:
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("pass-through channel was not closed")
	}
}

func TestCaptureRawProviderStream_UsesRawProviderRequestAPIFormat(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: lo.ToPtr(true),
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{apiFormat: llm.APIFormatAnthropicMessage},
		state:   state,
	}

	mw := captureRawProviderStream(outbound, nil)
	original := testHTTPStream(nil)

	result, err := mw.OnOutboundRawStream(ctx, original)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.NotEqual(t, original, result)
	assert.NotNil(t, state.RawStreamCh)
}

type errorStream struct {
	err error
}

func (s *errorStream) Next() bool                       { return false }
func (s *errorStream) Current() *httpclient.StreamEvent { return nil }
func (s *errorStream) Err() error                       { return s.err }
func (s *errorStream) Close() error                     { return nil }

type blockingStream struct {
	started   chan struct{}
	closed    chan struct{}
	startOnce sync.Once
	closeOnce sync.Once
}

func newBlockingStream() *blockingStream {
	return &blockingStream{
		started: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (s *blockingStream) Next() bool {
	s.startOnce.Do(func() {
		close(s.started)
	})
	<-s.closed

	return false
}

func (s *blockingStream) Current() *httpclient.StreamEvent { return nil }
func (s *blockingStream) Err() error                       { return nil }
func (s *blockingStream) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
	})

	return nil
}

// === applyPassThroughStream tests ===

func TestApplyPassThroughStream_Disabled(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{ID: 1, Name: "test"},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	mw := applyPassThroughStream(outbound, nil)
	transformed := testHTTPStream(nil)

	result, err := mw.OnInboundRawStream(ctx, transformed)
	require.NoError(t, err)
	assert.Equal(t, transformed, result)
}

func TestApplyPassThroughStream_NoRawChannel(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	mw := applyPassThroughStream(outbound, nil)
	transformed := testHTTPStream(nil)

	result, err := mw.OnInboundRawStream(ctx, transformed)
	require.NoError(t, err)
	assert.Equal(t, transformed, result)
}

func TestApplyPassThroughStream_ReturnsRawEvents(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	rawCh := make(chan *httpclient.StreamEvent, 8)
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		RawStreamCh:           rawCh,
		OriginalRequestStream: lo.ToPtr(true),
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	transformed := testHTTPStream([]*httpclient.StreamEvent{
		{Data: json.RawMessage(`{"id":"t1"}`)},
		{Data: json.RawMessage(`{"id":"t2"}`)},
	})

	rawEvents := []*httpclient.StreamEvent{
		{Data: json.RawMessage(`{"id":"r1"}`)},
		{Data: json.RawMessage(`{"id":"r2"}`)},
	}

	go func() {
		for _, ev := range rawEvents {
			rawCh <- ev
		}

		close(rawCh)
	}()

	mw := applyPassThroughStream(outbound, nil)
	result, err := mw.OnInboundRawStream(ctx, transformed)
	require.NoError(t, err)

	var passthroughEvents []*httpclient.StreamEvent
	for result.Next() {
		passthroughEvents = append(passthroughEvents, result.Current())
	}

	assert.Len(t, passthroughEvents, 2)
	assert.Equal(t, rawEvents, passthroughEvents)
}

func TestApplyPassThroughStream_DrainsInner(t *testing.T) {
	ctx := context.Background()
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}
	rawCh := make(chan *httpclient.StreamEvent, 8)
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		RawStreamCh:           rawCh,
		OriginalRequestStream: lo.ToPtr(true),
		LlmRequest: &llm.Request{
			APIFormat: llm.APIFormatOpenAIChatCompletion,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(llm.APIFormatOpenAIChatCompletion),
				Body:      []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		},
	}
	outbound := &PersistentOutboundTransformer{state: state}

	drained := make(chan struct{})
	transformed := &doneStream{
		stream: testHTTPStream([]*httpclient.StreamEvent{
			{Data: json.RawMessage(`{"id":"t1"}`)},
		}),
		done: drained,
	}

	go func() {
		rawCh <- &httpclient.StreamEvent{Data: json.RawMessage(`{"id":"r1"}`)}
		close(rawCh)
	}()

	mw := applyPassThroughStream(outbound, nil)
	result, err := mw.OnInboundRawStream(ctx, transformed)
	require.NoError(t, err)

	for result.Next() {
	}

	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("drain goroutine did not complete")
	}
}

func TestPassThroughChannelStream_DrainsBufferedEventsAfterCancel(t *testing.T) {
	// Reproduce the production race: client disconnect cancels the request context
	// while the terminal event is already buffered for the pipeline drain path.
	// Next() must prefer draining the buffer so InboundPersistentStream can see [DONE]
	// and mark the request completed instead of canceled.
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan *httpclient.StreamEvent, 2)
	ch <- &httpclient.StreamEvent{Data: json.RawMessage(`{"id":"chunk"}`)}
	ch <- &httpclient.StreamEvent{Data: []byte("[DONE]")}
	close(ch)
	cancel()

	stream := &passThroughChannelStream{ctx: ctx, ch: ch}

	var events []*httpclient.StreamEvent
	for stream.Next() {
		events = append(events, stream.Current())
	}

	require.Len(t, events, 2)
	assert.Equal(t, []byte("[DONE]"), events[1].Data)
	assert.True(t, IsTerminalStreamEvent(events[1]))
}

func TestPassThroughChannelStream_StopsAtEmptyBufferAfterCancel(t *testing.T) {
	// After cancellation Next() must never block waiting for the producer: it drains
	// buffered events, then ends the stream (canceling upstream via Close) at the
	// first empty-buffer moment even though the channel is still open.
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan *httpclient.StreamEvent, 2)
	ch <- &httpclient.StreamEvent{Data: json.RawMessage(`{"id":"chunk"}`)}
	cancel()

	upstreamCanceled := false
	stream := &passThroughChannelStream{ctx: ctx, ch: ch, cancel: func() { upstreamCanceled = true }}

	require.True(t, stream.Next())
	assert.Equal(t, []byte(`{"id":"chunk"}`), stream.Current().Data)

	require.False(t, stream.Next())
	assert.True(t, upstreamCanceled)
}

type doneStream struct {
	stream streams.Stream[*httpclient.StreamEvent]
	done   chan struct{}
}

func (s *doneStream) Next() bool {
	ok := s.stream.Next()
	if !ok {
		close(s.done)
	}

	return ok
}

func (s *doneStream) Current() *httpclient.StreamEvent { return s.stream.Current() }
func (s *doneStream) Err() error                       { return s.stream.Err() }
func (s *doneStream) Close() error                     { return s.stream.Close() }

// === Integration: LLM stream middleware runs during stream pass-through ===

// trackingLLM is a middleware that verifies OnOutboundLlmStream is called during pass-through.
type trackingLLM struct {
	pipeline.DummyMiddleware

	called    bool
	evtCount  int
	closeCall bool
	mu        sync.Mutex
}

func (m *trackingLLM) Name() string { return "tracking-llm" }

func (m *trackingLLM) OnOutboundLlmStream(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	m.mu.Lock()
	m.called = true
	m.mu.Unlock()

	return &trackingWrapper{
		stream: stream,
		mw:     m,
	}, nil
}

// eventCount returns the current event count under the mutex so tests can
// safely read it without racing with trackingWrapper.Next.
func (m *trackingLLM) eventCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.evtCount
}

type trackingWrapper struct {
	stream streams.Stream[*llm.Response]
	mw     *trackingLLM
}

func (w *trackingWrapper) Next() bool {
	ok := w.stream.Next()
	if ok {
		w.mw.mu.Lock()
		w.mw.evtCount++
		w.mw.mu.Unlock()
	}

	return ok
}

func (w *trackingWrapper) Current() *llm.Response { return w.stream.Current() }
func (w *trackingWrapper) Err() error             { return w.stream.Err() }

func (w *trackingWrapper) Close() error {
	w.mw.mu.Lock()
	w.mw.closeCall = true
	w.mw.mu.Unlock()

	return w.stream.Close()
}

// passthroughOutbound is an outbound transformer that maps raw events 1:1 to llm responses.
type passthroughOutbound struct {
	format llm.APIFormat
}

type passthroughPolicyOutbound struct {
	passthroughOutbound

	allow bool
}

func (t *passthroughOutbound) APIFormat() llm.APIFormat { return t.format }

func (t *passthroughOutbound) TransformRequest(ctx context.Context, req *llm.Request) (*httpclient.Request, error) {
	return &httpclient.Request{APIFormat: t.format.String()}, nil
}

func (t *passthroughOutbound) TransformResponse(ctx context.Context, resp *httpclient.Response) (*llm.Response, error) {
	return &llm.Response{}, nil
}

func (t *passthroughOutbound) TransformStream(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
	return streams.Map(stream, func(ev *httpclient.StreamEvent) *llm.Response {
		return &llm.Response{Model: string(ev.Data)}
	}), nil
}

func (t *passthroughOutbound) TransformError(ctx context.Context, err *httpclient.Error) *llm.ResponseError {
	return nil
}

func (t *passthroughOutbound) AggregateStreamChunks(ctx context.Context, _ *httpclient.Request, chunks []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
	return nil, llm.ResponseMeta{}, nil
}

func (t *passthroughPolicyOutbound) AllowPassThroughBody(ctx context.Context, llmReq *llm.Request, providerReq *httpclient.Request) bool {
	return t.allow
}

// passthroughInbound is an inbound transformer that maps llm responses 1:1 to raw events.
type passthroughInbound struct {
	format llm.APIFormat
}

func (t *passthroughInbound) APIFormat() llm.APIFormat { return t.format }

func (t *passthroughInbound) TransformRequest(ctx context.Context, req *httpclient.Request) (*llm.Request, error) {
	return &llm.Request{APIFormat: t.format}, nil
}

func (t *passthroughInbound) TransformResponse(ctx context.Context, resp *llm.Response) (*httpclient.Response, error) {
	return &httpclient.Response{}, nil
}

func (t *passthroughInbound) TransformStream(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error) {
	return streams.Map(stream, func(llmResp *llm.Response) *httpclient.StreamEvent {
		return &httpclient.StreamEvent{Data: json.RawMessage(llmResp.Model)}
	}), nil
}

func (t *passthroughInbound) TransformError(ctx context.Context, err error) *httpclient.Error {
	return nil
}

func (t *passthroughInbound) AggregateStreamChunks(ctx context.Context, chunks []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
	return nil, llm.ResponseMeta{}, nil
}

func TestPassThroughStream_LLMMiddlewareRuns(t *testing.T) {
	ctx := context.Background()
	format := llm.APIFormatOpenAIChatCompletion

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
		Outbound: &passthroughOutbound{format: format},
	}

	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: lo.ToPtr(true),
		LlmRequest: &llm.Request{
			APIFormat: format,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(format),
				Body:      []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(format),
		},
	}

	outbound := &PersistentOutboundTransformer{
		wrapped: &passthroughOutbound{format: format},
		state:   state,
	}

	tracker := &trackingLLM{}

	rawEvents := []*httpclient.StreamEvent{
		{Data: json.RawMessage(`"evt1"`)},
		{Data: json.RawMessage(`"evt2"`)},
	}
	srcStream := testHTTPStream(rawEvents)

	capMw := captureRawProviderStream(outbound, nil)
	pipelineStream, err := capMw.OnOutboundRawStream(ctx, srcStream)
	require.NoError(t, err)
	require.NotNil(t, state.RawStreamCh)

	llmStream, err := outbound.wrapped.TransformStream(ctx, nil, pipelineStream)
	require.NoError(t, err)

	trackedLLM, err := tracker.OnOutboundLlmStream(ctx, llmStream)
	require.NoError(t, err)
	require.True(t, tracker.called, "OnOutboundLlmStream should be called")

	inbound := &passthroughInbound{format: format}
	inboundStream, err := inbound.TransformStream(ctx, trackedLLM)
	require.NoError(t, err)

	applyMw := applyPassThroughStream(outbound, nil)
	result, err := applyMw.OnInboundRawStream(ctx, inboundStream)
	require.NoError(t, err)

	var passthroughEvents []*httpclient.StreamEvent
	for result.Next() {
		passthroughEvents = append(passthroughEvents, result.Current())
	}

	require.Len(t, passthroughEvents, 2)
	assert.Equal(t, rawEvents, passthroughEvents)

	// Wait for the applyPassThroughStream drain goroutine to finish processing.
	// Polling under the tracker mutex avoids racing with trackingWrapper.Next.
	require.Eventually(t, func() bool {
		return tracker.eventCount() == 2
	}, time.Second, 10*time.Millisecond, "tracking middleware should process 2 events")
}

// TestPassThroughResponsesStream_DeepSeekReasoningDoesNotDeadlock verifies that
// provider-specific reasoning events cannot fill the raw pass-through buffer before
// the inbound raw-stream consumer is attached.
func TestPassThroughResponsesStream_DeepSeekReasoningDoesNotDeadlock(t *testing.T) {
	const (
		model               = "deepseek-v4-flash"
		reasoningEventCount = 80
	)

	provider, err := responsestransformer.NewOutboundTransformer("https://api.deepseek.com/v1", "test-api-key")
	require.NoError(t, err)

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "deepseek-responses",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
		Outbound: provider,
	}
	candidate := &ChannelModelsCandidate{
		Channel: channel,
		Models: []biz.ChannelModelEntry{
			{RequestModel: model, ActualModel: model, Source: "direct"},
		},
		APIFormat: string(llm.APIFormatOpenAIResponse),
	}
	state := &PersistenceState{
		OriginalModel:           model,
		ChannelModelsCandidates: []*ChannelModelsCandidate{candidate},
	}
	inbound, outbound := NewPersistentTransformers(state, responsestransformer.NewInboundTransformer())
	executor := &mockExecutor{streamEvents: deepSeekResponsesReasoningEvents(reasoningEventCount)}
	pipe := pipeline.NewFactory(executor).Pipeline(
		inbound,
		outbound,
		pipeline.WithEmptyResponseDetection(),
		pipeline.WithMiddlewares(
			applyPassThroughStream(outbound, nil),
			applyPassThroughRequestBody(outbound, nil),
			captureRawProviderStream(outbound, nil),
		),
	)

	requestBody, err := json.Marshal(map[string]any{
		"model":  model,
		"stream": true,
		"input":  "Reply with OK",
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type processOutcome struct {
		result *pipeline.Result
		err    error
	}
	resultCh := make(chan processOutcome, 1)
	go func() {
		result, processErr := pipe.Process(ctx, &httpclient.Request{
			Method:      http.MethodPost,
			URL:         "/v1/responses",
			ContentType: "application/json",
			Headers:     http.Header{"Content-Type": []string{"application/json"}},
			Body:        requestBody,
		})
		resultCh <- processOutcome{result: result, err: processErr}
	}()

	var outcome processOutcome
	select {
	case outcome = <-resultCh:
	case <-time.After(2 * time.Second):
		cancel()
		select {
		case stopped := <-resultCh:
			if stopped.result != nil && stopped.result.EventStream != nil {
				_ = stopped.result.EventStream.Close()
			}
		case <-time.After(time.Second):
			t.Fatal("responses pass-through pipeline did not stop after cancellation")
		}
		t.Fatal("responses pass-through pipeline blocked before the raw stream consumer was attached")
	}

	require.NoError(t, outcome.err)
	require.NotNil(t, outcome.result)
	require.True(t, outcome.result.Stream)

	var eventTypes []string
	reasoningDeltaCount := 0
	for outcome.result.EventStream.Next() {
		eventType := outcome.result.EventStream.Current().Type
		eventTypes = append(eventTypes, eventType)
		if eventType == "response.reasoning_text.delta" {
			reasoningDeltaCount++
		}
	}
	require.NoError(t, outcome.result.EventStream.Err())
	require.Equal(t, reasoningEventCount, reasoningDeltaCount)
	require.Contains(t, eventTypes, "response.output_text.delta")
}

// deepSeekResponsesReasoningEvents builds the provider-specific event ordering that
// exposed the pass-through deadlock: many unknown reasoning deltas precede text output.
func deepSeekResponsesReasoningEvents(reasoningCount int) []*httpclient.StreamEvent {
	events := make([]*httpclient.StreamEvent, 0, reasoningCount+3)
	events = append(events, &httpclient.StreamEvent{
		Type: "response.created",
		Data: []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"resp_deepseek_test","object":"response","created_at":1700000000,"status":"in_progress","model":"deepseek-v4-flash","output":[]}}`),
	})

	for i := range reasoningCount {
		events = append(events, &httpclient.StreamEvent{
			Type: "response.reasoning_text.delta",
			Data: fmt.Appendf(
				nil,
				`{"type":"response.reasoning_text.delta","sequence_number":%d,"item_id":"reasoning_1","output_index":0,"content_index":0,"delta":"x"}`,
				i+1,
			),
		})
	}

	events = append(events,
		&httpclient.StreamEvent{
			Type: "response.output_text.delta",
			Data: fmt.Appendf(
				nil,
				`{"type":"response.output_text.delta","sequence_number":%d,"item_id":"message_1","output_index":1,"content_index":0,"delta":"OK"}`,
				reasoningCount+1,
			),
		},
		&httpclient.StreamEvent{
			Type: "response.completed",
			Data: fmt.Appendf(
				nil,
				`{"type":"response.completed","sequence_number":%d,"response":{"id":"resp_deepseek_test","object":"response","created_at":1700000000,"status":"completed","model":"deepseek-v4-flash","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				reasoningCount+2,
			),
		},
	)

	return events
}

func TestPassThroughStream_ErrorPropagates(t *testing.T) {
	ctx := context.Background()
	format := llm.APIFormatOpenAIChatCompletion

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}

	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: lo.ToPtr(true),
		LlmRequest: &llm.Request{
			APIFormat: format,
			Stream:    lo.ToPtr(true),
			RawRequest: &httpclient.Request{
				APIFormat: string(format),
				Body:      []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
			},
		},
		RawProviderRequest: &httpclient.Request{
			APIFormat: string(format),
		},
	}
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{apiFormat: format},
		state:   state,
	}

	errTest := errors.New("stream error")
	src := &errorStream{err: errTest}

	capMw := captureRawProviderStream(outbound, nil)
	result, err := capMw.OnOutboundRawStream(ctx, src)
	require.NoError(t, err)

	// Drain the stream until the producer goroutine closes the channel.
	// The channel close is the happens-before barrier for the goroutine's
	// write to rawStreamErr.
	for result.Next() { //nolint:revive // intentional drain
	}

	assert.Equal(t, errTest, result.Err())
	assert.Equal(t, errTest, *state.RawStreamErrRef)
}

func TestApplyPassThroughBodyPreservesMappedModel(t *testing.T) {
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "pass-through-model-mapping",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}

	outbound := &PersistentOutboundTransformer{
		state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
			LlmRequest: &llm.Request{
				Model:     "gpt-4o",
				APIFormat: llm.APIFormatOpenAIChatCompletion,
				RawRequest: &httpclient.Request{
					APIFormat: string(llm.APIFormatOpenAIChatCompletion),
					Body:      []byte(`{"model":"my-alias","messages":[{"role":"user","content":"hi"}],"temperature":0.4}`),
				},
			},
		},
	}

	request := &httpclient.Request{
		APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		Body:      []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
	}

	processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
	require.NoError(t, err)
	require.True(t, outbound.state.PassThroughApplied)
	require.Equal(t, "gpt-4o", gjson.GetBytes(processed.Body, "model").String())
	require.Equal(t, 0.4, gjson.GetBytes(processed.Body, "temperature").Float())
	require.Equal(t, "my-alias", gjson.GetBytes(outbound.state.LlmRequest.RawRequest.Body, "model").String())

	processed.Body[0] = '['
	require.Equal(t, `{"model":"my-alias","messages":[{"role":"user","content":"hi"}],"temperature":0.4}`, string(outbound.state.LlmRequest.RawRequest.Body))
}

func TestOpenAIJSONRequestBodyRoutingContracts(t *testing.T) {
	formats := []llm.APIFormat{
		llm.APIFormatOpenAIChatCompletion,
		llm.APIFormatOpenAICompletion,
		llm.APIFormatOpenAIResponse,
		llm.APIFormatOpenAIResponseCompact,
		llm.APIFormatOpenAIEmbedding,
		llm.APIFormatOpenAIModeration,
		llm.APIFormatOpenAIAlphaSearch,
		llm.APIFormatOpenAIImageGeneration,
		llm.APIFormatOpenAIVideo,
		llm.APIFormatOpenAISpeech,
	}

	for _, format := range formats {
		t.Run(format.String()+" pass-through", func(t *testing.T) {
			channel := &biz.Channel{Channel: &ent.Channel{
				ID:   1,
				Name: "openai-pass-through",
				Settings: &objects.ChannelSettings{
					PassThroughBody: lo.ToPtr(true),
				},
			}}
			outbound := &PersistentOutboundTransformer{state: &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
				LlmRequest: &llm.Request{
					Model:     "provider-model",
					APIFormat: format,
					RawRequest: &httpclient.Request{
						APIFormat: format.String(),
						Body:      []byte(`{"model":"client-alias","official_future_field":{"enabled":true}}`),
					},
				},
			}}
			transformed := &httpclient.Request{
				APIFormat: format.String(),
				Body:      []byte(`{"model":"provider-model","converted_only":true}`),
			}

			processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(t.Context(), transformed)
			require.NoError(t, err)
			require.True(t, outbound.state.PassThroughApplied)
			require.Equal(t, "provider-model", gjson.GetBytes(processed.Body, "model").String())
			require.True(t, gjson.GetBytes(processed.Body, "official_future_field.enabled").Bool())
			require.False(t, gjson.GetBytes(processed.Body, "converted_only").Exists())
		})

		t.Run(format.String()+" conversion", func(t *testing.T) {
			channel := &biz.Channel{Channel: &ent.Channel{
				ID:   1,
				Name: "openai-conversion",
				Settings: &objects.ChannelSettings{
					PassThroughBody: lo.ToPtr(true),
				},
			}}
			outbound := &PersistentOutboundTransformer{state: &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
				LlmRequest: &llm.Request{
					Model:     "provider-model",
					APIFormat: format,
					RawRequest: &httpclient.Request{
						APIFormat: format.String(),
						Body:      []byte(`{"model":"client-alias","original_only":true}`),
					},
				},
			}}
			transformed := &httpclient.Request{
				APIFormat: llm.APIFormatAnthropicMessage.String(),
				Body:      []byte(`{"model":"provider-model","converted_only":true}`),
			}

			processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(t.Context(), transformed)
			require.NoError(t, err)
			require.False(t, outbound.state.PassThroughApplied)
			require.Equal(t, transformed, processed)
			require.True(t, gjson.GetBytes(processed.Body, "converted_only").Bool())
			require.False(t, gjson.GetBytes(processed.Body, "original_only").Exists())
		})
	}
}

func TestOpenAIResponseBodyRoutingContracts(t *testing.T) {
	formats := []llm.APIFormat{
		llm.APIFormatOpenAIChatCompletion,
		llm.APIFormatOpenAICompletion,
		llm.APIFormatOpenAIResponse,
		llm.APIFormatOpenAIResponseCompact,
		llm.APIFormatOpenAIEmbedding,
		llm.APIFormatOpenAIModeration,
		llm.APIFormatOpenAIAlphaSearch,
		llm.APIFormatOpenAIImageGeneration,
		llm.APIFormatOpenAIImageEdit,
		llm.APIFormatOpenAIVideo,
		llm.APIFormatOpenAISpeech,
		llm.APIFormatOpenAITranscription,
		llm.APIFormatOpenAITranslation,
	}

	for _, format := range formats {
		t.Run(format.String()+" pass-through", func(t *testing.T) {
			channel := &biz.Channel{Channel: &ent.Channel{
				ID:   1,
				Name: "openai-response-pass-through",
				Settings: &objects.ChannelSettings{
					PassThroughBody: lo.ToPtr(true),
				},
			}}
			raw := &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"raw":true}`)}
			outbound := &PersistentOutboundTransformer{state: &PersistenceState{
				CurrentCandidate:    &ChannelModelsCandidate{Channel: channel},
				LlmRequest:          &llm.Request{APIFormat: format},
				RawProviderRequest:  &httpclient.Request{APIFormat: format.String()},
				RawProviderResponse: raw,
			}}
			transformed := &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"transformed":true}`)}

			processed, err := applyPassThroughResponse(outbound, nil).OnInboundRawResponse(t.Context(), transformed)
			require.NoError(t, err)
			require.Equal(t, raw, processed)
		})

		t.Run(format.String()+" conversion", func(t *testing.T) {
			channel := &biz.Channel{Channel: &ent.Channel{
				ID:   1,
				Name: "openai-response-conversion",
				Settings: &objects.ChannelSettings{
					PassThroughBody: lo.ToPtr(true),
				},
			}}
			outbound := &PersistentOutboundTransformer{state: &PersistenceState{
				CurrentCandidate:   &ChannelModelsCandidate{Channel: channel},
				LlmRequest:         &llm.Request{APIFormat: format},
				RawProviderRequest: &httpclient.Request{APIFormat: llm.APIFormatAnthropicMessage.String()},
				RawProviderResponse: &httpclient.Response{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"raw":true}`),
				},
			}}
			transformed := &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"transformed":true}`)}

			processed, err := applyPassThroughResponse(outbound, nil).OnInboundRawResponse(t.Context(), transformed)
			require.NoError(t, err)
			require.Equal(t, transformed, processed)
		})
	}
}

func TestApplyPassThroughBodySkipsWhenOutboundPolicyRejects(t *testing.T) {
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "policy-pass-through",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}

	outbound := &PersistentOutboundTransformer{
		wrapped: &passthroughPolicyOutbound{
			passthroughOutbound: passthroughOutbound{format: llm.APIFormatOpenAIResponse},
			allow:               false,
		},
		state: &PersistenceState{
			CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
			OriginalRequestStream: lo.ToPtr(true),
			LlmRequest: &llm.Request{
				Model:     "gpt-5.4-mini",
				APIFormat: llm.APIFormatOpenAIResponse,
				Stream:    lo.ToPtr(true),
				RawRequest: &httpclient.Request{
					APIFormat: string(llm.APIFormatOpenAIResponse),
					Body:      []byte(`{"model":"gpt-5.4-mini","input":"hi","stream":true,"temperature":0.4}`),
				},
			},
		},
	}

	request := &httpclient.Request{
		APIFormat: string(llm.APIFormatOpenAIResponse),
		Body:      []byte(`{"model":"gpt-5.4-mini","input":[{"role":"user","content":"hi"}],"stream":true}`),
	}

	processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
	require.NoError(t, err)
	require.False(t, outbound.state.PassThroughApplied)
	require.Equal(t, request, processed)
	require.False(t, gjson.GetBytes(processed.Body, "temperature").Exists())
}

func TestApplyPassThroughRequestHeaders(t *testing.T) {
	inboundHeaders := http.Header{
		"X-Codex-Turn-Metadata":                  {`{"session_id":"session-123","turn_id":"turn-456"}`},
		"X-Codex-Window-Id":                      {"window-123"},
		"X-Client-Request-Id":                    {"request-123"},
		"X-Codex-Beta-Features":                  {"js_repl"},
		"Session-Id":                             {"session-123"},
		"Originator":                             {"codex_desktop_rs"},
		"X-Openai-Internal-Codex-Responses-Lite": {"true"},
		"Thread-Id":                              {"thread-123"},
		"Authorization":                          {"Bearer inbound-secret"},
		"Cookie":                                 {"session=inbound-secret"},
		"Host":                                   {"client.example"},
		"Content-Length":                         {"12345"},
		"X-Untrusted-Custom-Header":              {"do-not-forward"},
	}
	outbound := &PersistentOutboundTransformer{
		state: &PersistenceState{
			PassThroughApplied: true,
			LlmRequest: &llm.Request{
				APIFormat:  llm.APIFormatOpenAIResponse,
				RawRequest: &httpclient.Request{Headers: inboundHeaders},
			},
		},
	}
	request := &httpclient.Request{Headers: http.Header{
		"Authorization": {"Bearer provider-secret"},
		"Originator":    {"axonhub"},
	}}

	processed, err := applyPassThroughRequestHeaders(outbound).OnOutboundRawRequest(context.Background(), request)
	require.NoError(t, err)

	for _, header := range codexResponsesPassThroughHeaders {
		require.Equal(t, inboundHeaders.Values(header), processed.Headers.Values(header), header)
	}
	require.Equal(t, "Bearer provider-secret", processed.Headers.Get("Authorization"))
	require.Empty(t, processed.Headers.Get("X-Openai-Internal-Codex-Responses-Lite"))
	require.Empty(t, processed.Headers.Get("Cookie"))
	require.Empty(t, processed.Headers.Get("Host"))
	require.Empty(t, processed.Headers.Get("Content-Length"))
	require.Empty(t, processed.Headers.Get("X-Untrusted-Custom-Header"))
}

func TestApplyPassThroughRequestHeadersRequiresResponsesBodyPassThrough(t *testing.T) {
	tests := []struct {
		name               string
		passThroughApplied bool
		apiFormat          llm.APIFormat
	}{
		{name: "body pass-through not applied", apiFormat: llm.APIFormatOpenAIResponse},
		{name: "different API format", passThroughApplied: true, apiFormat: llm.APIFormatOpenAIChatCompletion},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outbound := &PersistentOutboundTransformer{
				state: &PersistenceState{
					PassThroughApplied: tt.passThroughApplied,
					LlmRequest: &llm.Request{
						APIFormat: tt.apiFormat,
						RawRequest: &httpclient.Request{Headers: http.Header{
							"X-Codex-Turn-Metadata": {"must-not-forward"},
						}},
					},
				},
			}
			request := &httpclient.Request{Headers: make(http.Header)}

			processed, err := applyPassThroughRequestHeaders(outbound).OnOutboundRawRequest(context.Background(), request)
			require.NoError(t, err)
			require.Empty(t, processed.Headers.Get("X-Codex-Turn-Metadata"))
		})
	}
}

func TestApplyPassThroughBodyPreservesMappedModelForJinaRerank(t *testing.T) {
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "pass-through-jina-rerank-model-mapping",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}

	outbound := &PersistentOutboundTransformer{
		state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
			LlmRequest: &llm.Request{
				Model:     "Qwen/Qwen3-Reranker-8B",
				APIFormat: llm.APIFormatJinaRerank,
				RawRequest: &httpclient.Request{
					APIFormat: string(llm.APIFormatJinaRerank),
					Body:      []byte(`{"model":"Qwen-3-Rerank-8B","query":"what is ai","documents":["a","b"],"top_n":2}`),
				},
			},
		},
	}

	request := &httpclient.Request{
		APIFormat: string(llm.APIFormatJinaRerank),
		Body:      []byte(`{"model":"Qwen/Qwen3-Reranker-8B","query":"what is ai","documents":["a","b"]}`),
	}

	processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "Qwen/Qwen3-Reranker-8B", gjson.GetBytes(processed.Body, "model").String())
	require.Equal(t, float64(2), gjson.GetBytes(processed.Body, "top_n").Float())
	require.Equal(t, "Qwen-3-Rerank-8B", gjson.GetBytes(outbound.state.LlmRequest.RawRequest.Body, "model").String())
}

func TestApplyPassThroughBodyPreservesMappedModelForJinaEmbedding(t *testing.T) {
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "pass-through-jina-embedding-model-mapping",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}

	outbound := &PersistentOutboundTransformer{
		state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
			LlmRequest: &llm.Request{
				Model:     "jina-embeddings-v3",
				APIFormat: llm.APIFormatJinaEmbedding,
				RawRequest: &httpclient.Request{
					APIFormat: string(llm.APIFormatJinaEmbedding),
					Body:      []byte(`{"model":"my-embedding-alias","input":"hello","task":"retrieval.query"}`),
				},
			},
		},
	}

	request := &httpclient.Request{
		APIFormat: string(llm.APIFormatJinaEmbedding),
		Body:      []byte(`{"model":"jina-embeddings-v3","input":"hello"}`),
	}

	processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "jina-embeddings-v3", gjson.GetBytes(processed.Body, "model").String())
	require.Equal(t, "retrieval.query", gjson.GetBytes(processed.Body, "task").String())
	require.Equal(t, "my-embedding-alias", gjson.GetBytes(outbound.state.LlmRequest.RawRequest.Body, "model").String())
}

func TestApplyPassThroughBodySkipsPassThroughWhenSupportedStreamParameterChanges(t *testing.T) {
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "pass-through-stream-upgrade",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}

	request := &httpclient.Request{
		APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		Body:      []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}

	outbound := &PersistentOutboundTransformer{
		state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
			LlmRequest: &llm.Request{
				Model:     "gpt-4o",
				Stream:    lo.ToPtr(true),
				APIFormat: llm.APIFormatOpenAIChatCompletion,
				RawRequest: &httpclient.Request{
					APIFormat: string(llm.APIFormatOpenAIChatCompletion),
					Body:      []byte(`{"model":"my-alias","stream":false,"messages":[{"role":"user","content":"hi"}],"temperature":0.4}`),
				},
			},
		},
	}

	processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
	require.NoError(t, err)
	require.Equal(t, string(request.Body), string(processed.Body))
	require.Equal(t, "gpt-4o", gjson.GetBytes(processed.Body, "model").String())
	require.True(t, gjson.GetBytes(processed.Body, "stream").Bool())
	require.False(t, gjson.GetBytes(processed.Body, "temperature").Exists())
}

func TestApplyPassThroughBodyPreservesAlignedStreamWithoutPatchingIt(t *testing.T) {
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "pass-through-aligned-stream",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}

	outbound := &PersistentOutboundTransformer{
		state: &PersistenceState{
			CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
			OriginalRequestStream: lo.ToPtr(true),
			LlmRequest: &llm.Request{
				Model:     "gpt-4o",
				Stream:    lo.ToPtr(true),
				APIFormat: llm.APIFormatOpenAIChatCompletion,
				RawRequest: &httpclient.Request{
					APIFormat: string(llm.APIFormatOpenAIChatCompletion),
					Body:      []byte(`{"model":"my-alias","stream":true,"messages":[{"role":"user","content":"hi"}],"temperature":0.4}`),
				},
			},
		},
	}

	request := &httpclient.Request{
		APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		Body:      []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}

	processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "gpt-4o", gjson.GetBytes(processed.Body, "model").String())
	require.True(t, gjson.GetBytes(processed.Body, "stream").Bool())
	require.Equal(t, 0.4, gjson.GetBytes(processed.Body, "temperature").Float())
}

func TestMergePassThroughBodySkipsFormatsWithoutTopLevelModel(t *testing.T) {
	rawBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)

	merged, err := mergePassThroughRequestBody(rawBody, llm.APIFormatGeminiContents, "gemini-2.5-pro")
	require.NoError(t, err)
	require.Equal(t, string(rawBody), string(merged))
}

func TestMergePassThroughBodyPatchesModerationModel(t *testing.T) {
	rawBody := []byte(`{"model":"omni-moderation-latest","input":"hello"}`)

	merged, err := mergePassThroughRequestBody(rawBody, llm.APIFormatOpenAIModeration, "provider-moderation-v1")
	require.NoError(t, err)
	require.Equal(t, "provider-moderation-v1", gjson.GetBytes(merged, "model").String())
	require.Equal(t, "hello", gjson.GetBytes(merged, "input").String())
}

// TestApplyUserAgentPassThrough tests the User-Agent pass-through middleware.
func TestApplyUserAgentPassThrough(t *testing.T) {
	tests := []struct {
		name             string
		channelUASetting *bool // Channel-level override
		globalUAEnabled  bool  // System-level setting
		clientUA         string
		wantUAHeader     string
	}{
		{
			name:             "channel_disabled_ignores_global",
			channelUASetting: new(false),
			globalUAEnabled:  true,
			clientUA:         "Client/1.0",
			wantUAHeader:     "axonhub/1.0", // Pass-through disabled: middleware sets default UA
		},
		{
			name:             "channel_enabled_ignores_global",
			channelUASetting: new(true),
			globalUAEnabled:  false,
			clientUA:         "Client/1.0",
			wantUAHeader:     "Client/1.0",
		},
		{
			name:             "channel_nil_inherits_global_disabled",
			channelUASetting: nil,
			globalUAEnabled:  false,
			clientUA:         "Client/1.0",
			wantUAHeader:     "axonhub/1.0", // Pass-through disabled: middleware sets default UA
		},
		{
			name:             "channel_nil_inherits_global_enabled",
			channelUASetting: nil,
			globalUAEnabled:  true,
			clientUA:         "Client/1.0",
			wantUAHeader:     "Client/1.0",
		},
		{
			name:             "enabled_but_no_client_ua",
			channelUASetting: new(true),
			globalUAEnabled:  true,
			clientUA:         "",
			wantUAHeader:     "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, client := setupTest(t)

			// Create real system service with test database
			systemService := newTestSystemService(client)

			// Set global User-Agent pass-through setting
			err := systemService.SetUserAgentPassThrough(ctx, tt.globalUAEnabled)
			require.NoError(t, err)

			// Create mock channel with optional pass-through setting
			channelSettings := &objects.ChannelSettings{}
			if tt.channelUASetting != nil {
				channelSettings.PassThroughUserAgent = tt.channelUASetting
			}

			channel := &biz.Channel{
				Channel: &ent.Channel{
					ID:       1,
					Name:     "test-channel",
					Settings: channelSettings,
				},
				Outbound: &mockTransformer{},
			}

			// Create raw request with client UA - RawRequest is *httpclient.Request in llm.Request
			rawHeaders := make(http.Header)
			if tt.clientUA != "" {
				rawHeaders.Set("User-Agent", tt.clientUA)
			}

			llmRequest := &llm.Request{
				Model: "gpt-4",
				RawRequest: &httpclient.Request{
					Headers: rawHeaders,
				},
			}

			// Create outbound transformer
			outbound := &PersistentOutboundTransformer{
				wrapped: &mockTransformer{},
				state: &PersistenceState{
					CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
					LlmRequest:       llmRequest,
				},
			}

			// Create middleware
			middleware := applyUserAgentPassThrough(outbound, systemService)

			// Execute middleware
			rawRequest := &httpclient.Request{
				Headers: make(http.Header),
			}
			processedRequest, err := middleware.OnOutboundRawRequest(ctx, rawRequest)

			require.NoError(t, err)
			require.NotNil(t, processedRequest)

			// Verify User-Agent header is set correctly
			if tt.wantUAHeader != "" {
				require.Equal(t, tt.wantUAHeader, processedRequest.Headers.Get("User-Agent"))
			} else {
				// When no User-Agent expected, header should be empty
				require.Empty(t, processedRequest.Headers.Get("User-Agent"))
			}
		})
	}
}

// TestApplyUserAgentPassThrough_NoChannel tests the middleware when no channel is selected.
func TestApplyUserAgentPassThrough_NoChannel(t *testing.T) {
	ctx, client := setupTest(t)

	// Create real system service with test database
	systemService := newTestSystemService(client)

	// Create outbound without a channel
	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{},
		state:   &PersistenceState{},
	}

	// Create middleware
	middleware := applyUserAgentPassThrough(outbound, systemService)

	// Execute middleware
	rawRequest := &httpclient.Request{
		Headers: make(http.Header),
	}
	processedRequest, err := middleware.OnOutboundRawRequest(ctx, rawRequest)
	require.NoError(t, err)
	require.NotNil(t, processedRequest)
}

func TestApplyPassThroughBodySkipsMultipartFormats(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name      string
		apiFormat llm.APIFormat
	}{
		{name: "audio transcription", apiFormat: llm.APIFormatOpenAITranscription},
		{name: "audio translation", apiFormat: llm.APIFormatOpenAITranslation},
		{name: "image edit", apiFormat: llm.APIFormatOpenAIImageEdit},
		{name: "image variation", apiFormat: llm.APIFormatOpenAIImageVariation},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			channel := &biz.Channel{
				Channel: &ent.Channel{
					ID:   1,
					Name: "pass-through-multipart",
					Settings: &objects.ChannelSettings{
						PassThroughBody: lo.ToPtr(true),
					},
				},
			}

			// The inbound multipart body uses the client boundary; the outbound transformer
			// rebuilds the multipart body with a new boundary, so the inbound bytes must not
			// replace the outbound body.
			inboundBody := []byte("--client-boundary\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\noriginal-model\r\n--client-boundary--\r\n")
			outboundBody := []byte("--new-boundary\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nmapped-model\r\n--new-boundary--\r\n")

			outbound := &PersistentOutboundTransformer{
				state: &PersistenceState{
					CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
					LlmRequest: &llm.Request{
						Model:     "mapped-model",
						APIFormat: tt.apiFormat,
						RawRequest: &httpclient.Request{
							APIFormat: string(tt.apiFormat),
							Body:      inboundBody,
						},
					},
				},
			}

			request := &httpclient.Request{
				APIFormat: string(tt.apiFormat),
				Body:      outboundBody,
			}

			processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
			require.NoError(t, err)
			require.Equal(t, outboundBody, processed.Body)
			require.False(t, outbound.state.PassThroughApplied)
		})
	}
}

func TestApplyPassThroughBodySkipsMultipartVideo(t *testing.T) {
	channel := &biz.Channel{Channel: &ent.Channel{
		ID:   1,
		Name: "pass-through-multipart-video",
		Settings: &objects.ChannelSettings{
			PassThroughBody: lo.ToPtr(true),
		},
	}}
	inboundBody := []byte("--client-boundary\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nclient-alias\r\n--client-boundary--\r\n")
	outboundBody := []byte("--provider-boundary\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nprovider-model\r\n--provider-boundary--\r\n")
	outbound := &PersistentOutboundTransformer{state: &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
		LlmRequest: &llm.Request{
			Model:     "provider-model",
			APIFormat: llm.APIFormatOpenAIVideo,
			RawRequest: &httpclient.Request{
				APIFormat: llm.APIFormatOpenAIVideo.String(),
				Headers:   http.Header{"Content-Type": []string{"multipart/form-data; boundary=client-boundary"}},
				Body:      inboundBody,
			},
		},
	}}
	request := &httpclient.Request{
		APIFormat: llm.APIFormatOpenAIVideo.String(),
		Headers:   http.Header{"Content-Type": []string{"multipart/form-data; boundary=provider-boundary"}},
		Body:      outboundBody,
	}

	processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(t.Context(), request)
	require.NoError(t, err)
	require.False(t, outbound.state.PassThroughApplied)
	require.Equal(t, outboundBody, processed.Body)
}

func TestApplyPassThroughBodyAppliesJSONImageEdit(t *testing.T) {
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "pass-through-json-image-edit",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}

	inboundBody := []byte(`{"model":"my-edit-alias","prompt":"make it blue","image":"data:image/png;base64,aGk="}`)
	outboundBody := []byte("--new-boundary\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nmake it blue\r\n--new-boundary--\r\n")

	outbound := &PersistentOutboundTransformer{
		state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
			LlmRequest: &llm.Request{
				Model:     "sensenova-u1.5-lite",
				APIFormat: llm.APIFormatOpenAIImageEdit,
				RawRequest: &httpclient.Request{
					APIFormat: string(llm.APIFormatOpenAIImageEdit),
					Headers:   http.Header{"Content-Type": []string{"application/json"}},
					Body:      inboundBody,
				},
			},
		},
	}

	request := &httpclient.Request{
		APIFormat:   string(llm.APIFormatOpenAIImageEdit),
		Headers:     http.Header{"Content-Type": []string{"multipart/form-data; boundary=new-boundary"}},
		ContentType: "multipart/form-data; boundary=new-boundary",
		Body:        outboundBody,
	}

	processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
	require.NoError(t, err)
	require.True(t, outbound.state.PassThroughApplied)

	// The raw JSON body replaces the rebuilt multipart body, with the mapped model patched in.
	require.Equal(t, "sensenova-u1.5-lite", gjson.GetBytes(processed.Body, "model").String())
	require.Equal(t, "make it blue", gjson.GetBytes(processed.Body, "prompt").String())

	// Content-Type must match the replayed JSON body instead of the rebuilt multipart one.
	require.Equal(t, "application/json", processed.Headers.Get("Content-Type"))
	require.Equal(t, "application/json", processed.ContentType)
}

func TestPassThroughBodySupported_ImageEditContentType(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		supported   bool
	}{
		{name: "json", contentType: "application/json", supported: true},
		{name: "json with charset", contentType: "application/json; charset=utf-8", supported: true},
		{name: "json patch", contentType: "application/json-patch+json", supported: false},
		{name: "invalid", contentType: "application/json; charset", supported: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &llm.Request{
				APIFormat: llm.APIFormatOpenAIImageEdit,
				RawRequest: &httpclient.Request{
					Headers: http.Header{"Content-Type": []string{tt.contentType}},
				},
			}
			require.Equal(t, tt.supported, passThroughBodySupported(req))
		})
	}
}

func TestApplyPassThroughBodyAppliesSpeechModelPatch(t *testing.T) {
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "pass-through-speech",
			Settings: &objects.ChannelSettings{
				PassThroughBody: lo.ToPtr(true),
			},
		},
	}

	outbound := &PersistentOutboundTransformer{
		state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
			LlmRequest: &llm.Request{
				Model:     "tts-1-hd",
				APIFormat: llm.APIFormatOpenAISpeech,
				RawRequest: &httpclient.Request{
					APIFormat: string(llm.APIFormatOpenAISpeech),
					Body:      []byte(`{"model":"my-tts-alias","input":"hello","voice":"alloy"}`),
				},
			},
		},
	}

	request := &httpclient.Request{
		APIFormat: string(llm.APIFormatOpenAISpeech),
		Body:      []byte(`{"model":"tts-1-hd","input":"hello","voice":"alloy"}`),
	}

	processed, err := applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "tts-1-hd", gjson.GetBytes(processed.Body, "model").String())
	require.Equal(t, "alloy", gjson.GetBytes(processed.Body, "voice").String())
}

func TestPassThroughStream_ProtocolFailureStopsBothReaders(t *testing.T) {
	cases := []struct {
		name   string
		format llm.APIFormat
		event  *httpclient.StreamEvent
	}{
		{"chat", llm.APIFormatOpenAIChatCompletion, &httpclient.StreamEvent{Data: []byte(`{"error":{"code":"rate_limit_exceeded","message":"provider quota"}}`)}},
		{"messages", llm.APIFormatAnthropicMessage, &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"error","error":{"type":"overloaded_error","message":"provider overloaded"}}`)}},
		{"gemini", llm.APIFormatGeminiContents, &httpclient.StreamEvent{Data: []byte(`{"candidates":[{"content":{"parts":[{"text":"partial"}]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}`)}},
		{"responses", llm.APIFormatOpenAIResponse, &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"provider failed"}}}`)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			channel := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "fixture", Settings: &objects.ChannelSettings{PassThroughBody: lo.ToPtr(true)}}}
			state := &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{Channel: channel}, OriginalRequestStream: lo.ToPtr(true),
				LlmRequest:         &llm.Request{APIFormat: tc.format, Stream: lo.ToPtr(true)},
				RawProviderRequest: &httpclient.Request{APIFormat: tc.format.String()},
			}
			outbound := &PersistentOutboundTransformer{wrapped: &passthroughOutbound{format: tc.format}, state: state}
			source := &sliceEventStream{events: []*httpclient.StreamEvent{tc.event, &llm.DoneStreamEvent}}
			pipelineReader, err := captureRawProviderStream(outbound, nil).OnOutboundRawStream(ctx, source)
			require.NoError(t, err)
			defer pipelineReader.Close()
			rawReader := &passThroughChannelStream{ctx: ctx, ch: state.RawStreamCh, errRef: state.RawStreamErrRef}
			require.True(t, pipelineReader.Next())
			require.Same(t, tc.event, pipelineReader.Current())
			require.False(t, pipelineReader.Next())
			require.False(t, rawReader.Next())
			require.Error(t, pipelineReader.Err())
			require.Same(t, pipelineReader.Err(), rawReader.Err())
			require.True(t, pipeline.IsUpstreamError(rawReader.Err()))
			var cause *httpclient.Error
			require.ErrorAs(t, rawReader.Err(), &cause)
			require.Equal(t, tc.event.Data, cause.Body)
			require.NoError(t, source.Err())
		})
	}
}

func TestPassThroughResponsesStream_RealDecoderKeepsRawFailure(t *testing.T) {
	ctx := context.Background()
	format := llm.APIFormatOpenAIResponse
	provider, err := responsestransformer.NewOutboundTransformer("https://fixture.invalid/v1", "fixture-key")
	require.NoError(t, err)
	channel := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "fixture", Settings: &objects.ChannelSettings{PassThroughBody: lo.ToPtr(true)}}}
	state := &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: channel}, OriginalRequestStream: lo.ToPtr(true),
		LlmRequest:         &llm.Request{APIFormat: format, Stream: lo.ToPtr(true)},
		RawProviderRequest: &httpclient.Request{APIFormat: format.String()},
	}
	outbound := &PersistentOutboundTransformer{wrapped: provider, state: state}
	content := &httpclient.StreamEvent{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","delta":"partial"}`)}
	failure := &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"original provider diagnostic"}}}`)}
	source := testHTTPStream([]*httpclient.StreamEvent{content, failure, {Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"false-success","status":"completed"}}`)}})
	pipelineReader, err := captureRawProviderStream(outbound, nil).OnOutboundRawStream(ctx, source)
	require.NoError(t, err)
	decoded, err := outbound.TransformStream(ctx, state.RawProviderRequest, pipelineReader)
	require.NoError(t, err)
	encoded, err := responsestransformer.NewInboundTransformer().TransformStream(ctx, decoded)
	require.NoError(t, err)
	rawReader, err := applyPassThroughStream(outbound, nil).OnInboundRawStream(ctx, encoded)
	require.NoError(t, err)
	defer rawReader.Close()
	var delivered []*httpclient.StreamEvent
	for rawReader.Next() {
		delivered = append(delivered, rawReader.Current())
	}
	require.Equal(t, []*httpclient.StreamEvent{content}, delivered, "only the safe prefix is client output; failure belongs to Err")
	var providerFailure *llm.ResponseError
	require.True(t, pipeline.IsUpstreamError(rawReader.Err()))
	require.ErrorAs(t, rawReader.Err(), &providerFailure)
	require.Equal(t, "original provider diagnostic", providerFailure.Detail.Message)
	require.NoError(t, rawReader.Close())
	require.False(t, state.StreamCompleted)
}

func TestCaptureRawProviderResponse_ProtocolFailureKeepsWireCause(t *testing.T) {
	cases := []struct {
		format llm.APIFormat
		body   string
	}{
		{llm.APIFormatOpenAIChatCompletion, `{"error":{"code":"server_error","message":"provider failed"}}`},
		{llm.APIFormatAnthropicMessage, `{"type":"error","error":{"type":"api_error","message":"provider failed"}}`},
		{llm.APIFormatGeminiContents, `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"candidatesTokenCount":3}}`},
		{llm.APIFormatOpenAIResponse, `{"status":"failed","error":{"code":"server_error","message":"provider failed"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.format.String(), func(t *testing.T) {
			state := &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{PassThroughBody: lo.ToPtr(true)}}}},
				LlmRequest:       &llm.Request{APIFormat: tc.format}, RawProviderRequest: &httpclient.Request{APIFormat: tc.format.String()},
			}
			outbound := &PersistentOutboundTransformer{wrapped: &passthroughOutbound{format: tc.format}, state: state}
			raw := &httpclient.Response{StatusCode: http.StatusOK, Headers: http.Header{"Retry-After": {"9"}}, Body: []byte(tc.body)}
			result, err := captureRawProviderResponse(outbound, nil).OnOutboundRawResponse(context.Background(), raw)
			require.Nil(t, result)
			require.True(t, pipeline.IsUpstreamError(err))
			require.True(t, holdableFailure(err))
			require.True(t, groupFailoverProviderFailure(t.Context(), err))
			require.True(t, quietGenerationFailure(t.Context(), err))
			var failure *llm.ResponseError
			require.ErrorAs(t, err, &failure)
			var cause *httpclient.Error
			require.ErrorAs(t, err, &cause)
			require.Equal(t, raw.StatusCode, cause.StatusCode)
			require.Equal(t, raw.Headers, cause.Headers)
			require.Equal(t, raw.Body, cause.Body)
			require.Nil(t, state.RawProviderResponse)
			raw.StatusCode = http.StatusForbidden
			result, err = captureRawProviderResponse(outbound, nil).OnOutboundRawResponse(context.Background(), raw)
			require.NoError(t, err, "actual non-2xx transport handling belongs to the existing pipeline")
			require.Same(t, raw, result)
		})
	}
}

func TestPassThroughStream_PreReadOver64NonContentEventsDoesNotDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const metadataFrames = 150
	rawEvents := make([]*httpclient.StreamEvent, 0, metadataFrames+2)
	for range metadataFrames {
		rawEvents = append(rawEvents, &httpclient.StreamEvent{
			Data: json.RawMessage(`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{}}]}`),
		})
	}
	rawEvents = append(rawEvents,
		&httpclient.StreamEvent{Data: json.RawMessage(`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"stop"}]}`)},
		&httpclient.StreamEvent{Data: json.RawMessage(`[DONE]`)},
	)

	format := llm.APIFormatOpenAIChatCompletion
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "pt-deadlock", Settings: &objects.ChannelSettings{PassThroughBody: lo.ToPtr(true)}}}
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: ch},
		OriginalRequestStream: lo.ToPtr(true),
		LlmRequest:            &llm.Request{APIFormat: format, Stream: lo.ToPtr(true)},
		RawProviderRequest:    &httpclient.Request{APIFormat: format.String()},
	}
	provider, err := openai.NewOutboundTransformer("https://fixture.invalid/v1", "fixture")
	require.NoError(t, err)
	outbound := &PersistentOutboundTransformer{wrapped: provider, state: state}

	pipelineReader, err := captureRawProviderStream(outbound, nil).OnOutboundRawStream(ctx, testHTTPStream(rawEvents))
	require.NoError(t, err)

	decoded, err := provider.TransformStream(ctx, state.RawProviderRequest, pipelineReader)
	require.NoError(t, err)

	// Simulate preReadLlmStream reading all 150 metadata frames + 1 content frame
	// BEFORE applyPassThroughStream starts consuming state.RawStreamCh.
	var preRead []*llm.Response
	for decoded.Next() {
		ev := decoded.Current()
		preRead = append(preRead, ev)
		if pipeline.HasResponseContent(ev) {
			break
		}
	}
	require.NoError(t, decoded.Err())
	require.Len(t, preRead, metadataFrames+1)

	replayed := streams.PrependStream(decoded, preRead...)
	encoded, err := openai.NewInboundTransformer().TransformStream(ctx, replayed)
	require.NoError(t, err)

	rawReader, err := applyPassThroughStream(outbound, nil).OnInboundRawStream(ctx, encoded)
	require.NoError(t, err)
	defer rawReader.Close()

	var delivered []*httpclient.StreamEvent
	for rawReader.Next() {
		delivered = append(delivered, rawReader.Current())
	}
	require.NoError(t, rawReader.Err())
	require.Len(t, delivered, len(rawEvents))
	require.Equal(t, rawEvents, delivered)
}

func processPassThroughChatStream(t *testing.T, executor pipeline.Executor) (*pipeline.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	provider, err := openai.NewOutboundTransformer("https://fixture.invalid/v1", "fixture")
	require.NoError(t, err)
	channel := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{PassThroughBody: lo.ToPtr(true)}}}
	state := &PersistenceState{
		CurrentCandidate:      &ChannelModelsCandidate{Channel: channel},
		OriginalRequestStream: lo.ToPtr(true),
		LlmRequest:            &llm.Request{APIFormat: provider.APIFormat(), Stream: lo.ToPtr(true)},
		RawProviderRequest:    &httpclient.Request{APIFormat: provider.APIFormat().String()},
	}
	outbound := &PersistentOutboundTransformer{wrapped: provider, state: state}
	pipe := pipeline.NewFactory(executor).Pipeline(openai.NewInboundTransformer(), provider,
		pipeline.WithErrorInterception(), pipeline.WithMiddlewares(
			applyPassThroughStream(outbound, nil), captureRawProviderStream(outbound, nil)))
	return pipe.Process(ctx, buildTestRequest("fixture", "hello", true))
}

func TestPassThroughStream_FilteredPreCommitLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		frames  int
		padding int
	}{
		{"events", 2 * passThroughRawMaxBufferedEvents, 0},
		{"bytes", 512, 32 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Chat's NoNil consumes these without returning even one LLM event.
				filtered := &httpclient.StreamEvent{Data: []byte(`{"choices":[],"meta":"` + strings.Repeat("x", tc.padding) + `"}`)}
				events := make([]*httpclient.StreamEvent, tc.frames)
				for i := range events {
					events[i] = filtered
				}
				source := &sliceEventStream{events: events}
				executor := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
					return source, nil
				}}
				result, err := processPassThroughChatStream(t, executor)
				require.ErrorIs(t, err, pipeline.ErrPreCommitBufferExceeded)
				require.Nil(t, result)
				require.True(t, source.closed)
				require.Less(t, source.index, tc.frames, "stop the producer without waiting for EOF")
			})
		})
	}
}

func TestPassThroughStream_ClaimedFIFOAndLateFailure(t *testing.T) {
	// Exactly the allowed prelude, then content, then enough frames to put
	// the relay under backpressure while the client is not reading.
	prefix := make([]*httpclient.StreamEvent, 2*passThroughRawMaxBufferedEvents+1)
	for i := range prefix {
		prefix[i] = &httpclient.StreamEvent{Data: []byte(`{"choices":[]}`)}
	}
	prefix[passThroughRawMaxBufferedEvents].Data = []byte(`{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"accepted"}}]}`)
	body := []byte(`{"error":{"code":"server_error","message":"late provider failure"}}`)
	for _, tc := range []struct {
		name   string
		events []*httpclient.StreamEvent
		err    error
	}{
		{"frame", append(prefix, &httpclient.StreamEvent{Data: body}, &llm.DoneStreamEvent), nil},
		{"iterator", prefix, &llm.ResponseError{StatusCode: http.StatusBadGateway, Detail: llm.ErrorDetail{Message: "late provider failure"}, Cause: &httpclient.Error{StatusCode: http.StatusOK, Body: body}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				result, err := processPassThroughChatStream(t, &mockExecutorWithErrorStream{events: tc.events, streamErr: tc.err})
				require.NoError(t, err)
				raw := result.EventStream
				defer raw.Close()
				synctest.Wait() // producer blocked behind the slow client
				for i, want := range prefix {
					require.True(t, raw.Next())
					require.Same(t, want, raw.Current())
					if i == passThroughRawMaxBufferedEvents {
						synctest.Wait() // decoder has failed with a safe suffix still queued
					}
				}
				require.False(t, raw.Next(), "neither the failure nor a synthetic terminal is output")
				err = raw.Err()
				require.True(t, pipeline.IsUpstreamError(err))
				var failure *llm.ResponseError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, "late provider failure", failure.Detail.Message)
				var cause *httpclient.Error
				require.ErrorAs(t, err, &cause)
				require.Equal(t, body, cause.Body)
			})
		})
	}
}

func TestRawStreamFailureIgnoresModelContentAndOtherFormats(t *testing.T) {
	body := []byte(`{"choices":[{"delta":{"content":"provider quota exceeded","tool_calls":[{"function":{"arguments":"{\"error\":\"provider failed\"}"}}]}}],"candidates":[{"content":{"parts":[{"text":"Gemini generation ended: OTHER"}]},"finishReason":"STOP"}],"output":[{"type":"message","content":[{"type":"output_text","text":"provider failed"}]}],"status":"completed"}`)
	for _, format := range []llm.APIFormat{llm.APIFormatOpenAIChatCompletion, llm.APIFormatAnthropicMessage, llm.APIFormatGeminiContents, llm.APIFormatOpenAIResponse} {
		require.Nil(t, detectRawStreamFailure(&httpclient.StreamEvent{Data: body}, format))
	}
	require.Nil(t, detectRawStreamFailure(&httpclient.StreamEvent{Type: "error", Data: []byte(`{"error":{"message":"not a generation response"}}`)}, llm.APIFormatOpenAISpeech))
}
