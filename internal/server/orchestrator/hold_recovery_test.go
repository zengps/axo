package orchestrator

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

const (
	holdRecoveryDelay = 20 * time.Millisecond
	holdRecoveryPoll  = 5 * time.Millisecond
)

func holdRecoveryActiveWait(id string) (ActiveWait, bool) {
	for _, wait := range ListActiveWaits() {
		if wait.ID == id {
			return wait, true
		}
	}
	return ActiveWait{}, false
}

func newHoldRecoveryFixture(t *testing.T, parent context.Context, maxWaitSeconds int) (context.Context, *requestHold) {
	t.Helper()
	policy := &biz.RetryPolicy{HoldOnTotalFailure: true, HoldMaxWaitSeconds: maxWaitSeconds}
	ctx, hold := beginRequestHold(parent, time.Now(), maxWaitSeconds)
	hold.state = &PersistenceState{OriginalModel: "fixture-model"}
	hold.policy = func(context.Context) *biz.RetryPolicy { return policy }
	hold.initialDelay, hold.pollInterval = holdRecoveryDelay, holdRecoveryPoll
	t.Cleanup(func() {
		hold.finish()
		hold.cancel(nil)
		if _, found := holdRecoveryActiveWait(hold.id); found || CancelActiveWait(hold.id) {
			t.Errorf("finished wait %q is still listed or cancelable", hold.id)
		}
	})
	return ctx, hold
}

func TestHoldRecoveryOrdinaryFailureWaits(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"http_503", pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusServiceUnavailable})},
		{"http_429", pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusTooManyRequests})},
		{"transport_eof", pipeline.WrapUpstreamError(io.ErrUnexpectedEOF)},
		{"empty_response", pipeline.ErrEmptyResponse},
		{"no_candidates", ErrNoAvailableCandidates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, hold := newHoldRecoveryFixture(t, t.Context(), 0)
				require.True(t, holdableFailure(tc.err))
				start := time.Now()
				retry, err := hold.pause(ctx, tc.err)
				require.NoError(t, err)
				require.True(t, retry)
				require.Equal(t, holdRecoveryDelay, time.Since(start), "pause must wait until the retry timer fires")
			})
		})
	}
}

