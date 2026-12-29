package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

type rejectingRouter struct{ *mockOutbound }

func (*rejectingRouter) StopBeforeRetry(error) bool { return true }

func TestInterceptedRequestRejectionNeverContactsBackup(t *testing.T) {
	calls := 0
	raw := &httpclient.Error{StatusCode: 400, Body: []byte(`{"error":{"message":"invalid fixture parameter"}}`)}
	router := &rejectingRouter{&mockOutbound{
		canRetry:        func(error) bool { return true },
		hasMoreChannels: func() bool { return true },
		transformError: func(context.Context, *httpclient.Error) *llm.ResponseError {
			return &llm.ResponseError{StatusCode: 400}
		},
	}}
	executor := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) { calls++; return nil, raw }}
	p := NewFactory(executor).Pipeline(&mockInbound{}, router, WithRetry(1, 1, 0), WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
		t.Fatal("request rejection entered the capacity wait")
		return false, nil
	}))
	res, err := p.Process(t.Context(), &httpclient.Request{})
	require.Nil(t, res)
	require.ErrorIs(t, err, raw)
	require.Equal(t, 1, calls)
}

func TestPolicyCodeSurvivesUpstreamNormalization(t *testing.T) {
	for _, tc := range []struct {
		body     string
		terminal bool
	}{
		{`{"error":{"code":"content_policy_violation","message":"rejected"}}`, true},
		{`{"error":{"code":"INSUFFICIENT_BALANCE","message":"capacity"}}`, false},
		{`{"error":{"code":"image_content_policy_violation"}}`, true},
		{`{"error":{"code":"internal_error"},"output":[{"text":"blocked by our safety systems"}]}`, false},
	} {
		wire := &httpclient.Error{StatusCode: 403, Body: []byte(tc.body)}
		normalized := &llm.ResponseError{StatusCode: 403, Detail: llm.ErrorDetail{Type: "api_error"}, Cause: wire}
		require.Equal(t, tc.terminal, IsUpstreamPolicyRejection(WrapUpstreamError(normalized)))
	}
}

func TestPreReadResponseErrorWinsOverAccompanyingContent(t *testing.T) {
	failure := &llm.ResponseError{StatusCode: 429, Detail: llm.ErrorDetail{Type: "usage_limit_reached"}}
	item := llmContentChunk("do-not-commit")
	item.Error = failure
	source := &llmErrorAfterStream{items: []*llm.Response{item}}
	p := &pipeline{interceptErrors: true}
	result, err := p.preReadLlmStream(t.Context(), source, nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, failure)
	require.True(t, source.closed)
}

type terminalExecutorFailure struct{ error }

func (e terminalExecutorFailure) Unwrap() error    { return e.error }
func (terminalExecutorFailure) NonRetryable() bool { return true }

func TestTransformedExecutorHTTPErrorRetainsTerminalChain(t *testing.T) {
	for _, mode := range []string{"nonstream", "stream", "aggregate"} {
		for _, cause := range []string{"unset", "wire", "adapter", "at_timeout"} {
			t.Run(mode+"/"+cause, func(t *testing.T) {
				wire := &httpclient.Error{StatusCode: http.StatusInternalServerError}
				marker := &terminalExecutorFailure{wire}
				original := fmt.Errorf("private executor context: %w", marker)
				failure := &llm.ResponseError{StatusCode: wire.StatusCode, Detail: llm.ErrorDetail{Code: "upstream_error", Message: "provider diagnostic"}}
				var adapterCause error
				switch cause {
				case "wire":
					adapterCause = wire
				case "adapter":
					adapterCause = errors.New("private adapter diagnostic")
				}
				failure.Cause = adapterCause
				inbound := &mockInbound{transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
					stream := mode == "stream"
					return &llm.Request{Stream: &stream}, nil
				}}
				outbound := &mockOutbound{
					transformRequest: func(_ context.Context, req *llm.Request) (*httpclient.Request, error) {
						if mode == "aggregate" {
							req.Stream = new(true)
						}
						return &httpclient.Request{}, nil
					},
					transformError:  func(context.Context, *httpclient.Error) *llm.ResponseError { return failure },
					canRetry:        func(error) bool { return true },
					hasMoreChannels: func() bool { return true },
				}
				attempts := 0
				execute := func(ctx context.Context) error {
					attempts++
					if cause == "at_timeout" {
						<-ctx.Done()
					}
					return original
				}
				executor := &mockExecutor{
					do: func(ctx context.Context, _ *httpclient.Request) (*httpclient.Response, error) {
						return nil, execute(ctx)
					},
					doStream: func(ctx context.Context, _ *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
						return nil, execute(ctx)
					},
				}
				p := NewFactory(executor).Pipeline(inbound, outbound, WithRetry(1, 1, 0), WithResponseTimeouts(time.Millisecond, time.Millisecond), WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
					t.Fatal("terminal failure entered recovery")
					return false, nil
				}))
				result, err := p.Process(t.Context(), &httpclient.Request{})
				require.Nil(t, result)
				require.Equal(t, 1, attempts)
				require.True(t, IsUpstreamError(err))
				require.ErrorIs(t, err, original)
				require.ErrorIs(t, err, marker)
				require.ErrorIs(t, err, wire)
				if adapterCause != nil {
					require.ErrorIs(t, err, adapterCause)
				}
				var normalized *llm.ResponseError
				require.ErrorAs(t, err, &normalized)
				require.Equal(t, http.StatusInternalServerError, normalized.StatusCode)
				require.Equal(t, "upstream_error", normalized.Detail.Code)
				require.ErrorContains(t, err, "provider diagnostic")
				require.NotContains(t, err.Error(), "private")
			})
		}
	}
}

