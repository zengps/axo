package pipeline

import (
	"bytes"
	"context"
	"errors"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

type mockInbound struct {
	transformer.Inbound

	transformRequest      func(context.Context, *httpclient.Request) (*llm.Request, error)
	transformStream       func(context.Context, streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error)
	aggregateStreamChunks func(context.Context, []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error)
}

func (m *mockInbound) TransformRequest(ctx context.Context, req *httpclient.Request) (*llm.Request, error) {
	if m.transformRequest != nil {
		return m.transformRequest(ctx, req)
	}

	return &llm.Request{}, nil
}

func (m *mockInbound) TransformResponse(ctx context.Context, resp *llm.Response) (*httpclient.Response, error) {
	return &httpclient.Response{}, nil
}

func (m *mockInbound) TransformStream(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error) {
	if m.transformStream != nil {
		return m.transformStream(ctx, stream)
	}

	// Pass-through: convert each llm.Response to an empty StreamEvent
	return streams.Map(stream, func(resp *llm.Response) *httpclient.StreamEvent {
		return &httpclient.StreamEvent{}
	}), nil
}

func (m *mockInbound) AggregateStreamChunks(ctx context.Context, chunks []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
	if m.aggregateStreamChunks != nil {
		return m.aggregateStreamChunks(ctx, chunks)
	}

	return []byte(`{}`), llm.ResponseMeta{}, nil
}

type mockOutbound struct {
	transformer.Outbound

	apiFormat             llm.APIFormat
	hasMoreChannels       func() bool
	nextChannel           func(context.Context) error
	canRetry              func(error) bool
	prepareForRetry       func(context.Context) error
	transformRequest      func(context.Context, *llm.Request) (*httpclient.Request, error)
	transformResponse     func(context.Context, *httpclient.Response) (*llm.Response, error)
	transformStream       func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error)
	transformError        func(context.Context, *httpclient.Error) *llm.ResponseError
	aggregateStreamChunks func(context.Context, []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error)
}

func (m *mockOutbound) APIFormat() llm.APIFormat { return m.apiFormat }
func (m *mockOutbound) TransformRequest(ctx context.Context, req *llm.Request) (*httpclient.Request, error) {
	if m.transformRequest != nil {
		return m.transformRequest(ctx, req)
	}

	return &httpclient.Request{}, nil
}

func (m *mockOutbound) TransformResponse(ctx context.Context, resp *httpclient.Response) (*llm.Response, error) {
	if m.transformResponse != nil {
		return m.transformResponse(ctx, resp)
	}

	return &llm.Response{}, nil
}

func (m *mockOutbound) TransformStream(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
	if m.transformStream != nil {
		return m.transformStream(ctx, req, stream)
	}

	return nil, nil
}

func (m *mockOutbound) TransformError(ctx context.Context, err *httpclient.Error) *llm.ResponseError {
	if m.transformError != nil {
		return m.transformError(ctx, err)
	}

	return &llm.ResponseError{}
}

func (m *mockOutbound) HasMoreChannels() bool {
	if m.hasMoreChannels != nil {
		return m.hasMoreChannels()
	}

	return false
}

func (m *mockOutbound) NextChannel(ctx context.Context) error {
	if m.nextChannel != nil {
		return m.nextChannel(ctx)
	}

	return nil
}

func (m *mockOutbound) CanRetry(err error) bool {
	if m.canRetry != nil {
		return m.canRetry(err)
	}

	return false
}

func (m *mockOutbound) PrepareForRetry(ctx context.Context) error {
	if m.prepareForRetry != nil {
		return m.prepareForRetry(ctx)
	}

	return nil
}

type mockExecutor struct {
	do       func(context.Context, *httpclient.Request) (*httpclient.Response, error)
	doStream func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error)
}

func (m *mockExecutor) Do(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
	return m.do(ctx, req)
}

func (m *mockExecutor) DoStream(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	if m.doStream != nil {
		return m.doStream(ctx, req)
	}

	return nil, nil
}

type llmErrorAfterStream struct {
	items   []*llm.Response
	index   int
	current *llm.Response
	err     error
	closed  bool
}

func (s *llmErrorAfterStream) Next() bool {
	if s.index >= len(s.items) {
		return false
	}

	s.current = s.items[s.index]
	s.index++

	return true
}