func TestHoldRecoveryAllUpstreamStatusesHoldableAndLocalGuardsTerminal(t *testing.T) {
	for _, failure := range []error{
		pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"code":"content_policy_violation","message":"blocked by our safety systems"}}`)}),
		pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusUnauthorized}),
		pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusPaymentRequired}),
		pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusForbidden}),
		pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusUnprocessableEntity}),
		pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusTooManyRequests}),
	} {
		require.True(t, holdableFailure(failure))
	}
	for _, local := range []error{
		biz.ErrManagedRouteDenied,
		context.Canceled,
		context.DeadlineExceeded,
		pipeline.WrapUpstreamError(transformer.ErrInvalidRequest),
		axo.NewDuduAdmissionError("fixture", "not dispatched", nil),
		ompTurnLimit{errors.New("100 model replies")},
		pipeline.ErrPreCommitBufferExceeded,
		httpclient.ErrStreamEventTooLarge,
	} {
		require.False(t, holdableFailure(local), "%v", local)
	}
}

func TestHoldRecoveryAnthropicStreamErrors(t *testing.T) {
	// parseAnthropicStreamErrorEvent preserves the provider type but has no HTTP status.
	for _, kind := range []string{"rate_limit_error", "overloaded_error", "invalid_request_error", "safety_violation", "stream_error"} {
		t.Run(kind, func(t *testing.T) {
			detail := llm.ErrorDetail{Type: kind}
			event := &llm.ResponseError{Detail: detail}
			require.True(t, holdableFailure(pipeline.WrapUpstreamError(event)))
			require.False(t, holdableFailure(event), "an unmarked error is not an upstream stream failure")
			badRequest := &llm.ResponseError{StatusCode: http.StatusBadRequest, Detail: detail}
			require.True(t, holdableFailure(pipeline.WrapUpstreamError(badRequest)))
		})
	}
}

func TestHoldRecoveryCallerCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, disconnect := context.WithCancelCause(t.Context())
		defer disconnect(nil)
		ctx, hold := newHoldRecoveryFixture(t, parent, 0)
		cause := errors.New("caller disconnected")
		timer := time.AfterFunc(holdRecoveryDelay/2, func() { disconnect(cause) })
		defer timer.Stop()

		start := time.Now()
		retry, err := hold.pause(ctx, ErrNoAvailableCandidates)
		require.False(t, retry)
		require.ErrorIs(t, err, cause, "pause must return the caller's cause, not just context.Canceled")
		require.ErrorIs(t, context.Cause(ctx), cause)
		require.Less(t, time.Since(start), holdRecoveryDelay)
	})
}

func TestHoldRecoveryOwnerCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, hold := newHoldRecoveryFixture(t, t.Context(), 0)
		var listed ActiveWait
		var canceled bool
		timer := time.AfterFunc(holdRecoveryDelay/2, func() {
			if wait, ok := holdRecoveryActiveWait(hold.id); ok {
				listed = wait
				canceled = CancelActiveWait(wait.ID)
			}
		})
		defer timer.Stop()

		start := time.Now()
		retry, err := hold.pause(ctx, &httpclient.Error{StatusCode: http.StatusServiceUnavailable})
		require.False(t, retry)
		synctest.Wait()
		require.True(t, canceled, "owner must be able to discover and cancel this request while pause is blocked")
		require.ErrorIs(t, err, ErrHoldCanceled)
		require.ErrorIs(t, context.Cause(ctx), ErrHoldCanceled)
		require.Equal(t, "fixture-model", listed.Model)
		require.True(t, listed.StartedAt.Equal(start))
		require.True(t, listed.NextRetryAt.After(time.Now()), "owner cancellation must beat the scheduled retry")
	})
}

func TestHoldRecoveryMaxWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, hold := newHoldRecoveryFixture(t, t.Context(), 1)
		start := time.Now()
		retry, err := hold.pause(ctx, ErrNoAvailableCandidates)
		require.NoError(t, err)
		require.True(t, retry)
		retry, err = hold.pause(ctx, &httpclient.Error{StatusCode: http.StatusTooManyRequests, Headers: http.Header{"Retry-After": {"2"}}})
		require.False(t, retry)
		require.NoError(t, err)
		require.NoError(t, context.Cause(ctx))
		require.Equal(t, holdRecoveryDelay, time.Since(start), "do not sleep for an impossible retry")
	})
}

func TestHoldRecoveryRetryAfter(t *testing.T) {
	now := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"delta_seconds", "7", 7 * time.Second},
		{"http_date", now.Add(11 * time.Second).Format(http.TimeFormat), 11 * time.Second},
		{"past_date", now.Add(-time.Second).Format(http.TimeFormat), 0},
		{"malformed", "later", 0},
		{"zero", "0", 0},
		{"negative", "-1", 0},
		{"missing", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := &httpclient.Error{StatusCode: http.StatusTooManyRequests}
			if tc.value != "" {
				raw.Headers = http.Header{"Retry-After": {tc.value}}
			}
			require.Equal(t, tc.want, holdRetryAfter(pipeline.WrapUpstreamError(raw), now))
		})
	}
	require.Zero(t, holdRetryAfter(io.ErrUnexpectedEOF, now))
}

func TestRecoveryNoRoomForRetry(t *testing.T) {
	for _, callerDeadline := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, hold := newHoldRecoveryFixture(t, t.Context(), 1)
			hold.initialDelay = time.Second
			if callerDeadline {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, holdRecoveryDelay)
				defer cancel()
				hold.initialDelay = 2 * holdRecoveryDelay
			}
			start := time.Now()
			retry, err := hold.recover(ctx, &llm.Request{}, ErrNoAvailableCandidates)
			require.NoError(t, err)
			require.False(t, retry)
			require.Zero(t, time.Since(start))
			_, found := holdRecoveryActiveWait(hold.id)
			require.False(t, found)
		})
	}
}

func TestRecoveryPauseWakesWithoutBackoff(t *testing.T) {
	for _, stop := range []string{"client_cancel", "owner_cancel", "disable"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, disconnect := context.WithCancel(t.Context())
				defer disconnect()
				ctx, hold := newHoldRecoveryFixture(t, parent, 600)
				epoch, disable := context.WithCancel(t.Context())
				defer disable()
				hold.watchDisable(epoch)
				failure := pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusServiceUnavailable, Body: []byte("private diagnostic")})
				result := make(chan error, 1)
				go func() {
					_, err := hold.pause(ctx, failure)
					result <- err
				}()
				synctest.Wait()
				wait, found := holdRecoveryActiveWait(hold.id)
				require.True(t, found)
				require.True(t, wait.NextRetryAt.After(time.Now()))
				require.Equal(t, "upstream HTTP 503", wait.LastErrorSummary)
				start := time.Now()
				want := context.Canceled
				switch stop {
				case "client_cancel":
					disconnect()
				case "owner_cancel":
					want = ErrHoldCanceled
					require.True(t, CancelActiveWait(hold.id))
				case "disable":
					want = ErrHoldDisabled
					disable()
				}
				require.ErrorIs(t, <-result, want)
				require.Zero(t, time.Since(start), "do not wait for policy polling or a retry tick")
			})
		})
	}
}

const configuredHoldErrorMessage = `Model "fixture-provider" is not available for this group`

func configuredHoldCandidate(t *testing.T, id int, configured bool) *ChannelModelsCandidate {
	t.Helper()
	candidate := duduFailoverCandidate(t, id, "https://fixture.invalid/v1", channel.TypeOpenai)
	candidate.Models[0].ActualModel = "fixture-provider"
	if configured {
		candidate.Channel.Settings = &objects.ChannelSettings{RetryableErrorPatterns: []objects.RetryableErrorPattern{
			{Pattern: `Model "[^"]+" is not available for this group`, Regex: true},
		}}
	}
	return candidate
}

