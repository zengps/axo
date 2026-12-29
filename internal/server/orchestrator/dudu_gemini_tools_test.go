package orchestrator

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	geminioai "github.com/looplj/axonhub/llm/transformer/gemini/openai"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func TestDuduToolContinuityGate(t *testing.T) {
	ctx := context.Background()
	out, err := geminioai.NewOutboundTransformer("https://station.invalid/v1#", "fixture-channel-key")
	require.NoError(t, err)
	ch := &biz.Channel{Channel: &ent.Channel{Type: channel.TypeGeminiOpenai, ID: 31}, Outbound: out}
	key := &ent.APIKey{ID: 32, ProjectID: 33, Type: apikey.TypeUser}
	p := &PersistentOutboundTransformer{wrapped: out, state: &PersistenceState{APIKey: key, CurrentCandidate: &ChannelModelsCandidate{Channel: ch}}}
	client := openai.NewInboundTransformer()
	req, err := client.TransformRequest(ctx, &httpclient.Request{
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body: []byte(`{"model":"gemini-3-pro-preview","messages":[{"role":"user","content":"Compare temperatures"}],"tools":[{"type":"function","function":{"name":"weather"}}]}`),
	})
	require.NoError(t, err)
	ch.Settings = &objects.ChannelSettings{PassThroughBody: new(true)}
	p.state.LlmRequest = req
	check := func(wantPassThrough bool) {
		t.Helper()
		wire, err := p.transformDuduToolRequest(ctx, req)
		require.NoError(t, err)
		p.state.RawProviderRequest = wire
		require.Equal(t, wantPassThrough, p.isPassThroughEnabled(ctx, nil))
		final, err := finalizeTransportRequest(p).OnOutboundRawRequest(ctx, wire)
		require.NoError(t, err)
		require.Same(t, wire, final)
		if !wantPassThrough {
			wire.Auth.APIKey = "override-different-from-provider-selection"
			_, err = finalizeTransportRequest(p).OnOutboundRawRequest(ctx, wire)
			require.ErrorIs(t, err, geminioai.ErrToolSignatureHistory)
		}
	}
	check(true)
	ch.Tags = []string{duduToolContinuityTag}
	check(false)
	for _, format := range []llm.APIFormat{llm.APIFormatOpenAIResponse, llm.APIFormatAnthropicMessage} {
		req.APIFormat = format
		wire, err := p.transformDuduToolRequest(ctx, req)
		require.NoError(t, err)
		require.False(t, p.duduToolPassThroughAllowed(wire))
	}
	req.APIFormat = llm.APIFormatOpenAIChatCompletion
	key.Type = apikey.TypeNoauth
	check(true)
	key.Type = apikey.TypeUser
	p.state.APIKey = nil
	check(true)
	p.state.APIKey = key
	ch.Type = channel.TypeOpenai
	check(true)
	req.Messages = []llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_axodudu_unavailable"}}}}
	wire, err := p.transformDuduToolRequest(ctx, req)
	require.Nil(t, wire)
	require.ErrorIs(t, err, geminioai.ErrToolSignatureHistory)
}