func TestInterceptedStreamHandoffDoesNotReplayWithoutOutputReady(t *testing.T) {
	failure := errors.New("local presentation failed after handoff")
	attempts := 0
	inbound := &mockInbound{
		transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
			return &llm.Request{Stream: new(true)}, nil
		},
		transformStream: func(context.Context, streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error) {
			return nil, failure
		},
	}
	outbound := &mockOutbound{
		transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
			return streams.SliceStream([]*llm.Response{llmContentChunk("accepted")}), nil
		},
		canRetry:        func(error) bool { return true },
		hasMoreChannels: func() bool { return true },
	}
	executor := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		attempts++
		return streams.SliceStream([]*httpclient.StreamEvent{}), nil
	}}
	p := NewFactory(executor).Pipeline(inbound, outbound, WithErrorInterception(), WithRetry(1, 1, 0))
	result, err := p.Process(t.Context(), &httpclient.Request{})
	require.Nil(t, result)
	require.ErrorIs(t, err, failure)
	require.False(t, IsUpstreamError(err))
	require.Equal(t, 1, attempts)
}

func TestInterceptedStopRetainsLastUpstreamFailure(t *testing.T) {
	for _, stop := range []string{"attempt", "delay", "recovery", "next_round"} {
		t.Run(stop, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			cause := errors.New("shared recovery deadline")
			wire := &httpclient.Error{StatusCode: 503, Body: []byte(`{"error":{"message":"provider exhausted"}}`)}
			failure := &llm.ResponseError{StatusCode: 503, Detail: llm.ErrorDetail{Message: "provider exhausted"}}
			attempts := 0
			executor := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
				attempts++
				if stop == "attempt" {
					cancel(cause)
				}
				return nil, wire
			}}
			outbound := &mockOutbound{
				transformError: func(context.Context, *httpclient.Error) *llm.ResponseError { return failure },
				canRetry:       func(error) bool { return stop == "delay" },
				prepareForRetry: func(context.Context) error {
					cancel(cause)
					return nil
				},
			}
			p := NewFactory(executor).Pipeline(&mockInbound{}, outbound, WithRetry(0, 1, time.Hour), WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
				cancel(cause)
				if stop == "next_round" {
					return true, nil
				}
				return false, cause
			}))
			result, err := p.Process(ctx, &httpclient.Request{})
			require.Nil(t, result)
			require.ErrorIs(t, err, cause)
			require.ErrorIs(t, err, wire)
			require.ErrorIs(t, err, failure)
			require.True(t, IsUpstreamError(err))
			require.Equal(t, 1, attempts)
		})
	}
}

type lazyLocalStreamFailure struct {
	DummyMiddleware
	failure error
}

func (m *lazyLocalStreamFailure) OnOutboundLlmStream(_ context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	return streams.MapErr(stream, func(*llm.Response) (*llm.Response, error) { return nil, m.failure }), nil
}