func (s *llmErrorAfterStream) Current() *llm.Response {
	return s.current
}

func (s *llmErrorAfterStream) Err() error {
	if s.index >= len(s.items) {
		return s.err
	}

	return nil
}

func (s *llmErrorAfterStream) Close() error {
	s.closed = true
	return nil
}

type mockMiddleware struct {
	Middleware

	errorCalls int
}

func (m *mockMiddleware) OnInboundLlmRequest(ctx context.Context, request *llm.Request) (*llm.Request, error) {
	return request, nil
}

func (m *mockMiddleware) OnInboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	return response, nil
}

func (m *mockMiddleware) OnInboundRawStream(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	return stream, nil
}

func (m *mockMiddleware) OnOutboundRawRequest(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	return request, nil
}

func (m *mockMiddleware) OnOutboundRawError(ctx context.Context, err error) {
	m.errorCalls++
}

func (m *mockMiddleware) OnOutboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	return response, nil
}

func (m *mockMiddleware) OnOutboundLlmResponse(ctx context.Context, response *llm.Response) (*llm.Response, error) {
	return response, nil
}

func (m *mockMiddleware) OnOutboundRawStream(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	return stream, nil
}

func (m *mockMiddleware) OnOutboundLlmStream(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	return stream, nil
}

func TestPipeline_Process_RetryLogic(t *testing.T) {
	ctx := context.Background()
	inbound := &mockInbound{}

	t.Run("SameChannelRetrySuccess", func(t *testing.T) {
		execCalls := 0
		executor := &mockExecutor{
			do: func(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
				execCalls++
				if execCalls == 1 {
					return nil, errors.New("temporary error")
				}

				return &httpclient.Response{}, nil
			},
		}

		prepareCalls := 0
		outbound := &mockOutbound{
			canRetry: func(err error) bool { return true },
			prepareForRetry: func(ctx context.Context) error {
				prepareCalls++
				return nil
			},
		}

		mw := &mockMiddleware{}
		p := &pipeline{
			Executor:              executor,
			Inbound:               inbound,
			Outbound:              outbound,
			maxSameChannelRetries: 2,
			middlewares:           []Middleware{mw},
		}

		res, err := p.Process(ctx, &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 2, execCalls)
		require.Equal(t, 1, prepareCalls)
		require.Equal(t, 1, mw.errorCalls)
	})

	t.Run("CrossChannelRetrySuccess", func(t *testing.T) {
		execCalls := 0
		executor := &mockExecutor{
			do: func(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
				execCalls++
				if execCalls == 1 {
					return nil, errors.New("channel error")
				}

				return &httpclient.Response{}, nil
			},
		}

		switchCalls := 0
		outbound := &mockOutbound{
			canRetry:        func(err error) bool { return false }, // No same channel retry
			hasMoreChannels: func() bool { return true },
			nextChannel: func(ctx context.Context) error {
				switchCalls++
				return nil
			},
		}

		p := &pipeline{
			Executor:          executor,
			Inbound:           inbound,
			Outbound:          outbound,
			maxChannelRetries: 1,
		}

		res, err := p.Process(ctx, &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 2, execCalls)
		require.Equal(t, 1, switchCalls)
	})

	t.Run("MixedRetrySuccess", func(t *testing.T) {
		execCalls := 0
		executor := &mockExecutor{
			do: func(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
				execCalls++
				if execCalls < 4 { // Fail 3 times
					return nil, errors.New("fail")
				}

				return &httpclient.Response{}, nil
			},
		}

		prepareCalls := 0
		switchCalls := 0
		outbound := &mockOutbound{
			canRetry: func(err error) bool { return true },
			prepareForRetry: func(ctx context.Context) error {
				prepareCalls++
				return nil
			},
			hasMoreChannels: func() bool { return true },
			nextChannel: func(ctx context.Context) error {
				switchCalls++
				return nil
			},
		}

		p := &pipeline{
			Executor:              executor,
			Inbound:               inbound,
			Outbound:              outbound,
			maxSameChannelRetries: 2,
			maxChannelRetries:     1,
		}

		// Sequence:
		// 1. exec 1 -> fail
		// 2. same-channel retry 1 (prepare 1) -> exec 2 -> fail
		// 3. same-channel retry 2 (prepare 2) -> exec 3 -> fail
		// 4. same-channel exhausted -> switch 1 -> same-channel reset -> exec 4 -> success
		res, err := p.Process(ctx, &httpclient.Request{})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 4, execCalls)
		require.Equal(t, 2, prepareCalls)
		require.Equal(t, 1, switchCalls)
	})

	t.Run("AllExhausted", func(t *testing.T) {
		execCalls := 0
		executor := &mockExecutor{
			do: func(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
				execCalls++
				return nil, errors.New("permanent fail")
			},
		}

		outbound := &mockOutbound{
			canRetry:        func(err error) bool { return true },
			hasMoreChannels: func() bool { return true },
		}

		p := &pipeline{
			Executor:              executor,
			Inbound:               inbound,
			Outbound:              outbound,
			maxSameChannelRetries: 1,
			maxChannelRetries:     1,
		}

		// Sequence:
		// 1. exec 1 -> fail
		// 2. same-channel retry 1 -> exec 2 -> fail
		// 3. same-channel exhausted -> switch 1 -> same-channel reset
		// 4. exec 3 -> fail
		// 5. same-channel retry 1 -> exec 4 -> fail
		// 6. same-channel exhausted -> switch 2 (but maxChannelRetries=1) -> stop
		res, err := p.Process(ctx, &httpclient.Request{})
		require.Error(t, err)
		require.Nil(t, res)
		require.Equal(t, 4, execCalls)
	})
}

