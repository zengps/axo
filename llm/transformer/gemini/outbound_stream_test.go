package gemini

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestOutboundTransformer_TransformStreamChunk(t *testing.T) {
	transformer := &OutboundTransformer{
		config: Config{
			BaseURL:    DefaultBaseURL,
			APIVersion: DefaultAPIVersion,
		},
	}

	tests := []struct {
		name           string
		event          *httpclient.StreamEvent
		expectedResp   *llm.Response
		expectedErr    bool
		validateResult func(*testing.T, *llm.Response)
	}{
		{
			name:  "nil event returns nil",
			event: nil,
			validateResult: func(t *testing.T, resp *llm.Response) {
				require.Nil(t, resp)
			},
		},
		{
			name: "empty data returns nil",
			event: &httpclient.StreamEvent{
				Data: []byte{},
			},
			validateResult: func(t *testing.T, resp *llm.Response) {
				require.Nil(t, resp)
			},
		},
		{
			name: "bare transport marker is not semantic completion",
			event: &httpclient.StreamEvent{
				Data: []byte("[DONE]"),
			},
			validateResult: func(t *testing.T, resp *llm.Response) {
				require.Nil(t, resp)
			},
		},
		{
			name: "simple text response",
			event: &httpclient.StreamEvent{
				Data: mustMarshal(&GenerateContentResponse{
					ResponseID:   "resp-123",
					ModelVersion: "gemini-2.0-flash",
					Candidates: []*Candidate{
						{
							Index: 0,
							Content: &Content{
								Role: "model",
								Parts: []*Part{
									{Text: "Hello, world!"},
								},
							},
							FinishReason: "STOP",
						},
					},
					UsageMetadata: &UsageMetadata{
						PromptTokenCount:     10,
						CandidatesTokenCount: 5,
						TotalTokenCount:      15,
					},
				}),
			},
			validateResult: func(t *testing.T, resp *llm.Response) {
				require.NotNil(t, resp)
				require.Equal(t, "resp-123", resp.ID)
				require.Equal(t, "gemini-2.0-flash", resp.Model)
				require.Equal(t, "chat.completion.chunk", resp.Object)
				require.Len(t, resp.Choices, 1)
				require.NotNil(t, resp.Choices[0].Delta)
				require.NotNil(t, resp.Choices[0].Delta.Content.Content)
				require.Equal(t, "Hello, world!", *resp.Choices[0].Delta.Content.Content)
				require.NotNil(t, resp.Choices[0].FinishReason)
				require.Equal(t, "stop", *resp.Choices[0].FinishReason)
				require.NotNil(t, resp.Usage)
				require.Equal(t, int64(10), resp.Usage.PromptTokens)
				require.Equal(t, int64(5), resp.Usage.CompletionTokens)
			},
		},
		{
			name: "response with thinking content",
			event: &httpclient.StreamEvent{
				Data: mustMarshal(&GenerateContentResponse{
					ResponseID:   "resp-456",
					ModelVersion: "gemini-2.0-flash-thinking",
					Candidates: []*Candidate{
						{
							Index: 0,
							Content: &Content{
								Role: "model",
								Parts: []*Part{
									{Text: "Let me think about this...", Thought: true},
									{Text: "The answer is 42."},
								},
							},
							FinishReason: "STOP",
						},
					},
				}),
			},
			validateResult: func(t *testing.T, resp *llm.Response) {
				require.NotNil(t, resp)
				require.Len(t, resp.Choices, 1)
				require.NotNil(t, resp.Choices[0].Delta)
				require.NotNil(t, resp.Choices[0].Delta.ReasoningContent)
				require.Equal(t, "Let me think about this...", *resp.Choices[0].Delta.ReasoningContent)
				require.NotNil(t, resp.Choices[0].Delta.Content.Content)
				require.Equal(t, "The answer is 42.", *resp.Choices[0].Delta.Content.Content)
			},
		},
		{
			name: "response with function call",
			event: &httpclient.StreamEvent{
				Data: mustMarshal(&GenerateContentResponse{
					ResponseID:   "resp-789",
					ModelVersion: "gemini-2.0-flash",
					Candidates: []*Candidate{
						{
							Index: 0,
							Content: &Content{
								Role: "model",
								Parts: []*Part{
									{
										FunctionCall: &FunctionCall{
											ID:   "call-123",
											Name: "get_weather",
											Args: map[string]any{"location": "Tokyo"},
										},
									},
								},
							},
							FinishReason: "STOP",
						},
					},
				}),
			},
			validateResult: func(t *testing.T, resp *llm.Response) {
				require.NotNil(t, resp)
				require.Len(t, resp.Choices, 1)
				require.NotNil(t, resp.Choices[0].Delta)
				require.Len(t, resp.Choices[0].Delta.ToolCalls, 1)
				require.Equal(t, "call-123", resp.Choices[0].Delta.ToolCalls[0].ID)
				require.Equal(t, "get_weather", resp.Choices[0].Delta.ToolCalls[0].Function.Name)
				require.Contains(t, resp.Choices[0].Delta.ToolCalls[0].Function.Arguments, "Tokyo")
			},
		},
		{
			name: "invalid JSON returns error",
			event: &httpclient.StreamEvent{
				Data: []byte("invalid json"),
			},
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := transformer.TransformStreamChunk(context.Background(), tt.event)

			if tt.expectedErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)

			if tt.validateResult != nil {
				tt.validateResult(t, resp)
			}
		})
	}
}

func TestOutboundTransformer_TransformStream(t *testing.T) {
	transformer := &OutboundTransformer{
		config: Config{
			BaseURL:    DefaultBaseURL,
			APIVersion: DefaultAPIVersion,
		},
	}

	// Create test stream events
	events := []*httpclient.StreamEvent{
		{
			Data: mustMarshal(&GenerateContentResponse{
				ResponseID:   "resp-stream-1",
				ModelVersion: "gemini-2.0-flash",
				Candidates: []*Candidate{
					{
						Index: 0,
						Content: &Content{
							Role:  "model",
							Parts: []*Part{{Text: "Hello"}},
						},
					},
				},
			}),
		},
		{
			Data: mustMarshal(&GenerateContentResponse{
				ResponseID:   "resp-stream-1",
				ModelVersion: "gemini-2.0-flash",
				Candidates: []*Candidate{
					{
						Index: 0,
						Content: &Content{
							Role:  "model",
							Parts: []*Part{{Text: ", world!"}},
						},
						FinishReason: "STOP",
					},
				},
				UsageMetadata: &UsageMetadata{
					PromptTokenCount:     10,
					CandidatesTokenCount: 5,
					TotalTokenCount:      15,
				},
			}),
		},
	}

	// Create a stream from the events
	inputStream := streams.SliceStream(events)

	// Transform the stream
	outputStream, err := transformer.TransformStream(context.Background(), nil, inputStream)
	require.NoError(t, err)
	require.NotNil(t, outputStream)

	// Collect results
	var results []*llm.Response
	for outputStream.Next() {
		results = append(results, outputStream.Current())
	}

	require.NoError(t, outputStream.Err())

	// Verify results - streaming uses Delta instead of Message
	require.GreaterOrEqual(t, len(results), 2)
	require.NotNil(t, results[0].Choices[0].Delta)
	require.Equal(t, "Hello", *results[0].Choices[0].Delta.Content.Content)
	require.NotNil(t, results[1].Choices[0].Delta)
	require.Equal(t, ", world!", *results[1].Choices[0].Delta.Content.Content)
}