func TestInterceptedLazyLocalFailureKeepsProvenance(t *testing.T) {
	failure := errors.New("managed local policy rejected output")
	inbound := &mockInbound{transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
		return &llm.Request{Stream: new(true)}, nil
	}}
	outbound := &mockOutbound{transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
		return streams.SliceStream([]*llm.Response{llmContentChunk("provider output")}), nil
	}}
	executor := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		return streams.SliceStream([]*httpclient.StreamEvent{}), nil
	}}
	p := NewFactory(executor).Pipeline(inbound, outbound, WithErrorInterception(), WithMiddlewares(&lazyLocalStreamFailure{failure: failure}))
	result, err := p.Process(t.Context(), &httpclient.Request{})
	require.Nil(t, result)
	require.ErrorIs(t, err, failure)
	require.False(t, IsUpstreamError(err))
}

// The alternate reader already has the good prefix queued when the formatter
// discovers a later failure. Force that ordering without sleeps or goroutines.
func TestLateProviderFailureDoesNotRetractQueuedContent(t *testing.T) {
	failure := &llm.ResponseError{StatusCode: http.StatusBadGateway}
	in := &mockInbound{transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
		return &llm.Request{Stream: new(true)}, nil
	}, transformStream: transformLlmContentToEvents}
	out := &mockOutbound{transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
		return streams.SliceStream([]*llm.Response{llmContentChunk("accepted"), {Error: failure}}), nil
	}}
	exec := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		return streams.SliceStream([]*httpclient.StreamEvent{}), nil
	}}
	drainFirst := OnInboundRawStream("drain-first", func(_ context.Context, s streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
		require.True(t, s.Next())
		prefix := s.Current()
		require.False(t, s.Next())
		require.ErrorIs(t, s.Err(), failure)
		return streams.PrependStream(s, prefix), nil
	})
	r, err := NewFactory(exec).Pipeline(in, out, WithErrorInterception(), WithMiddlewares(drainFirst)).Process(t.Context(), &httpclient.Request{})
	require.NoError(t, err)
	defer r.EventStream.Close()
	require.True(t, r.EventStream.Next())
	require.Equal(t, "accepted", string(r.EventStream.Current().Data))
	require.False(t, r.EventStream.Next())
	require.ErrorIs(t, r.EventStream.Err(), failure)
}

func TestInterceptedLateErrorItemDoesNotBecomeOutput(t *testing.T) {
	for _, aggregate := range []bool{false, true} {
		failure := &llm.ResponseError{StatusCode: 429, Detail: llm.ErrorDetail{Code: "insufficient_quota", Message: "quota exhausted"}}
		failedItem := llmContentChunk("failure must not escape")
		failedItem.Error = failure
		attempts := 0
		inbound := &mockInbound{
			transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
				return &llm.Request{Stream: new(!aggregate)}, nil
			},
			transformStream: transformLlmContentToEvents,
		}
		outbound := &mockOutbound{
			transformRequest: func(_ context.Context, req *llm.Request) (*httpclient.Request, error) {
				req.Stream = new(true)
				return &httpclient.Request{}, nil
			},
			transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
				return streams.SliceStream([]*llm.Response{llmContentChunk("accepted"), failedItem, llm.DoneResponse}), nil
			},
		}
		executor := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
			attempts++
			return streams.SliceStream([]*httpclient.StreamEvent{}), nil
		}}
		p := NewFactory(executor).Pipeline(inbound, outbound, WithErrorInterception())
		result, err := p.Process(t.Context(), &httpclient.Request{})
		if aggregate {
			require.Nil(t, result)
			require.ErrorIs(t, err, failure)
			require.True(t, IsUpstreamError(err))
		} else {
			require.NoError(t, err)
			require.True(t, result.EventStream.Next())
			require.Equal(t, "accepted", string(result.EventStream.Current().Data))
			require.False(t, result.EventStream.Next())
			require.ErrorIs(t, result.EventStream.Err(), failure)
			require.True(t, IsUpstreamError(result.EventStream.Err()))
			require.NoError(t, result.EventStream.Close())
		}
		require.Equal(t, 1, attempts)
	}
}

func TestRecoveryNewFailureDoesNotInheritPreviousUpstream(t *testing.T) {
	for _, recoveryErr := range []error{
		errors.New("managed key grant revoked"),
		&llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Code: "invalid_request_error"}},
		&llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Code: "invalid_request_error"}, Cause: context.Canceled},
		WrapUpstreamError(&llm.ResponseError{StatusCode: 429, Detail: llm.ErrorDetail{Code: "rate_limit_error"}}),
	} {
		wire := &httpclient.Error{StatusCode: 503, Body: []byte(`{"error":{"message":"old provider failure"}}`)}
		executor := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
			return nil, wire
		}}
		outbound := &mockOutbound{transformError: func(context.Context, *httpclient.Error) *llm.ResponseError {
			return &llm.ResponseError{StatusCode: 503}
		}}
		p := NewFactory(executor).Pipeline(&mockInbound{}, outbound, WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
			return false, recoveryErr
		}))
		result, err := p.Process(t.Context(), &httpclient.Request{})
		require.Nil(t, result)
		require.Same(t, recoveryErr, err)
		require.NotErrorIs(t, err, wire)
		require.Equal(t, IsUpstreamError(recoveryErr), IsUpstreamError(err))
	}
}