func TestPipeline_Process_SameChannelRetriesDoNotConsumeSwitches(t *testing.T) {
	var calls []int
	channel := 1
	outbound := &mockOutbound{
		canRetry:        func(error) bool { return true },
		hasMoreChannels: func() bool { return channel < 5 },
		nextChannel: func(context.Context) error {
			channel++
			return nil
		},
	}
	executor := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
		calls = append(calls, channel)
		return nil, errors.New("provider unavailable")
	}}
	pipe := NewFactory(executor).Pipeline(&mockInbound{}, outbound, WithRetry(3, 2, 0))
	_, err := pipe.Process(t.Context(), &httpclient.Request{})
	require.Error(t, err)
	require.Equal(t, []int{1, 1, 1, 2, 2, 2, 3, 3, 3, 4, 4, 4}, calls)
}

func TestPipeline_Process_RetryPreservesOriginalStreamIntent(t *testing.T) {
	ctx := context.Background()

	inbound := &mockInbound{
		aggregateStreamChunks: func(ctx context.Context, chunks []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
			return []byte(`{"ok":true}`), llm.ResponseMeta{}, nil
		},
	}

	attempts := 0
	executor := &mockExecutor{
		doStream: func(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("temporary stream failure")
			}

			return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte("chunk")}}), nil
		},
	}

	transformAttempts := 0
	outbound := &mockOutbound{
		canRetry: func(err error) bool { return true },
		prepareForRetry: func(ctx context.Context) error {
			return nil
		},
		transformRequest: func(ctx context.Context, req *llm.Request) (*httpclient.Request, error) {
			transformAttempts++
			require.False(t, req.Stream != nil && *req.Stream, "attempt %d should begin as non-stream", transformAttempts)
			req.Stream = lo.ToPtr(true)

			return &httpclient.Request{}, nil
		},
		transformStream: func(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
			return streams.SliceStream([]*llm.Response{
				llmContentChunk("ok"),
				llm.DoneResponse,
			}), nil
		},
	}

	p := &pipeline{
		Executor:              executor,
		Inbound:               inbound,
		Outbound:              outbound,
		maxSameChannelRetries: 1,
	}

	res, err := p.Process(ctx, &httpclient.Request{})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.Stream)
	require.NotNil(t, res.Response)
	require.Equal(t, `{"ok":true}`, string(res.Response.Body))
	require.Equal(t, 2, attempts)
	require.Equal(t, 2, transformAttempts)
}

