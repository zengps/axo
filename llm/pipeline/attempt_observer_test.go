package pipeline

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

type attemptObservedOutbound struct {
	*mockOutbound
	observe func(context.Context) func(*Result, error)
}

func (o *attemptObservedOutbound) ObserveAttempt(ctx context.Context) func(*Result, error) {
	return o.observe(ctx)
}

func TestPipeline_AttemptObserver_CompletesBeforeSameModelRetryAndChannelSwitch(t *testing.T) {
	type completedAttempt struct {
		channel int
		model int
		err error
	}
	channel, model, dispatches, captures := 1, 0, 0, 0
	admitted := false
	var completed []completedAttempt
	outbound := &attemptObservedOutbound{mockOutbound: &mockOutbound{
		canRetry: func(error) bool { return true },
		prepareForRetry: func(context.Context) error {
			require.Len(t, completed, dispatches, "observe before replacing the selected upstream model")
			model++
			return nil
		},
		hasMoreChannels: func() bool { return channel == 1 },
		nextChannel: func(context.Context) error {
			require.Len(t, completed, dispatches, "observe before replacing the channel")
			channel, model = 2, 0
			return nil
		},
	}}
	outbound.observe = func(context.Context) func(*Result, error) {
		require.True(t, admitted, "local raw admission must precede observation")
		admitted = false
		captures++
		selectedChannel, selectedModel := channel, model
		return func(result *Result, err error) {
			require.Equal(t, selectedChannel, channel)
			require.Equal(t, selectedModel, model)
			if err != nil {
				require.Nil(t, result)
			} else {
				require.NotNil(t, result.Response)
			}
			completed = append(completed, completedAttempt{selectedChannel, selectedModel, err})
		}
	}
	executor := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
		dispatches++
		if dispatches < 3 {
			return nil, errors.New("fixture upstream failure")
		}
		return &httpclient.Response{}, nil
	}}
	pipe := NewFactory(executor).Pipeline(&mockInbound{}, outbound, WithRetry(1, 1, 0), WithMiddlewares(
		OnRawRequest("admit", func(_ context.Context, req *httpclient.Request) (*httpclient.Request, error) {
			admitted = true
			return req, nil
		}),
	))
	result, err := pipe.Process(t.Context(), &httpclient.Request{})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 3, dispatches)
	require.Equal(t, 3, captures)
	require.Len(t, completed, 3)
	require.Equal(t, 1, completed[0].channel)
	require.Equal(t, 0, completed[0].model)
	require.Equal(t, 1, completed[1].channel)
	require.Equal(t, 1, completed[1].model)
	require.Equal(t, 2, completed[2].channel)
	require.Equal(t, 0, completed[2].model)
	require.Error(t, completed[0].err)
	require.Error(t, completed[1].err)
	require.NoError(t, completed[2].err)
}

func TestPipeline_AttemptObserver_NonStreamWaitsForOutputGate(t *testing.T) {
	for _, veto := range []error{nil, context.DeadlineExceeded} {
		gateCalls, observerCalls, dispatches := 0, 0, 0
		out := &attemptObservedOutbound{mockOutbound: &mockOutbound{}, observe: func(context.Context) func(*Result, error) {
			return func(result *Result, err error) {
				observerCalls++
				require.Equal(t, 1, gateCalls)
				require.ErrorIs(t, err, veto)
				require.Equal(t, veto == nil, result != nil)
			}
		}}
		exec := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
			dispatches++
			return &httpclient.Response{}, nil
		}}
		pipe := NewFactory(exec).Pipeline(&mockInbound{}, out, WithRetry(2, 2, 0), WithOutputReady(func(context.Context) error { gateCalls++; return veto }))
		_, err := pipe.Process(t.Context(), &httpclient.Request{})
		require.ErrorIs(t, err, veto)
		require.Equal(t, 1, observerCalls)
		require.Equal(t, 1, dispatches)
	}
}

