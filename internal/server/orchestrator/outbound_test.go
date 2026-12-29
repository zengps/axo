//nolint:exhaustruct_v5 // Test fixtures intentionally set only fields relevant to each scenario.
package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	entchannel "github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/pipeline/cc"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// mockTransformer is a simple mock transformer for testing.
type mockTransformer struct {
	aggregatedResponse []byte
	aggregatedMeta     llm.ResponseMeta
	aggregatedErr      error
	apiFormat          llm.APIFormat
	requestAPIFormat   llm.APIFormat
	includeEffort      bool
}

type mockTransportFinalizer struct {
	*mockTransformer

	marker string
}

func (m *mockTransportFinalizer) FinalizeTransportRequest(request *httpclient.Request) *httpclient.Request {
	cloned := *request
	cloned.Headers = request.Headers.Clone()
	cloned.Headers.Set("X-Test-Transport", m.marker)
	return &cloned
}

func (m *mockTransformer) TransformRequest(ctx context.Context, req *llm.Request) (*httpclient.Request, error) {
	payload := map[string]any{
		"model":       req.Model,
		"messages":    req.Messages,
		"temperature": 0.5,
		"max_tokens":  1000,
	}
	if m.includeEffort {
		payload["reasoning_effort"] = req.ReasoningEffort
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	return &httpclient.Request{
		Method:    "POST",
		URL:       "https://api.example.com/v1/chat/completions",
		Body:      body,
		APIFormat: string(m.requestAPIFormat),
	}, nil
}

func TestPersistentOutboundTransformer_TransformRequest_ReasoningEffortMapping(t *testing.T) {
	tests := []struct {
		name           string
		channelType    entchannel.Type
		userAgent      string
		wantEffort     string
		wantSecondRole string
	}{
		{
			name:           "Claude Code maps DeepSeek OpenAI outbound",
			channelType:    entchannel.TypeDeepseek,
			userAgent:      "claude-cli/2.1.170 (external, cli)",
			wantEffort:     "max",
			wantSecondRole: "user",
		},
		{
			name:           "Claude Code maps OpenCode OpenAI outbound",
			channelType:    entchannel.TypeOpencodeGo,
			userAgent:      "claude-cli/2.1.170 (external, cli)",
			wantEffort:     "max",
			wantSecondRole: "user",
		},
		{
			name:           "non Claude Code client gets the channel mapping too",
			channelType:    entchannel.TypeDeepseek,
			userAgent:      "codex_cli_rs/1.0",
			wantEffort:     "max",
			wantSecondRole: "system",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outbound := &mockTransformer{
				apiFormat:        llm.APIFormatGeminiContents,
				requestAPIFormat: llm.APIFormatOpenAIChatCompletion,
				includeEffort:    true,
			}
			selectedChannel := &biz.Channel{
				Channel: &ent.Channel{
					ID:   1,
					Name: tt.name,
					Type: tt.channelType,
					Settings: &objects.ChannelSettings{TransformOptions: objects.TransformOptions{
						ReasoningEffortMapping: []llm.ReasoningEffortMapping{{From: "xhigh", To: "max"}},
					}},
				},
				Outbound: outbound,
			}
			processor := &PersistentOutboundTransformer{
				wrapped: outbound,
				outboundLlmRequestMiddlewares: []pipeline.OutboundLlmRequestMiddleware{
					cc.SystemCacheCompatibility(),
				},
				state: &PersistenceState{
					ChannelModelsCandidates: []*ChannelModelsCandidate{{
						Channel:   selectedChannel,
						Models:    []biz.ChannelModelEntry{{RequestModel: "alias", ActualModel: "provider-model"}},
						APIFormat: llm.APIFormatOpenAIChatCompletion.String(),
					}},
				},
			}
			request := &llm.Request{
				Model:           "alias",
				ReasoningEffort: "xhigh",
				Messages: []llm.Message{
					{Role: "user", Content: llm.MessageContent{Content: lo.ToPtr("hello")}},
					{Role: "system", Content: llm.MessageContent{Content: lo.ToPtr("reminder")}},
				},
				RawRequest: &httpclient.Request{Headers: http.Header{
					"User-Agent": []string{tt.userAgent},
				}},
			}

			httpRequest, err := processor.TransformRequest(context.Background(), request)
			require.NoError(t, err)
			require.Equal(t, tt.wantEffort, gjson.GetBytes(httpRequest.Body, "reasoning_effort").String())
			require.Equal(t, tt.wantSecondRole, gjson.GetBytes(httpRequest.Body, "messages.1.role").String())
		})
	}
}

func TestPersistentOutboundTransformer_TransformRequest_AppliesSystemCompatibilityPerAttempt(t *testing.T) {
	tests := []struct {
		name          string
		formats       []llm.APIFormat
		expectedRoles []string
	}{
		{
			name:          "supported then unsupported",
			formats:       []llm.APIFormat{llm.APIFormatOpenAIChatCompletion, llm.APIFormatGeminiContents},
			expectedRoles: []string{"user", "system"},
		},
		{
			name:          "unsupported then supported",
			formats:       []llm.APIFormat{llm.APIFormatGeminiContents, llm.APIFormatOpenAIResponse},
			expectedRoles: []string{"system", "user"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidates := make([]*ChannelModelsCandidate, 0, len(tt.formats))
			for index, format := range tt.formats {
				outbound := &mockTransformer{apiFormat: format, requestAPIFormat: format}
				channel := &biz.Channel{
					Channel:  &ent.Channel{ID: index + 1, Name: format.String()},
					Outbound: outbound,
				}
				candidates = append(candidates, &ChannelModelsCandidate{
					Channel:   channel,
					Models:    []biz.ChannelModelEntry{{RequestModel: "alias", ActualModel: "provider-model"}},
					APIFormat: format.String(),
				})
			}

			state := &PersistenceState{ChannelModelsCandidates: candidates}
			_, processor := NewPersistentTransformers(state, nil, cc.SystemCacheCompatibility())
			request := &llm.Request{
				Model: "alias",
				Messages: []llm.Message{
					{Role: "system"},
					{Role: "user"},
					{Role: "system", Content: llm.MessageContent{Content: lo.ToPtr("reminder")}},
				},
				RawRequest: &httpclient.Request{Headers: http.Header{
					"User-Agent": []string{"claude-cli/2.1.170 (external, cli)"},
				}},
			}

			for attempt, expectedRole := range tt.expectedRoles {
				processor.state.CurrentCandidateIndex = attempt
				httpRequest, err := processor.TransformRequest(context.Background(), request)
				require.NoError(t, err)
				require.Equal(t, expectedRole, gjson.GetBytes(httpRequest.Body, "messages.2.role").String())
				require.Equal(t, "system", request.Messages[2].Role, "attempt middleware must not mutate the shared request")
			}
		})
	}
}

func (m *mockTransformer) TransformResponse(ctx context.Context, resp *httpclient.Response) (*llm.Response, error) {
	return &llm.Response{}, nil
}

func (m *mockTransformer) TransformStream(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
	return nil, nil
}

func (m *mockTransformer) TransformError(ctx context.Context, err *httpclient.Error) *llm.ResponseError {
	return nil
}

func (m *mockTransformer) AggregateStreamChunks(ctx context.Context, _ *httpclient.Request, chunks []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
	return m.aggregatedResponse, m.aggregatedMeta, m.aggregatedErr
}

func (m *mockTransformer) APIFormat() llm.APIFormat {
	if m.apiFormat != "" {
		return m.apiFormat
	}

	return llm.APIFormatOpenAIChatCompletion
}

func TestPersistentOutboundTransformer_TransformRequest_OriginalModelRestoration(t *testing.T) {
	tests := []struct {
		name               string
		originalModel      string
		inputModel         string
		actualModel        string
		expectedFinalModel string
	}{
		{
			name:               "no original model - should use candidate ActualModel",
			originalModel:      "",
			inputModel:         "gpt-4",
			actualModel:        "gpt-4",
			expectedFinalModel: "gpt-4",
		},
		{
			name:               "has original model - should use candidate ActualModel (not OriginalModel)",
			originalModel:      "gpt-3.5-turbo",
			inputModel:         "mapped-gpt-4",
			actualModel:        "gpt-4",
			expectedFinalModel: "gpt-4",
		},
		{
			name:               "candidate ActualModel different from input - should use ActualModel",
			originalModel:      "gpt-4",
			inputModel:         "mapped-gpt-4",
			actualModel:        "claude-3-opus",
			expectedFinalModel: "claude-3-opus",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup
			ctx := context.Background()

			channel := &biz.Channel{
				Channel: &ent.Channel{
					ID:              1,
					Name:            "test-channel",
					SupportedModels: []string{"gpt-4", "gpt-3.5-turbo"},
					Settings:        nil,
				},
				Outbound: &mockTransformer{},
			}

			processor := &PersistentOutboundTransformer{
				wrapped: &mockTransformer{},
				state: &PersistenceState{
					OriginalModel:    tt.originalModel,
					CurrentCandidate: &ChannelModelsCandidate{Channel: channel},
					ChannelModelsCandidates: []*ChannelModelsCandidate{
						{Channel: channel, Priority: 0, Models: []biz.ChannelModelEntry{{RequestModel: tt.inputModel, ActualModel: tt.actualModel}}},
					},
					CurrentCandidateIndex: 0,
					RequestExec:           &ent.RequestExecution{ID: 1}, // Dummy to skip creation
				},
			}

			text := "Hello"
			llmRequest := &llm.Request{
				Model: tt.inputModel,
				Messages: []llm.Message{
					{
						Role: "user",
						Content: llm.MessageContent{
							Content: &text,
						},
					},
				},
			}

			// Execute
			channelRequest, err := processor.TransformRequest(ctx, llmRequest)

			// Assert
			require.NoError(t, err)
			require.NotNil(t, channelRequest)

			// Verify model restoration in the request body
			bodyStr := string(channelRequest.Body)
			model := gjson.Get(bodyStr, "model")
			require.Equal(t, tt.expectedFinalModel, model.String())

			// Also verify the llmRequest was modified
			require.Equal(t, tt.expectedFinalModel, llmRequest.Model)
		})
	}
}