func TestPipeline_Process_StreamRetriesMetadataOnlyCleanEOFWithoutLeak(t *testing.T) {
	streamFlag := true
	inbound := &mockInbound{
		transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
			return &llm.Request{Stream: &streamFlag}, nil
		},
		transformStream: transformLlmContentToEvents,
	}

	attempts := 0
	executor := &mockExecutor{
		doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
			attempts++

			return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte("raw")}}), nil
		},
	}
	outbound := &mockOutbound{
		canRetry:        func(err error) bool { return errors.Is(err, llm.ErrStreamIncomplete) },
		prepareForRetry: func(context.Context) error { return nil },
		transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
			if attempts == 1 {
				return streams.SliceStream([]*llm.Response{{
					ID:      "first-attempt-metadata",
					Object:  "chat.completion.chunk",
					Choices: []llm.Choice{{Delta: &llm.Message{}}},
				}}), nil
			}

			return streams.SliceStream([]*llm.Response{
				llmContentChunk("ok"),
				llm.DoneResponse,
			}), nil
		},
	}
	p := NewFactory(executor).Pipeline(inbound, outbound, WithRetry(0, 1, 0))

	res, err := p.Process(t.Context(), &httpclient.Request{})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 2, attempts)

	events, err := streams.All(res.EventStream)
	require.NoError(t, err)
	payloads := make([]string, 0, len(events))
	for _, event := range events {
		payloads = append(payloads, string(event.Data))
	}
	require.NotContains(t, payloads, "metadata")
	require.Equal(t, []string{"ok", "[DONE]"}, payloads)
}

func TestPipeline_Process_StreamRetriesPreCommitError(t *testing.T) {
	ctx := context.Background()
	streamFlag := true
	upstreamErr := &llm.ResponseError{
		StatusCode: http.StatusInternalServerError,
		Detail: llm.ErrorDetail{
			Message: "upstream stream failed before content",
			Type:    "server_error",
		},
	}

	inbound := &mockInbound{
		transformRequest: func(ctx context.Context, req *httpclient.Request) (*llm.Request, error) {
			return &llm.Request{Stream: &streamFlag}, nil
		},
		transformStream: transformLlmContentToEvents,
	}

	attempts := 0
	executor := &mockExecutor{
		doStream: func(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
			attempts++
			return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte("raw")}}), nil
		},
	}

	prepareCalls := 0
	outbound := &mockOutbound{
		canRetry: func(err error) bool {
			return errors.Is(err, upstreamErr)
		},
		prepareForRetry: func(ctx context.Context) error {
			prepareCalls++
			return nil
		},
		transformStream: func(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
			if attempts == 1 {
				return &llmErrorAfterStream{
					items: []*llm.Response{
						{
							Object: "chat.completion.chunk",
							Choices: []llm.Choice{{
								Delta: &llm.Message{},
							}},
						},
					},
					err: upstreamErr,
				}, nil
			}

			return streams.SliceStream([]*llm.Response{
				llmContentChunk("ok"),
				llm.DoneResponse,
			}), nil
		},
	}

	p := NewFactory(executor).Pipeline(inbound, outbound, WithRetry(0, 1, 0))

	res, err := p.Process(ctx, &httpclient.Request{})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.True(t, res.Stream)
	require.Equal(t, 2, attempts)
	require.Equal(t, 1, prepareCalls)

	events, err := streams.All(res.EventStream)
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, "ok", string(events[0].Data))
	require.Equal(t, "[DONE]", string(events[1].Data))
}

