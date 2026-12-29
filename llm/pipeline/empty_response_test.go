package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestGeminiPreReadBudget(t *testing.T) {
	const prefix = "{\"q\":\""
	msg := &llm.Message{ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: "lookup", Arguments: prefix + "\t\b\r\n\x00<hello>\\&\u2028你"}}}}
	event := &llm.Response{Choices: []llm.Choice{{Delta: msg}}}
	before, err := json.Marshal(event)
	require.NoError(t, err)
	n, err := preCommitEventSize(event)
	require.NoError(t, err)
	require.Equal(t, len(before), n)
	after, err := json.Marshal(event)
	require.NoError(t, err)
	require.Equal(t, before, after, "budget accounting must not edit replayed tool deltas")

	args := prefix + strings.Repeat("x", maxPreCommitBufferedBytes)
	p := &pipeline{interceptErrors: true}
	msg.ToolCalls[0].Function.Arguments = args
	source := &llmErrorAfterStream{items: []*llm.Response{event}}
	stream, err := p.preReadLlmStream(withInboundFormat(t.Context(), llm.APIFormatGeminiContents), source, nil)
	require.ErrorIs(t, err, ErrPreCommitBufferExceeded)
	require.Nil(t, stream)
	require.True(t, source.closed)

	msg.ToolCalls[0].Function.Arguments = args + `"}`
	stream, err = p.preReadLlmStream(withInboundFormat(t.Context(), llm.APIFormatGeminiContents), streams.SliceStream([]*llm.Response{event}), nil)
	require.NoError(t, err, "a complete first tool is not private metadata")
	defer stream.Close()
	require.True(t, stream.Next())
	require.Same(t, event, stream.Current())
}

func TestHasResponseContent_ReasoningSignature(t *testing.T) {
	signature := "gAAAA_reasoning"

	require.True(t, HasResponseContent(&llm.Response{
		Object: "chat.completion.chunk",
		Choices: []llm.Choice{{
			Delta: &llm.Message{ReasoningSignature: &signature},
		}},
	}))
}

