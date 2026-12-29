package gemini

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

// TransformStream transforms the unified stream response format to Gemini HTTP response stream.
// Gemini's stream format is a stream of GenerateContentResponse.
func (t *InboundTransformer) TransformStream(
	ctx context.Context,
	llmStream streams.Stream[*llm.Response],
) (streams.Stream[*httpclient.StreamEvent], error) {
	return &geminiInboundStream{
		ctx:                          ctx,
		source:                       llmStream,
		tools:                        pipeline.GeminiStreamToolsFromContext(ctx),
		pendingReasoningSignatureByC: make(map[int]*string),
	}, nil
}

// geminiInboundStream is a stateful transformer that aggregates tool call deltas.
// Gemini clients expect each streamed functionCall part to contain a complete args object,
// but OpenAI/Anthropic-compatible streams may send partial tool call deltas.
//
//nolint:containedctx // Checked.
type geminiInboundStream struct {
	ctx    context.Context
	source streams.Stream[*llm.Response]

	current *httpclient.StreamEvent
	err     error

	tools *pipeline.GeminiStreamTools
	// choiceIndex -> last seen reasoning signature delta (may arrive as a standalone chunk)
	pendingReasoningSignatureByC map[int]*string
}

func (s *geminiInboundStream) Next() bool {
	if s.err != nil {
		return false
	}

	for s.source.Next() {
		chunk := s.source.Current()

		event, err := s.transformChunk(chunk)
		if err != nil {
			s.err = err
			return false
		}

		if event == nil {
			continue
		}

		s.current = event

		return true
	}

	if err := s.source.Err(); err != nil {
		s.err = err
	}

	return false
}

func (s *geminiInboundStream) Current() *httpclient.StreamEvent {
	return s.current
}

func (s *geminiInboundStream) Err() error {
	if s.err != nil {
		return s.err
	}

	return s.source.Err()
}

func (s *geminiInboundStream) Close() error {
	return s.source.Close()
}

//nolint:maintidx // Chunk transformation is inherently complex.
func (s *geminiInboundStream) transformChunk(chunk *llm.Response) (*httpclient.StreamEvent, error) {
	if chunk == nil {
		return nil, nil
	}

	// Handle [DONE] marker
	if chunk.Object == "[DONE]" {
		return nil, nil
	}

	// Fast-path: no choices
	if len(chunk.Choices) == 0 {
		return (&InboundTransformer{}).TransformStreamChunk(s.ctx, chunk)
	}

	out := &llm.Response{
		ID:                chunk.ID,
		Object:            chunk.Object,
		Created:           chunk.Created,
		Model:             chunk.Model,
		SystemFingerprint: chunk.SystemFingerprint,
		ServiceTier:       chunk.ServiceTier,
		Usage:             chunk.Usage,
		Error:             chunk.Error,
		RequestType:       chunk.RequestType,
		TransformerMetadata: func() map[string]any {
			if chunk.TransformerMetadata == nil {
				return nil
			}

			return maps.Clone(chunk.TransformerMetadata)
		}(),
		Choices: make([]llm.Choice, 0, len(chunk.Choices)),
	}

	emitAny := false

	for _, choice := range chunk.Choices {
		outChoice := llm.Choice{
			Index:        choice.Index,
			FinishReason: choice.FinishReason,
			Logprobs:     choice.Logprobs,
			TransformerMetadata: func() map[string]any {
				if choice.TransformerMetadata == nil {
					return nil
				}

				return maps.Clone(choice.TransformerMetadata)
			}(),
		}

		completed := s.tools.Collect(choice)
		srcMsg := choice.Delta
		targetIsDelta := true

		if srcMsg == nil {
			srcMsg = choice.Message
			targetIsDelta = false
		}

		if srcMsg == nil {
			if choice.FinishReason == nil {
				out.Choices = append(out.Choices, outChoice)
				continue
			}
			// Some providers omit delta entirely on the tool_calls finish.
			srcMsg = &llm.Message{}
			targetIsDelta = true
		}

		// Only completed tools are sent to Gemini.
		dstMsg := *srcMsg

		choiceIndex := choice.Index
		if s.pendingReasoningSignatureByC == nil {
			s.pendingReasoningSignatureByC = make(map[int]*string)
		}
		// Buffer a signature-only delta for later: Anthropic streaming may deliver signature
		// in a standalone chunk (signature_delta) before/after tool call chunks.
		if dstMsg.ReasoningSignature != nil && *dstMsg.ReasoningSignature != "" {
			s.pendingReasoningSignatureByC[choiceIndex] = dstMsg.ReasoningSignature
		} else if pending := s.pendingReasoningSignatureByC[choiceIndex]; pending != nil && *pending != "" {
			// Carry the pending signature forward so conversion can attach it to a Gemini part.
			dstMsg.ReasoningSignature = pending
		}

		dstMsg.ToolCalls = completed

		if targetIsDelta {
			outChoice.Delta = &dstMsg
		} else {
			outChoice.Message = &dstMsg
		}

		// Emit if there is any non-tool content, any flushed tool call, or a finish reason.
		if pipeline.HasGeminiStreamContent(&dstMsg) || len(completed) > 0 || outChoice.FinishReason != nil {
			emitAny = true
			// Once we've emitted a chunk that can carry the signature, clear the pending buffer.
			// This avoids re-attaching the same signature onto subsequent chunks.
			if dstMsg.ReasoningSignature != nil && *dstMsg.ReasoningSignature != "" {
				delete(s.pendingReasoningSignatureByC, choiceIndex)
			}
		}

		out.Choices = append(out.Choices, outChoice)
	}

	if !emitAny {
		return nil, nil
	}

	geminiResp := convertLLMToGeminiResponse(out, true)

	eventData, err := json.Marshal(geminiResp)
	if err != nil {
		return nil, err
	}

	return &httpclient.StreamEvent{Data: eventData}, nil
}

// TransformStreamChunk transforms a single unified Response chunk to Gemini StreamEvent.
func (t *InboundTransformer) TransformStreamChunk(
	ctx context.Context,
	chatResp *llm.Response,
) (*httpclient.StreamEvent, error) {
	if chatResp == nil {
		return nil, nil
	}

	// Handle [DONE] marker
	if chatResp.Object == "[DONE]" {
		// Gemini doesn't use [DONE] marker, but we can return an nil to signal the end of the stream.
		//nolint:nilnil // Checked.
		return nil, nil
	}

	// Convert to Gemini response format (streaming)
	geminiResp := convertLLMToGeminiResponse(chatResp, true)

	eventData, err := json.Marshal(geminiResp)
	if err != nil {
		return nil, err
	}

	return &httpclient.StreamEvent{
		Data: eventData,
	}, nil
}

// AggregateStreamChunks aggregates streaming chunks into a complete response body in Gemini format.
func (t *InboundTransformer) AggregateStreamChunks(
	ctx context.Context,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return AggregateStreamChunks(ctx, chunks)
}