func TestUninterceptedRetryCancellationDoesNotInheritPreviousUpstream(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("caller stopped ordinary request")
	wire := &httpclient.Error{StatusCode: 503}
	executor := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
		return nil, wire
	}}
	outbound := &mockOutbound{
		transformError: func(context.Context, *httpclient.Error) *llm.ResponseError {
			return &llm.ResponseError{StatusCode: 503}
		},
		canRetry: func(error) bool { return true },
		prepareForRetry: func(context.Context) error {
			cancel(cause)
			return nil
		},
	}
	p := NewFactory(executor).Pipeline(&mockInbound{}, outbound, WithRetry(0, 1, time.Hour))
	result, err := p.Process(ctx, &httpclient.Request{})
	require.Nil(t, result)
	require.Same(t, cause, err)
	require.NotErrorIs(t, err, wire)
	require.False(t, IsUpstreamError(err))
}

type replacingStreamFailure struct {
	source  streams.Stream[*llm.Response]
	failure error
}

func (s *replacingStreamFailure) Next() bool {
	return s.source.Next()
}

func (s *replacingStreamFailure) Current() *httpclient.StreamEvent {
	return &httpclient.StreamEvent{Data: []byte("accepted")}
}

func (s *replacingStreamFailure) Err() error   { return s.failure }
func (s *replacingStreamFailure) Close() error { return s.source.Close() }

func TestDecodedProviderFailureWinsOverFormatterError(t *testing.T) {
	providerFailure := &llm.ResponseError{StatusCode: 403, Detail: llm.ErrorDetail{Code: "insufficient_quota"}}
	formatterFailure := errors.New("local formatter could not encode provider failure")
	outbound := &mockOutbound{transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
		return &llmErrorAfterStream{items: []*llm.Response{llmContentChunk("accepted")}, err: providerFailure}, nil
	}}
	inbound := &mockInbound{
		transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
			return &llm.Request{Stream: new(true)}, nil
		},
		transformStream: func(_ context.Context, source streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error) {
			return &replacingStreamFailure{source: source, failure: formatterFailure}, nil
		},
	}
	executor := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		return streams.SliceStream([]*httpclient.StreamEvent{}), nil
	}}
	p := NewFactory(executor).Pipeline(inbound, outbound, WithErrorInterception())
	result, err := p.Process(t.Context(), &httpclient.Request{})
	require.NoError(t, err)
	require.True(t, result.EventStream.Next())
	require.False(t, result.EventStream.Next())
	require.ErrorIs(t, result.EventStream.Err(), providerFailure)
	require.NotErrorIs(t, result.EventStream.Err(), formatterFailure)
	require.True(t, IsUpstreamError(result.EventStream.Err()))
	require.NoError(t, result.EventStream.Close())
}

type observedErrorSource struct {
	llmErrorAfterStream
	errorReads int
}

func (s *observedErrorSource) Err() error {
	s.errorReads++
	return s.llmErrorAfterStream.Err()
}

func TestUpstreamFailureLatchDoesNotPeekUnconsumedSource(t *testing.T) {
	failure := errors.New("source failed after accepted data")
	source := &observedErrorSource{llmErrorAfterStream: llmErrorAfterStream{
		items: []*llm.Response{llmContentChunk("accepted")},
		err:   failure,
	}}
	stream := &upstreamLlmStream{Stream: source, requireTerminal: true}
	require.NoError(t, stream.Err())
	require.True(t, stream.Next())
	require.Equal(t, "accepted", *stream.Current().Choices[0].Delta.Content.Content)
	require.NoError(t, stream.Err(), "the last accepted item is not a failed Next")
	require.Zero(t, source.errorReads)
	require.False(t, stream.Next())
	require.ErrorIs(t, stream.Err(), failure)
	require.True(t, IsUpstreamError(stream.Err()))
	require.False(t, stream.Next())
	require.Equal(t, 1, source.errorReads, "observers only read the published error")
	require.NoError(t, stream.Close())
}