func TestOutboundTransformer_TransformStream_AllowsMissingResponseID(t *testing.T) {
	transformer := &OutboundTransformer{
		config: Config{
			BaseURL:    DefaultBaseURL,
			APIVersion: DefaultAPIVersion,
		},
	}

	events := []*httpclient.StreamEvent{
		{
			Data: mustMarshal(&GenerateContentResponse{
				ModelVersion: "gemini-2.5-flash",
				Candidates: []*Candidate{{
					Index: 0,
					Content: &Content{
						Role:  "model",
						Parts: []*Part{{Text: "第一段"}},
					},
				}},
			}),
		},
		{
			Data: mustMarshal(&GenerateContentResponse{
				ModelVersion: "gemini-2.5-flash",
				Candidates: []*Candidate{{
					Index: 0,
					Content: &Content{
						Role:  "model",
						Parts: []*Part{{Text: "第二段"}},
					},
					FinishReason: "STOP",
				}},
			}),
		},
	}

	stream, err := transformer.TransformStream(context.Background(), nil, streams.SliceStream(events))
	require.NoError(t, err)

	var responses []*llm.Response
	for stream.Next() {
		if response := stream.Current(); response != nil && response.Object != "[DONE]" {
			responses = append(responses, response)
		}
	}

	require.NoError(t, stream.Err())
	require.Len(t, responses, 2)
	require.NotEmpty(t, responses[0].ID)
	require.Equal(t, responses[0].ID, responses[1].ID)
}

func TestOutboundTransformer_TransformStream_ToolCallIndexAccumulation(t *testing.T) {
	transformer := &OutboundTransformer{
		config: Config{
			BaseURL:    DefaultBaseURL,
			APIVersion: DefaultAPIVersion,
		},
	}

	// Create test stream events with tool calls across multiple events
	// This tests that tool call index accumulates across the entire stream
	events := []*httpclient.StreamEvent{
		{
			Data: mustMarshal(&GenerateContentResponse{
				ResponseID:   "resp-tool-stream-1",
				ModelVersion: "gemini-2.0-flash",
				Candidates: []*Candidate{
					{
						Index: 0,
						Content: &Content{
							Role: "model",
							Parts: []*Part{
								{
									FunctionCall: &FunctionCall{
										ID:   "call-1",
										Name: "get_weather",
										Args: map[string]any{"location": "Tokyo"},
									},
								},
							},
						},
					},
				},
			}),
		},
		{
			Data: mustMarshal(&GenerateContentResponse{
				ResponseID:   "resp-tool-stream-1",
				ModelVersion: "gemini-2.0-flash",
				Candidates: []*Candidate{
					{
						Index: 0,
						Content: &Content{
							Role: "model",
							Parts: []*Part{
								{
									FunctionCall: &FunctionCall{
										ID:   "call-2",
										Name: "get_time",
										Args: map[string]any{"timezone": "JST"},
									},
								},
							},
						},
						FinishReason: "STOP",
					},
				},
			}),
		},
	}

	// Create a stream from the events
	inputStream := streams.SliceStream(events)

	// Transform the stream
	outputStream, err := transformer.TransformStream(context.Background(), nil, inputStream)
	require.NoError(t, err)
	require.NotNil(t, outputStream)

	// Collect results
	var results []*llm.Response

	for outputStream.Next() {
		resp := outputStream.Current()
		if resp != nil {
			results = append(results, resp)
		}
	}

	require.NoError(t, outputStream.Err())

	// Filter out [DONE] response
	var toolCallResults []*llm.Response

	for _, r := range results {
		if r.Object != "[DONE]" {
			toolCallResults = append(toolCallResults, r)
		}
	}

	// Verify we have 2 tool call responses
	require.Len(t, toolCallResults, 2)

	// First event: tool call with index 0
	require.Len(t, toolCallResults[0].Choices[0].Delta.ToolCalls, 1)
	require.Equal(t, 0, toolCallResults[0].Choices[0].Delta.ToolCalls[0].Index)
	require.Equal(t, "call-1", toolCallResults[0].Choices[0].Delta.ToolCalls[0].ID)
	require.Equal(t, "get_weather", toolCallResults[0].Choices[0].Delta.ToolCalls[0].Function.Name)

	// Second event: tool call with index 1 (accumulated from previous event)
	require.Len(t, toolCallResults[1].Choices[0].Delta.ToolCalls, 1)
	require.Equal(t, 1, toolCallResults[1].Choices[0].Delta.ToolCalls[0].Index)
	require.Equal(t, "call-2", toolCallResults[1].Choices[0].Delta.ToolCalls[0].ID)
	require.Equal(t, "get_time", toolCallResults[1].Choices[0].Delta.ToolCalls[0].Function.Name)
}

func TestOutboundTransformer_TransformStream_MultipleToolCallsInSingleEvent(t *testing.T) {
	transformer := &OutboundTransformer{
		config: Config{
			BaseURL:    DefaultBaseURL,
			APIVersion: DefaultAPIVersion,
		},
	}

	// Create test stream event with multiple tool calls in a single event
	events := []*httpclient.StreamEvent{
		{
			Data: mustMarshal(&GenerateContentResponse{
				ResponseID:   "resp-multi-tool-1",
				ModelVersion: "gemini-2.0-flash",
				Candidates: []*Candidate{
					{
						Index: 0,
						Content: &Content{
							Role: "model",
							Parts: []*Part{
								{
									FunctionCall: &FunctionCall{
										ID:   "call-a",
										Name: "func_a",
										Args: map[string]any{"param": "value_a"},
									},
								},
								{
									FunctionCall: &FunctionCall{
										ID:   "call-b",
										Name: "func_b",
										Args: map[string]any{"param": "value_b"},
									},
								},
							},
						},
						FinishReason: "STOP",
					},
				},
			}),
		},
	}

	// Create a stream from the events
	inputStream := streams.SliceStream(events)

	// Transform the stream
	outputStream, err := transformer.TransformStream(context.Background(), nil, inputStream)
	require.NoError(t, err)
	require.NotNil(t, outputStream)

	// Collect results
	var results []*llm.Response

	for outputStream.Next() {
		resp := outputStream.Current()
		if resp != nil && resp.Object != "[DONE]" {
			results = append(results, resp)
		}
	}

	require.NoError(t, outputStream.Err())
	require.Len(t, results, 1)

	// Verify both tool calls have correct indices within the same event
	require.Len(t, results[0].Choices[0].Delta.ToolCalls, 2)
	require.Equal(t, 0, results[0].Choices[0].Delta.ToolCalls[0].Index)
	require.Equal(t, "call-a", results[0].Choices[0].Delta.ToolCalls[0].ID)
	require.Equal(t, 1, results[0].Choices[0].Delta.ToolCalls[1].Index)
	require.Equal(t, "call-b", results[0].Choices[0].Delta.ToolCalls[1].ID)
}