func TestPipeline_AttemptObserver_LocalErrorsNeverStartAnAttempt(t *testing.T) {
	for _, stage := range []string{"inbound", "outbound", "raw admission"} {
		t.Run(stage, func(t *testing.T) {
			localErr := errors.New("fixture local rejection")
			inbound := &mockInbound{}
			outbound := &attemptObservedOutbound{mockOutbound: &mockOutbound{}, observe: func(context.Context) func(*Result, error) {
				t.Fatal("a local rejection must not be observed as an upstream attempt")
				return nil
			}}
			var middlewares []Middleware
			switch stage {
			case "inbound":
				inbound.transformRequest = func(context.Context, *httpclient.Request) (*llm.Request, error) { return nil, localErr }
			case "outbound":
				outbound.transformRequest = func(context.Context, *llm.Request) (*httpclient.Request, error) { return nil, localErr }
			case "raw admission":
				middlewares = append(middlewares, OnRawRequest("reject", func(context.Context, *httpclient.Request) (*httpclient.Request, error) { return nil, localErr }))
			}
			executor := &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
				t.Fatal("local rejection must not reach the executor")
				return nil, nil
			}}
			pipe := NewFactory(executor).Pipeline(inbound, outbound, WithMiddlewares(middlewares...))
			result, err := pipe.Process(t.Context(), &httpclient.Request{})
			require.Nil(t, result)
			require.ErrorIs(t, err, localErr)
		})
	}
}

func TestPipeline_AttemptObserver_StreamCallbackOnlyOnceAndCloseDoesNotRepeatIt(t *testing.T) {
	streaming, callbacks := true, 0
	inbound := &mockInbound{transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
		return &llm.Request{Stream: &streaming}, nil
	}}
	outbound := &attemptObservedOutbound{mockOutbound: &mockOutbound{transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
		return streams.SliceStream([]*llm.Response{llm.DoneResponse}), nil
	}}, observe: func(context.Context) func(*Result, error) {
		return func(result *Result, err error) {
			callbacks++
			require.NoError(t, err)
			require.True(t, result.Stream)
			require.NotNil(t, result.EventStream)
		}
	}}
	executor := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
		return streams.SliceStream([]*httpclient.StreamEvent{}), nil
	}}
	pipe := NewFactory(executor).Pipeline(inbound, outbound)
	result, err := pipe.Process(t.Context(), &httpclient.Request{})
	require.NoError(t, err)
	require.Equal(t, 1, callbacks)
	for result.EventStream.Next() {
		_ = result.EventStream.Current()
	}
	require.NoError(t, result.EventStream.Err())
	require.NoError(t, result.EventStream.Close())
	require.NoError(t, result.EventStream.Close())
	require.Equal(t, 1, callbacks)
}

type attemptNonRetryableError struct { terminal bool }

func (e *attemptNonRetryableError) Error() string { return "fixture non-retryable history error" }
func (e *attemptNonRetryableError) NonRetryable() bool { return e.terminal }

func TestPipeline_NonRetryableMarker_StopsRetrySwitchAndRecovery(t *testing.T) {
	for _, terminal := range []bool{true, false} {
		t.Run(fmt.Sprintf("terminal=%v", terminal), func(t *testing.T) {
			raw := &attemptNonRetryableError{terminal: terminal}
			transforms, prepares, switches, recoveries := 0, 0, 0, 0
			outbound := &mockOutbound{
				transformRequest: func(context.Context, *llm.Request) (*httpclient.Request, error) {
					transforms++
					return nil, fmt.Errorf("local history: %w", raw)
				},
				canRetry: func(error) bool { return true },
				prepareForRetry: func(context.Context) error { prepares++; return nil },
				hasMoreChannels: func() bool { return true },
				nextChannel: func(context.Context) error { switches++; return nil },
			}
			pipe := NewFactory(&mockExecutor{}).Pipeline(&mockInbound{}, outbound, WithRetry(1, 1, 0), WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
				recoveries++
				return false, nil
			}))
			result, err := pipe.Process(t.Context(), &httpclient.Request{})
			require.Nil(t, result)
			require.ErrorIs(t, err, raw)
			if terminal {
				require.Equal(t, 1, transforms)
				require.Zero(t, prepares)
				require.Zero(t, switches)
				require.Zero(t, recoveries)
			} else {
				require.Equal(t, 4, transforms)
				require.Equal(t, 2, prepares)
				require.Equal(t, 1, switches)
				require.Equal(t, 1, recoveries)
			}
		})
	}
}