func TestPipeline_InterceptionFallsBackOnUpstreamFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		detail   llm.ErrorDetail
		terminal bool
		hold     bool
	}{
		{name: "temporary outage", detail: llm.ErrorDetail{Type: "server_error", Message: "fixture unavailable"}},
		{name: "policy code", detail: llm.ErrorDetail{Code: "content_policy_violation"}},
		{name: "explicit policy rejection", detail: llm.ErrorDetail{Type: "invalid_request_error", Message: "This request was blocked by our safety systems."}},
		{name: "all routes exhausted before first content", detail: llm.ErrorDetail{Type: "overloaded_error"}, hold: true},
		{name: "policy rejection with recovery enabled", detail: llm.ErrorDetail{Code: "content_filter"}, hold: true},
		{name: "non-retryable local refusal", err: terminalExecutorFailure{errors.New("local policy refused")}, terminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var failure error = &llm.ResponseError{Detail: tc.detail}
			if tc.err != nil {
				failure = tc.err
			}
			attempts, switches := 0, 0
			inbound := &mockInbound{
				transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
					return &llm.Request{Stream: lo.ToPtr(true)}, nil
				},
				transformStream: transformLlmContentToEvents,
			}
			outbound := &mockOutbound{
				hasMoreChannels: func() bool { return switches == 0 },
				nextChannel:     func(context.Context) error { switches++; return nil },
				transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
					if attempts == 1 {
						return &llmErrorAfterStream{items: []*llm.Response{{ID: "failed-attempt"}}, err: failure}, nil
					}
					return streams.SliceStream([]*llm.Response{llmContentChunk("backup output"), llm.DoneResponse}), nil
				},
			}
			executor := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				attempts++
				return streams.SliceStream([]*httpclient.StreamEvent{}), nil
			}}
			opts := []Option{WithErrorInterception(), WithRetry(1, 0, 0)}
			recoveries := 0
			if tc.hold {
				// No ordinary retries remain. The first attempt's metadata must
				// stay private while this logical request waits for a fresh round.
				opts = []Option{WithExhaustedRecovery(func(_ context.Context, _ *llm.Request, err error) (bool, error) {
					recoveries++
					require.ErrorIs(t, err, failure)
					return recoveries == 1, nil
				})}
			}
			p := NewFactory(executor).Pipeline(inbound, outbound, opts...)
			result, err := p.Process(t.Context(), &httpclient.Request{})
			if tc.terminal {
				require.ErrorIs(t, err, failure)
				require.Nil(t, result)
				require.Equal(t, 1, attempts)
				require.Zero(t, switches)
				require.Zero(t, recoveries)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 2, attempts)
			if tc.hold {
				require.Equal(t, 1, recoveries)
				require.Zero(t, switches)
			} else {
				require.Equal(t, 1, switches)
			}
			events, err := streams.All(result.EventStream)
			require.NoError(t, err)
			require.Len(t, events, 2)
			require.Equal(t, "backup output", string(events[0].Data))
			require.Equal(t, "[DONE]", string(events[1].Data))
		})
	}
}

func TestPipeline_Process_StreamDoesNotRetryAfterContent(t *testing.T) {
	ctx := context.Background()
	streamFlag := true
	upstreamErr := &llm.ResponseError{
		StatusCode: http.StatusInternalServerError,
		Detail: llm.ErrorDetail{
			Message: "upstream stream failed after content",
			Type:    "server_error",
		},
	}

	inbound := &mockInbound{
		transformRequest: func(ctx context.Context, req *httpclient.Request) (*llm.Request, error) {
			return &llm.Request{Stream: &streamFlag}, nil
		},
		transformStream: transformLlmContentToEvents,
	}

	attempts := 0
	executor := &mockExecutor{
		doStream: func(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
			attempts++
			return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte("raw")}}), nil
		},
	}

	prepareCalls := 0
	outbound := &mockOutbound{
		canRetry: func(err error) bool {
			return true
		},
		prepareForRetry: func(ctx context.Context) error {
			prepareCalls++
			return nil
		},
		transformStream: func(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
			return &llmErrorAfterStream{
				items: []*llm.Response{llmContentChunk("partial")},
				err:   upstreamErr,
			}, nil
		},
	}

	p := NewFactory(executor).Pipeline(inbound, outbound, WithRetry(0, 1, 0))

	res, err := p.Process(ctx, &httpclient.Request{})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.True(t, res.Stream)
	require.Equal(t, 1, attempts)
	require.Equal(t, 0, prepareCalls)

	require.True(t, res.EventStream.Next())
	require.Equal(t, "partial", string(res.EventStream.Current().Data))
	require.False(t, res.EventStream.Next())
	require.ErrorIs(t, res.EventStream.Err(), upstreamErr)
}

