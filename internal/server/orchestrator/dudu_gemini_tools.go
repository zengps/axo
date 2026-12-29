package orchestrator

import (
	"context"
	"slices"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	geminioai "github.com/looplj/axonhub/llm/transformer/gemini/openai"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const duduToolContinuityTag = "gemini-tool-continuity"

func (p *PersistentOutboundTransformer) transformDuduToolRequest(ctx context.Context, req *llm.Request) (*httpclient.Request, error) {
	ch := p.GetCurrentChannel()
	_, geminiChat := p.wrapped.(*geminioai.OutboundTransformer)
	if ch != nil && ch.Channel != nil && ch.Type == channel.TypeGeminiOpenai && geminiChat &&
		req != nil && duduToolClientFormat(req.APIFormat) && slices.Contains(ch.Tags, duduToolContinuityTag) {
		key := p.state.APIKey
		if key != nil && key.Type != apikey.TypeNoauth && ch.ID > 0 && key.ProjectID > 0 && key.ID > 0 {
			ctx = geminioai.WithToolSignatureScope(ctx, ch.ID, key.ProjectID, key.ID)
			// The generic Responses session store may invent a per-request ID
			// for stateless input. Use only a stable client trace for continuity.
			if req.APIFormat == llm.APIFormatOpenAIResponse && !shared.IsResponsesWebSocket(ctx) {
				session := ""
				if trace, ok := contexts.GetTrace(ctx); ok && trace != nil {
					session = trace.TraceID
				}
				ctx = geminioai.WithToolSignatureSession(ctx, session)
			}
			return p.wrapped.TransformRequest(ctx, req)
		}
	}
	// Never present an AXO-issued reference as a provider's tool-call ID, even
	// if the next request selected a different channel or the tag was removed.
	if geminioai.HasToolSignatureReference(req) {
		return nil, geminioai.ErrToolSignatureHistory
	}
	return p.wrapped.TransformRequest(ctx, req)
}

func duduToolClientFormat(format llm.APIFormat) bool {
	return format == llm.APIFormatOpenAIChatCompletion || format == llm.APIFormatOpenAIResponse || format == llm.APIFormatAnthropicMessage
}

func (p *PersistentOutboundTransformer) duduToolPassThroughAllowed(req *httpclient.Request) bool {
	out, ok := p.wrapped.(*geminioai.OutboundTransformer)
	return !ok || out.AllowPassThroughBody(nil, nil, req)
}

func (p *PersistentOutboundTransformer) validateDuduToolRequest(req *httpclient.Request) error {
	if out, ok := p.wrapped.(*geminioai.OutboundTransformer); ok {
		return out.ValidateToolSignatureTransport(req)
	}
	return nil
}