func TestPersistentOutboundTransformer_PrepareForRetry(t *testing.T) {
	// Setup
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test-channel",
		},
		Outbound: &mockTransformer{},
	}

	t.Run("single model, retry should trigger 'reuse same model' logic", func(t *testing.T) {
		// Case: single model, retry should trigger "reuse same model" logic
		processor := &PersistentOutboundTransformer{
			wrapped: &mockTransformer{},
			state: &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{
					Channel: channel,
					Models: []biz.ChannelModelEntry{
						{RequestModel: "gpt-4", ActualModel: "gpt-4"},
					},
				},
				CurrentModelIndex: 0,
				RequestExec:       &ent.RequestExecution{ID: 1},
			},
		}

		// Execute PrepareForRetry
		// It should reset RequestExec and do not increase the CurrentModelIndex
		err := processor.PrepareForRetry(ctx)

		// Assert
		require.NoError(t, err)
		require.Zero(t, processor.state.CurrentModelIndex)
		require.Nil(t, processor.state.RequestExec)
	})

	t.Run("multiple models, retry should trigger 'reuse same model' logic", func(t *testing.T) {
		// Case: multiple models, retry should trigger "reuse same model" logic
		processor := &PersistentOutboundTransformer{
			wrapped: &mockTransformer{},
			state: &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{
					Channel: channel,
					Models: []biz.ChannelModelEntry{
						{RequestModel: "gpt-4", ActualModel: "gpt-4"},
						{RequestModel: "gpt-3.5-turbo", ActualModel: "gpt-3.5-turbo"},
					},
				},
				CurrentModelIndex: 0,
				RequestExec:       &ent.RequestExecution{ID: 1},
			},
		}

		// Execute PrepareForRetry
		// It should reset RequestExec and do increased the CurrentModelIndex
		err := processor.PrepareForRetry(ctx)

		// Assert
		require.NoError(t, err)
		require.Equal(t, 1, processor.state.CurrentModelIndex)
		require.Nil(t, processor.state.RequestExec)
	})
}

func TestPersistentOutboundTransformer_PrepareForRetry_UsesCandidateAPIFormatOutbound(t *testing.T) {
	ctx := context.Background()

	primaryOutbound := &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion}
	embeddingOutbound := &mockTransformer{apiFormat: llm.APIFormatOpenAIEmbedding}
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test-channel",
		},
		Outbound: primaryOutbound,
		Outbounds: map[string]transformer.Outbound{
			llm.APIFormatOpenAIEmbedding.String(): embeddingOutbound,
		},
	}

	processor := &PersistentOutboundTransformer{
		wrapped: primaryOutbound,
		state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{
				Channel:   channel,
				APIFormat: llm.APIFormatOpenAIEmbedding.String(),
				Models: []biz.ChannelModelEntry{
					{RequestModel: "text-embedding-3-small", ActualModel: "text-embedding-3-small"},
					{RequestModel: "text-embedding-3-large", ActualModel: "text-embedding-3-large"},
				},
			},
			CurrentModelIndex: 0,
			RequestExec:       &ent.RequestExecution{ID: 1},
		},
	}

	err := processor.PrepareForRetry(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, processor.state.CurrentModelIndex)
	require.Same(t, embeddingOutbound, processor.wrapped)
}

func TestPersistentOutboundTransformer_PrepareForRetry_RefreshesModelAPIFormat(t *testing.T) {
	ctx := context.Background()
	ch := &biz.Channel{Channel: &ent.Channel{
		ID:   1,
		Name: "multi-model",
		Endpoints: []objects.ChannelEndpoint{
			{APIFormat: llm.APIFormatOpenAIChatCompletion.String()},
			{APIFormat: llm.APIFormatOpenAIResponse.String()},
			{APIFormat: llm.APIFormatAnthropicMessage.String()},
		},
		Settings: &objects.ChannelSettings{ModelProtocols: []objects.ModelProtocol{
			{Model: "model-a", APIFormats: []string{llm.APIFormatAnthropicMessage.String()}},
			{Model: "model-b", APIFormats: []string{llm.APIFormatOpenAIResponse.String()}},
		}},
	}}
	req := &llm.Request{
		Model:       "requested-model",
		RequestType: llm.RequestTypeChat,
		APIFormat:   llm.APIFormatOpenAIChatCompletion,
	}
	candidate := &ChannelModelsCandidate{
		Channel: ch,
		Models: []biz.ChannelModelEntry{
			{RequestModel: "model-a", ActualModel: "model-a"},
			{RequestModel: "model-b", ActualModel: "model-b"},
		},
	}
	populateAPIFormat(ctx, []*ChannelModelsCandidate{candidate}, req)

	processor := &PersistentOutboundTransformer{
		state: &PersistenceState{
			CurrentCandidate:  candidate,
			CurrentModelIndex: 0,
			OriginalModel:     req.Model,
			LlmRequest:        req,
			RequestExec:       &ent.RequestExecution{ID: 1},
		},
	}

	require.Equal(t, llm.APIFormatAnthropicMessage.String(), candidate.APIFormat)
	require.NoError(t, processor.PrepareForRetry(ctx))
	require.Equal(t, 1, processor.state.CurrentModelIndex)
	require.Equal(t, llm.APIFormatOpenAIResponse.String(), candidate.APIFormat)
}

func TestPersistentOutboundTransformer_NextChannel_UsesCandidateAPIFormatOutbound(t *testing.T) {
	ctx := context.Background()

	primaryOutbound := &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion}
	embeddingOutbound := &mockTransformer{apiFormat: llm.APIFormatOpenAIEmbedding}
	chatChannel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "chat-channel",
		},
		Outbound: primaryOutbound,
	}
	embeddingChannel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   2,
			Name: "embedding-channel",
		},
		Outbound: primaryOutbound,
		Outbounds: map[string]transformer.Outbound{
			llm.APIFormatOpenAIEmbedding.String(): embeddingOutbound,
		},
	}

	processor := &PersistentOutboundTransformer{
		wrapped: primaryOutbound,
		state: &PersistenceState{
			CurrentCandidateIndex: 0,
			ChannelModelsCandidates: []*ChannelModelsCandidate{
				{
					Channel: chatChannel,
					Models:  []biz.ChannelModelEntry{{RequestModel: "gpt-4o-mini", ActualModel: "gpt-4o-mini"}},
				},
				{
					Channel:   embeddingChannel,
					APIFormat: llm.APIFormatOpenAIEmbedding.String(),
					Models:    []biz.ChannelModelEntry{{RequestModel: "text-embedding-3-small", ActualModel: "text-embedding-3-small"}},
				},
			},
		},
	}

	err := processor.NextChannel(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, processor.state.CurrentCandidateIndex)
	require.Same(t, embeddingChannel, processor.state.CurrentCandidate.Channel)
	require.Same(t, embeddingOutbound, processor.wrapped)
}

