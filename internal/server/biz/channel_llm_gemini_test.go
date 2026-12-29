package biz

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	geminitransformer "github.com/looplj/axonhub/llm/transformer/gemini"
)

func TestGeminiChannel_BuildChannelWithOutbounds(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := authz.WithTestBypass(context.Background())

	entChannel := client.Channel.Create().
		SetName("Gemini Multi Endpoint Channel").
		SetType(channel.TypeGemini).
		SetBaseURL("https://generativelanguage.googleapis.com").
		SetCredentials(objects.ChannelCredentials{APIKey: "test-key"}).
		SetSupportedModels([]string{"gemini-2.5-pro"}).
		SetDefaultTestModel("gemini-2.5-pro").
		SaveX(ctx)

	channelSvc := NewChannelServiceForTest(client)

	built, err := channelSvc.buildChannelWithOutbounds(entChannel)
	require.NoError(t, err)
	require.NotNil(t, built)
	require.NotNil(t, built.Outbound)
	require.Len(t, built.Outbounds, 2)

	require.Equal(t, llm.APIFormatGeminiContents, built.Outbound.APIFormat())

	embeddingOutbound, err := BuildOutboundByAPIFormat(built, llm.APIFormatGeminiEmbedding.String())
	require.NoError(t, err)
	require.NotNil(t, embeddingOutbound)
	_, ok := embeddingOutbound.(*geminitransformer.OutboundTransformer)
	require.True(t, ok)
}

// These fixtures exercise the exact cached/per-key-test constructors without
// making an HTTP request or requiring an OMP client profile.
func TestGeminiChannel_ToolCallCompatibilitySelectedSnapshot(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:gemini_compatibility?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	svc := NewChannelServiceForTest(client)
	t.Cleanup(svc.Stop)
	for _, channelType := range []channel.Type{channel.TypeGemini, channel.TypeGeminiVertex, channel.TypeZenmuxGemini, channel.TypeOpenai} {
		t.Run(string(channelType), func(t *testing.T) {
			// Construct ON before OFF to catch settings leaking to the next candidate.
			for _, enabled := range []bool{true, false} {
				entity := &ent.Channel{
					ID: 1, Name: "fixture", Type: channelType, BaseURL: "https://fixture.invalid",
					Credentials: objects.ChannelCredentials{APIKey: "fixture-key"},
					Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{
						Config: objects.ChannelEgressConfig{GeminiToolCallCompatibility: enabled},
					}},
				}
				if channelType == channel.TypeOpenai {
					entity.Endpoints = []objects.ChannelEndpoint{{APIFormat: llm.APIFormatGeminiContents.String()}}
				}
				built, err := svc.buildChannelWithOutbounds(entity)
				require.NoError(t, err)
				out, err := BuildOutboundByAPIFormat(built, llm.APIFormatGeminiContents.String())
				require.NoError(t, err)
				assertGeminiToolFragmentCompatibility(t, out, enabled)
				if embedding := built.Outbounds[llm.APIFormatGeminiEmbedding.String()]; embedding != nil {
					response, err := embedding.TransformResponse(context.Background(), &httpclient.Response{
						StatusCode: 200, Body: []byte(`{"embedding":{"values":[0.1,0.2]}}`),
						Request: &httpclient.Request{APIFormat: llm.APIFormatGeminiEmbedding.String(), RequestType: llm.RequestTypeEmbedding.String()},
					})
					require.NoError(t, err)
					require.Equal(t, llm.RequestTypeEmbedding, response.RequestType)
					require.Len(t, response.Embedding.Data, 1)
				}
				// Monitor/channel-key probes reconstruct the current channel with an
				// explicit credential; the option must follow that snapshot too.
				probe, err := svc.buildChannelWithOutbounds(entity, "probe-key")
				require.NoError(t, err)
				assertGeminiToolFragmentCompatibility(t, probe.Outbounds[llm.APIFormatGeminiContents.String()], enabled)
				if channelType == channel.TypeOpenai {
					response, err := built.Outbound.TransformResponse(context.Background(), &httpclient.Response{
						StatusCode: 200,
						Body: []byte(`{"id":"chat-fixture","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`),
					})
					require.NoError(t, err)
					require.Equal(t, "{}", response.Choices[0].Message.ToolCalls[0].Function.Arguments, "OpenAI output must not be repaired")
				}
			}
		})
	}
	legacy, err := svc.buildChannelWithOutbounds(&ent.Channel{
		ID: 2, Name: "legacy", Type: channel.TypeGemini, BaseURL: "https://fixture.invalid",
		Credentials: objects.ChannelCredentials{APIKey: "legacy-key"},
	})
	require.NoError(t, err)
	assertGeminiToolFragmentCompatibility(t, legacy.Outbound, false)
}

func TestGeminiChannel_ToolCallCompatibilityOtherProtocolsUnchanged(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:gemini_other_protocols?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	svc := NewChannelServiceForTest(client)
	t.Cleanup(svc.Stop)
	for _, channelType := range []channel.Type{channel.TypeOpenai, channel.TypeGeminiOpenai, channel.TypeAnthropic} {
		var baseline *llm.Response
		for _, enabled := range []bool{false, true} {
			built, err := svc.buildChannelWithOutbounds(&ent.Channel{
				ID: 1, Name: "other protocol", Type: channelType, BaseURL: "https://fixture.invalid",
				Credentials: objects.ChannelCredentials{APIKey: "fixture-key"},
				Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{GeminiToolCallCompatibility: enabled}}},
			})
			require.NoError(t, err)
			body := `{"id":"fixture","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
			if channelType == channel.TypeAnthropic {
				body = `{"id":"fixture","type":"message","role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"lookup","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
			}
			response, err := built.Outbound.TransformResponse(context.Background(), &httpclient.Response{StatusCode: 200, Body: []byte(body)})
			require.NoError(t, err)
			if !enabled {
				baseline = response
			} else {
				require.Equal(t, baseline.Choices, response.Choices, string(channelType))
				require.Equal(t, baseline.Usage, response.Usage, string(channelType))
			}
		}
	}
}

func assertGeminiToolFragmentCompatibility(t *testing.T, out transformer.Outbound, enabled bool) {
	t.Helper()
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"responseId":"fixture","candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"lookup"}}]}}]}`)},
		{Data: []byte(`{"responseId":"fixture","candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"call-1","args":{"q":"value"}}}]},"finishReason":"STOP"}]}`)},
	}
	stream, err := out.TransformStream(context.Background(), nil, streams.SliceStream(events))
	require.NoError(t, err)
	defer stream.Close()
	var calls []llm.ToolCall
	for stream.Next() {
		response := stream.Current()
		if response == nil { continue }
		for _, choice := range response.Choices {
			if choice.Delta != nil { calls = append(calls, choice.Delta.ToolCalls...) }
		}
	}
	require.NoError(t, stream.Err())
	if enabled {
		require.Len(t, calls, 1)
		require.Equal(t, "lookup", calls[0].Function.Name)
		require.JSONEq(t, `{"q":"value"}`, calls[0].Function.Arguments)
	} else {
		require.Len(t, calls, 2)
		require.Equal(t, "lookup", calls[0].Function.Name)
		require.NotContains(t, calls[0].Function.Arguments, "value")
		require.Empty(t, calls[1].Function.Name)
	}
}