func TestOutboundTransformer_AggregateStreamChunks(t *testing.T) {
	transformer := &OutboundTransformer{
		config: Config{
			BaseURL:    DefaultBaseURL,
			APIVersion: DefaultAPIVersion,
		},
	}

	tests := []struct {
		name           string
		chunks         []*httpclient.StreamEvent
		validateResult func(*testing.T, []byte, llm.ResponseMeta)
		expectedErr    bool
	}{
		{
			name:   "empty chunks returns empty response",
			chunks: nil,
			validateResult: func(t *testing.T, data []byte, meta llm.ResponseMeta) {
				var resp llm.Response

				err := json.Unmarshal(data, &resp)
				require.NoError(t, err)
			},
		},
		{
			name: "aggregate simple text chunks",
			chunks: []*httpclient.StreamEvent{
				{
					Data: mustMarshal(&GenerateContentResponse{
						ResponseID:   "resp-agg-1",
						ModelVersion: "gemini-2.0-flash",
						Candidates: []*Candidate{
							{
								Index: 0,
								Content: &Content{
									Role:  "model",
									Parts: []*Part{{Text: "Hello"}},
								},
							},
						},
					}),
				},
				{
					Data: mustMarshal(&GenerateContentResponse{
						ResponseID:   "resp-agg-1",
						ModelVersion: "gemini-2.0-flash",
						Candidates: []*Candidate{
							{
								Index: 0,
								Content: &Content{
									Role:  "model",
									Parts: []*Part{{Text: ", world!"}},
								},
								FinishReason: "STOP",
							},
						},
						UsageMetadata: &UsageMetadata{
							PromptTokenCount:     10,
							CandidatesTokenCount: 5,
							TotalTokenCount:      15,
						},
					}),
				},
			},
			validateResult: func(t *testing.T, data []byte, meta llm.ResponseMeta) {
				// First parse as Gemini format
				var geminiResp GenerateContentResponse

				err := json.Unmarshal(data, &geminiResp)
				require.NoError(t, err)

				// Convert to LLM format (non-streaming for aggregated result)
				llmResp := convertGeminiToLLMResponse(&geminiResp, false)

				require.Equal(t, "resp-agg-1", llmResp.ID)
				require.Len(t, llmResp.Choices, 1)
				require.NotNil(t, llmResp.Choices[0].Message.Content.Content)
				require.Equal(t, "Hello, world!", *llmResp.Choices[0].Message.Content.Content)
				require.NotNil(t, llmResp.Usage)
				require.Equal(t, int64(10), llmResp.Usage.PromptTokens)
			},
		},
		{
			name: "aggregate with thinking content",
			chunks: []*httpclient.StreamEvent{
				{
					Data: mustMarshal(&GenerateContentResponse{
						ResponseID:   "resp-think-1",
						ModelVersion: "gemini-2.0-flash-thinking",
						Candidates: []*Candidate{
							{
								Index: 0,
								Content: &Content{
									Role:  "model",
									Parts: []*Part{{Text: "Let me think...", Thought: true}},
								},
							},
						},
					}),
				},
				{
					Data: mustMarshal(&GenerateContentResponse{
						ResponseID:   "resp-think-1",
						ModelVersion: "gemini-2.0-flash-thinking",
						Candidates: []*Candidate{
							{
								Index: 0,
								Content: &Content{
									Role:  "model",
									Parts: []*Part{{Text: "The answer is 42."}},
								},
								FinishReason: "STOP",
							},
						},
					}),
				},
			},
			validateResult: func(t *testing.T, data []byte, meta llm.ResponseMeta) {
				// First parse as Gemini format
				var geminiResp GenerateContentResponse

				err := json.Unmarshal(data, &geminiResp)
				require.NoError(t, err)

				// Convert to LLM format (non-streaming for aggregated result)
				llmResp := convertGeminiToLLMResponse(&geminiResp, false)

				require.Len(t, llmResp.Choices, 1)
				require.NotNil(t, llmResp.Choices[0].Message.ReasoningContent)
				require.Equal(t, "Let me think...", *llmResp.Choices[0].Message.ReasoningContent)
				require.NotNil(t, llmResp.Choices[0].Message.Content.Content)
				require.Equal(t, "The answer is 42.", *llmResp.Choices[0].Message.Content.Content)
			},
		},
		{
			name: "aggregate with tool calls",
			chunks: []*httpclient.StreamEvent{
				{
					Data: mustMarshal(&GenerateContentResponse{
						ResponseID:   "resp-tool-1",
						ModelVersion: "gemini-2.0-flash",
						Candidates: []*Candidate{
							{
								Index: 0,
								Content: &Content{
									Role: "model",
									Parts: []*Part{
										{
											FunctionCall: &FunctionCall{
												ID:   "call-1",
												Name: "get_weather",
												Args: map[string]any{"location": "Tokyo"},
											},
										},
									},
								},
								FinishReason: "STOP",
							},
						},
					}),
				},
			},
			validateResult: func(t *testing.T, data []byte, meta llm.ResponseMeta) {
				// First parse as Gemini format
				var geminiResp GenerateContentResponse

				err := json.Unmarshal(data, &geminiResp)
				require.NoError(t, err)

				// Convert to LLM format (non-streaming for aggregated result)
				llmResp := convertGeminiToLLMResponse(&geminiResp, false)

				require.Len(t, llmResp.Choices, 1)
				require.Len(t, llmResp.Choices[0].Message.ToolCalls, 1)
				require.Equal(t, "call-1", llmResp.Choices[0].Message.ToolCalls[0].ID)
				require.Equal(t, "get_weather", llmResp.Choices[0].Message.ToolCalls[0].Function.Name)
			},
		},
		{
			name: "skip [DONE] marker",
			chunks: []*httpclient.StreamEvent{
				{
					Data: mustMarshal(&GenerateContentResponse{
						ResponseID:   "resp-done-1",
						ModelVersion: "gemini-2.0-flash",
						Candidates: []*Candidate{
							{
								Index: 0,
								Content: &Content{
									Role:  "model",
									Parts: []*Part{{Text: "Hello"}},
								},
								FinishReason: "STOP",
							},
						},
					}),
				},
				{
					Data: []byte("[DONE]"),
				},
			},
			validateResult: func(t *testing.T, data []byte, meta llm.ResponseMeta) {
				// First parse as Gemini format
				var geminiResp GenerateContentResponse

				err := json.Unmarshal(data, &geminiResp)
				require.NoError(t, err)

				// Convert to LLM format (non-streaming for aggregated result)
				llmResp := convertGeminiToLLMResponse(&geminiResp, false)

				require.Len(t, llmResp.Choices, 1)
				require.Equal(t, "Hello", *llmResp.Choices[0].Message.Content.Content)
			},
		},
		{
			name: "skip invalid JSON chunks",
			chunks: []*httpclient.StreamEvent{
				{
					Data: []byte("invalid json"),
				},
				{
					Data: mustMarshal(&GenerateContentResponse{
						ResponseID:   "resp-skip-1",
						ModelVersion: "gemini-2.0-flash",
						Candidates: []*Candidate{
							{
								Index: 0,
								Content: &Content{
									Role:  "model",
									Parts: []*Part{{Text: "Valid response"}},
								},
								FinishReason: "STOP",
							},
						},
					}),
				},
			},
			validateResult: func(t *testing.T, data []byte, meta llm.ResponseMeta) {
				// First parse as Gemini format
				var geminiResp GenerateContentResponse

				err := json.Unmarshal(data, &geminiResp)
				require.NoError(t, err)

				// Convert to LLM format (non-streaming for aggregated result)
				llmResp := convertGeminiToLLMResponse(&geminiResp, false)

				require.Len(t, llmResp.Choices, 1)
				require.Equal(t, "Valid response", *llmResp.Choices[0].Message.Content.Content)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, meta, err := transformer.AggregateStreamChunks(context.Background(), nil, tt.chunks)

			if tt.expectedErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)

			if tt.validateResult != nil {
				tt.validateResult(t, data, meta)
			}
		})
	}
}