func TestFinalizeTransportRequestUsesSwitchedCandidate(t *testing.T) {
	firstOutbound := new(mockTransportFinalizer)
	firstOutbound.mockTransformer = new(mockTransformer)
	firstOutbound.marker = "websocket"
	secondOutbound := new(mockTransportFinalizer)
	secondOutbound.mockTransformer = new(mockTransformer)
	secondOutbound.marker = "http"

	firstEntChannel := new(ent.Channel)
	firstEntChannel.ID = 1
	firstEntChannel.Name = "websocket"
	firstChannel := new(biz.Channel)
	firstChannel.Channel = firstEntChannel
	firstChannel.Outbound = firstOutbound
	var firstModel biz.ChannelModelEntry
	firstModel.RequestModel = "gpt-5"
	firstModel.ActualModel = "gpt-5"
	firstCandidate := new(ChannelModelsCandidate)
	firstCandidate.Channel = firstChannel
	firstCandidate.Models = []biz.ChannelModelEntry{firstModel}

	secondEntChannel := new(ent.Channel)
	secondEntChannel.ID = 2
	secondEntChannel.Name = "http"
	secondChannel := new(biz.Channel)
	secondChannel.Channel = secondEntChannel
	secondChannel.Outbound = secondOutbound
	var secondModel biz.ChannelModelEntry
	secondModel.RequestModel = "gpt-5"
	secondModel.ActualModel = "gpt-5"
	secondCandidate := new(ChannelModelsCandidate)
	secondCandidate.Channel = secondChannel
	secondCandidate.Models = []biz.ChannelModelEntry{secondModel}

	state := new(PersistenceState)
	state.CurrentCandidateIndex = 0
	state.ChannelModelsCandidates = []*ChannelModelsCandidate{firstCandidate, secondCandidate}
	processor := new(PersistentOutboundTransformer)
	processor.wrapped = firstOutbound
	processor.state = state
	middleware := finalizeTransportRequest(processor)
	request := new(httpclient.Request)
	request.Headers = make(http.Header)

	first, err := middleware.OnOutboundRawRequest(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, "websocket", first.Headers.Get("X-Test-Transport"))

	require.NoError(t, processor.NextChannel(context.Background()))
	second, err := middleware.OnOutboundRawRequest(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, "http", second.Headers.Get("X-Test-Transport"))
}

func TestSelectOutboundForCandidate(t *testing.T) {
	primaryOutbound := &mockTransformer{apiFormat: llm.APIFormatOpenAIChatCompletion}
	embeddingOutbound := &mockTransformer{apiFormat: llm.APIFormatOpenAIEmbedding}

	t.Run("nil candidate returns nil", func(t *testing.T) {
		require.Nil(t, selectOutboundForCandidate(nil))
	})

	t.Run("candidate with nil channel returns nil", func(t *testing.T) {
		candidate := &ChannelModelsCandidate{APIFormat: llm.APIFormatOpenAIEmbedding.String()}
		require.Nil(t, selectOutboundForCandidate(candidate))
	})

	t.Run("api format set and found in outbounds returns matching outbound", func(t *testing.T) {
		channel := &biz.Channel{
			Channel:   &ent.Channel{ID: 1, Name: "test"},
			Outbound:  primaryOutbound,
			Outbounds: map[string]transformer.Outbound{llm.APIFormatOpenAIEmbedding.String(): embeddingOutbound},
		}
		candidate := &ChannelModelsCandidate{
			Channel:   channel,
			APIFormat: llm.APIFormatOpenAIEmbedding.String(),
		}
		require.Same(t, embeddingOutbound, selectOutboundForCandidate(candidate))
	})

	t.Run("api format set but not in outbounds falls back to channel outbound", func(t *testing.T) {
		channel := &biz.Channel{
			Channel:   &ent.Channel{ID: 1, Name: "test"},
			Outbound:  primaryOutbound,
			Outbounds: map[string]transformer.Outbound{},
		}
		candidate := &ChannelModelsCandidate{
			Channel:   channel,
			APIFormat: llm.APIFormatOpenAIEmbedding.String(),
		}
		require.Same(t, primaryOutbound, selectOutboundForCandidate(candidate))
	})

	t.Run("nil outbounds falls back to channel outbound", func(t *testing.T) {
		channel := &biz.Channel{
			Channel:  &ent.Channel{ID: 1, Name: "test"},
			Outbound: primaryOutbound,
		}
		candidate := &ChannelModelsCandidate{
			Channel:   channel,
			APIFormat: llm.APIFormatOpenAIEmbedding.String(),
		}
		require.Same(t, primaryOutbound, selectOutboundForCandidate(candidate))
	})

	t.Run("empty api format falls back to channel outbound", func(t *testing.T) {
		channel := &biz.Channel{
			Channel:   &ent.Channel{ID: 1, Name: "test"},
			Outbound:  primaryOutbound,
			Outbounds: map[string]transformer.Outbound{llm.APIFormatOpenAIEmbedding.String(): embeddingOutbound},
		}
		candidate := &ChannelModelsCandidate{
			Channel:   channel,
			APIFormat: "",
		}
		require.Same(t, primaryOutbound, selectOutboundForCandidate(candidate))
	})
}

func TestPersistentOutboundTransformer_TransformRequest_ResetsStreamCompletedForNewAttempt(t *testing.T) {
	ctx := context.Background()

	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:              1,
			Name:            "test-channel",
			SupportedModels: []string{"gpt-4"},
		},
		Outbound: &mockTransformer{},
	}

	processor := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{},
		state: &PersistenceState{
			StreamCompleted: true,
			ChannelModelsCandidates: []*ChannelModelsCandidate{
				{Channel: channel, Priority: 0, Models: []biz.ChannelModelEntry{{RequestModel: "gpt-4", ActualModel: "gpt-4"}}},
			},
			CurrentCandidateIndex: 0,
			RequestExec:           &ent.RequestExecution{ID: 1},
		},
	}

	text := "Hello"
	llmRequest := &llm.Request{
		Model: "gpt-4",
		Messages: []llm.Message{{
			Role: "user",
			Content: llm.MessageContent{
				Content: &text,
			},
		}},
	}

	_, err := processor.TransformRequest(ctx, llmRequest)
	require.NoError(t, err)
	require.False(t, processor.state.StreamCompleted)
}

func TestPersistentOutboundTransformer_CanRetry(t *testing.T) {
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test-channel",
		},
		Outbound: &mockTransformer{},
	}

	retryableErr := &httpclient.Error{StatusCode: http.StatusTooManyRequests}
	nonRetryableErr := &httpclient.Error{StatusCode: http.StatusBadRequest}

	t.Run("no current candidate", func(t *testing.T) {
		outbound := &PersistentOutboundTransformer{
			wrapped: &mockTransformer{},
			state: &PersistenceState{
				CurrentCandidate: nil,
			},
		}

		require.False(t, outbound.CanRetry(retryableErr))
	})

	t.Run("nil error", func(t *testing.T) {
		outbound := &PersistentOutboundTransformer{
			wrapped: &mockTransformer{},
			state: &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{
					Channel: channel,
					Models:  []biz.ChannelModelEntry{{RequestModel: "gpt-4", ActualModel: "gpt-4"}},
				},
			},
		}

		require.False(t, outbound.CanRetry(nil))
	})

	t.Run("non-retryable error", func(t *testing.T) {
		outbound := &PersistentOutboundTransformer{
			wrapped: &mockTransformer{},
			state: &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{
					Channel: channel,
					Models:  []biz.ChannelModelEntry{{RequestModel: "gpt-4", ActualModel: "gpt-4"}},
				},
			},
		}

		require.False(t, outbound.CanRetry(nonRetryableErr))
	})

	t.Run("skip-by-circuit-breaker should not trigger same-channel retry", func(t *testing.T) {
		outbound := &PersistentOutboundTransformer{
			wrapped: &mockTransformer{},
			state: &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{
					Channel: channel,
					Models: []biz.ChannelModelEntry{
						{RequestModel: "gpt-4", ActualModel: "gpt-4"},
						{RequestModel: "gpt-3.5-turbo", ActualModel: "gpt-3.5-turbo"},
					},
				},
				CurrentModelIndex: 0,
			},
		}

		require.False(t, outbound.CanRetry(errSkipCandidateByCircuitBreaker))
	})

	t.Run("sticky preference neither cancels nor extends configured retries", func(t *testing.T) {
		first := duduFailoverCandidate(t, 1, "https://first.invalid", entchannel.TypeOpenai)
		first.TraceSticky = true
		first.Models = append(first.Models, biz.ChannelModelEntry{RequestModel: "fixture", ActualModel: "alternate"})
		peer := duduFailoverCandidate(t, 2, "https://next.invalid", entchannel.TypeOpenai)
		state, inbound, outbound, exec := newDuduFailoverFixture(t, first, peer)
		state.preOutput = &preOutputRoutes{}
		state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
		exec.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
			if id == 1 {
				return nil, retryableErr
			}
			return duduFailoverResponse(req, buildMockOpenAIResponse("answer", "fixture", "peer answer", 1, 1)), nil
		}
		pipe := pipeline.NewFactory(exec).Pipeline(inbound, outbound, pipeline.WithRetry(1, 2, 0), pipeline.WithErrorInterception())
		result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
		require.NoError(t, err)
		require.Equal(t, []int{1, 1, 1, 2}, exec.calls)
		require.Contains(t, string(result.Response.Body), "peer answer")
	})

	t.Run("auto-aggregate empty errors are retryable", func(t *testing.T) {
		for _, retryErr := range []error{
			fmt.Errorf("failed to auto-aggregate streaming response: %w", pipeline.ErrEmptyResponse),
			fmt.Errorf("failed to auto-aggregate streaming response: %w", pipeline.ErrEmptyStreamChunks),
			fmt.Errorf("failed to auto-aggregate streaming response: %w", pipeline.ErrEmptyAggregatedBody),
		} {
			outbound := &PersistentOutboundTransformer{
				wrapped: &mockTransformer{},
				state: &PersistenceState{
					CurrentCandidate: &ChannelModelsCandidate{
						Channel: channel,
						Models:  []biz.ChannelModelEntry{{RequestModel: "gpt-4", ActualModel: "gpt-4"}},
					},
					CurrentModelIndex: 0,
				},
			}

			require.True(t, outbound.CanRetry(retryErr))
		}
	})
}