func configuredHoldFailure() *httpclient.Error {
	return &httpclient.Error{StatusCode: http.StatusNotFound, Body: []byte(`{"error":{"code":404,"message":"Model \"fixture-provider\" is not available for this group","status":"NOT_FOUND"}}`)}
}

// This is the same hook used by persistence, with only database I/O replaced.
// It also verifies the candidate remains available after each failure hook.
type holdRecoveryErrorRecorder struct {
	pipeline.DummyMiddleware
	state      *PersistenceState
	errors     []error
	candidates []*ChannelModelsCandidate
}

func (m *holdRecoveryErrorRecorder) OnOutboundRawError(_ context.Context, err error) {
	m.errors = append(m.errors, err)
	m.candidates = append(m.candidates, m.state.CurrentCandidate)
}

func TestHoldRecoveryConfiguredFailure(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name           string
			configured     bool
			statusOnly     bool
			otherCandidate bool
			refreshOther   bool
			wantSuccess    bool
			wantCalls      []int
			wantRefreshes  int
		}{
			{name: "explicit_regex", configured: true, wantSuccess: true, wantCalls: []int{1, 1, 1}, wantRefreshes: 1},
			{name: "explicit_status", statusOnly: true, wantSuccess: true, wantCalls: []int{1, 1, 1}, wantRefreshes: 1},
			{name: "unconfigured_404", wantSuccess: true, wantCalls: []int{1, 1, 1}, wantRefreshes: 2},
			{name: "previous_candidate_switches_and_recovers", configured: true, otherCandidate: true, wantSuccess: true, wantCalls: []int{1, 1, 2}, wantRefreshes: 0},
			{name: "previous_round_refreshes_other", configured: true, refreshOther: true, wantSuccess: true, wantCalls: []int{1, 1, 2}, wantRefreshes: 1},
		} {
			name := "nonstream/" + tc.name
			if stream {
				name = "stream/" + tc.name
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					primary := configuredHoldCandidate(t, 1, tc.configured)
					if tc.statusOnly {
						primary.Channel.Settings = &objects.ChannelSettings{RetryableStatusCodes: []int{http.StatusNotFound}}
					}
					candidates := []*ChannelModelsCandidate{primary}
					if tc.otherCandidate {
						candidates = append(candidates, configuredHoldCandidate(t, 2, false))
					}
					state, inbound, outbound, executor := newDuduFailoverFixture(t, candidates...)
					ctx, hold := newHoldRecoveryFixture(t, t.Context(), 1)
					hold.state, hold.outbound = state, outbound.PersistentOutboundTransformer
					recorder := &holdRecoveryErrorRecorder{state: state}
					refreshes := 0
					hold.selectCandidates = pipeline.OnLlmRequest("offline-configured-hold", func(_ context.Context, req *llm.Request) (*llm.Request, error) {
						refreshes++
						require.Equal(t, "fixture", req.Model, "recovery must retain the original requested model")
						state.ChannelModelsCandidates = candidates
						if tc.refreshOther {
							state.ChannelModelsCandidates = []*ChannelModelsCandidate{configuredHoldCandidate(t, 2, false)}
						}
						return req, nil
					})
					raw := configuredHoldFailure()
					var originalAuthorization string
					checkRequest := func(request *httpclient.Request) bool {
						require.Equal(t, "fixture-provider", gjson.GetBytes(request.Body, "model").String(), "hold must not rewrite the mapped provider model")
						if len(executor.calls) == 1 {
							originalAuthorization = request.Headers.Get("Authorization")
						} else {
							require.Equal(t, originalAuthorization, request.Headers.Get("Authorization"), "recovery must not rewrite the candidate credential")
						}
						return tc.wantSuccess && len(executor.calls) == 3
					}
					executor.do = func(_ context.Context, request *httpclient.Request, _ int) (*httpclient.Response, error) {
						if checkRequest(request) {
							return duduFailoverResponse(request, buildMockOpenAIResponse("recovered", "fixture-provider", "recovered answer", 1, 1)), nil
						}
						return nil, raw
					}
					executor.doStream = func(_ context.Context, request *httpclient.Request, _ int) (streams.Stream[*httpclient.StreamEvent], error) {
						if checkRequest(request) {
							return streams.SliceStream([]*httpclient.StreamEvent{
								{Data: []byte(`{"id":"recovered","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"recovered answer"},"finish_reason":"stop"}]}`)},
								{Data: []byte("[DONE]")},
							}), nil
						}
						return nil, raw
					}
					pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound,
						pipeline.WithRetry(1, 1, 0), pipeline.WithExhaustedRecovery(hold.recover), pipeline.WithMiddlewares(recorder))
					result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", stream))
					if tc.wantSuccess {
						require.NoError(t, err)
						if stream {
							var body []byte
							for result.EventStream.Next() {
								body = append(body, result.EventStream.Current().Data...)
							}
							require.NoError(t, result.EventStream.Err())
							require.NoError(t, result.EventStream.Close())
							require.Contains(t, string(body), "recovered answer")
							require.NotContains(t, string(body), configuredHoldErrorMessage, "a failed attempt must not enter the client stream")
						} else {
							require.Contains(t, string(result.Response.Body), "recovered answer")
							require.NotContains(t, string(result.Response.Body), configuredHoldErrorMessage)
						}
					} else {
						require.Nil(t, result)
						require.ErrorContains(t, err, configuredHoldErrorMessage)
						require.Equal(t, http.StatusNotFound, ExtractStatusCodeFromError(err))
					}
					require.Equal(t, tc.wantCalls, executor.calls)
					require.Equal(t, tc.wantRefreshes, refreshes)
					wantFailures := len(tc.wantCalls)
					if tc.wantSuccess {
						wantFailures--
					}
					require.Len(t, recorder.errors, wantFailures)
					for i, failure := range recorder.errors {
						require.Same(t, raw, failure, "the raw failure hook must retain the original 404 and body")
						require.Equal(t, tc.wantCalls[i], recorder.candidates[i].Channel.ID)
					}
				})
			})
		}
	}
}