func TestPipeline_Process_StreamKeepsMetadataPrivateUntilContent(t *testing.T) {
	ctx := context.Background()
	streamFlag := true
	const nonContentEventsBeforeContent = 64

	inbound := &mockInbound{
		transformRequest: func(ctx context.Context, req *httpclient.Request) (*llm.Request, error) {
			return &llm.Request{Stream: &streamFlag}, nil
		},
		transformStream: transformLlmContentToEvents,
	}

	attempts := 0
	executor := &mockExecutor{
		doStream: func(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
			attempts++
			return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte("raw")}}), nil
		},
	}

	var sourceStream *llmErrorAfterStream
	outbound := &mockOutbound{
		canRetry: func(err error) bool {
			return true
		},
		transformStream: func(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
			items := make([]*llm.Response, 0, nonContentEventsBeforeContent+2)
			for i := 0; i < nonContentEventsBeforeContent; i++ {
				items = append(items, llmEmptyChunk())
			}
			items = append(items, llmContentChunk("ok"), llm.DoneResponse)

			sourceStream = &llmErrorAfterStream{items: items}

			return sourceStream, nil
		},
	}

	p := NewFactory(executor).Pipeline(inbound, outbound, WithRetry(0, 1, 0))

	res, err := p.Process(ctx, &httpclient.Request{})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.True(t, res.Stream)
	require.Equal(t, 1, attempts)
	require.NotNil(t, sourceStream)
	require.Equal(t, nonContentEventsBeforeContent+1, sourceStream.index)

	events, err := streams.All(res.EventStream)
	require.NoError(t, err)
	require.Len(t, events, nonContentEventsBeforeContent+2)
	require.Equal(t, "metadata", string(events[0].Data))
	require.Equal(t, "ok", string(events[nonContentEventsBeforeContent].Data))
	require.Equal(t, "[DONE]", string(events[nonContentEventsBeforeContent+1].Data))
}

func TestPipeline_Process_StreamFailsClosedAtPreCommitBufferLimit(t *testing.T) {
	ctx := context.Background()
	streamFlag := true

	inbound := &mockInbound{
		transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
			return &llm.Request{Stream: &streamFlag}, nil
		},
	}

	attempts := 0
	prepareForRetryCalls := 0
	nextChannelCalls := 0
	executor := &mockExecutor{
		doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
			attempts++
			return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte("raw")}}), nil
		},
	}
	sourceEvents := make([]*llm.Response, maxPreCommitBufferedEvents+1)
	for i := range sourceEvents {
		sourceEvents[i] = llmEmptyChunk()
	}
	sourceStream := &llmErrorAfterStream{items: sourceEvents}
	outbound := &mockOutbound{
		hasMoreChannels: func() bool { return true },
		nextChannel: func(context.Context) error {
			nextChannelCalls++
			return nil
		},
		transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
			return sourceStream, nil
		},
		canRetry: func(error) bool { return true },
		prepareForRetry: func(context.Context) error {
			prepareForRetryCalls++
			return nil
		},
	}
	p := NewFactory(executor).Pipeline(inbound, outbound, WithRetry(1, 1, 0))

	res, err := p.Process(ctx, &httpclient.Request{})
	require.Nil(t, res)
	require.ErrorIs(t, err, ErrPreCommitBufferExceeded)
	require.Equal(t, 1, attempts, "resource-limit failures must not be retried")
	require.Equal(t, 0, prepareForRetryCalls, "resource-limit failures must bypass same-channel retry preparation")
	require.Equal(t, 0, nextChannelCalls, "resource-limit failures must not switch channels")
	require.True(t, sourceStream.closed, "resource-limit failures must close the source stream")
}

func TestPipeline_PreReadLlmStreamReturnsIncompleteForMetadataOnlyEOFWithRetry(t *testing.T) {
	ctx := t.Context()
	sourceStream := &llmErrorAfterStream{items: []*llm.Response{llmEmptyChunk()}}
	p := &pipeline{maxSameChannelRetries: 1}

	stream, err := p.preReadLlmStream(ctx, sourceStream, nil)
	require.Nil(t, stream)
	require.ErrorIs(t, err, llm.ErrStreamIncomplete)
	require.True(t, sourceStream.closed)
}

func TestPipeline_PreReadLlmStreamReturnsIncompleteForEmptyEOFWithRetry(t *testing.T) {
	ctx := t.Context()
	sourceStream := &llmErrorAfterStream{}
	p := &pipeline{maxSameChannelRetries: 1}

	stream, err := p.preReadLlmStream(ctx, sourceStream, nil)
	require.Nil(t, stream)
	require.ErrorIs(t, err, llm.ErrStreamIncomplete)
	require.True(t, sourceStream.closed)
}

func TestPipeline_PreReadLlmStreamFailsClosedAtPreCommitByteLimit(t *testing.T) {
	ctx := context.Background()
	const metadataEvents = 9
	const metadataBytesPerEvent = 1024 * 1024

	sourceEvents := make([]*llm.Response, metadataEvents)
	for i := range sourceEvents {
		sourceEvents[i] = &llm.Response{
			ID:     strings.Repeat("m", metadataBytesPerEvent),
			Object: "chat.completion.chunk",
			Choices: []llm.Choice{{
				Delta: &llm.Message{},
			}},
		}
	}
	sourceStream := &llmErrorAfterStream{items: sourceEvents}
	p := &pipeline{maxSameChannelRetries: 1}

	stream, err := p.preReadLlmStream(ctx, sourceStream, nil)
	require.Nil(t, stream)
	require.ErrorIs(t, err, ErrPreCommitBufferExceeded)
	require.True(t, sourceStream.closed, "byte-limit failures must close the source stream")
}