func TestShouldForceStreamingForCandidate(t *testing.T) {
	newCandidate := func(policy objects.CapabilityPolicy, apiFormat llm.APIFormat) *ChannelModelsCandidate {
		return &ChannelModelsCandidate{
			APIFormat: apiFormat.String(),
			Channel: &biz.Channel{
				Channel: &ent.Channel{
					Policies: objects.ChannelPolicies{Stream: policy},
				},
			},
		}
	}

	t.Run("supported require-stream fallback request forces streaming", func(t *testing.T) {
		require.True(t, shouldForceStreamingForCandidate(
			newCandidate(objects.CapabilityPolicyRequire, llm.APIFormatOpenAIChatCompletion),
			&llm.Request{RequestType: llm.RequestTypeChat, APIFormat: llm.APIFormatOpenAIChatCompletion},
		))
	})

	t.Run("native non-stream candidate does not force streaming", func(t *testing.T) {
		require.False(t, shouldForceStreamingForCandidate(
			newCandidate(objects.CapabilityPolicyUnlimited, llm.APIFormatOpenAIChatCompletion),
			&llm.Request{RequestType: llm.RequestTypeChat, APIFormat: llm.APIFormatOpenAIChatCompletion},
		))
	})

	t.Run("unsupported embedding request does not force streaming", func(t *testing.T) {
		require.False(t, shouldForceStreamingForCandidate(
			newCandidate(objects.CapabilityPolicyRequire, llm.APIFormatOpenAIEmbedding),
			&llm.Request{RequestType: llm.RequestTypeEmbedding, APIFormat: llm.APIFormatOpenAIEmbedding},
		))
	})

	t.Run("unsupported compact request does not force streaming", func(t *testing.T) {
		require.False(t, shouldForceStreamingForCandidate(
			newCandidate(objects.CapabilityPolicyRequire, llm.APIFormatOpenAIResponseCompact),
			&llm.Request{RequestType: llm.RequestTypeCompact, APIFormat: llm.APIFormatOpenAIResponseCompact},
		))
	})

	t.Run("client requested stream keeps existing streaming path", func(t *testing.T) {
		require.False(t, shouldForceStreamingForCandidate(
			newCandidate(objects.CapabilityPolicyRequire, llm.APIFormatOpenAIChatCompletion),
			&llm.Request{Stream: lo.ToPtr(true), RequestType: llm.RequestTypeChat, APIFormat: llm.APIFormatOpenAIChatCompletion},
		))
	})
}

func TestIsCompletedAggregatedOutboundResponse(t *testing.T) {
	t.Run("usage with completion tokens means completed", func(t *testing.T) {
		require.True(t, isCompletedAggregated(llm.ResponseMeta{Usage: &llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}}))
	})

	t.Run("usage with zero completion tokens is not completed", func(t *testing.T) {
		require.False(t, isCompletedAggregated(llm.ResponseMeta{Usage: &llm.Usage{PromptTokens: 10, CompletionTokens: 0, TotalTokens: 10}}))
	})

	t.Run("response id without usage is not completed", func(t *testing.T) {
		require.False(t, isCompletedAggregated(llm.ResponseMeta{ID: "resp_123"}))
	})

	t.Run("explicit completed flag is completed", func(t *testing.T) {
		require.True(t, isCompletedAggregated(llm.ResponseMeta{ID: llm.SpeechStreamResponseID, Completed: true}))
	})

	t.Run("speech stream aggregate id alone is not completed", func(t *testing.T) {
		require.False(t, isCompletedAggregated(llm.ResponseMeta{ID: llm.SpeechStreamResponseID}))
	})

	t.Run("missing usage and id is not completed", func(t *testing.T) {
		require.False(t, isCompletedAggregated(llm.ResponseMeta{}))
	})
}

type sliceEventStream struct {
	events []*httpclient.StreamEvent
	index  int
	err    error
	closed bool
}

func (s *sliceEventStream) Next() bool {
	if s.index >= len(s.events) {
		return false
	}

	s.index++
	return true
}

func (s *sliceEventStream) Current() *httpclient.StreamEvent {
	if s.index == 0 || s.index > len(s.events) {
		return nil
	}

	return s.events[s.index-1]
}

func (s *sliceEventStream) Err() error {
	return s.err
}

func (s *sliceEventStream) Close() error {
	s.closed = true
	return nil
}

