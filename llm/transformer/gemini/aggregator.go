package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// candidateAggregator is a helper struct to aggregate data for each candidate.
type candidateAggregator struct {
	index             int64
	textParts         strings.Builder
	reasoningContent  strings.Builder
	toolCalls         map[int]*llm.ToolCall
	inlineDataParts   []*Blob
	finishReason      string
	groundingMetadata *GroundingMetadata
}

// AggregateStreamChunks aggregates Gemini streaming response chunks into a complete response.
// The output is always in Gemini format.
func AggregateStreamChunks(
	ctx context.Context,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return aggregateStreamChunks(ctx, chunks, false)
}

func aggregateStreamChunks(ctx context.Context, chunks []*httpclient.StreamEvent, compatibility bool) ([]byte, llm.ResponseMeta, error) {
	if len(chunks) == 0 {
		data, err := json.Marshal(&GenerateContentResponse{})
		return data, llm.ResponseMeta{Empty: true}, err
	}

	var (
		lastResp      *GenerateContentResponse
		usage         *UsageMetadata
		responseID    string
		modelVersion  string
		candidateAggs = make(map[int64]*candidateAggregator)
	)
	var toolState *geminiToolCallState
	if compatibility {
		toolState = newGeminiToolCallState()
	}

	for _, chunk := range chunks {
		if chunk != nil {
			if failure := shared.DetectErrorEnvelope(chunk.Data, chunk.Type); failure != nil {
				return nil, llm.ResponseMeta{}, failure
			}
		}
		// Do not associate fragments across an explicit terminal marker.
		if chunk != nil && string(chunk.Data) == "[DONE]" {
			if err := toolState.finish(); err != nil {
				return nil, llm.ResponseMeta{}, err
			}
			continue
		}
		if chunk == nil || len(chunk.Data) == 0 {
			continue
		}

		var geminiResp GenerateContentResponse
		if err := json.Unmarshal(chunk.Data, &geminiResp); err != nil {
			if compatibility {
				return nil, llm.ResponseMeta{}, fmt.Errorf("gemini tool call compatibility received invalid response JSON")
			}
			continue // Skip invalid chunks
		}
		if failure := detectFailedGeneration(&geminiResp, chunk.Data); failure != nil {
			return nil, llm.ResponseMeta{}, failure
		}

		// Capture response ID and model version
		if responseID == "" && geminiResp.ResponseID != "" {
			responseID = geminiResp.ResponseID
		}

		if modelVersion == "" && geminiResp.ModelVersion != "" {
			modelVersion = geminiResp.ModelVersion
		}

		// Process each candidate
		for _, candidate := range geminiResp.Candidates {
			if candidate == nil {
				continue
			}

			candidateIndex := candidate.Index

			// Initialize candidate aggregator if it doesn't exist
			if _, ok := candidateAggs[candidateIndex]; !ok {
				candidateAggs[candidateIndex] = &candidateAggregator{
					index:     candidateIndex,
					toolCalls: make(map[int]*llm.ToolCall),
				}
			}

			agg := candidateAggs[candidateIndex]

			// Process content parts
			if candidate.Content != nil {
				for _, part := range candidate.Content.Parts {
					if part == nil {
						continue
					}
					if toolState != nil && toolState.pending[candidateIndex] != nil && part.FunctionCall == nil {
						return nil, llm.ResponseMeta{}, fmt.Errorf("gemini non-call part interrupts an incomplete tool call")
					}

					switch {
					case part.Text != "":
						if part.Thought {
							agg.reasoningContent.WriteString(part.Text)
						} else {
							agg.textParts.WriteString(part.Text)
						}

					case part.FunctionCall != nil:
						toolCallIndex := len(agg.toolCalls)
						if compatibility {
							tc, complete, err := convertGeminiFunctionCall(part, candidateIndex, toolState, &toolCallIndex)
							if err != nil {
								return nil, llm.ResponseMeta{}, err
							}
							if complete {
								agg.toolCalls[tc.Index] = &tc
							}
						} else {
							argsJSON, _ := json.Marshal(part.FunctionCall.Args)
							agg.toolCalls[toolCallIndex] = &llm.ToolCall{
								Index: toolCallIndex,
								ID:    part.FunctionCall.ID,
								Type:  "function",
								Function: llm.FunctionCall{
									Name:      part.FunctionCall.Name,
									Arguments: string(argsJSON),
								},
							}
							setOutboundToolCallThoughtSignature(agg.toolCalls[toolCallIndex], part.ThoughtSignature)
						}

					case part.InlineData != nil:
						agg.inlineDataParts = append(agg.inlineDataParts, part.InlineData)
					}
				}
			}

			// Capture finish reason
			if candidate.FinishReason != "" {
				if toolState != nil && toolState.pending[candidateIndex] != nil {
					return nil, llm.ResponseMeta{}, fmt.Errorf("gemini tool call is incomplete at candidate finish")
				}
				agg.finishReason = candidate.FinishReason
			}

			// Capture grounding metadata (use the last one if multiple chunks have it)
			if candidate.GroundingMetadata != nil {
				agg.groundingMetadata = candidate.GroundingMetadata
			}
		}

		// Extract usage information if present
		if geminiResp.UsageMetadata != nil {
			usage = geminiResp.UsageMetadata
		}

		lastResp = &geminiResp
	}
	if err := toolState.finish(); err != nil {
		return nil, llm.ResponseMeta{}, err
	}

	// Build the final response in Gemini format
	if lastResp == nil {
		data, err := json.Marshal(&GenerateContentResponse{})
		return data, llm.ResponseMeta{Empty: true}, err
	}

	return buildGeminiResponse(candidateAggs, responseID, modelVersion, usage, compatibility)
}