func TestHasResponseContent(t *testing.T) {
	t.Run("empty response", func(t *testing.T) {
		require.False(t, HasResponseContent(&llm.Response{}))
	})

	t.Run("alpha search response", func(t *testing.T) {
		require.True(t, HasResponseContent(&llm.Response{
			AlphaSearch: &llm.AlphaSearchResponse{Body: []byte(`{"ok":true}`)},
		}))
		require.False(t, HasResponseContent(&llm.Response{
			AlphaSearch: &llm.AlphaSearchResponse{Body: nil},
		}))
	})

	t.Run("message text content", func(t *testing.T) {
		require.True(t, HasResponseContent(&llm.Response{
			Choices: []llm.Choice{{
				Message: &llm.Message{
					Content: llm.MessageContent{Content: lo.ToPtr("hello")},
				},
			}},
		}))
	})

	t.Run("tool calls", func(t *testing.T) {
		require.True(t, HasResponseContent(&llm.Response{
			Choices: []llm.Choice{{
				Message: &llm.Message{
					ToolCalls: []llm.ToolCall{{ID: "call_1"}},
				},
			}},
		}))
	})

	t.Run("reasoning content", func(t *testing.T) {
		require.True(t, HasResponseContent(&llm.Response{
			Choices: []llm.Choice{{
				Message: &llm.Message{
					ReasoningContent: lo.ToPtr("thinking"),
				},
			}},
		}))
	})

	t.Run("speech response audio", func(t *testing.T) {
		require.True(t, HasResponseContent(&llm.Response{
			Speech: &llm.SpeechResponse{Audio: []byte{0x01, 0x02}},
		}))
	})

	t.Run("empty speech response", func(t *testing.T) {
		require.False(t, HasResponseContent(&llm.Response{
			Speech: &llm.SpeechResponse{},
		}))
	})

	t.Run("transcription response text", func(t *testing.T) {
		require.True(t, HasResponseContent(&llm.Response{
			Transcription: &llm.TranscriptionResponse{Text: "hello"},
		}))
	})

	t.Run("transcription response raw", func(t *testing.T) {
		require.True(t, HasResponseContent(&llm.Response{
			Transcription: &llm.TranscriptionResponse{Raw: []byte("1\n00:00:00,000 --> 00:00:01,000\nhi\n")},
		}))
	})

	t.Run("empty transcription response", func(t *testing.T) {
		require.False(t, HasResponseContent(&llm.Response{
			Transcription: &llm.TranscriptionResponse{},
		}))
	})

	t.Run("embedding response data", func(t *testing.T) {
		require.True(t, HasResponseContent(&llm.Response{
			Embedding: &llm.EmbeddingResponse{
				Object: "list",
				Data: []llm.EmbeddingData{{
					Object: "embedding",
					Embedding: llm.Embedding{
						Embedding: []float64{0.1, 0.2, 0.3},
					},
					Index: 0,
				}},
			},
		}))
	})

	t.Run("moderation response with results", func(t *testing.T) {
		require.True(t, HasResponseContent(&llm.Response{
			Moderation: &llm.ModerationResponse{
				Results: []llm.ModerationClassification{{
					Flagged: false,
					Categories: map[string]bool{
						"hate": false,
					},
					CategoryScores: map[string]float64{
						"hate": 0.01,
					},
				}},
			},
		}))
	})

	t.Run("empty moderation response", func(t *testing.T) {
		require.False(t, HasResponseContent(&llm.Response{
			Moderation: &llm.ModerationResponse{},
		}))
	})

	t.Run("all-empty text parts only", func(t *testing.T) {
		// Anthropic refusal/empty replies surface as content:[{type:text,text:""}].
		// The converter keeps them as MultipleContent parts with empty text; that
		// shape carries no client-usable output and must stay "empty".
		require.False(t, hasMessageContent(&llm.Message{
			Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{
				{Type: "text", Text: lo.ToPtr("")},
			}},
		}))
		require.False(t, HasResponseContent(&llm.Response{
			Choices: []llm.Choice{{Message: &llm.Message{
				Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{
					{Type: "text", Text: lo.ToPtr("")},
				}},
			}}},
		}))
	})

	t.Run("mixed empty and non-empty text parts", func(t *testing.T) {
		require.True(t, hasMessageContent(&llm.Message{
			Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{
				{Type: "text", Text: lo.ToPtr("")},
				{Type: "text", Text: lo.ToPtr("real")},
			}},
		}))
	})

	t.Run("non-text parts still count", func(t *testing.T) {
		require.True(t, hasMessageContent(&llm.Message{
			Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,x"}},
			}},
		}))
	})

	t.Run("refusal text still counts", func(t *testing.T) {
		require.True(t, hasMessageContent(&llm.Message{Refusal: "cannot help with that"}))
	})
}