func TestHoldRecoveryConfiguredFailureTerminalBoundaries(t *testing.T) {
	for _, kind := range []string{"canceled", "deadline", "managed_denied", "local_admission", "invalid_request", "omp_turn_limit", "axo_history", "one_shot", "local_error", "ordinary_body"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				candidate := configuredHoldCandidate(t, 1, true)
				candidate.Channel.Settings.RetryableErrorPatterns[0].Pattern = ".*"
				state, inbound, outbound, executor := newDuduFailoverFixture(t, candidate)
				ctx, hold := newHoldRecoveryFixture(t, t.Context(), 1)
				hold.state, hold.outbound = state, outbound.PersistentOutboundTransformer
				refreshes := 0
				hold.selectCandidates = pipeline.OnLlmRequest("unexpected-hold-selection", func(_ context.Context, req *llm.Request) (*llm.Request, error) {
					refreshes++
					return req, errors.New("terminal failure unexpectedly entered recovery")
				})
				executor.do = func(_ context.Context, request *httpclient.Request, _ int) (*httpclient.Response, error) {
					switch kind {
					case "canceled":
						return nil, context.Canceled
					case "deadline":
						return nil, context.DeadlineExceeded
					case "managed_denied":
						return nil, biz.ErrManagedRouteDenied
					case "local_admission":
						return nil, axo.NewDuduAdmissionError("fixture", "not dispatched", nil)
					case "invalid_request":
						return nil, transformer.ErrInvalidRequest
					case "omp_turn_limit":
						return nil, ompTurnLimit{errors.New("100 model replies")}
					case "axo_history":
						state.AXOHistoryError = errors.New("fixture history cannot leave its route")
						return nil, configuredHoldFailure()
					case "one_shot":
						return nil, duduDispatchedFailure{error: configuredHoldFailure()}
					default:
						return duduFailoverResponse(request, buildMockOpenAIResponse("ordinary", "fixture-provider", configuredHoldErrorMessage, 1, 1)), nil
					}
				}
				start := time.Now()
				if kind == "local_error" {
					state.CurrentCandidate = candidate
					recovered, err := hold.recover(ctx, &llm.Request{}, errors.New(configuredHoldErrorMessage))
					require.NoError(t, err)
					require.False(t, recovered, "matching an unmarked local error is not enough to hold")
					require.Empty(t, executor.calls)
				} else {
					pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(0, 1, 0), pipeline.WithExhaustedRecovery(hold.recover))
					result, err := pipe.Process(ctx, buildTestRequest("fixture", configuredHoldErrorMessage, false))
					if kind == "ordinary_body" {
						require.NoError(t, err)
						require.Contains(t, string(result.Response.Body), "is not available for this group")
					} else {
						require.Error(t, err)
						require.Nil(t, result)
					}
					require.Equal(t, []int{1}, executor.calls)
				}
				require.Zero(t, refreshes)
				require.True(t, hold.started.IsZero())
				require.Zero(t, time.Since(start))
			})
		})
	}
}