func TestOutboundTransformer_TransformStreamChunk_FinishReasons(t *testing.T) {
	transformer := &OutboundTransformer{
		config: Config{
			BaseURL:    DefaultBaseURL,
			APIVersion: DefaultAPIVersion,
		},
	}

	tests := []struct {
		name                 string
		geminiFinishReason   string
		expectedFinishReason string
	}{
		{"STOP to stop", "STOP", "stop"},
		{"MAX_TOKENS to length", "MAX_TOKENS", "length"},
		{"SAFETY to content_filter", "SAFETY", "content_filter"},
		{"RECITATION to content_filter", "RECITATION", "content_filter"},
		{"unknown to stop", "UNKNOWN", "stop"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := &httpclient.StreamEvent{
				Data: mustMarshal(&GenerateContentResponse{
					ResponseID: "test-response-id",
					Candidates: []*Candidate{
						{
							Index: 0,
							Content: &Content{
								Role:  "model",
								Parts: []*Part{{Text: "test"}},
							},
							FinishReason: tt.geminiFinishReason,
						},
					},
				}),
			}

			resp, err := transformer.TransformStreamChunk(context.Background(), event)
			require.NoError(t, err)
			require.NotNil(t, resp)
			require.NotNil(t, resp.Choices[0].FinishReason)
			require.Equal(t, tt.expectedFinishReason, *resp.Choices[0].FinishReason)
		})
	}
}

func TestOutboundTransformer_StreamTransformation_WithTestData(t *testing.T) {
	transformer := &OutboundTransformer{
		config: Config{
			BaseURL:    DefaultBaseURL,
			APIVersion: DefaultAPIVersion,
		},
	}

	tests := []struct {
		name               string
		inputStreamFile    string
		expectedStreamFile string
		expectedAggregated func(t *testing.T, result *llm.Response)
	}{
		{
			name:               "stream transformation with stop finish reason",
			inputStreamFile:    "gemini-stop.stream.jsonl",
			expectedStreamFile: "llm-stop.stream.jsonl",
			expectedAggregated: func(t *testing.T, result *llm.Response) {
				t.Helper()
				require.Equal(t, "resp-gemini-stop-1", result.ID)
				require.Equal(t, "gemini-2.0-flash", result.Model)
				require.Equal(t, "chat.completion", result.Object)
				require.Len(t, result.Choices, 1)
				require.NotNil(t, result.Choices[0].Message)
				require.NotNil(t, result.Choices[0].Message.Content.Content)
				require.Equal(t, "Hello, world!", *result.Choices[0].Message.Content.Content)
				require.NotNil(t, result.Choices[0].FinishReason)
				require.Equal(t, "stop", *result.Choices[0].FinishReason)

				// Verify usage
				require.NotNil(t, result.Usage)
				require.Equal(t, int64(10), result.Usage.PromptTokens)
				require.Equal(t, int64(5), result.Usage.CompletionTokens)
			},
		},
		{
			name:               "stream transformation with tool calls",
			inputStreamFile:    "gemini-tool.stream.jsonl",
			expectedStreamFile: "llm-tool.stream.jsonl",
			expectedAggregated: func(t *testing.T, result *llm.Response) {
				t.Helper()
				require.Equal(t, "resp-gemini-tool-1", result.ID)
				require.Len(t, result.Choices, 1)

				// Should have tool calls (when tool calls present, content is nil per aggregator logic)
				require.Len(t, result.Choices[0].Message.ToolCalls, 1)
				require.Equal(t, "get_weather", result.Choices[0].Message.ToolCalls[0].Function.Name)
				require.Contains(t, result.Choices[0].Message.ToolCalls[0].Function.Arguments, "Tokyo")

				require.NotNil(t, result.Choices[0].FinishReason)
				require.Equal(t, "tool_calls", *result.Choices[0].FinishReason)
			},
		},
		{
			name:               "stream transformation with thinking content",
			inputStreamFile:    "gemini-think.stream.jsonl",
			expectedStreamFile: "llm-think.stream.jsonl",
			expectedAggregated: func(t *testing.T, result *llm.Response) {
				t.Helper()
				require.Equal(t, "resp-gemini-think-1", result.ID)
				require.Len(t, result.Choices, 1)

				// Should have reasoning content
				require.NotNil(t, result.Choices[0].Message.ReasoningContent)
				require.Contains(t, *result.Choices[0].Message.ReasoningContent, "think")

				// Should have text content
				require.NotNil(t, result.Choices[0].Message.Content.Content)
				require.Equal(t, "The answer is 42.", *result.Choices[0].Message.Content.Content)

				require.NotNil(t, result.Choices[0].FinishReason)
				require.Equal(t, "stop", *result.Choices[0].FinishReason)
			},
		},
		{
			name:               "stream transformation with parallel tool calls",
			inputStreamFile:    "gemini-parallel_tool.stream.jsonl",
			expectedStreamFile: "llm-parallel_tool.stream.jsonl",
			expectedAggregated: func(t *testing.T, result *llm.Response) {
				t.Helper()
				require.Equal(t, "resp-gemini-parallel-1", result.ID)
				require.Len(t, result.Choices, 1)

				// Should have 2 tool calls with correct indices
				require.Len(t, result.Choices[0].Message.ToolCalls, 2)
				require.Equal(t, 0, result.Choices[0].Message.ToolCalls[0].Index)
				require.Equal(t, "get_weather", result.Choices[0].Message.ToolCalls[0].Function.Name)
				require.Equal(t, 1, result.Choices[0].Message.ToolCalls[1].Index)
				require.Equal(t, "get_time", result.Choices[0].Message.ToolCalls[1].Function.Name)

				require.NotNil(t, result.Choices[0].FinishReason)
				require.Equal(t, "tool_calls", *result.Choices[0].FinishReason)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Load Gemini format stream events
			geminiEvents, err := loadGeminiStreamChunks(t, tt.inputStreamFile)
			require.NoError(t, err)

			// Create a mock stream from Gemini events
			mockStream := streams.SliceStream(geminiEvents)

			// Transform the stream (Gemini -> LLM)
			transformedStream, err := transformer.TransformStream(t.Context(), nil, mockStream)
			require.NoError(t, err)

			// Collect all transformed responses
			var actualResponses []*llm.Response

			for transformedStream.Next() {
				resp := transformedStream.Current()
				if resp != nil {
					actualResponses = append(actualResponses, resp)
				}
			}

			require.NoError(t, transformedStream.Err())

			// Test aggregation
			aggregatedBytes, meta, err := transformer.AggregateStreamChunks(t.Context(), nil, geminiEvents)
			require.NoError(t, err)
			require.NotEmpty(t, meta.ID)

			// First parse as Gemini format
			var geminiResp GenerateContentResponse

			err = json.Unmarshal(aggregatedBytes, &geminiResp)
			require.NoError(t, err)

			// Convert to LLM format (non-streaming for aggregated result)
			aggregatedResp := convertGeminiToLLMResponse(&geminiResp, false)

			// Run custom validation if provided
			if tt.expectedAggregated != nil {
				tt.expectedAggregated(t, aggregatedResp)
			}
		})
	}
}

// loadGeminiStreamChunks loads Gemini stream chunks from a JSONL file in testdata directory.
func loadGeminiStreamChunks(t *testing.T, filename string) ([]*httpclient.StreamEvent, error) {
	t.Helper()

	file, err := os.Open("testdata/" + filename)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var chunks []*httpclient.StreamEvent

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var temp struct {
			LastEventID string `json:"LastEventID"`
			Type        string `json:"Type"`
			Data        string `json:"Data"`
		}

		if err := json.Unmarshal([]byte(line), &temp); err != nil {
			return nil, err
		}

		chunks = append(chunks, &httpclient.StreamEvent{
			LastEventID: temp.LastEventID,
			Type:        temp.Type,
			Data:        []byte(temp.Data),
		})
	}

	return chunks, scanner.Err()
}

// Helper function to marshal JSON for tests.
func mustMarshal(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}

	return data
}