func TestOutboundPersistentStream_Close_AggregatedResponsesCompletionHandling(t *testing.T) {
	ctx := context.Background()
	ctx = authz.WithTestBypass(ctx)

	t.Run("response in_progress without terminal event is not completed", func(t *testing.T) {
		client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
		defer client.Close()

		ctx := ent.NewContext(ctx, client)
		project := createTestProject(t, ctx, client)
		ch := createTestChannel(t, ctx, client)
		_, requestService, systemService, usageLogService := setupTestServices(t, client)
		require.NoError(t, systemService.SetStoragePolicy(ctx, &biz.StoragePolicy{
			StoreChunks:       true,
			StoreRequestBody:  true,
			StoreResponseBody: true,
		}))

		req, err := client.Request.Create().
			SetProjectID(project.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4.1").
			SetStatus(request.StatusPending).
			SetRequestBody([]byte(`{"stream":true}`)).
			Save(ctx)
		require.NoError(t, err)

		exec, err := client.RequestExecution.Create().
			SetRequestID(req.ID).
			SetProjectID(project.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4.1").
			SetRequestBody([]byte(`{"stream":true}`)).
			SetFormat("openai/responses").
			SetStatus(requestexecution.StatusPending).
			SetStream(true).
			Save(ctx)
		require.NoError(t, err)

		partialEvent := &httpclient.StreamEvent{Type: "response.in_progress", Data: []byte(`{"type":"response.in_progress"}`)}
		stream := &sliceEventStream{
			events: []*httpclient.StreamEvent{partialEvent},
		}
		transformer := &mockTransformer{
			apiFormat:          llm.APIFormatOpenAIResponse,
			aggregatedResponse: []byte(`{"id":"resp_123","status":"in_progress"}`),
		}
		state := &PersistenceState{}

		persistentStream := NewOutboundPersistentStream(ctx, stream, req, exec, requestService, usageLogService, transformer, nil, state)
		for persistentStream.Next() {
			_ = persistentStream.Current()
		}
		require.NoError(t, persistentStream.Close())

		dbExec, err := client.RequestExecution.Get(ctx, exec.ID)
		require.NoError(t, err)
		require.NotEqual(t, requestexecution.StatusCompleted, dbExec.Status)
		require.Equal(t, requestexecution.StatusFailed, dbExec.Status)
		require.Contains(t, dbExec.ErrorMessage, "stream ended without terminal event or completed response")
		require.False(t, state.StreamCompleted)

		storeChunks, err := systemService.StoreChunks(ctx)
		require.NoError(t, err)
		require.True(t, storeChunks, "store_chunks should be enabled for this test")

		// Incomplete streams must still persist buffered chunks for debugging.
		require.Len(t, dbExec.ResponseChunks, 1, "failed execution should keep response_chunks in DB")
	})

	t.Run("aggregated completed response without terminal event is completed", func(t *testing.T) {
		client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
		defer client.Close()

		ctx := ent.NewContext(ctx, client)
		project := createTestProject(t, ctx, client)
		ch := createTestChannel(t, ctx, client)
		_, requestService, _, usageLogService := setupTestServices(t, client)

		req, err := client.Request.Create().
			SetProjectID(project.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4.1").
			SetStatus(request.StatusPending).
			SetRequestBody([]byte(`{"stream":true}`)).
			Save(ctx)
		require.NoError(t, err)

		exec, err := client.RequestExecution.Create().
			SetRequestID(req.ID).
			SetProjectID(project.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4.1").
			SetRequestBody([]byte(`{"stream":true}`)).
			SetFormat("openai/responses").
			SetStatus(requestexecution.StatusPending).
			SetStream(true).
			Save(ctx)
		require.NoError(t, err)

		aggregated := []byte(`{"id":"resp_456","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"hi"}]}]}`)
		stream := &sliceEventStream{
			events: []*httpclient.StreamEvent{{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","delta":"hi"}`)}},
		}
		transformer := &mockTransformer{
			apiFormat:          llm.APIFormatOpenAIResponse,
			aggregatedResponse: aggregated,
			aggregatedMeta: llm.ResponseMeta{
				ID: "resp_456",
				Usage: &llm.Usage{
					PromptTokens:     10,
					CompletionTokens: 2,
					TotalTokens:      12,
				},
			},
		}
		state := &PersistenceState{}

		persistentStream := NewOutboundPersistentStream(ctx, stream, req, exec, requestService, usageLogService, transformer, nil, state)
		for persistentStream.Next() {
			_ = persistentStream.Current()
		}
		require.NoError(t, persistentStream.Close())

		dbExec, err := client.RequestExecution.Get(ctx, exec.ID)
		require.NoError(t, err)
		require.Equal(t, requestexecution.StatusCompleted, dbExec.Status)
		require.JSONEq(t, string(aggregated), string(dbExec.ResponseBody))
		require.Equal(t, "resp_456", dbExec.ExternalID)
		require.True(t, state.StreamCompleted)
	})

	t.Run("canceled client with aggregated completed response is still completed", func(t *testing.T) {
		client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
		defer client.Close()

		baseCtx := ent.NewContext(ctx, client)
		project := createTestProject(t, baseCtx, client)
		ch := createTestChannel(t, baseCtx, client)
		_, requestService, _, usageLogService := setupTestServices(t, client)

		req, err := client.Request.Create().
			SetProjectID(project.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4.1").
			SetStatus(request.StatusPending).
			SetRequestBody([]byte(`{"stream":true}`)).
			Save(baseCtx)
		require.NoError(t, err)

		exec, err := client.RequestExecution.Create().
			SetRequestID(req.ID).
			SetProjectID(project.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4.1").
			SetRequestBody([]byte(`{"stream":true}`)).
			SetFormat("openai/responses").
			SetStatus(requestexecution.StatusPending).
			SetStream(true).
			Save(baseCtx)
		require.NoError(t, err)

		aggregated := []byte(`{"id":"resp_codex_like","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}`)
		stream := &sliceEventStream{
			events: []*httpclient.StreamEvent{{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","delta":"done"}`)}},
			err:    context.Canceled,
		}
		transformer := &mockTransformer{
			apiFormat:          llm.APIFormatOpenAIResponse,
			aggregatedResponse: aggregated,
			aggregatedMeta: llm.ResponseMeta{
				ID: "resp_codex_like",
				Usage: &llm.Usage{
					PromptTokens:     20,
					CompletionTokens: 1,
					TotalTokens:      21,
				},
			},
		}
		state := &PersistenceState{}

		requestCtx, cancel := context.WithCancel(baseCtx)
		cancel()

		persistentStream := NewOutboundPersistentStream(requestCtx, stream, req, exec, requestService, usageLogService, transformer, nil, state)
		for persistentStream.Next() {
			_ = persistentStream.Current()
		}
		require.NoError(t, persistentStream.Close())

		dbExec, err := client.RequestExecution.Get(baseCtx, exec.ID)
		require.NoError(t, err)
		require.Equal(t, requestexecution.StatusCompleted, dbExec.Status)
		require.JSONEq(t, string(aggregated), string(dbExec.ResponseBody))
		require.Equal(t, "resp_codex_like", dbExec.ExternalID)
		require.True(t, state.StreamCompleted)
	})

	t.Run("canceled client after finish reason is still completed without done or usage", func(t *testing.T) {
		client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
		defer client.Close()

		baseCtx := ent.NewContext(ctx, client)
		project := createTestProject(t, baseCtx, client)
		ch := createTestChannel(t, baseCtx, client)
		_, requestService, _, usageLogService := setupTestServices(t, client)

		req, err := client.Request.Create().
			SetProjectID(project.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4.1").
			SetStatus(request.StatusPending).
			SetRequestBody([]byte(`{"stream":true}`)).
			Save(baseCtx)
		require.NoError(t, err)

		exec, err := client.RequestExecution.Create().
			SetRequestID(req.ID).
			SetProjectID(project.ID).
			SetChannelID(ch.ID).
			SetModelID("gpt-4.1").
			SetRequestBody([]byte(`{"stream":true}`)).
			SetFormat("openai/chat_completions").
			SetStatus(requestexecution.StatusPending).
			SetStream(true).
			Save(baseCtx)
		require.NoError(t, err)

		finalChunk := &httpclient.StreamEvent{
			Data: []byte(`{"id":"chatcmpl_complete","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`),
		}
		stream := &sliceEventStream{events: []*httpclient.StreamEvent{finalChunk}}
		aggregated := []byte(`{"id":"chatcmpl_complete","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
		transformer := &mockTransformer{
			apiFormat:          llm.APIFormatOpenAIChatCompletion,
			aggregatedResponse: aggregated,
			aggregatedMeta:     llm.ResponseMeta{ID: "chatcmpl_complete"},
		}
		state := &PersistenceState{}

		requestCtx, cancel := context.WithCancel(baseCtx)
		persistentStream := NewOutboundPersistentStream(requestCtx, stream, req, exec, requestService, usageLogService, transformer, nil, state)
		require.True(t, persistentStream.Next())
		require.Equal(t, finalChunk, persistentStream.Current())
		require.True(t, state.StreamCompleted)

		// Simulate the agent closing its SSE request immediately after consuming
		// the final semantic response, before a trailing [DONE] can be consumed.
		cancel()
		require.NoError(t, persistentStream.Close())

		dbExec, err := client.RequestExecution.Get(baseCtx, exec.ID)
		require.NoError(t, err)
		require.Equal(t, requestexecution.StatusCompleted, dbExec.Status)
		require.Empty(t, dbExec.ErrorMessage)
		require.JSONEq(t, string(aggregated), string(dbExec.ResponseBody))
	})
}

func TestPersistentOutboundTransformer_TransformRequest_WithPrepopulatedState(t *testing.T) {
	// Setup
	ctx := context.Background()

	// Pre-populate channels (now done by inbound transformer)
	testChannel := &biz.Channel{
		Channel: &ent.Channel{
			ID:              1,
			Name:            "test-channel",
			SupportedModels: []string{"gpt-4", "gpt-3.5-turbo"}, // Add gpt-3.5-turbo
			Settings:        nil,
		},
		Outbound: &mockTransformer{},
	}

	processor := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{},
		state: &PersistenceState{
			OriginalModel: "gpt-3.5-turbo",
			ChannelModelsCandidates: []*ChannelModelsCandidate{
				{Channel: testChannel, Priority: 0, Models: []biz.ChannelModelEntry{{RequestModel: "gpt-3.5-turbo", ActualModel: "gpt-3.5-turbo"}}},
			}, // Pre-populated by inbound
			CurrentCandidateIndex: 0,
			RequestExec:           &ent.RequestExecution{ID: 1}, // Dummy to skip creation
		},
	}

	text := "Hello"
	llmRequest := &llm.Request{
		Model: "mapped-gpt-4", // This was mapped by inbound transformer
		Messages: []llm.Message{
			{
				Role: "user",
				Content: llm.MessageContent{
					Content: &text,
				},
			},
		},
	}

	// Execute
	channelRequest, err := processor.TransformRequest(ctx, llmRequest)

	// Assert
	require.NoError(t, err)
	require.NotNil(t, channelRequest)

	// Verify original model was restored
	require.Equal(t, "gpt-3.5-turbo", llmRequest.Model)

	// Verify channel was used
	require.Equal(t, testChannel, processor.state.CurrentCandidate.Channel)
}

func TestFilterResponseCustomToolMessagesForNonResponsesOutbound(t *testing.T) {
	baseRequest := &llm.Request{
		APIFormat: llm.APIFormatOpenAIResponse,
		Messages: []llm.Message{
			{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{
					{
						ID:   "call_custom_1",
						Type: llm.ToolTypeResponsesCustomTool,
						ResponseCustomToolCall: &llm.ResponseCustomToolCall{
							CallID: "call_custom_1",
							Name:   "apply_patch",
							Input:  "*** Begin Patch\n*** End Patch\n",
						},
					},
					{
						ID:   "call_function_1",
						Type: llm.ToolTypeFunction,
						Function: llm.FunctionCall{
							Name:      "get_weather",
							Arguments: "{}",
						},
					},
				},
			},
			{
				Role:       "tool",
				ToolCallID: func() *string { v := "call_custom_1"; return &v }(),
				Content: llm.MessageContent{
					Content: func() *string { v := "custom"; return &v }(),
				},
			},
			{
				Role:       "tool",
				ToolCallID: func() *string { v := "call_function_1"; return &v }(),
				Content: llm.MessageContent{
					Content: func() *string { v := "function"; return &v }(),
				},
			},
		},
	}

	t.Run("filters when inbound is responses and outbound is not", func(t *testing.T) {
		got := filterResponseCustomToolMessagesForNonResponsesOutbound(baseRequest, llm.APIFormatOpenAIChatCompletion)
		require.NotSame(t, baseRequest, got)
		require.Len(t, got.Messages, 2)
		require.Len(t, got.Messages[0].ToolCalls, 1)
		require.Equal(t, llm.ToolTypeFunction, got.Messages[0].ToolCalls[0].Type)
		require.NotNil(t, got.Messages[1].ToolCallID)
		require.Equal(t, "call_function_1", *got.Messages[1].ToolCallID)
	})

	t.Run("does not filter when outbound is responses", func(t *testing.T) {
		got := filterResponseCustomToolMessagesForNonResponsesOutbound(baseRequest, llm.APIFormatOpenAIResponse)
		require.Same(t, baseRequest, got)
	})

	t.Run("does not filter when inbound is not responses", func(t *testing.T) {
		nonResponsesReq := *baseRequest
		nonResponsesReq.APIFormat = llm.APIFormatOpenAIChatCompletion
		got := filterResponseCustomToolMessagesForNonResponsesOutbound(&nonResponsesReq, llm.APIFormatOpenAIChatCompletion)
		require.Same(t, &nonResponsesReq, got)
	})
}

// Exercise the actual attempt finalizer and admission path. A raw 429 alone
// is not a cooldown. A positive Retry-After applies to every model on the route.
func checkRateLimitRetrySequence(t *testing.T, headers http.Header, multipleModels bool, cooldown time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		first := duduFailoverCandidate(t, 1, "https://one.invalid/v1", entchannel.TypeOpenai)
		backup := duduFailoverCandidate(t, 2, "https://two.invalid/v1", entchannel.TypeOpenai)
		if multipleModels {
			first.Models = append(first.Models, biz.ChannelModelEntry{RequestModel: "fixture", ActualModel: "alternate"})
		}
		state, inbound, outbound, exec := newDuduFailoverFixture(t, first, backup)
		state.preOutput = &preOutputRoutes{}
		state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
		tracker := NewChannelRequestTracker()
		var models []string
		exec.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
			models = append(models, gjson.GetBytes(req.Body, "model").String())
			if id == 1 {
				return nil, &httpclient.Error{StatusCode: http.StatusTooManyRequests, Headers: headers, Body: []byte(`{"error":{"message":"busy"}}`)}
			}
			return duduFailoverResponse(req, buildMockOpenAIResponse("answer", "fixture", "peer recovered", 1, 1)), nil
		}
		pipe := pipeline.NewFactory(exec).Pipeline(inbound, outbound,
			pipeline.WithErrorInterception(), pipeline.WithRetry(1, 2, time.Second),
			pipeline.WithMiddlewares(withRateLimitAdmission(outbound.PersistentOutboundTransformer, tracker), withRateLimitTracking(outbound.PersistentOutboundTransformer, tracker)))
		start := time.Now()
		result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
		require.NoError(t, err)
		require.Contains(t, string(result.Response.Body), "peer recovered")
		if cooldown > 0 {
			require.Equal(t, []int{1, 2}, exec.calls)
			require.Equal(t, []string{"fixture", "fixture"}, models)
			require.Zero(t, time.Since(start), "a cooling route must not delay a healthy peer")
			until, ok := tracker.GetCooldownUntil(1)
			require.True(t, ok)
			require.Equal(t, cooldown, until.Sub(start))
			return
		}
		require.Equal(t, []int{1, 1, 1, 2}, exec.calls)
		require.Equal(t, 2*time.Second, time.Since(start))
		require.False(t, tracker.IsCoolingDown(1))
		if multipleModels {
			require.Equal(t, []string{"fixture", "alternate", "alternate", "fixture"}, models)
		}
	})
}

func TestPersistentOutboundTransformer_CanRetry_429_WithRetryAfter(t *testing.T) {
	t.Run("explicit cooldown", func(t *testing.T) {
		checkRateLimitRetrySequence(t, http.Header{"Retry-After": {"30"}}, false, 30*time.Second)
	})
	t.Run("cooldown alongside other headers", func(t *testing.T) {
		checkRateLimitRetrySequence(t, http.Header{"Retry-After": {"60"}, "Content-Type": {"application/json"}}, false, time.Minute)
	})
}

func TestPersistentOutboundTransformer_CanRetry_429_WithoutRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers http.Header
	}{
		{"nil_headers", nil},
		{"empty_headers", http.Header{}},
		{"other_headers", http.Header{"Content-Type": {"application/json"}}},
		{"no_delay", http.Header{"Retry-After": {"0"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRateLimitRetrySequence(t, tc.headers, false, 0)
		})
	}
}

func TestPersistentOutboundTransformer_CanRetry_ChannelRetryableStatusCodes(t *testing.T) {
	channel := &biz.Channel{
		Channel: &ent.Channel{
			ID:   1,
			Name: "test-channel",
			Settings: &objects.ChannelSettings{
				RetryableStatusCodes: []int{http.StatusBadRequest, http.StatusForbidden},
			},
		},
		Outbound: &mockTransformer{},
	}

	outbound := &PersistentOutboundTransformer{
		wrapped: &mockTransformer{},
		state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{
				Channel: channel,
				Models:  []biz.ChannelModelEntry{{RequestModel: "gpt-4", ActualModel: "gpt-4"}},
			},
			CurrentModelIndex: 0,
		},
	}

	require.True(t, outbound.CanRetry(&httpclient.Error{StatusCode: http.StatusBadRequest}))
	require.True(t, outbound.CanRetry(&httpclient.Error{StatusCode: http.StatusForbidden}))
	require.False(t, outbound.CanRetry(&httpclient.Error{StatusCode: http.StatusUnauthorized}))
}

func TestPersistentOutboundTransformer_CanRetry_429_WithMultipleModels(t *testing.T) {
	t.Run("cooldown blocks every model", func(t *testing.T) {
		checkRateLimitRetrySequence(t, http.Header{"Retry-After": {"30"}}, true, 30*time.Second)
	})
	t.Run("models share one retry budget", func(t *testing.T) {
		checkRateLimitRetrySequence(t, nil, true, 0)
	})
}

func TestOutboundPersistentStream_TerminalSurvivesMissingBody(t *testing.T) {
	for _, cause := range []string{"aggregation", "storage", "already failed"} {
		t.Run(cause, func(t *testing.T) {
			ctx, client := setupTest(t)
			project, ch := createTestProject(t, ctx, client), createTestChannel(t, ctx, client)
			_, requests, system, usage := setupTestServices(t, client)
			require.NoError(t, system.SetStoragePolicy(ctx, &biz.StoragePolicy{StoreChunks: true, StoreResponseBody: true}))
			req := client.Request.Create().SetProjectID(project.ID).SetChannelID(ch.ID).SetModelID("fixture").
				SetStatus(request.StatusCompleted).SetRequestBody([]byte(`{}`)).SaveX(ctx)
			exec := client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(project.ID).SetChannelID(ch.ID).
				SetModelID("fixture").SetFormat("openai/chat_completions").SetStatus(requestexecution.StatusProcessing).
				SetRequestBody([]byte(`{}`)).SetStream(true).SaveX(ctx)
			out := &mockTransformer{aggregatedErr: fmt.Errorf("aggregation failed")}
			want := requestexecution.StatusCompleted
			if cause == "storage" {
				out.aggregatedErr = nil
				out.aggregatedResponse = []byte(`{"id":"completed"}`)
				client.RequestExecution.Use(func(next ent.Mutator) ent.Mutator {
					return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
						if update, ok := m.(*ent.RequestExecutionMutation); ok {
							if _, set := update.ResponseBody(); set {
								return nil, fmt.Errorf("body storage failed")
							}
						}
						return next.Mutate(ctx, m)
					})
				})
			} else if cause == "already failed" {
				want = requestexecution.StatusFailed
				client.RequestExecution.UpdateOneID(exec.ID).SetStatus(want).SaveX(ctx)
			}
			wire := &sliceEventStream{events: []*httpclient.StreamEvent{{Data: []byte(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`)}}}
			perf := &biz.PerformanceRecord{StartTime: time.Now().Add(-time.Second), Stream: true}
			s := NewOutboundPersistentStream(ctx, wire, req, exec, requests, usage, out, perf, &PersistenceState{})
			require.True(t, s.Next())
			require.NotNil(t, s.Current())
			require.NoError(t, s.Close())
			require.NoError(t, s.Close())
			row := client.RequestExecution.GetX(ctx, exec.ID)
			require.Equal(t, want, row.Status)
			if want == requestexecution.StatusCompleted {
				require.NotNil(t, row.MetricsLatencyMs)
			}
			require.Len(t, row.ResponseChunks, 1)
			require.Zero(t, client.UsageLog.Query().CountX(ctx))
		})
	}
}

// A transport failure after content was delivered must keep the latency metrics that
// were already captured and persist a classified error, so operators can tell "stalled
// before the first byte" from "cut after N tokens" and the status code is not lost.
func TestOutboundPersistentStream_Close_TransportErrorKeepsMetricsAndClassifiesError(t *testing.T) {
	ctx := authz.WithTestBypass(context.Background())

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx = ent.NewContext(ctx, client)
	project := createTestProject(t, ctx, client)
	ch := createTestChannel(t, ctx, client)
	_, requestService, _, usageLogService := setupTestServices(t, client)

	req, err := client.Request.Create().
		SetProjectID(project.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4.1").
		SetStatus(request.StatusPending).
		SetRequestBody([]byte(`{"stream":true}`)).
		Save(ctx)
	require.NoError(t, err)

	exec, err := client.RequestExecution.Create().
		SetRequestID(req.ID).
		SetProjectID(project.ID).
		SetChannelID(ch.ID).
		SetModelID("gpt-4.1").
		SetRequestBody([]byte(`{"stream":true}`)).
		SetFormat("openai/chat_completions").
		SetStatus(requestexecution.StatusPending).
		SetStream(true).
		Save(ctx)
	require.NoError(t, err)

	stream := &sliceEventStream{
		events: []*httpclient.StreamEvent{
			{Data: []byte(`{"id":"1","choices":[{"delta":{"content":"He"}}]}`)},
		},
		err: fmt.Errorf("read body: %w", io.ErrUnexpectedEOF),
	}

	start := time.Now().Add(-1500 * time.Millisecond)
	firstToken := start.Add(400 * time.Millisecond)
	perf := &biz.PerformanceRecord{StartTime: start, FirstTokenTime: &firstToken, Stream: true}
	transformer := &mockTransformer{apiFormat: llm.APIFormatOpenAIResponse}

	persistentStream := NewOutboundPersistentStream(ctx, stream, req, exec, requestService, usageLogService, transformer, perf, &PersistenceState{})
	for persistentStream.Next() {
		_ = persistentStream.Current()
	}
	require.NoError(t, persistentStream.Close())

	dbExec, err := client.RequestExecution.Get(ctx, exec.ID)
	require.NoError(t, err)
	require.Equal(t, requestexecution.StatusFailed, dbExec.Status)
	require.Contains(t, dbExec.ErrorMessage, "Upstream provider closed the connection before the response completed")
	require.Contains(t, dbExec.ErrorMessage, "unexpected EOF")
	require.NotNil(t, dbExec.ResponseStatusCode)
	require.Equal(t, http.StatusBadGateway, *dbExec.ResponseStatusCode)
	require.NotNil(t, dbExec.MetricsFirstTokenLatencyMs)
	require.Equal(t, int64(400), *dbExec.MetricsFirstTokenLatencyMs)
	require.NotNil(t, dbExec.MetricsLatencyMs)
	require.GreaterOrEqual(t, *dbExec.MetricsLatencyMs, int64(1500))
}

func newChatFailurePipeline(t *testing.T) (context.Context, *PersistenceState, *PersistentInboundTransformer, *PersistentOutboundTransformer) {
	t.Helper()
	actual, err := openai.NewOutboundTransformer("https://provider.invalid/v1", "fixture")
	require.NoError(t, err)
	ctx, state, in, out := newGroupFailoverAttemptPipeline(t, actual, openai.NewInboundTransformer())
	state.preOutput = &preOutputRoutes{}
	backup := createTestChannels(t, ctx, ent.FromContext(ctx))[1]
	state.ChannelModelsCandidates = append(state.ChannelModelsCandidates, &ChannelModelsCandidate{
		Channel: &biz.Channel{Channel: backup, Outbound: actual}, APIFormat: actual.APIFormat().String(),
		Models: []biz.ChannelModelEntry{{RequestModel: "profile-mapped-model", ActualModel: "provider-model-v1"}},
	})
	return ctx, state, in, out
}

func TestOutboundPersistentStream_PublicChatTruncationDoesNotBill(t *testing.T) {
	ctx, state, in, out := newChatFailurePipeline(t)
	executor := &mockExecutor{streamEvents: []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"partial","choices":[{"index":0,"delta":{"content":"an unfinished reply"}}]}`)},
		{Data: []byte(`{"id":"partial","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`)},
	}}
	pipe := pipeline.NewFactory(executor).Pipeline(in, out, pipeline.WithErrorInterception(), pipeline.WithRetry(1, 0, 0), pipeline.WithMiddlewares(persistRequest(in), persistRequestExecution(out)))
	result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "stream with partial usage", true))
	require.NoError(t, err)
	for result.EventStream.Next() {
		_ = result.EventStream.Current()
	}
	require.ErrorIs(t, result.EventStream.Err(), llm.ErrStreamIncomplete)
	require.NoError(t, result.EventStream.Close())
	db := ent.FromContext(ctx)
	require.EqualValues(t, 1, executor.requestCalls.Load(), "never replay delivered output")
	require.Equal(t, request.StatusFailed, db.Request.GetX(ctx, state.Request.ID).Status)
	require.Equal(t, requestexecution.StatusFailed, db.RequestExecution.Query().OnlyX(ctx).Status)
	require.Zero(t, db.UsageLog.Query().CountX(ctx))
}

func TestOutboundPersistentStream_PrivateAggregateRejectsUsageOnlyEOF(t *testing.T) {
	for _, switches := range []int{0, 1} {
		t.Run(fmt.Sprintf("switches=%d", switches), func(t *testing.T) {
			ctx, state, in, out := newChatFailurePipeline(t)
			for _, candidate := range state.ChannelModelsCandidates {
				candidate.Channel.Policies.Stream = objects.CapabilityPolicyRequire
			}
			require.NoError(t, state.SystemService.SetStoragePolicy(ctx, &biz.StoragePolicy{StoreChunks: true, StoreResponseBody: true}))
			calls := 0
			exec := &groupFailoverAttemptExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				calls++
				if calls == 1 {
					return streams.SliceStream([]*httpclient.StreamEvent{
						{Data: []byte(`{"id":"lost","choices":[{"index":0,"delta":{"content":"private"}}]}`)},
						{Data: []byte(`{"id":"lost","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`)},
					}), nil
				}
				require.Equal(t, request.StatusProcessing, ent.FromContext(ctx).Request.GetX(ctx, state.Request.ID).Status,
					"a failed private attempt must not stop request polling before the next attempt")
				return streams.SliceStream([]*httpclient.StreamEvent{
					{Data: []byte(`{"id":"ok","choices":[{"index":0,"delta":{"content":"delivered"},"finish_reason":"stop"}]}`)},
					{Data: []byte(`{"id":"ok","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`)},
				}), nil
			}}
			pipe := pipeline.NewFactory(exec).Pipeline(in, out, pipeline.WithErrorInterception(), pipeline.WithRetry(switches, 0, 0), pipeline.WithMiddlewares(persistRequest(in), persistRequestExecution(out)))
			result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "test", false))
			client := ent.FromContext(ctx)
			rows := client.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(ctx)
			require.Equal(t, 1+switches, calls)
			require.Len(t, rows, calls)
			require.Equal(t, requestexecution.StatusFailed, rows[0].Status)
			require.Contains(t, rows[0].ErrorMessage, llm.ErrStreamIncomplete.Error())
			require.Len(t, rows[0].ResponseChunks, 2, "keep the failed wire for diagnostics")
			if switches == 0 {
				require.Nil(t, result)
				require.ErrorIs(t, err, llm.ErrStreamIncomplete)
				require.True(t, pipeline.IsUpstreamError(err))
				require.False(t, state.StreamCompleted)
				// This fixture runs the inner pipeline without the Process error owner.
				require.Equal(t, request.StatusProcessing, client.Request.GetX(ctx, state.Request.ID).Status)
				require.Zero(t, client.UsageLog.Query().CountX(ctx))
				return
			}
			require.NoError(t, err)
			require.False(t, result.Stream)
			require.Equal(t, "delivered", gjson.GetBytes(result.Response.Body, "choices.0.message.content").Str)
			require.NotContains(t, string(result.Response.Body), "private")
			require.Equal(t, request.StatusCompleted, client.Request.GetX(ctx, state.Request.ID).Status)
			require.Equal(t, requestexecution.StatusCompleted, rows[1].Status)
			require.Equal(t, int64(5), client.UsageLog.Query().OnlyX(ctx).TotalTokens)
		})
	}
}

func TestChatFailedFinish_UsesExistingOutputGate(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		json, late   bool
	}{
		{name: "JSON with text", reason: "failed", json: true},
		{name: "first delta", reason: "error"},
		{name: "provider cancellation", reason: "cancelled"},
		{name: "after output", reason: "canceled", late: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, state, in, out := newChatFailurePipeline(t)
			calls := 0
			first := &sliceEventStream{}
			exec := &groupFailoverAttemptExecutor{
				do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
					calls++
					body := buildMockOpenAIResponse("ok", "provider-model-v1", "delivered", 2, 3)
					if calls == 1 {
						body = []byte(`{"id":"bad","choices":[{"message":{"role":"assistant","content":"private"},"finish_reason":"` + tc.reason + `"}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`)
					}
					return &httpclient.Response{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": {"application/json"}}, Body: body}, nil
				},
				doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
					calls++
					if calls > 1 {
						return streams.SliceStream([]*httpclient.StreamEvent{
							{Data: []byte(`{"id":"ok","choices":[{"index":0,"delta":{"content":"delivered error failed cancelled canceled"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`)},
						}), nil
					}
					if tc.late {
						first.events = append(first.events, &httpclient.StreamEvent{Data: []byte(`{"id":"bad","choices":[{"index":0,"delta":{"content":"real prefix"}}]}`)})
					}
					first.events = append(first.events, &httpclient.StreamEvent{Data: []byte(`{"id":"bad","choices":[{"index":0,"delta":{"content":"private"},"finish_reason":"` + tc.reason + `"}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`)}, &llm.DoneStreamEvent)
					return first, nil
				},
			}
			pipe := pipeline.NewFactory(exec).Pipeline(in, out, pipeline.WithErrorInterception(), pipeline.WithRetry(1, 0, 0), pipeline.WithMiddlewares(persistRequest(in), persistRequestExecution(out)))
			result, err := pipe.Process(ctx, buildTestRequest("profile-mapped-model", "test", !tc.json))
			require.NoError(t, err)
			var delivered []byte
			if tc.json {
				delivered = result.Response.Body
			} else {
				s := result.EventStream
				for s.Next() {
					delivered = append(delivered, s.Current().Data...)
				}
				if tc.late {
					require.True(t, pipeline.IsUpstreamError(s.Err()))
					require.Contains(t, string(delivered), "real prefix")
					require.NotContains(t, string(delivered), "[DONE]")
				} else {
					require.NoError(t, s.Err())
				}
				require.NoError(t, s.Close())
				require.Equal(t, len(first.events)-1, first.index, "do not read past an explicit failure")
			}
			require.NotContains(t, string(delivered), "private")
			client := ent.FromContext(ctx)
			rows := client.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(ctx)
			require.Len(t, rows, calls)
			require.Equal(t, requestexecution.StatusFailed, rows[0].Status)
			require.Contains(t, rows[0].ErrorMessage, tc.reason)
			require.Equal(t, 2, state.ChannelService.GroupFailover.Debt("profile-mapped-model", rows[0].ChannelID, "provider-model-v1", time.Now()))
			if tc.late {
				require.Equal(t, 1, calls, "do not replay after real output")
				require.Zero(t, client.UsageLog.Query().CountX(ctx))
				return
			}
			require.Equal(t, 2, calls)
			require.Contains(t, string(delivered), "delivered")
			require.NotEqual(t, rows[0].ChannelID, rows[1].ChannelID)
			require.Equal(t, requestexecution.StatusCompleted, rows[1].Status)
			require.Equal(t, int64(5), client.UsageLog.Query().OnlyX(ctx).TotalTokens)
		})
	}
}