func TestHoldRecoveryConfiguredFailureAfterOutputDoesNotReplay(t *testing.T) {
	for _, delta := range []string{
		`{"content":"already delivered"}`,
		`{"tool_calls":[{"index":0,"id":"fixture-tool","type":"function","function":{"name":"fixture_command","arguments":"{}"}}]}`,
	} {
		t.Run(delta, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				state, inbound, outbound, executor := newDuduFailoverFixture(t, configuredHoldCandidate(t, 1, true))
				ctx, hold := newHoldRecoveryFixture(t, t.Context(), 1)
				hold.state, hold.outbound = state, outbound.PersistentOutboundTransformer
				raw := configuredHoldFailure()
				executor.doStream = func(context.Context, *httpclient.Request, int) (streams.Stream[*httpclient.StreamEvent], error) {
					return &errorAfterEventsStream{items: []*httpclient.StreamEvent{
						{Data: []byte(`{"id":"fixture","object":"chat.completion.chunk","choices":[{"index":0,"delta":` + delta + `}]}`)},
					}, err: raw}, nil
				}
				recoveries := 0
				pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(0, 2, 0), pipeline.WithExhaustedRecovery(func(ctx context.Context, req *llm.Request, err error) (bool, error) {
					recoveries++
					return hold.recover(ctx, req, err)
				}))
				result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", true))
				require.NoError(t, err)
				var body []byte
				for result.EventStream.Next() {
					body = append(body, result.EventStream.Current().Data...)
				}
				require.NotEmpty(t, body)
				require.ErrorIs(t, result.EventStream.Err(), raw)
				require.NoError(t, result.EventStream.Close())
				require.Equal(t, []int{1}, executor.calls)
				require.Zero(t, recoveries)
				require.True(t, hold.started.IsZero())
			})
		})
	}
}