// Ensure lo is used to satisfy linter.
var _ = lo.ToPtr[string]

// Raw JSON intentionally distinguishes omitted args from an explicit empty
// object; FunctionCall.Args has omitempty and must not build these fixtures.
func toolFragmentEvent(parts, finish string) *httpclient.StreamEvent {
	return &httpclient.StreamEvent{Data: []byte(`{"responseId":"fragment-test","modelVersion":"gemini-test","candidates":[{"index":0,"content":{"role":"model","parts":` + parts + `},"finishReason":"` + finish + `"}],"usageMetadata":{"promptTokenCount":20,"cachedContentTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":23}}`)}
}

func collectFragmentCalls(t *testing.T, stream streams.Stream[*llm.Response]) ([]llm.ToolCall, error) {
	t.Helper()
	var calls []llm.ToolCall
	for stream.Next() {
		response := stream.Current()
		if response == nil {
			continue
		}
		for _, choice := range response.Choices {
			if choice.Delta != nil {
				calls = append(calls, choice.Delta.ToolCalls...)
			}
		}
	}
	return calls, stream.Err()
}

func TestGeminiToolCallCompatibility(t *testing.T) {
	const start = `{"functionCall":{"name":"Bash"},"thoughtSignature":"c3ludGhldGljLXNpZ25hdHVyZQ=="}`
	const args = `{"functionCall":{"args":{"command":"synthetic command; not executed"}}}`
	tests := []struct {
		name   string
		events []*httpclient.StreamEvent
		want   []string
	}{
		{"same frame", []*httpclient.StreamEvent{toolFragmentEvent(`[`+start+`,`+args+`]`, "STOP")}, []string{`{"command":"synthetic command; not executed"}`}},
		{"cross frame", []*httpclient.StreamEvent{toolFragmentEvent(`[`+start+`]`, ""), toolFragmentEvent(`[`+args+`]`, "STOP")}, []string{`{"command":"synthetic command; not executed"}`}},
		{"explicit ID", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"id":"call-1","name":"Bash"}}]`, ""), toolFragmentEvent(`[{"functionCall":{"id":"call-1","args":{"command":"unchanged"}}}]`, "STOP")}, []string{`{"command":"unchanged"}`}},
		{"signature on args", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, ""), toolFragmentEvent(`[{"functionCall":{"args":{"command":"unchanged"}},"thoughtSignature":"c3ludGhldGljLXNpZ25hdHVyZQ=="}]`, "STOP")}, []string{`{"command":"unchanged"}`}},
		{"same name parallel", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{"command":"first"}}},{"functionCall":{"name":"Bash","args":{"command":"second"}}}]`, "STOP")}, []string{`{"command":"first"}`, `{"command":"second"}`}},
		{"same name across frames", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{"command":"first"}}}]`, ""), toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{"command":"second"}}}]`, "STOP")}, []string{`{"command":"first"}`, `{"command":"second"}`}},
		{"explicit empty args", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{}}}]`, "STOP")}, []string{`{}`}},
		{"split empty args", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, ""), toolFragmentEvent(`[{"functionCall":{"args":{}}}]`, "STOP")}, []string{`{}`}},
		{"separate finish", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, ""), toolFragmentEvent(`[{"functionCall":{"args":{"command":"unchanged"}}}]`, ""), toolFragmentEvent(`[]`, "STOP")}, []string{`{"command":"unchanged"}`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: true}}
			stream, err := outbound.TransformStream(context.Background(), nil, streams.SliceStream(tt.events))
			require.NoError(t, err)
			calls, err := collectFragmentCalls(t, stream)
			require.NoError(t, err)
			require.Len(t, calls, len(tt.want))
			for i, call := range calls {
				require.Equal(t, i, call.Index)
				require.NotEmpty(t, call.ID)
				require.Equal(t, "Bash", call.Function.Name)
				require.JSONEq(t, tt.want[i], call.Function.Arguments)
				if i > 0 {
					require.NotEqual(t, calls[i-1].ID, call.ID)
				}
			}
			if tt.name == "explicit ID" {
				require.Equal(t, "call-1", calls[0].ID)
			}
			if tt.name == "same frame" || tt.name == "cross frame" || tt.name == "signature on args" {
				// Native signatures are opaque. The outbound request helper filters
				// unknown provider formats and is not a preservation accessor.
				signature := getInboundGeminiToolCallThoughtSignature(calls[0])
				require.NotNil(t, signature)
				require.Equal(t, "c3ludGhldGljLXNpZ25hdHVyZQ==", *signature)
			}
			if len(tt.events) == 1 {
				direct, err := outbound.TransformResponse(context.Background(), &httpclient.Response{StatusCode: 200, Body: tt.events[0].Data})
				require.NoError(t, err)
				require.Len(t, direct.Choices[0].Message.ToolCalls, len(tt.want))
				for i, call := range direct.Choices[0].Message.ToolCalls {
					require.Equal(t, "Bash", call.Function.Name)
					require.JSONEq(t, tt.want[i], call.Function.Arguments)
				}
			}

			// Exercise saved native response_body -> nonstream conversion as well.
			body, meta, err := outbound.AggregateStreamChunks(context.Background(), nil, tt.events)
			require.NoError(t, err)
			require.Equal(t, int64(20), meta.Usage.PromptTokens)
			require.Equal(t, int64(7), meta.Usage.PromptTokensDetails.CachedTokens)
			require.Equal(t, int64(3), meta.Usage.CompletionTokens)
			require.Equal(t, int64(23), meta.Usage.TotalTokens)
			result, err := outbound.TransformResponse(context.Background(), &httpclient.Response{StatusCode: 200, Body: body})
			require.NoError(t, err)
			require.Len(t, result.Choices[0].Message.ToolCalls, len(tt.want))
			for i, call := range result.Choices[0].Message.ToolCalls {
				require.Equal(t, "Bash", call.Function.Name)
				require.JSONEq(t, tt.want[i], call.Function.Arguments)
			}
			var native GenerateContentResponse
			require.NoError(t, json.Unmarshal(body, &native))
			require.Equal(t, int64(7), native.UsageMetadata.CachedContentTokenCount)
			require.Equal(t, int64(3), native.UsageMetadata.CandidatesTokenCount)
			if tt.name == "same frame" || tt.name == "cross frame" || tt.name == "signature on args" {
				require.Equal(t, "c3ludGhldGljLXNpZ25hdHVyZQ==", native.Candidates[0].Content.Parts[0].ThoughtSignature)
				signature := getInboundGeminiToolCallThoughtSignature(result.Choices[0].Message.ToolCalls[0])
				require.NotNil(t, signature)
				require.Equal(t, "c3ludGhldGljLXNpZ25hdHVyZQ==", *signature)
			}
		})
	}
}

func TestGeminiToolCallCompatibilityDoesNotCommitSignedIncompleteCall(t *testing.T) {
	event := toolFragmentEvent(`[{"functionCall":{"name":"Bash"},"thoughtSignature":"c3ludGhldGljLXNpZ25hdHVyZQ=="}]`, "")
	outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: true}}
	stream, err := outbound.TransformStream(context.Background(), nil, streams.SliceStream([]*httpclient.StreamEvent{event}))
	require.NoError(t, err)
	var sawSignature bool
	for stream.Next() {
		response := stream.Current()
		for _, choice := range response.Choices {
			if choice.Delta != nil && choice.Delta.ReasoningSignature != nil {
				sawSignature = true
			}
		}
	}
	require.Error(t, stream.Err())
	require.False(t, sawSignature, "an incomplete signed call must not commit a reasoning-only prelude")
}

func TestGeminiToolCallCompatibilityPreservesIndependentSignatureAndCompleteCalls(t *testing.T) {
	const signature = "c3ludGhldGljLXNpZ25hdHVyZQ=="
	for _, tc := range []struct {
		name, parts string
		compatible  bool
		wantText    string
		wantCall    bool
	}{
		{"independent text before pending", `[{"text":"working","thoughtSignature":"` + signature + `"},{"functionCall":{"name":"Bash"},"thoughtSignature":"` + signature + `"}]`, true, "working", false},
		{"standalone signature", `[{"thoughtSignature":"` + signature + `"}]`, true, "", false},
		{"complete empty args", `[{"functionCall":{"id":"stable-call","name":"Bash","args":{}},"thoughtSignature":"` + signature + `"}]`, true, "", true},
		{"compatibility off", `[{"functionCall":{"id":"stable-call","name":"Bash"},"thoughtSignature":"` + signature + `"}]`, false, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: tc.compatible}}
			stream, err := outbound.TransformStream(context.Background(), nil, streams.SliceStream([]*httpclient.StreamEvent{toolFragmentEvent(tc.parts, "")}))
			require.NoError(t, err)
			defer stream.Close()
			require.True(t, stream.Next())
			delta := stream.Current().Choices[0].Delta
			require.NotNil(t, delta.ReasoningSignature)
			require.NotEmpty(t, *delta.ReasoningSignature)
			if tc.wantText != "" {
				require.NotNil(t, delta.Content.Content)
				require.Equal(t, tc.wantText, *delta.Content.Content)
			}
			if tc.wantCall {
				require.Len(t, delta.ToolCalls, 1)
				require.Equal(t, "stable-call", delta.ToolCalls[0].ID)
				require.Equal(t, "Bash", delta.ToolCalls[0].Function.Name)
				toolSignature := getInboundGeminiToolCallThoughtSignature(delta.ToolCalls[0])
				require.NotNil(t, toolSignature)
				require.Equal(t, signature, *toolSignature)
			} else {
				require.Empty(t, delta.ToolCalls)
			}
		})
	}
}

func TestGeminiToolCallCompatibilityRejectsAmbiguousFragments(t *testing.T) {
	tests := []struct {
		name   string
		events []*httpclient.StreamEvent
	}{
		{"orphan args", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"args":{"command":"private-data"}}}]`, "STOP")}},
		{"truncated EOF", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, "")}},
		{"truncated finish", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, "STOP")}},
		{"finish-only truncation", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, ""), {Data: []byte(`{"candidates":[{"index":0,"finishReason":"MAX_TOKENS"}]}`)}}},
		{"different IDs", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"id":"a","name":"Bash"}},{"functionCall":{"id":"b","args":{"command":"private-data"}}}]`, "STOP")}},
		{"different signatures", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"},"thoughtSignature":"a"},{"functionCall":{"args":{"command":"private-data"}},"thoughtSignature":"b"}]`, "STOP")}},
		{"interrupted by text", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}},{"text":"private-data"},{"functionCall":{"args":{"command":"private-data"}}}]`, "STOP")}},
		{"multiple starts", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}},{"functionCall":{"name":"Read"}},{"functionCall":{"args":{"command":"private-data"}}}]`, "STOP")}},
		{"complete empty call cannot continue", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{}}},{"functionCall":{"args":{"command":"private-data"}}}]`, "STOP")}},
		{"complete call cannot continue", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{"command":"first"}}},{"functionCall":{"args":{"command":"private-data"}}}]`, "STOP")}},
		{"different candidate", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, ""), {Data: []byte(`{"candidates":[{"index":1,"content":{"parts":[{"functionCall":{"args":{"command":"private-data"}}}]}}]}`)}}},
		{"terminal interruption", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, ""), {Data: []byte("[DONE]")}, toolFragmentEvent(`[{"functionCall":{"args":{"command":"private-data"}}}]`, "STOP")}},
		{"invalid args JSON", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":"private-data"}}]`, "STOP")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: true}}
			stream, err := outbound.TransformStream(context.Background(), nil, streams.SliceStream(tt.events))
			require.NoError(t, err)
			calls, err := collectFragmentCalls(t, stream)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private-data")
			require.Empty(t, calls, "incomplete or ambiguous calls must never be delivered")
			_, _, err = outbound.AggregateStreamChunks(context.Background(), nil, tt.events)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private-data")
			if len(tt.events) == 1 {
				_, err = outbound.TransformResponse(context.Background(), &httpclient.Response{StatusCode: 200, Body: tt.events[0].Data})
				require.Error(t, err)
				require.NotContains(t, err.Error(), "private-data")
			}
		})
	}
}

