package antigravity

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestExecutor_RetryOnNilResponseWithError(t *testing.T) {
	// Verify that retry logic works when httpclient returns nil response but *httpclient.Error
	callCount := 0
	mockClient := &mockHTTPClient{
		doFunc: func(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
			callCount++
			if callCount == 1 {
				// First call simulates httpclient behavior for 429: nil response, specific error
				return nil, &httpclient.Error{
					Method:     request.Method,
					URL:        request.URL,
					StatusCode: 429,
					Status:     "429 Too Many Requests",
					Body:       []byte(`{"error": "rate limit"}`),
				}
			}
			// Second call succeeds
			return &httpclient.Response{
				StatusCode: 200,
				Body:       []byte(`{"response": {"candidates": []}}`),
			}, nil
		},
	}

	executor := NewExecutor(mockClient)

	request := &httpclient.Request{
		Method: http.MethodPost,
		URL:    "https://daily-cloudcode-pa.sandbox.googleapis.com/v1internal:generateContent",
		Metadata: map[string]string{
			"antigravity_model": "claude-sonnet-4-5",
		},
	}

	resp, err := executor.Do(context.Background(), request)

	require.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, 2, mockClient.callCount)
	// Should have tried Daily (failed) then Autopush (succeeded)
	assert.Equal(t, EndpointDaily, mockClient.endpoints[0])
	assert.Equal(t, EndpointAutopush, mockClient.endpoints[1])
}

func TestExecutor_NoRetryOnNonRetryableNilResponseWithError(t *testing.T) {
	// Verify that we DO NOT retry for 400 Bad Request
	callCount := 0
	mockClient := &mockHTTPClient{
		doFunc: func(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
			callCount++

			return nil, &httpclient.Error{
				Method:     request.Method,
				URL:        request.URL,
				StatusCode: 400,
				Status:     "400 Bad Request",
				Body:       []byte(`{"error": "bad request"}`),
			}
		},
	}

	executor := NewExecutor(mockClient)

	request := &httpclient.Request{
		Method: http.MethodPost,
		URL:    "https://daily-cloudcode-pa.sandbox.googleapis.com/v1internal:generateContent",
		Metadata: map[string]string{
			"antigravity_model": "claude-sonnet-4-5",
		},
	}

	resp, err := executor.Do(context.Background(), request)

	require.Error(t, err) // Should return error
	assert.Nil(t, resp)
	assert.Equal(t, 1, mockClient.callCount) // Should NOT retry
}

func TestExecutor_DispatchGuardRechecksBeforeFallback(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, allowedSends := range []int{1, 2} {
			name := "non_stream"
			if streaming {
				name = "stream"
			}
			if allowedSends == 2 {
				name += "_after_second_send"
			}
			t.Run(name, func(t *testing.T) {
				allowed := true
				dispatched := 0
				guardErr := errors.New("dispatch denied")
				guardChecks := 0
				ctx := httpclient.WithDispatchGuard(context.Background(), func(context.Context) error {
					guardChecks++
					if !allowed {
						return guardErr
					}
					return nil
				})
				client := &mockHTTPClient{
					doFunc: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
						dispatched++
						allowed = dispatched < allowedSends
						return &httpclient.Response{StatusCode: http.StatusServiceUnavailable}, nil
					},
					doStreamFunc: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
						dispatched++
						allowed = dispatched < allowedSends
						return nil, &httpclient.Error{StatusCode: http.StatusServiceUnavailable}
					},
				}
				executor := NewExecutor(client)
				request := &httpclient.Request{
					Method: http.MethodPost,
					URL:    EndpointDaily + "/v1internal:generateContent",
				}

				var err error
				if streaming {
					var stream streams.Stream[*httpclient.StreamEvent]
					stream, err = executor.DoStream(ctx, request)
					assert.Nil(t, stream)
				} else {
					var response *httpclient.Response
					response, err = executor.Do(ctx, request)
					assert.Nil(t, response)
				}

				require.Same(t, guardErr, err)
				assert.Equal(t, allowedSends, client.callCount)
				assert.Equal(t, allowedSends+1, guardChecks)
				for i, endpoint := range GetFallbackEndpoints() {
					failure := executor.healthTracker.GetFailure("", endpoint)
					if i < allowedSends {
						require.NotNil(t, failure)
						assert.Equal(t, http.StatusServiceUnavailable, failure.StatusCode)
					} else {
						assert.Nil(t, failure)
					}
				}
			})
		}
	}
}

func TestExecutor_DispatchGuardDeniesInitialSend(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "non_stream"
		if streaming {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			guardErr := errors.New("dispatch denied")
			ctx := httpclient.WithDispatchGuard(context.Background(), func(context.Context) error {
				return guardErr
			})
			client := &mockHTTPClient{}
			executor := NewExecutor(client)
			request := &httpclient.Request{
				Method: http.MethodPost,
				URL:    EndpointDaily + "/v1internal:generateContent",
			}

			var err error
			if streaming {
				var stream streams.Stream[*httpclient.StreamEvent]
				stream, err = executor.DoStream(ctx, request)
				assert.Nil(t, stream)
			} else {
				var response *httpclient.Response
				response, err = executor.Do(ctx, request)
				assert.Nil(t, response)
			}

			require.Same(t, guardErr, err)
			assert.Zero(t, client.callCount)
			for _, endpoint := range GetFallbackEndpoints() {
				assert.Nil(t, executor.healthTracker.GetFailure("", endpoint))
			}
		})
	}
}

type dispatchGuardFailedStream struct {
	streams.Stream[*httpclient.StreamEvent]
	err error
}

func (s *dispatchGuardFailedStream) Err() error {
	return s.err
}

func TestExecutor_DispatchGuardDoesNotReplayEmittedStream(t *testing.T) {
	allowed := true
	guardChecks := 0
	ctx := httpclient.WithDispatchGuard(context.Background(), func(context.Context) error {
		guardChecks++
		if !allowed {
			return errors.New("dispatch denied")
		}
		return nil
	})
	upstreamErr := errors.New("stream disconnected")
	event := &httpclient.StreamEvent{Data: []byte(`{"text":"partial answer"}`)}
	client := &mockHTTPClient{
		doStreamFunc: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
			return &dispatchGuardFailedStream{
				Stream: streams.SliceStream([]*httpclient.StreamEvent{event}),
				err:    upstreamErr,
			}, nil
		},
	}
	executor := NewExecutor(client)
	stream, err := executor.DoStream(ctx, &httpclient.Request{
		Method: http.MethodPost,
		URL:    EndpointDaily + "/v1internal:streamGenerateContent",
	})
	require.NoError(t, err)
	defer func() { assert.NoError(t, stream.Close()) }()

	require.True(t, stream.Next())
	assert.Equal(t, event.Data, stream.Current().Data)
	allowed = false
	assert.False(t, stream.Next())
	assert.Same(t, upstreamErr, stream.Err())
	assert.Equal(t, 1, client.callCount)
	assert.Equal(t, 1, guardChecks)
	for _, endpoint := range GetFallbackEndpoints() {
		assert.Nil(t, executor.healthTracker.GetFailure("", endpoint))
	}
}