func TestHoldRecoveryConfiguredFailureWaitBoundaries(t *testing.T) {
	for _, stop := range []string{"max_wait", "caller_cancel", "owner_cancel", "disabled"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				candidate := configuredHoldCandidate(t, 1, true)
				state, inbound, outbound, executor := newDuduFailoverFixture(t, candidate)
				parent, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				ctx, hold := newHoldRecoveryFixture(t, parent, 1)
				hold.state, hold.outbound = state, outbound.PersistentOutboundTransformer
				hold.selectCandidates = pipeline.OnLlmRequest("offline-configured-hold", func(_ context.Context, req *llm.Request) (*llm.Request, error) {
					state.ChannelModelsCandidates = []*ChannelModelsCandidate{candidate}
					return req, nil
				})
				raw := configuredHoldFailure()
				recorder := &holdRecoveryErrorRecorder{state: state}
				executor.do = func(context.Context, *httpclient.Request, int) (*httpclient.Response, error) { return nil, raw }
				var wantErr error = raw
				switch stop {
				case "caller_cancel":
					wantErr = errors.New("fixture caller stopped")
					timer := time.AfterFunc(holdRecoveryDelay/2, func() { cancel(wantErr) })
					defer timer.Stop()
				case "owner_cancel":
					wantErr = ErrHoldCanceled
					timer := time.AfterFunc(holdRecoveryDelay/2, func() { CancelActiveWait(hold.id) })
					defer timer.Stop()
				case "disabled":
					wantErr = ErrHoldDisabled
					hold.policy = func(context.Context) *biz.RetryPolicy { return &biz.RetryPolicy{HoldMaxWaitSeconds: 1} }
				}
				pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(0, 0, 0), pipeline.WithExhaustedRecovery(hold.recover), pipeline.WithMiddlewares(recorder))
				start := time.Now()
				result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", false))
				require.Nil(t, result)
				require.ErrorIs(t, err, wantErr)
				elapsed := time.Since(start)
				if stop == "max_wait" {
					require.Less(t, elapsed, time.Second)
					require.GreaterOrEqual(t, elapsed+hold.delay, time.Second)
					require.Greater(t, len(executor.calls), 1)
				} else {
					require.Less(t, elapsed, holdRecoveryDelay)
					require.Equal(t, []int{1}, executor.calls)
				}
				require.Len(t, recorder.errors, len(executor.calls))
				for _, failure := range recorder.errors {
					require.Same(t, raw, failure, "a hold terminal cause must not overwrite the original execution failure")
				}
			})
		})
	}
}