func TestPipeline_PreReadLlmStreamAllowsLargeFirstMeaningfulEvent(t *testing.T) {
	ctx := context.Background()
	largeContent := strings.Repeat("x", maxPreCommitBufferedBytes+1)
	sourceStream := &llmErrorAfterStream{items: []*llm.Response{
		llmContentChunk(largeContent),
		llm.DoneResponse,
	}}
	p := &pipeline{maxSameChannelRetries: 1}

	stream, err := p.preReadLlmStream(ctx, sourceStream, nil)
	require.NoError(t, err)
	require.NotNil(t, stream)
	require.False(t, sourceStream.closed)
	require.True(t, stream.Next())
	require.Equal(t, largeContent, *stream.Current().Choices[0].Delta.Content.Content)
}

func TestPipeline_Process_StreamEventTooLargeBypassesAllRetries(t *testing.T) {
	ctx := context.Background()
	streamFlag := true
	inbound := &mockInbound{
		transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
			return &llm.Request{Stream: &streamFlag}, nil
		},
	}

	const limit = 1024
	raw := "data: " + strings.Repeat("x", limit+1) + "\n\n"
	body := newPipelineTrackingReadCloser([]byte(raw))
	attempts := 0
	prepareForRetryCalls := 0
	nextChannelCalls := 0
	executor := &mockExecutor{
		doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
			attempts++
			return httpclient.NewSSEDecoderWithMaxEventSize(ctx, body, limit), nil
		},
	}
	outbound := &mockOutbound{
		hasMoreChannels: func() bool { return true },
		nextChannel: func(context.Context) error {
			nextChannelCalls++
			return nil
		},
		transformStream: func(_ context.Context, _ *httpclient.Request, rawStream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
			return streams.Map(rawStream, func(*httpclient.StreamEvent) *llm.Response { return llmEmptyChunk() }), nil
		},
		canRetry: func(error) bool { return true },
		prepareForRetry: func(context.Context) error {
			prepareForRetryCalls++
			return nil
		},
	}
	p := NewFactory(executor).Pipeline(inbound, outbound, WithRetry(1, 1, 0))

	res, err := p.Process(ctx, &httpclient.Request{})
	require.Nil(t, res)
	require.ErrorIs(t, err, httpclient.ErrStreamEventTooLarge)
	require.Equal(t, 1, attempts)
	require.Equal(t, 0, prepareForRetryCalls)
	require.Equal(t, 0, nextChannelCalls)
	require.True(t, body.closed)
}

type pipelineTrackingReadCloser struct {
	*bytes.Reader
	closed bool
}

func newPipelineTrackingReadCloser(data []byte) *pipelineTrackingReadCloser {
	return &pipelineTrackingReadCloser{Reader: bytes.NewReader(data)}
}

func (r *pipelineTrackingReadCloser) Close() error {
	r.closed = true
	return nil
}

func llmEmptyChunk() *llm.Response {
	return &llm.Response{
		Object: "chat.completion.chunk",
		Choices: []llm.Choice{{
			Delta: &llm.Message{},
		}},
	}
}

func llmContentChunk(content string) *llm.Response {
	return &llm.Response{
		Object: "chat.completion.chunk",
		Choices: []llm.Choice{{
			Delta: &llm.Message{
				Content: llm.MessageContent{Content: lo.ToPtr(content)},
			},
		}},
	}
}

func transformLlmContentToEvents(_ context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error) {
	return streams.Map(stream, func(resp *llm.Response) *httpclient.StreamEvent {
		if resp == llm.DoneResponse || (resp != nil && resp.Object == "[DONE]") {
			return &httpclient.StreamEvent{Data: []byte("[DONE]")}
		}

		for _, choice := range resp.Choices {
			if choice.Delta != nil && choice.Delta.Content.Content != nil {
				return &httpclient.StreamEvent{Data: []byte(*choice.Delta.Content.Content)}
			}
		}

		return &httpclient.StreamEvent{Data: []byte("metadata")}
	}), nil
}