func TestOutboundPersistentStream_ProtocolFailuresKeepAudit(t *testing.T) {
	cases := []struct {
		name    string
		format  llm.APIFormat
		content *httpclient.StreamEvent
		failure *httpclient.StreamEvent
		message string
		status  int
	}{
		{
			name: "chat envelope", format: llm.APIFormatOpenAIChatCompletion,
			content: &httpclient.StreamEvent{Data: []byte(`{"choices":[{"delta":{"content":"partial"}}]}`)},
			failure: &httpclient.StreamEvent{Data: []byte(`{"error":{"message":"provider quota exhausted","code":"rate_limit_exceeded"}}`)},
			message: "provider quota exhausted", status: http.StatusTooManyRequests,
		},
		{
			name: "chat failed finish", format: llm.APIFormatOpenAIChatCompletion,
			content: &httpclient.StreamEvent{Data: []byte(`{"choices":[{"delta":{"content":"partial"}}]}`)},
			failure: &httpclient.StreamEvent{Data: []byte(`{"choices":[{"finish_reason":"stop"},{"finish_reason":"failed"}]}`)},
			message: "Chat generation ended: failed", status: http.StatusBadGateway,
		},
		{
			name: "messages envelope", format: llm.APIFormatAnthropicMessage,
			content: &httpclient.StreamEvent{Type: "content_block_delta", Data: []byte(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial"}}`)},
			failure: &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"error","error":{"type":"overloaded_error","message":"provider overloaded"}}`)},
			message: "provider overloaded", status: http.StatusServiceUnavailable,
		},
		{
			name: "gemini envelope", format: llm.APIFormatGeminiContents,
			content: &httpclient.StreamEvent{Data: []byte(`{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`)},
			failure: &httpclient.StreamEvent{Data: []byte(`{"error":{"code":503,"status":"UNAVAILABLE","message":"native provider unavailable"}}`)},
			message: "native provider unavailable", status: http.StatusServiceUnavailable,
		},
		{
			name: "gemini failed terminal", format: llm.APIFormatGeminiContents,
			content: &httpclient.StreamEvent{Data: []byte(`{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`)},
			failure: &httpclient.StreamEvent{Data: []byte(`{"candidates":[{"content":{"parts":[{"text":"partial"}]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3}}`)},
			message: "Gemini generation ended: MALFORMED_FUNCTION_CALL", status: http.StatusBadGateway,
		},
		{
			name: "responses failed terminal", format: llm.APIFormatOpenAIResponse,
			content: &httpclient.StreamEvent{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","delta":"partial"}`)},
			failure: &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"responses provider quota exhausted"},"usage":{"input_tokens":7,"output_tokens":3}}}`)},
			message: "responses provider quota exhausted", status: http.StatusTooManyRequests,
		},
		{
			name: "responses semantic error", format: llm.APIFormatOpenAIResponseWebSocket,
			content: &httpclient.StreamEvent{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","delta":"partial"}`)},
			failure: &httpclient.StreamEvent{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","error":{"code":"server_error","message":"responses provider failed"}}}`)},
			message: "responses provider failed", status: http.StatusInternalServerError,
		},
	}
	for _, tc := range cases {
		for _, afterContent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/after_content=%t", tc.name, afterContent), func(t *testing.T) {
				client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
				defer client.Close()
				ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
				project, ch := createTestProject(t, ctx, client), createTestChannel(t, ctx, client)
				_, requestService, systemService, usageLogService := setupTestServices(t, client)
				require.NoError(t, systemService.SetStoragePolicy(ctx, &biz.StoragePolicy{StoreChunks: true, StoreResponseBody: true}))
				req := client.Request.Create().SetProjectID(project.ID).SetChannelID(ch.ID).SetModelID("fixture").
					SetStatus(request.StatusProcessing).SetRequestBody([]byte(`{"stream":true}`)).SaveX(ctx)
				exec := client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(project.ID).SetChannelID(ch.ID).
					SetModelID("fixture").SetFormat(tc.format.String()).SetStatus(requestexecution.StatusPending).
					SetRequestBody([]byte(`{"stream":true}`)).SetStream(true).SaveX(ctx)
				events := []*httpclient.StreamEvent{}
				if afterContent {
					events = append(events, tc.content)
				}
				events = append(events, tc.failure, &llm.DoneStreamEvent)
				source := &sliceEventStream{events: events}
				out := &mockTransformer{apiFormat: tc.format, aggregatedResponse: []byte(`{"id":"false-success"}`),
					aggregatedMeta: llm.ResponseMeta{ID: "false-success", Completed: true, Usage: &llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}}}
				state := &PersistenceState{}
				stream := NewOutboundPersistentStream(ctx, source, req, exec, requestService, usageLogService, out, nil, state)
				var delivered []*httpclient.StreamEvent
				for stream.Next() {
					delivered = append(delivered, stream.Current())
				}
				require.Same(t, tc.failure, delivered[len(delivered)-1])
				require.NoError(t, source.Err(), "provider iterator has clean EOF; protocol failure must still win")
				var failure *llm.ResponseError
				require.ErrorAs(t, stream.Err(), &failure)
				require.Equal(t, tc.message, failure.Detail.Message)
				require.NoError(t, stream.Close())
				require.False(t, state.StreamCompleted)
				dbExec := client.RequestExecution.GetX(ctx, exec.ID)
				require.Equal(t, requestexecution.StatusFailed, dbExec.Status)
				require.Equal(t, tc.message, dbExec.ErrorMessage)
				require.NotNil(t, dbExec.ResponseStatusCode)
				require.Equal(t, tc.status, *dbExec.ResponseStatusCode)
				require.Zero(t, client.UsageLog.Query().CountX(ctx))
				chunks, err := requestService.LoadRequestExecutionResponseChunks(ctx, dbExec)
				require.NoError(t, err)
				var stored struct {
					Data json.RawMessage `json:"data"`
				}
				require.NoError(t, json.Unmarshal(chunks[len(chunks)-1], &stored))
				require.JSONEq(t, string(tc.failure.Data), string(stored.Data))
			})
		}
	}
}

func TestExtractProtocolErrorAuditKeepsNon2xxWire(t *testing.T) {
	for _, wireStatus := range []int{http.StatusOK, http.StatusForbidden} {
		raw := &httpclient.Error{StatusCode: wireStatus, Body: []byte(`{"error":{"message":"wire denied"}}`)}
		failure := &llm.ResponseError{StatusCode: http.StatusTooManyRequests, Detail: llm.ErrorDetail{Message: "semantic quota"}, Cause: raw}
		expectedStatus, expectedMessage := wireStatus, "wire denied"
		if wireStatus == http.StatusOK {
			expectedStatus, expectedMessage = http.StatusTooManyRequests, "semantic quota"
		}
		require.Equal(t, expectedMessage, ExtractErrorMessage(failure))
		require.Equal(t, expectedStatus, *ExtractErrorInfo(failure).StatusCode)
	}
}