func TestGeminiToolCallCompatibilityDefaultOff(t *testing.T) {
	event := toolFragmentEvent(`[{"functionCall":{"name":"Bash"}},{"functionCall":{"args":{"command":"unchanged"}}}]`, "STOP")
	outbound, err := NewOutboundTransformerWithConfig(Config{})
	require.NoError(t, err)
	stream, err := outbound.TransformStream(context.Background(), nil, streams.SliceStream([]*httpclient.StreamEvent{event}))
	require.NoError(t, err)
	calls, err := collectFragmentCalls(t, stream)
	require.NoError(t, err)
	require.Len(t, calls, 2)
	require.Equal(t, "Bash", calls[0].Function.Name)
	require.Equal(t, "null", calls[0].Function.Arguments)
	require.Empty(t, calls[1].Function.Name)
	require.NotEqual(t, calls[0].ID, calls[1].ID)
	body, _, err := outbound.AggregateStreamChunks(context.Background(), nil, []*httpclient.StreamEvent{event})
	require.NoError(t, err)
	var native GenerateContentResponse
	require.NoError(t, json.Unmarshal(body, &native))
	require.Len(t, native.Candidates[0].Content.Parts, 2)
	require.Empty(t, native.Candidates[0].Content.Parts[1].FunctionCall.Name)
}

func TestGeminiToolCallCompatibilityConsumers(t *testing.T) {
	consumers := []struct {
		name    string
		inbound transformer.Inbound
	}{
		{"anthropic", anthropic.NewInboundTransformer()},
		{"responses", responses.NewInboundTransformer()},
		{"chat", openai.NewInboundTransformer()},
	}
	fixtures := []struct {
		name   string
		events []*httpclient.StreamEvent
		args   string
	}{
		{"cross frame", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, ""), toolFragmentEvent(`[{"functionCall":{"args":{"command":"synthetic command; not executed"}}}]`, "STOP")}, `{"command":"synthetic command; not executed"}`},
		{"same frame", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}},{"functionCall":{"args":{"command":"synthetic command; not executed"}}}]`, "STOP")}, `{"command":"synthetic command; not executed"}`},
		{"empty args", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{}}}]`, "STOP")}, `{}`},
		{"separate finish", []*httpclient.StreamEvent{toolFragmentEvent(`[{"functionCall":{"name":"Bash"}}]`, ""), toolFragmentEvent(`[{"functionCall":{"args":{"command":"unchanged"}}}]`, ""), toolFragmentEvent(`[]`, "STOP")}, `{"command":"unchanged"}`},
	}
	for _, consumer := range consumers {
		for _, fixture := range fixtures {
			t.Run(consumer.name+"/"+fixture.name, func(t *testing.T) {
				ctx := context.Background()
				outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: true}}
				unified, err := outbound.TransformStream(ctx, nil, streams.SliceStream(fixture.events))
				require.NoError(t, err)
				wire, err := consumer.inbound.TransformStream(ctx, unified)
				require.NoError(t, err)
				var events []*httpclient.StreamEvent
				for wire.Next() {
					if event := wire.Current(); event != nil {
						events = append(events, event)
					}
				}
				require.NoError(t, wire.Err())
				body, _, err := consumer.inbound.AggregateStreamChunks(ctx, events)
				require.NoError(t, err)
				assertFragmentConsumerBody(t, consumer.name, body, fixture.args)

				// The actual persistence/replay contract: native aggregation, then
				// nonstream conversion, then the client's real response serializer.
				nativeBody, _, err := outbound.AggregateStreamChunks(ctx, nil, fixture.events)
				require.NoError(t, err)
				response, err := outbound.TransformResponse(ctx, &httpclient.Response{StatusCode: 200, Body: nativeBody})
				require.NoError(t, err)
				clientResponse, err := consumer.inbound.TransformResponse(ctx, response)
				require.NoError(t, err)
				assertFragmentConsumerBody(t, consumer.name, clientResponse.Body, fixture.args)
			})
		}
	}
}