// buildGeminiResponse builds a Gemini format response from aggregated data.
func buildGeminiResponse(
	candidateAggs map[int64]*candidateAggregator,
	responseID, modelVersion string,
	usage *UsageMetadata,
	compatibility bool,
) ([]byte, llm.ResponseMeta, error) {
	candidates := make([]*Candidate, len(candidateAggs))
	empty := true

	for i := range candidates {
		agg := candidateAggs[int64(i)]
		if agg == nil {
			continue
		}

		content := &Content{
			Role: "model",
		}

		parts := make([]*Part, 0)

		// Add reasoning content (thinking) first if present
		if agg.reasoningContent.Len() > 0 {
			parts = append(parts, &Part{
				Text:    agg.reasoningContent.String(),
				Thought: true,
			})
		}

		// Add text content
		if agg.textParts.Len() > 0 {
			parts = append(parts, &Part{Text: agg.textParts.String()})
		}

		// Add tool calls
		for idx := range len(agg.toolCalls) {
			tc := agg.toolCalls[idx]

			var args map[string]any
			if tc.Function.Arguments != "" {
				_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			}

			var thoughtSignature string
			if signature := getInboundGeminiToolCallThoughtSignature(*tc); signature != nil {
				thoughtSignature = *signature
			}

			parts = append(parts, &Part{
				FunctionCall: &FunctionCall{
					ID:   tc.ID,
					Name: tc.Function.Name,
					Args: args,
				},
				ThoughtSignature: thoughtSignature,
			})
		}

		// Add inline data parts (images, etc.)
		for _, inlineData := range agg.inlineDataParts {
			parts = append(parts, &Part{
				InlineData: inlineData,
			})
		}

		content.Parts = parts

		// Determine finish reason
		finishReason := agg.finishReason
		if finishReason == "" {
			finishReason = "STOP"
		}

		// Preserve safety and other explicit non-STOP terminations.
		if len(parts) != 0 || finishReason != "STOP" {
			empty = false
		}
		candidates[i] = &Candidate{
			Index:             agg.index,
			Content:           content,
			FinishReason:      finishReason,
			GroundingMetadata: agg.groundingMetadata,
		}
	}

	// Build the final response
	response := &GenerateContentResponse{
		ResponseID:    responseID,
		ModelVersion:  modelVersion,
		Candidates:    candidates,
		UsageMetadata: usage,
	}

	data, err := marshalAggregatedGeminiResponse(response, compatibility)
	if err != nil {
		return nil, llm.ResponseMeta{}, err
	}

	var llmUsage *llm.Usage
	if usage != nil {
		llmUsage = convertToLLMUsage(usage)
	}

	return data, llm.ResponseMeta{
		ID:    responseID,
		Usage: llmUsage,
		Empty: empty,
	}, nil
}

// Only the opt-in aggregation boundary preserves explicit empty args. The
// shared FunctionCall model and default/native marshaling remain unchanged.
func marshalAggregatedGeminiResponse(response *GenerateContentResponse, compatibility bool) ([]byte, error) {
	if !compatibility {
		return json.Marshal(response)
	}
	needsEmptyArgs := false
	for _, candidate := range response.Candidates {
		if candidate == nil || candidate.Content == nil {
			continue
		}
		for _, part := range candidate.Content.Parts {
			if part.FunctionCall != nil && part.FunctionCall.Args != nil && len(part.FunctionCall.Args) == 0 {
				needsEmptyArgs = true
				break
			}
		}
	}
	if !needsEmptyArgs {
		return json.Marshal(response)
	}

	type completeCall struct {
		*FunctionCall
		Args map[string]any `json:"args"`
	}
	type completePart struct {
		*Part
		FunctionCall *completeCall `json:"functionCall,omitempty"`
	}
	type completeContent struct {
		*Content
		Parts []completePart `json:"parts,omitempty"`
	}
	type completeCandidate struct {
		*Candidate
		Content *completeContent `json:"content,omitempty"`
	}
	output := struct {
		*GenerateContentResponse
		Candidates []completeCandidate `json:"candidates,omitempty"`
	}{GenerateContentResponse: response, Candidates: make([]completeCandidate, len(response.Candidates))}
	for i, candidate := range response.Candidates {
		output.Candidates[i].Candidate = candidate
		if candidate == nil || candidate.Content == nil {
			continue
		}
		content := &completeContent{Content: candidate.Content, Parts: make([]completePart, len(candidate.Content.Parts))}
		for j, part := range candidate.Content.Parts {
			content.Parts[j].Part = part
			if part.FunctionCall != nil {
				content.Parts[j].FunctionCall = &completeCall{FunctionCall: part.FunctionCall, Args: part.FunctionCall.Args}
			}
		}
		output.Candidates[i].Content = content
	}
	return json.Marshal(output)
}