func TestPipeline_Process_StreamEmptyResponseDetection(t *testing.T) {
	ctx := context.Background()

	t.Run("retries on empty stream response", func(t *testing.T) {
		streamCalls := 0
		executor := &mockExecutor{
			doStream: func(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				streamCalls++
				// Return a minimal stream that the outbound TransformStream will convert
				return streams.SliceStream([]*httpclient.StreamEvent{{}}), nil
			},
		}

		prepareCalls := 0
		outbound := &mockOutbound{
			transformStream: func(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
				if streamCalls == 1 {
					// First call: empty response (finish reason, no content)
					return streams.SliceStream([]*llm.Response{
						{Choices: []llm.Choice{{FinishReason: lo.ToPtr("stop"), Message: &llm.Message{}}}},
					}), nil
				}
				// Second call: response with content
				return streams.SliceStream([]*llm.Response{
					{Choices: []llm.Choice{{
						Message: &llm.Message{
							Content: llm.MessageContent{Content: lo.ToPtr("ok")},
						},
					}}},
					llm.DoneResponse,
				}), nil
			},
			canRetry: func(err error) bool { return errors.Is(err, ErrEmptyResponse) },
			prepareForRetry: func(ctx context.Context) error {
				prepareCalls++
				return nil
			},
		}

		streamFlag := true
		streamInbound := &mockInbound{
			transformRequest: func(ctx context.Context, req *httpclient.Request) (*llm.Request, error) {
				return &llm.Request{Stream: &streamFlag}, nil
			},
		}

		p := &pipeline{
			Executor:               executor,
			Inbound:                streamInbound,
			Outbound:               outbound,
			maxSameChannelRetries:  1,
			emptyResponseDetection: true,
		}

		res, err := p.Process(ctx, &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.True(t, res.Stream)
		require.Equal(t, 2, streamCalls)
		require.Equal(t, 1, prepareCalls)
	})

	t.Run("retries on empty binary speech stream", func(t *testing.T) {
		// TTS binary streams emit a terminal *llm.Response{Object:"[DONE]"} that is
		// not the shared llm.DoneResponse sentinel. Empty-response detection must
		// still recognize it so providers returning 200 + zero audio chunks trigger
		// a retry instead of being recorded as completed.
		streamCalls := 0
		executor := &mockExecutor{
			doStream: func(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				streamCalls++
				return streams.SliceStream([]*httpclient.StreamEvent{{}}), nil
			},
		}

		prepareCalls := 0
		outbound := &mockOutbound{
			transformStream: func(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
				if streamCalls == 1 {
					// Empty binary speech stream: only the [DONE] terminator, no SpeechAudioChunk.
					return streams.SliceStream([]*llm.Response{
						{Object: "[DONE]", RequestType: llm.RequestTypeSpeech, APIFormat: llm.APIFormatOpenAISpeech},
					}), nil
				}

				return streams.SliceStream([]*llm.Response{
					{
						RequestType: llm.RequestTypeSpeech,
						APIFormat:   llm.APIFormatOpenAISpeech,
						SpeechAudioChunk: &llm.SpeechAudioChunk{
							Audio:       []byte{0x01, 0x02},
							ContentType: "audio/mpeg",
						},
					},
					{Object: "[DONE]", RequestType: llm.RequestTypeSpeech, APIFormat: llm.APIFormatOpenAISpeech},
				}), nil
			},
			canRetry: func(err error) bool { return errors.Is(err, ErrEmptyResponse) },
			prepareForRetry: func(ctx context.Context) error {
				prepareCalls++
				return nil
			},
		}

		streamFlag := true
		streamInbound := &mockInbound{
			transformRequest: func(ctx context.Context, req *httpclient.Request) (*llm.Request, error) {
				return &llm.Request{Stream: &streamFlag}, nil
			},
		}

		p := &pipeline{
			Executor:               executor,
			Inbound:                streamInbound,
			Outbound:               outbound,
			maxSameChannelRetries:  1,
			emptyResponseDetection: true,
		}

		res, err := p.Process(ctx, &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 2, streamCalls)
		require.Equal(t, 1, prepareCalls)
	})

	t.Run("retries on empty TTS SSE stream with only done event", func(t *testing.T) {
		// TTS stream_format=sse providers that emit only "speech.audio.done" (no
		// speech.audio.delta) must still be treated as empty so empty-response
		// detection retries instead of completing a request with audio_bytes=0.
		streamCalls := 0
		executor := &mockExecutor{
			doStream: func(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				streamCalls++
				return streams.SliceStream([]*httpclient.StreamEvent{{}}), nil
			},
		}

		prepareCalls := 0
		outbound := &mockOutbound{
			transformStream: func(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
				if streamCalls == 1 {
					return streams.SliceStream([]*llm.Response{
						{
							RequestType:       llm.RequestTypeSpeech,
							APIFormat:         llm.APIFormatOpenAISpeech,
							SpeechStreamEvent: &llm.SpeechStreamEvent{Type: "speech.audio.done"},
						},
						llm.DoneResponse,
					}), nil
				}

				return streams.SliceStream([]*llm.Response{
					{
						RequestType: llm.RequestTypeSpeech,
						APIFormat:   llm.APIFormatOpenAISpeech,
						SpeechStreamEvent: &llm.SpeechStreamEvent{
							Type:        "speech.audio.delta",
							AudioBase64: "YWJjZA==",
						},
					},
					llm.DoneResponse,
				}), nil
			},
			canRetry: func(err error) bool { return errors.Is(err, ErrEmptyResponse) },
			prepareForRetry: func(ctx context.Context) error {
				prepareCalls++
				return nil
			},
		}

		streamFlag := true
		streamInbound := &mockInbound{
			transformRequest: func(ctx context.Context, req *httpclient.Request) (*llm.Request, error) {
				return &llm.Request{Stream: &streamFlag}, nil
			},
		}

		p := &pipeline{
			Executor:               executor,
			Inbound:                streamInbound,
			Outbound:               outbound,
			maxSameChannelRetries:  1,
			emptyResponseDetection: true,
		}

		res, err := p.Process(ctx, &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 2, streamCalls)
		require.Equal(t, 1, prepareCalls)
	})

	t.Run("accepts stream response with content", func(t *testing.T) {
		streamCalls := 0
		executor := &mockExecutor{
			doStream: func(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				streamCalls++
				return streams.SliceStream([]*httpclient.StreamEvent{{}}), nil
			},
		}

		outbound := &mockOutbound{
			transformStream: func(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
				return streams.SliceStream([]*llm.Response{
					{Choices: []llm.Choice{{
						Delta: &llm.Message{
							Content: llm.MessageContent{Content: lo.ToPtr("hello")},
						},
					}}},
					llm.DoneResponse,
				}), nil
			},
		}

		streamFlag := true
		streamInbound := &mockInbound{
			transformRequest: func(ctx context.Context, req *httpclient.Request) (*llm.Request, error) {
				return &llm.Request{Stream: &streamFlag}, nil
			},
		}

		p := &pipeline{
			Executor:               executor,
			Inbound:                streamInbound,
			Outbound:               outbound,
			emptyResponseDetection: true,
		}

		res, err := p.Process(ctx, &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.True(t, res.Stream)
		require.Equal(t, 1, streamCalls)
	})
}

type stripResponseContent struct{ mockMiddleware }

func (m *stripResponseContent) OnOutboundLlmResponse(_ context.Context, response *llm.Response) (*llm.Response, error) {
	if response.Choices[0].Message.Content.Content != nil && *response.Choices[0].Message.Content.Content == "discard" {
		response.Choices[0].Message.Content.Content = nil
	}
	return response, nil
}

func TestNonStreamEmptyAfterResponseMiddleware(t *testing.T) {
	for _, interception := range []bool{false, true} {
		name := "baseline"
		if interception {
			name = "with_interception"
		}
		t.Run(name, func(t *testing.T) {
			attempts := 0
			mw := &stripResponseContent{}
			p := &pipeline{
				Executor: &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
					attempts++
					return &httpclient.Response{}, nil
				}},
				Inbound: &mockInbound{},
				Outbound: &mockOutbound{
					transformResponse: func(context.Context, *httpclient.Response) (*llm.Response, error) {
						text := "ok"
						if attempts == 1 {
							text = "discard"
						}
						return &llm.Response{Choices: []llm.Choice{{Message: &llm.Message{
							Content: llm.MessageContent{Content: &text},
						}}}}, nil
					},
					canRetry: func(err error) bool { return errors.Is(err, ErrEmptyResponse) },
				},
				middlewares:            []Middleware{mw},
				maxSameChannelRetries:  1,
				emptyResponseDetection: true,
				interceptErrors:        interception,
			}
			res, err := p.Process(t.Context(), &httpclient.Request{})
			require.NoError(t, err)
			require.NotNil(t, res)
			require.Equal(t, 2, attempts, "the empty first attempt must not reach the caller")
			require.Equal(t, 1, mw.errorCalls)
		})
	}
}