func assertFragmentConsumerBody(t *testing.T, consumer string, body []byte, args string) {
	t.Helper()
	var result struct {
		Content []struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Output []struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"output"`
		Choices []struct {
			Message struct {
				ToolCalls []llm.ToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	switch consumer {
	case "anthropic":
		require.Len(t, result.Content, 1)
		require.Equal(t, "tool_use", result.Content[0].Type)
		require.NotEmpty(t, result.Content[0].ID)
		require.Equal(t, "Bash", result.Content[0].Name)
		require.JSONEq(t, args, string(result.Content[0].Input))
	case "responses":
		var count int
		for _, item := range result.Output {
			if item.Type == "function_call" {
				count++
				require.NotEmpty(t, item.CallID)
				require.Equal(t, "Bash", item.Name)
				require.JSONEq(t, args, item.Arguments)
			}
		}
		require.Equal(t, 1, count)
	case "chat":
		require.Len(t, result.Choices, 1)
		require.Len(t, result.Choices[0].Message.ToolCalls, 1)
		call := result.Choices[0].Message.ToolCalls[0]
		require.NotEmpty(t, call.ID)
		require.Equal(t, "Bash", call.Function.Name)
		require.JSONEq(t, args, call.Function.Arguments)
	}
}

func TestGeminiToolCallCompatibilityOption(t *testing.T) {
	outbound, err := NewOutboundTransformerWithConfig(Config{}, WithToolCallCompatibility(true))
	require.NoError(t, err)
	event := toolFragmentEvent(`[{"functionCall":{"name":"Bash"}},{"functionCall":{"args":{"command":"unchanged"}}}]`, "STOP")
	result, err := outbound.TransformResponse(context.Background(), &httpclient.Response{StatusCode: 200, Body: event.Data})
	require.NoError(t, err)
	require.Len(t, result.Choices[0].Message.ToolCalls, 1)
	require.Equal(t, "Bash", result.Choices[0].Message.ToolCalls[0].Function.Name)
	require.JSONEq(t, `{"command":"unchanged"}`, result.Choices[0].Message.ToolCalls[0].Function.Arguments)
}

func TestGeminiStreamFinishMessages(t *testing.T) {
	const signature = "c3ludGhldGljLXNpZ25hdHVyZQ=="
	localFrames, err := loadGeminiStreamChunks(t, "gemini-tool2.stream.jsonl")
	require.NoError(t, err)
	for _, mode := range []struct {
		name       string
		compatible bool
	}{{"native", false}, {"compatible", true}} {
		for _, fixture := range []struct {
			name, stop, tool, args, text, signature string
			events                                  []*httpclient.StreamEvent
		}{
			{"local separate STOP sample", "tool_use", "get_user_city", `{"user_id":"123"}`, "Let me check that for you.", "", localFrames},
			{"signed complete call", "tool_use", "Bash", `{"command":"unchanged"}`, "", signature, []*httpclient.StreamEvent{
				toolFragmentEvent(`[{"functionCall":{"id":"stable-call","name":"Bash","args":{"command":"unchanged"}},"thoughtSignature":"`+signature+`"}]`, ""),
				{Data: []byte(`{"candidates":[{"index":0,"finishReason":"STOP"}]}`)},
			}},
			{"empty args", "tool_use", "Bash", `{}`, "", "", []*httpclient.StreamEvent{
				toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{}}}]`, ""), toolFragmentEvent(`[]`, "STOP"),
			}},
			{"length after tool", "max_tokens", "Bash", `{}`, "", "", []*httpclient.StreamEvent{
				toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{}}}]`, ""), toolFragmentEvent(`[]`, "MAX_TOKENS"),
			}},
			{"ordinary text", "end_turn", "", "", "plain answer", "", []*httpclient.StreamEvent{
				toolFragmentEvent(`[{"text":"plain answer"}]`, ""), toolFragmentEvent(`[]`, "STOP"),
			}},
		} {
			t.Run(mode.name+"/"+fixture.name, func(t *testing.T) {
				outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: mode.compatible}}
				unified, err := outbound.TransformStream(t.Context(), nil, streams.SliceStream(fixture.events))
				require.NoError(t, err)
				consumer := anthropic.NewInboundTransformer()
				wire, err := consumer.TransformStream(t.Context(), unified)
				require.NoError(t, err)
				defer wire.Close()
				events, err := streams.All(wire)
				require.NoError(t, err)
				var stops []string
				var messageStops int
				for _, event := range events {
					if event == nil {
						continue
					}
					var decoded anthropic.StreamEvent
					require.NoError(t, json.Unmarshal(event.Data, &decoded))
					if decoded.Type == "message_delta" && decoded.Delta != nil && decoded.Delta.StopReason != nil {
						stops = append(stops, *decoded.Delta.StopReason)
					}
					if decoded.Type == "message_stop" {
						messageStops++
					}
				}
				require.Equal(t, []string{fixture.stop}, stops)
				require.Equal(t, 1, messageStops)
				body, _, err := consumer.AggregateStreamChunks(t.Context(), events)
				require.NoError(t, err)
				var message anthropic.Message
				require.NoError(t, json.Unmarshal(body, &message))
				var calls []anthropic.MessageContentBlock
				var text, gotSignature string
				for _, block := range message.Content {
					switch block.Type {
					case "tool_use":
						calls = append(calls, block)
					case "text":
						if block.Text != nil {
							text += *block.Text
						}
					case "thinking":
						if block.Signature != nil {
							gotSignature = *block.Signature
						}
					}
				}
				require.Equal(t, fixture.text, text)
				if fixture.tool == "" {
					require.Empty(t, calls)
				} else {
					require.Len(t, calls, 1)
					require.NotEmpty(t, calls[0].ID)
					require.Equal(t, fixture.tool, *calls[0].Name)
					require.JSONEq(t, fixture.args, string(calls[0].Input))
				}
				if fixture.signature != "" {
					require.Equal(t, fixture.signature, gotSignature)
					require.Equal(t, "stable-call", calls[0].ID)
				}
			})
		}
	}
}

func TestGeminiStreamFinishIsolation(t *testing.T) {
	for _, compatible := range []bool{false, true} {
		outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: compatible}}
		toolStream, err := outbound.TransformStream(t.Context(), nil, streams.SliceStream([]*httpclient.StreamEvent{
			{Data: []byte(`{"responseId":"shared-id","candidates":[{"index":7,"content":{"parts":[{"functionCall":{"name":"Bash","args":{}}}]}}]}`)},
			{Data: []byte(`{"candidates":[{"index":0,"finishReason":"STOP"},{"index":7,"finishReason":"STOP"},{"index":2,"finishReason":"STOP"}]}`)},
		}))
		require.NoError(t, err)
		defer toolStream.Close()
		require.True(t, toolStream.Next())
		first := toolStream.Current().Choices[0]
		require.Nil(t, first.FinishReason)
		require.Len(t, first.Delta.ToolCalls, 1)
		require.Equal(t, 0, first.Delta.ToolCalls[0].Index)

		// Interleave a second request on the same transformer, even with the same
		// upstream response ID. State belongs to the stream, not the transformer.
		plainStream, err := outbound.TransformStream(t.Context(), nil, streams.SliceStream([]*httpclient.StreamEvent{
			{Data: []byte(`{"responseId":"shared-id","candidates":[{"index":7,"content":{"parts":[{"text":"plain"}]},"finishReason":"STOP"}]}`)},
		}))
		require.NoError(t, err)
		defer plainStream.Close()
		plain, err := streams.All(plainStream)
		require.NoError(t, err)
		require.Equal(t, "stop", *plain[0].Choices[0].FinishReason)
		require.Empty(t, plain[0].Choices[0].Delta.ToolCalls)

		require.True(t, toolStream.Next())
		choices := toolStream.Current().Choices
		require.Len(t, choices, 3)
		for i, reason := range []string{"stop", "tool_calls", "stop"} {
			require.Equal(t, reason, *choices[i].FinishReason)
			require.Nil(t, choices[i].Delta, "a finish-only frame must not replay a tool")
		}
		require.True(t, toolStream.Next())
		require.Equal(t, llm.DoneResponse, toolStream.Current())
		require.False(t, toolStream.Next())
		require.NoError(t, toolStream.Err())

		chunk, err := outbound.TransformStreamChunk(t.Context(), toolFragmentEvent(`[]`, "STOP"))
		require.NoError(t, err)
		require.Equal(t, "stop", *chunk.Choices[0].FinishReason)
	}
}

func TestGeminiStreamFinishKeepsTerminalReasons(t *testing.T) {
	for _, compatible := range []bool{false, true} {
		for _, terminal := range []struct{ upstream, want string }{
			{"STOP", "tool_calls"}, {"MAX_TOKENS", "length"},
			{"SAFETY", "content_filter"}, {"RECITATION", "content_filter"},
			{"MALFORMED_FUNCTION_CALL", "error"}, {"UNEXPECTED_TOOL_CALL", "error"},
			{"OTHER", "error"}, {"", ""},
		} {
			outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: compatible}}
			stream, err := outbound.TransformStream(t.Context(), nil, streams.SliceStream([]*httpclient.StreamEvent{
				toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{}}}]`, ""),
				toolFragmentEvent(`[]`, terminal.upstream),
			}))
			require.NoError(t, err)
			chunks, err := streams.All(stream)
			if terminal.want == "error" {
				var failure *llm.ResponseError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, terminal.upstream, failure.Detail.Code)
				require.Len(t, chunks, 1, "the failure cannot become a normal terminal")
				require.False(t, stream.Next(), "a failed stream cannot revive on appended DONE")
				require.NoError(t, stream.Close())
				continue
			}
			if terminal.upstream == "" {
				require.ErrorIs(t, err, llm.ErrStreamIncomplete)
				require.Len(t, chunks, 2, "no synthetic completion after truncated stream")
				require.NoError(t, stream.Close())
				continue
			}
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			require.Len(t, chunks, 3, "no synthetic tool or STOP frame")
			require.Nil(t, chunks[0].Choices[0].FinishReason)
			require.Len(t, chunks[0].Choices[0].Delta.ToolCalls, 1)
			require.Empty(t, chunks[1].Choices[0].Delta.ToolCalls)
			if terminal.want == "" {
				require.Nil(t, chunks[1].Choices[0].FinishReason)
			} else {
				require.Equal(t, terminal.want, *chunks[1].Choices[0].FinishReason, "upstream=%s compatible=%t", terminal.upstream, compatible)
			}
			require.Equal(t, llm.DoneResponse, chunks[2])
		}
	}
}