func TestPipeline_Process_AllCandidatesKeepStatuslessUpstreamFailure(t *testing.T) {
	streaming := true
	raw := &llm.ResponseError{Detail: llm.ErrorDetail{Type: "invalid_request_error", Message: "fixture upstream failure"}}
	chosen, attempts := 0, 0
	inbound := &mockInbound{
		transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
			return &llm.Request{Stream: &streaming}, nil
		},
		transformStream: transformLlmContentToEvents,
	}
	outbound := &mockOutbound{
		hasMoreChannels: func() bool { return chosen == 0 },
		nextChannel:     func(context.Context) error { chosen++; return nil },
		transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
			return &llmErrorAfterStream{err: raw}, nil
		},
	}
	executor := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		attempts++
		return streams.SliceStream([]*httpclient.StreamEvent{}), nil
	}}
	p := NewFactory(executor).Pipeline(inbound, outbound, WithRetry(1, 0, 0))
	result, err := p.Process(t.Context(), &httpclient.Request{})
	require.Nil(t, result)
	require.ErrorIs(t, err, raw)
	require.True(t, IsUpstreamError(err))
	require.Equal(t, 2, attempts)
	require.Zero(t, raw.StatusCode, "client presentation must not change routing error")
	require.Equal(t, "fixture upstream failure", raw.Detail.Message)
}

func TestPipeline_AutoAggregateMarksLateFailureAsUpstream(t *testing.T) {
	for _, aggregateFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "stream error", true: "aggregate error"}[aggregateFailure], func(t *testing.T) {
			raw := &llm.ResponseError{StatusCode: http.StatusBadRequest, Detail: llm.ErrorDetail{Type: "invalid_request_error", Message: "fixture upstream failure"}}
			inbound := &mockInbound{
				transformStream: transformLlmContentToEvents,
				aggregateStreamChunks: func(context.Context, []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
					return nil, llm.ResponseMeta{}, raw
				},
			}
			outbound := &mockOutbound{transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
				if aggregateFailure {
					return streams.SliceStream([]*llm.Response{llmContentChunk("fixture content"), llm.DoneResponse}), nil
				}
				return &llmErrorAfterStream{items: []*llm.Response{llmContentChunk("fixture content")}, err: raw}, nil
			}}
			executor := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				return streams.SliceStream([]*httpclient.StreamEvent{}), nil
			}}
			p := NewFactory(executor).Pipeline(inbound, outbound)
			result, err := p.autoAggregateStream(t.Context(), executor, &httpclient.Request{})
			require.Nil(t, result)
			require.ErrorIs(t, err, raw)
			require.True(t, IsUpstreamError(err))
			require.Equal(t, "fixture upstream failure", raw.Detail.Message)
		})
	}
}

type testLocalSkipError struct{ msg string }

func (e testLocalSkipError) Error() string   { return e.msg }
func (e testLocalSkipError) LocalSkip() bool { return true }

func TestPipeline_ChannelSwitchSkipsRetryDelayAndLocalSkipPreservesSwitchBudget(t *testing.T) {
	channelIdx := 0
	calls := 0
	outbound := &mockOutbound{
		hasMoreChannels: func() bool { return channelIdx < 3 },
		nextChannel: func(context.Context) error {
			channelIdx++
			return nil
		},
		canRetry: func(error) bool { return false },
	}
	executor := &mockExecutor{
		do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
			calls++
			switch channelIdx {
			case 0, 1:
				return nil, testLocalSkipError{msg: "cooling down"}
			case 2:
				return nil, &httpclient.Error{StatusCode: http.StatusBadGateway}
			default:
				return &httpclient.Response{StatusCode: http.StatusOK}, nil
			}
		},
	}
	// maxChannelRetries=1 is enough to reach channelIdx=3 because local skips
	// (0 -> 1 -> 2) do not burn channel switch budget, and channel switches do
	// not sleep retryDelay (200ms).
	p := NewFactory(executor).Pipeline(&mockInbound{}, outbound, WithRetry(1, 0, 200*time.Millisecond))
	start := time.Now()
	res, err := p.Process(t.Context(), &httpclient.Request{})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 4, calls)
	require.Less(t, time.Since(start), 150*time.Millisecond)
}