func TestPipeline_Process_NonStreamEmptyResponseDetection(t *testing.T) {
	ctx := context.Background()

	t.Run("retries on empty non-stream response", func(t *testing.T) {
		execCalls := 0
		executor := &mockExecutor{
			do: func(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
				execCalls++
				return &httpclient.Response{}, nil
			},
		}

		prepareCalls := 0
		outbound := &mockOutbound{
			transformResponse: func(ctx context.Context, resp *httpclient.Response) (*llm.Response, error) {
				if execCalls == 1 {
					return &llm.Response{
						Choices: []llm.Choice{{Message: &llm.Message{}}},
					}, nil
				}

				return &llm.Response{
					Choices: []llm.Choice{{
						Message: &llm.Message{
							Content: llm.MessageContent{Content: lo.ToPtr("ok")},
						},
					}},
				}, nil
			},
			canRetry: func(err error) bool { return errors.Is(err, ErrEmptyResponse) },
			prepareForRetry: func(ctx context.Context) error {
				prepareCalls++
				return nil
			},
		}

		p := &pipeline{
			Executor:               executor,
			Inbound:                &mockInbound{},
			Outbound:               outbound,
			maxSameChannelRetries:  1,
			emptyResponseDetection: true,
		}

		res, err := p.Process(ctx, &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 2, execCalls)
		require.Equal(t, 1, prepareCalls)
	})

	t.Run("accepts non-stream tool-call response", func(t *testing.T) {
		executor := &mockExecutor{
			do: func(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
				return &httpclient.Response{}, nil
			},
		}

		outbound := &mockOutbound{
			transformResponse: func(ctx context.Context, resp *httpclient.Response) (*llm.Response, error) {
				return &llm.Response{
					Choices: []llm.Choice{{
						Message: &llm.Message{
							ToolCalls: []llm.ToolCall{{ID: "call_1"}},
						},
					}},
				}, nil
			},
		}

		p := &pipeline{
			Executor:               executor,
			Inbound:                &mockInbound{},
			Outbound:               outbound,
			emptyResponseDetection: true,
		}

		res, err := p.Process(context.Background(), &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
	})

	t.Run("accepts non-stream embedding response", func(t *testing.T) {
		execCalls := 0
		executor := &mockExecutor{
			do: func(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
				execCalls++
				return &httpclient.Response{}, nil
			},
		}

		outbound := &mockOutbound{
			transformResponse: func(ctx context.Context, resp *httpclient.Response) (*llm.Response, error) {
				return &llm.Response{
					RequestType: llm.RequestTypeEmbedding,
					Embedding: &llm.EmbeddingResponse{
						Object: "list",
						Data: []llm.EmbeddingData{{
							Object: "embedding",
							Embedding: llm.Embedding{
								Embedding: []float64{0.1, 0.2, 0.3},
							},
							Index: 0,
						}},
					},
				}, nil
			},
		}

		p := &pipeline{
			Executor:               executor,
			Inbound:                &mockInbound{},
			Outbound:               outbound,
			emptyResponseDetection: true,
		}

		res, err := p.Process(context.Background(), &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 1, execCalls)
	})

	t.Run("accepts non-stream moderation response", func(t *testing.T) {
		execCalls := 0
		executor := &mockExecutor{
			do: func(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
				execCalls++
				return &httpclient.Response{}, nil
			},
		}

		outbound := &mockOutbound{
			transformResponse: func(ctx context.Context, resp *httpclient.Response) (*llm.Response, error) {
				return &llm.Response{
					RequestType: llm.RequestTypeModeration,
					APIFormat:   llm.APIFormatOpenAIModeration,
					Moderation: &llm.ModerationResponse{
						Results: []llm.ModerationClassification{{
							Flagged: false,
							Categories: map[string]bool{
								"hate": false,
							},
							CategoryScores: map[string]float64{
								"hate": 0.01,
							},
						}},
					},
				}, nil
			},
		}

		p := &pipeline{
			Executor:               executor,
			Inbound:                &mockInbound{},
			Outbound:               outbound,
			emptyResponseDetection: true,
		}

		res, err := p.Process(context.Background(), &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 1, execCalls)
	})
}

func TestEmptyResponseDetectionPreservesSafetyTerminal(t *testing.T) {
	refusal := &llm.Response{Choices: []llm.Choice{{FinishReason: new("content_filter")}}}
	require.True(t, HasResponseContent(refusal))
	p := &pipeline{interceptErrors: true, emptyResponseDetection: true}
	stream, err := p.preReadLlmStream(t.Context(), streams.SliceStream([]*llm.Response{refusal}), nil)
	require.NoError(t, err)
	defer stream.Close()
	require.True(t, stream.Next())
	require.Same(t, refusal, stream.Current())
}