func TestGeminiStreamFinishDoesNotRememberUndeliveredCalls(t *testing.T) {
	outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: true}}
	state := &streamState{toolState: newGeminiToolCallState()}
	// Candidate 0 converts successfully, but candidate 1 rejects the entire
	// frame. Nothing from candidate 0 has reached a consumer.
	failed, err := outbound.transformStreamChunkWithState(&httpclient.StreamEvent{Data: []byte(`{"candidates":[{"index":0,"content":{"parts":[{"functionCall":{"name":"Bash","args":{}}}]}},{"index":1,"content":{"parts":[{"functionCall":{"args":{}}}]}}]}`)}, state)
	require.Error(t, err)
	require.Nil(t, failed)
	finish, err := outbound.transformStreamChunkWithState(toolFragmentEvent(`[]`, "STOP"), state)
	require.NoError(t, err)
	require.Equal(t, "stop", *finish.Choices[0].FinishReason)

	for _, parts := range []string{
		`[{"functionCall":{"name":"Bash"}}]`,
		`[{"functionCall":{"args":{}}}]`,
	} {
		for _, sameFrameFinish := range []string{"", "STOP"} {
			native := &OutboundTransformer{}
			stream, err := native.TransformStream(t.Context(), nil, streams.SliceStream([]*httpclient.StreamEvent{
				toolFragmentEvent(parts, sameFrameFinish), toolFragmentEvent(`[]`, "STOP"),
			}))
			require.NoError(t, err)
			chunks, err := streams.All(stream)
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			for _, chunk := range chunks {
				for _, choice := range chunk.Choices {
					if choice.FinishReason != nil {
						require.Equal(t, "stop", *choice.FinishReason)
					}
				}
			}
		}
	}
}

func TestGeminiStreamFinishPropagatesSourceError(t *testing.T) {
	wantErr := errors.New("stream interrupted")
	for _, compatible := range []bool{false, true} {
		outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: compatible}}
		source := streams.MapErr(streams.SliceStream([]*httpclient.StreamEvent{
			toolFragmentEvent(`[{"functionCall":{"name":"Bash","args":{}}}]`, ""), nil,
		}), func(event *httpclient.StreamEvent) (*httpclient.StreamEvent, error) {
			if event == nil {
				return nil, wantErr
			}
			return event, nil
		})
		stream, err := outbound.TransformStream(t.Context(), nil, source)
		require.NoError(t, err)
		chunks, err := streams.All(stream)
		require.ErrorIs(t, err, wantErr)
		require.NoError(t, stream.Close())
		require.Len(t, chunks, 1, "an interrupted source must not synthesize a terminal frame")
		require.Nil(t, chunks[0].Choices[0].FinishReason)
		require.Len(t, chunks[0].Choices[0].Delta.ToolCalls, 1)
	}
}

func TestGeminiStreamRejectsEOFWithoutNativeTerminal(t *testing.T) {
	for _, compatible := range []bool{false, true} {
		for _, body := range []string{
			`{"responseId":"prelude"}`,
			`{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read","args":{}}}]}}]}`,
		} {
			outbound := &OutboundTransformer{config: Config{ToolCallCompatibility: compatible}}
			stream, err := outbound.TransformStream(t.Context(), nil, streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte(body)}, {Data: []byte("[DONE]")}}))
			require.NoError(t, err)
			chunks, err := streams.All(stream)
			require.ErrorIs(t, err, llm.ErrStreamIncomplete)
			for _, chunk := range chunks {
				require.NotSame(t, llm.DoneResponse, chunk)
			}
			require.False(t, stream.Next())
			require.NoError(t, stream.Close())
		}
	}
}
