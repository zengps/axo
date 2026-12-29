package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// streamState tracks state across streaming events.
type streamState struct {
	toolCallIndex    int
	responseID       string
	toolState        *geminiToolCallState
	emittedToolCalls map[int]bool
}

// TransformStream transforms the HTTP stream response to the unified response format.
// Gemini's stream is a stream of GenerateContentResponse.
func (t *OutboundTransformer) TransformStream(
	ctx context.Context,
	req *httpclient.Request,
	stream streams.Stream[*httpclient.StreamEvent],
) (streams.Stream[*llm.Response], error) {
	// Track tool call index and optional compatibility state across stream events.
	state := &streamState{}
	if t.config.ToolCallCompatibility {
		state.toolState = newGeminiToolCallState()
	}
	return shared.CompleteStream(streams.MapErr(stream, func(event *httpclient.StreamEvent) (*llm.Response, error) {
		return t.transformStreamChunkWithState(event, state)
	})), nil
}

// TransformStreamChunk transforms a single Gemini streaming chunk to unified Response.
// Note: This method does not track tool call index across events. Use TransformStream for proper streaming.
func (t *OutboundTransformer) TransformStreamChunk(
	ctx context.Context,
	event *httpclient.StreamEvent,
) (*llm.Response, error) {
	state := &streamState{}
	if t.config.ToolCallCompatibility {
		state.toolState = newGeminiToolCallState()
	}
	return t.transformStreamChunkWithState(event, state)
}

// transformStreamChunkWithState transforms a single Gemini streaming chunk with state tracking.
func (t *OutboundTransformer) transformStreamChunkWithState(
	event *httpclient.StreamEvent,
	state *streamState,
) (*llm.Response, error) {
	if event != nil {
		if failure := shared.DetectErrorEnvelope(event.Data, event.Type); failure != nil {
			return nil, failure
		}
	}
	if event == nil || len(event.Data) == 0 {
		return nil, nil
	}

	// A transport marker is not Gemini's semantic finish. Preserve pending-call
	// validation, but require a candidate finish before stream completion.
	if string(event.Data) == "[DONE]" {
		if err := state.toolState.finish(); err != nil {
			return nil, err
		}
		return nil, nil
	}

	// Parse the Gemini response chunk
	var resp GenerateContentResponse
	if err := json.Unmarshal(event.Data, &resp); err != nil {
		if state.toolState != nil {
			return nil, fmt.Errorf("gemini tool call compatibility received invalid response JSON")
		}
		return nil, err
	}
	if failure := detectFailedGeneration(&resp, event.Data); failure != nil {
		return nil, failure
	}

	// Gemini does not guarantee responseId in every streaming chunk. Keep one
	// stable ID for the whole stream so downstream clients can correlate chunks.
	if state.responseID == "" {
		state.responseID = resp.ResponseID
		if state.responseID == "" {
			state.responseID = "chatcmpl-" + uuid.NewString()
		}
	}
	resp.ResponseID = state.responseID

	// Convert to unified response format (streaming) with tool call index tracking.
	llmResp, nextIndex, err := convertGeminiToLLMResponseWithToolState(&resp, true, state.toolCallIndex, state.toolState)
	if err != nil {
		return nil, err
	}
	state.toolCallIndex = nextIndex

	// Remember only complete calls in a successfully converted frame. In
	// particular, buffered compatibility fragments (or a failed frame) must not
	// affect a later finish. Native conversion serializes args as an object or null.
	for i := range llmResp.Choices {
		choice := &llmResp.Choices[i]
		if choice.Delta != nil && !state.emittedToolCalls[choice.Index] {
			for _, call := range choice.Delta.ToolCalls {
				if call.Function.Name != "" && strings.HasPrefix(call.Function.Arguments, "{") {
					if state.emittedToolCalls == nil {
						state.emittedToolCalls = make(map[int]bool)
					}
					state.emittedToolCalls[choice.Index] = true
					break
				}
			}
		}
		// KEEP length, refusal and every other upstream terminal reason. Only a
		// real STOP may become tool_calls, including a separate finish-only frame.
		if resp.Candidates[i].FinishReason == "STOP" {
			*choice.FinishReason = "stop"
			if state.emittedToolCalls[choice.Index] {
				*choice.FinishReason = "tool_calls"
			}
		}
	}

	return llmResp, nil
}

// AggregateStreamChunks aggregates Gemini streaming response chunks into a complete response.
func (t *OutboundTransformer) AggregateStreamChunks(
	ctx context.Context, _ *httpclient.Request,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return aggregateStreamChunks(ctx, chunks, t.config.ToolCallCompatibility)
}
