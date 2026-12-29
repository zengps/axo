package orchestrator

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

func TestPreOutputFailsOverIndependentlyRegardlessOfStatusOrSite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"400_bad_request", 400, `{"error":{"type":"invalid_request_error","message":"unsupported parameter"}}`},
		{"400_policy", 400, `{"error":{"code":"content_policy_violation","message":"blocked by our safety systems"}}`},
		{"401_auth", 401, `{"error":{"code":"invalid_api_key","message":"unauthorized"}}`},
		{"402_payment", 402, `{"error":{"code":"payment_required","message":"payment needed"}}`},
		{"403_balance", 403, `{"code":"INSUFFICIENT_BALANCE","message":"Insufficient account balance"}`},
		{"403_server_exhausted", 403, `{"error":{"code":"server_error","message":"All available accounts exhausted"}}`},
		{"403_forbidden", 403, `{"error":{"type":"permission_error","message":"forbidden"}}`},
		{"403_waf_html", 403, `<html>RuleID: x</html>`},
		{"404_missing_model", 404, `{"error":{"code":"model_not_found","message":"no model"}}`},
		{"422_unprocessable", 422, `{"error":{"type":"invalid_request_error","message":"unprocessable"}}`},
		{"429_openai_error", 429, `{"error":{"message":"openai_error","type":"bad_response_status_code","code":"bad_response_status_code"}}`},
		{"429_html", 429, `<h1>Too many requests</h1>`},
		{"429_usage_limit", 429, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`},
		{"502_quota", 502, `{"error":{"code":"insufficient_quota","message":"quota exhausted"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Same site and untagged channels are treated as independent routes.
			first := duduFailoverCandidate(t, 1, "https://api.same-site.invalid/v1", channel.TypeOpenai)
			secondSameSite := duduFailoverCandidate(t, 2, "https://api.same-site.invalid/v1", channel.TypeOpenai)
			state, inbound, outbound, executor := newDuduFailoverFixture(t, first, secondSameSite)
			state.preOutput = &preOutputRoutes{}
			state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
			raw := &httpclient.Error{StatusCode: tc.status, Headers: http.Header{"Retry-After": {"1800"}}, Body: []byte(tc.body)}
			executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
				if id == 1 {
					return nil, raw
				}
				return duduFailoverResponse(req, buildMockOpenAIResponse("backup", "fixture", "second channel answer", 1, 1)), nil
			}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithErrorInterception(), pipeline.WithRetry(1, 2, 0))
			result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
			require.NoError(t, err)
			require.Contains(t, string(result.Response.Body), "second channel answer")
			require.Equal(t, []int{1, 2}, executor.calls)
		})
	}
}

func TestPreOutputConfiguredSwitchLimit(t *testing.T) {
	// Supply more eligible routes than the configured limit, as happens with
	// independently scoped providers. No hold callback: test one round only.
	for _, tc := range []struct {
		name                       string
		switches, retries, working int
	}{
		{"zero_switches", 0, 2, 2},
		{"no_extra_retry", 3, 0, 4},
		{"one_extra_retry", 3, 1, 4},
		{"three_extra_retries", 3, 3, 4},
		{"three_cannot_reach_fifth", 3, 2, 5},
		{"ten_reach_fifth", 10, 2, 5},
		{"ten_reach_eleventh", 10, 2, 11},
		{"ten_cannot_reach_twelfth", 10, 2, 12},
		{"twenty_reach_twenty_first", 20, 2, 21},
		{"twenty_cannot_reach_twenty_second", 20, 2, 22},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := make([]*ChannelModelsCandidate, tc.switches+2)
			for i := range routes {
				routes[i] = duduFailoverCandidate(t, i+1, fmt.Sprintf("https://route-%d.invalid/v1", i+1),
					channel.TypeOpenai, fmt.Sprintf("recovery-scope:r%d", i+1))
			}
			state, inbound, outbound, executor := newDuduFailoverFixture(t, routes...)
			state.preOutput = &preOutputRoutes{}
			state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
			executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
				if id != tc.working {
					return nil, &httpclient.Error{StatusCode: 502, Body: []byte(`{"error":{"type":"api_error","message":"upstream unavailable"}}`)}
				}
				return duduFailoverResponse(req, buildMockOpenAIResponse("tail", "fixture", "tail answer", 1, 1)), nil
			}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound,
				pipeline.WithErrorInterception(), pipeline.WithRetry(tc.switches, tc.retries, 0))
			result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
			var want []int
			for id := 1; id <= min(tc.working, 1+tc.switches); id++ {
				want = append(want, id)
				if id != tc.working {
					for range tc.retries {
						want = append(want, id)
					}
				}
			}
			require.Equal(t, want, executor.calls)
			if tc.working > tc.switches+1 {
				require.Error(t, err)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.Contains(t, string(result.Response.Body), "tail answer")
			}
		})
	}
}

func TestPreOutputTerminalBoundaries(t *testing.T) {
	candidate := duduFailoverCandidate(t, 1, "https://one.invalid", channel.TypeOpenai)
	outbound := &PersistentOutboundTransformer{state: &PersistenceState{preOutput: &preOutputRoutes{}, CurrentCandidate: candidate}}
	require.False(t, outbound.PreserveAttemptErrorOnTimeout(pipeline.WrapUpstreamError(context.Canceled)))
	require.False(t, outbound.PreserveAttemptErrorOnTimeout(pipeline.WrapUpstreamError(context.DeadlineExceeded)))
	require.True(t, outbound.PreserveAttemptErrorOnTimeout(pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: 403})))
	require.True(t, outbound.StopBeforeRetry(pipeline.WrapUpstreamError(context.Canceled)))
	require.True(t, outbound.StopBeforeRetry(pipeline.WrapUpstreamError(context.DeadlineExceeded)))
	require.False(t, outbound.StopBeforeRetry(newProviderCooldown(time.Now().Add(time.Minute))))
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"bad_request_400", 400, `{"error":{"type":"invalid_request_error","message":"bad param"}}`},
		{"policy_400", 400, `{"error":{"code":"content_policy_violation","message":"blocked by our safety systems"}}`},
		{"auth_401", 401, `{"error":{"code":"invalid_api_key"}}`},
		{"payment_402", 402, `{"error":{"message":"payment needed"}}`},
		{"forbidden_403", 403, `{"error":{"message":"permission denied"}}`},
		{"edge_403", 403, `<html>RuleID: x</html>`},
		{"not_found_404", 404, `{"error":{"code":"model_not_found"}}`},
		{"unprocessable_422", 422, `{"error":{"message":"unprocessable"}}`},
		{"edge_429", 429, `<html>RuleID: x</html>`},
		{"openai_error_429", 429, `{"error":{"type":"bad_response_status_code","code":"bad_response_status_code","message":"openai_error"}}`},
		{"server_500", 500, `{"error":{"type":"server_error","message":"service unavailable"}}`},
		{"quota_502", 502, `{"error":{"code":"insufficient_quota"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: tc.status, Body: []byte(tc.body)})
			require.False(t, outbound.StopBeforeRetry(err))
		})
	}
}

func TestGroupWithdrawalDoesNotSpendSwitchBudget(t *testing.T) {
	state, inbound, outbound, executor := newDuduFailoverFixture(t,
		configuredHoldCandidate(t, 1, false), configuredHoldCandidate(t, 2, false), configuredHoldCandidate(t, 3, false))
	state.preOutput = &preOutputRoutes{}
	withdrawal := pipeline.OnRawRequest("withdraw-before-dispatch", func(_ context.Context, req *httpclient.Request) (*httpclient.Request, error) {
		if state.CurrentCandidate.Channel.ID == 1 {
			return nil, groupRouteUnavailable{}
		}
		return req, nil
	})
	executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
		if id == 2 {
			return nil, &httpclient.Error{StatusCode: 503}
		}
		return duduFailoverResponse(req, buildMockOpenAIResponse("ok", "fixture", "third route", 1, 1)), nil
	}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithErrorInterception(), pipeline.WithRetry(1, 0, 0), pipeline.WithMiddlewares(withdrawal))
	result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
	require.NoError(t, err)
	require.Equal(t, []int{2, 3}, executor.calls)
	require.Contains(t, string(result.Response.Body), "third route")
}

func TestUpstreamDialTimeoutFailoverAndRetry(t *testing.T) {
	first := duduFailoverCandidate(t, 1, "https://dial-timeout.invalid/v1", channel.TypeOpenai, "recovery-scope:a")
	second := duduFailoverCandidate(t, 2, "https://backup.invalid/v1", channel.TypeOpenai, "recovery-scope:b")
	state, inbound, outbound, executor := newDuduFailoverFixture(t, first, second)
	state.preOutput = &preOutputRoutes{}
	state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
	dialTimeout := &net.OpError{Op: "dial", Net: "tcp", Err: osTimeoutError{}}
	executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
		if id == 1 {
			return nil, dialTimeout
		}
		return duduFailoverResponse(req, buildMockOpenAIResponse("ok", "fixture", "backup after dial timeout", 1, 1)), nil
	}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithErrorInterception(), pipeline.WithRetry(2, 2, 0))
	result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, executor.calls)
	require.Contains(t, string(result.Response.Body), "backup after dial timeout")
	require.False(t, outbound.StopBeforeRetry(pipeline.WrapUpstreamError(dialTimeout)))
	require.True(t, holdableFailure(pipeline.WrapUpstreamError(dialTimeout)))
}

func TestHoldRecoveryUsesEarliestEligibleRoute(t *testing.T) {
	for _, tc := range []struct {
		name       string
		firstDelay string
		secondCode int
		want       time.Duration
	}{
		{"independent_after_limit", "", 429, holdRecoveryDelay},
		{"one_ready_after_503", "", 503, holdRecoveryDelay},
		{"all_cooling", "2", 503, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := duduFailoverCandidate(t, 1, "https://fast.invalid/v1", channel.TypeOpenai, "recovery-scope:a")
				second := duduFailoverCandidate(t, 2, "https://slow.invalid/v1", channel.TypeOpenai, "recovery-scope:b")
				pool := preOutputPool{first, second}
				state, inbound, outbound, executor := newDuduFailoverFixture(t, pool...)
				state.preOutput = &preOutputRoutes{}
				state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
				selector := recoveryCandidateSelector{base: pool, routes: state.preOutput}
				_, err := selector.Select(t.Context(), &llm.Request{})
				require.NoError(t, err)

				ctx, h := newHoldRecoveryFixture(t, t.Context(), 10)
				h.state, h.outbound = state, outbound.PersistentOutboundTransformer
				h.selectCandidates = pipeline.OnLlmRequest("select-without-inherited-cooldown", func(ctx context.Context, req *llm.Request) (*llm.Request, error) {
					c, err := selector.Select(ctx, req)
					state.ChannelModelsCandidates = c
					return req, err
				})
				calls := 0
				executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
					calls++
					if calls == 1 {
						return nil, &httpclient.Error{StatusCode: 503, Headers: http.Header{"Retry-After": {tc.firstDelay}}}
					}
					if calls == 2 {
						var body []byte
						if tc.secondCode == 429 {
							body = []byte(`{"error":{"type":"rate_limit_error","message":"slow"}}`)
						}
						return nil, &httpclient.Error{StatusCode: tc.secondCode, Headers: http.Header{"Retry-After": {"600"}}, Body: body}
					}
					return duduFailoverResponse(req, buildMockOpenAIResponse("ok", "fixture", "first recovered without 600s sleep", 1, 1)), nil
				}
				pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound,
					pipeline.WithErrorInterception(), pipeline.WithRetry(1, 0, 0), pipeline.WithExhaustedRecovery(h.recover))
				start := time.Now()
				result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", false))
				require.NoError(t, err)
				require.Contains(t, string(result.Response.Body), "first recovered without 600s sleep")
				require.Equal(t, []int{1, 2, 1}, executor.calls)
				require.Equal(t, tc.want, time.Since(start))
				h.finish()
			})
		})
	}
}

func TestPaymentAndBillingErrorsFailOverAcrossChannels(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		code    string
		message string
	}{
		{"unclassified_402", 402, "api_error", "settlement unavailable"},
		{"402_with_quota_code", 402, "insufficient_balance", "balance exhausted"},
		{"payment_code_on_5xx", 502, "payment_declined", "invoice refused"},
		{"unscoped_balance_403", 403, "insufficient_balance", "insufficient account balance"},
	} {
		for _, stream := range []bool{false, true} {
			for _, intercept := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/intercept=%t", tc.name, stream, intercept), func(t *testing.T) {
					primary := duduFailoverCandidate(t, 1, "https://primary.invalid", channel.TypeOpenai)
					backup := duduFailoverCandidate(t, 2, "https://primary.invalid", channel.TypeOpenai)
					state, inbound, outbound, executor := newDuduFailoverFixture(t, primary, backup)
					state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
					raw := &httpclient.Error{StatusCode: tc.status, Body: fmt.Appendf(nil, `{"error":{"code":%q,"message":%q}}`, tc.code, tc.message)}
					executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
						if id == 1 {
							return nil, raw
						}
						return duduFailoverResponse(req, buildMockOpenAIResponse("backup", "fixture", "backup answer", 1, 1)), nil
					}
					executor.doStream = func(_ context.Context, _ *httpclient.Request, id int) (streams.Stream[*httpclient.StreamEvent], error) {
						if id == 1 {
							return nil, raw
						}
						return streams.SliceStream([]*httpclient.StreamEvent{
							{Data: []byte(`{"id":"backup","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"backup answer"},"finish_reason":"stop"}]}`)},
							{Data: []byte("[DONE]")},
						}), nil
					}
					opts := []pipeline.Option{pipeline.WithRetry(1, 0, 0)}
					if intercept {
						state.preOutput = &preOutputRoutes{}
						opts = append(opts, pipeline.WithErrorInterception())
					}
					pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, opts...)
					result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", stream))
					require.NoError(t, err)
					require.Equal(t, []int{1, 2}, executor.calls)
					if stream {
						var output []byte
						for result.EventStream.Next() {
							output = append(output, result.EventStream.Current().Data...)
						}
						require.NoError(t, result.EventStream.Err())
						require.NoError(t, result.EventStream.Close())
						require.Contains(t, string(output), "backup answer")
					} else {
						require.Contains(t, string(result.Response.Body), "backup answer")
					}
				})
			}
		}
	}
}

func TestOrdinary500KeepsSameChannelRetry(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, intercept := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/intercept=%t", stream, intercept), func(t *testing.T) {
				state, inbound, outbound, executor := newDuduFailoverFixture(t, duduFailoverCandidate(t, 1, "https://primary.invalid", channel.TypeOpenai))
				raw := &httpclient.Error{StatusCode: http.StatusInternalServerError, Body: []byte(`{"error":{"type":"server_error","message":"service unavailable"}}`)}
				// Only the first attempt fails; the fixture then returns its normal response.
				executor.do = func(context.Context, *httpclient.Request, int) (*httpclient.Response, error) {
					executor.do = nil
					return nil, raw
				}
				executor.doStream = func(context.Context, *httpclient.Request, int) (streams.Stream[*httpclient.StreamEvent], error) {
					executor.doStream = nil
					return nil, raw
				}
				opts := []pipeline.Option{pipeline.WithRetry(0, 1, 0)}
				if intercept {
					state.preOutput = &preOutputRoutes{}
					opts = append(opts, pipeline.WithErrorInterception())
				}
				pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, opts...)
				result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", stream))
				require.NoError(t, err)
				require.Equal(t, []int{1, 1}, executor.calls)
				if stream {
					require.NoError(t, result.EventStream.Close())
				} else {
					require.Contains(t, string(result.Response.Body), "backup answer")
				}
			})
		}
	}
}

type preOutputPool []*ChannelModelsCandidate

func (s preOutputPool) Select(context.Context, *llm.Request) ([]*ChannelModelsCandidate, error) {
	return s, nil
}

func TestPreOutputHoldFreshBeforeRepeating(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := preOutputPool{configuredHoldCandidate(t, 1, false), configuredHoldCandidate(t, 2, false), configuredHoldCandidate(t, 3, false)}
		state, inbound, outbound, executor := newDuduFailoverFixture(t, pool[:2]...)
		state.preOutput = &preOutputRoutes{}
		selector := recoveryCandidateSelector{base: pool, routes: state.preOutput}
		_, err := selector.Select(t.Context(), &llm.Request{})
		require.NoError(t, err)
		ctx, h := newHoldRecoveryFixture(t, t.Context(), 1)
		h.state, h.outbound = state, outbound.PersistentOutboundTransformer
		h.selectCandidates = pipeline.OnLlmRequest("rank-eligible-tail", func(ctx context.Context, req *llm.Request) (*llm.Request, error) {
			c, err := selector.Select(ctx, req)
			state.ChannelModelsCandidates = c
			return req, err
		})
		executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
			require.LessOrEqual(t, len(executor.calls), len(pool), "recovery revisited a failed route before the untouched tail")
			if id != 3 {
				return nil, &httpclient.Error{StatusCode: 503}
			}
			return duduFailoverResponse(req, buildMockOpenAIResponse("tail", "fixture", "answer from authorized tail", 1, 1)), nil
		}
		start := time.Now()
		pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 0, 0), pipeline.WithExhaustedRecovery(h.recover))
		result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", false))
		require.NoError(t, err)
		require.Contains(t, string(result.Response.Body), "answer from authorized tail")
		require.Equal(t, []int{1, 2, 3}, executor.calls)
		require.Zero(t, time.Since(start))
		h.finish()
		time.Sleep(2 * time.Second)
		require.NoError(t, ctx.Err(), "completed recovery must not cancel a live result")
	})
}

func TestPreOutputRecoverySweepsTailAgainAfterBackoff(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		switches, retries, deadline int
		delay                       time.Duration
	}{
		{"without_same_channel_retries", 10, 0, 600, time.Second},
		{"two_switch_boundaries", 10, 2, 600, time.Second},
		{"twenty_switches", 20, 2, 600, time.Second},
		{"deadline_before_next_attempt", 20, 2, 1, 2 * time.Second},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					// Every candidate fails on the first sweep. Only the last one on
					// the second sweep recovers. Retries are not separate visits.
					pool := make(preOutputPool, 24)
					for i := range pool {
						pool[i] = duduFailoverCandidate(t, i+1, "https://fixture.invalid/v1", channel.TypeOpenai)
					}
					state, inbound, outbound, exec := newDuduFailoverFixture(t, pool...)
					state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
					state.preOutput = &preOutputRoutes{}
					selector := recoveryCandidateSelector{base: pool, routes: state.preOutput}
					ctx, h := newHoldRecoveryFixture(t, t.Context(), tc.deadline)
					h.initialDelay = 5 * time.Second
					h.state, h.outbound = state, outbound.PersistentOutboundTransformer
					h.selectCandidates = pipeline.OnLlmRequest("rerank", func(ctx context.Context, req *llm.Request) (*llm.Request, error) {
						c, err := selector.Select(ctx, req)
						state.ChannelModelsCandidates = c
						return req, err
					})
					_, err := selector.Select(ctx, &llm.Request{})
					require.NoError(t, err)
					var previous, sweep int
					fail := func(id int) error {
						if id == 1 && previous == len(pool) {
							sweep++
						}
						previous = id
						if id == len(pool) {
							if sweep == 1 {
								return nil
							}
							return &httpclient.Error{StatusCode: http.StatusTooManyRequests}
						}
						if id%3 == 0 {
							return fmt.Errorf("upstream %d: unexpected protocol variant", id)
						}
						return &httpclient.Error{StatusCode: 599}
					}
					exec.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
						if err := fail(id); err != nil {
							return nil, err
						}
						return duduFailoverResponse(req, buildMockOpenAIResponse("ok", "fixture", "tail recovered", 1, 1)), nil
					}
					exec.doStream = func(_ context.Context, _ *httpclient.Request, id int) (streams.Stream[*httpclient.StreamEvent], error) {
						if err := fail(id); err != nil {
							return nil, err
						}
						return streams.SliceStream([]*httpclient.StreamEvent{
							{Data: []byte(`{"id":"ok","choices":[{"index":0,"delta":{"content":"tail recovered"},"finish_reason":"stop"}]}`)},
							{Data: []byte("[DONE]")},
						}), nil
					}
					p := pipeline.NewFactory(exec).Pipeline(inbound, outbound, pipeline.WithErrorInterception(),
						pipeline.WithRetry(tc.switches, tc.retries, tc.delay), pipeline.WithExhaustedRecovery(h.recover))
					start := time.Now()
					result, err := p.Process(ctx, buildTestRequest("fixture", "route to the recovered endpoint", stream))
					if tc.deadline == 1 {
						require.ErrorIs(t, err, context.DeadlineExceeded)
						require.Nil(t, result)
						require.Equal(t, []int{1}, exec.calls)
						require.Equal(t, time.Second, time.Since(start))
						return
					}
					require.NoError(t, err)
					// Each failed visit gets the configured retries. No per-switch
					// delays, one backoff between sweeps, no retries after success.
					var want []int
					for round := range 2 {
						for id := 1; id <= len(pool); id++ {
							want = append(want, id)
							if round == 1 && id == len(pool) {
								break
							}
							for range tc.retries {
								want = append(want, id)
							}
						}
					}
					require.Equal(t, want, exec.calls)
					require.Equal(t, h.initialDelay+time.Duration(47*tc.retries)*tc.delay, time.Since(start))
					t.Logf("two sweeps, last peer recovered: sends=%d virtual_elapsed=%v", len(exec.calls), time.Since(start))
					if stream {
						events, err := streams.All(result.EventStream)
						require.NoError(t, err)
						var body []byte
						for _, event := range events {
							body = append(body, event.Data...)
						}
						require.Contains(t, string(body), "tail recovered")
					} else {
						require.Contains(t, string(result.Response.Body), "tail recovered")
					}
				})
			})
		}
	}
}

func TestPreOutputCooldownAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := NewChannelRequestTracker()
		c := configuredHoldCandidate(t, 1, false)
		outbound := &PersistentOutboundTransformer{state: &PersistenceState{CurrentCandidate: c}}
		tracking := withRateLimitTracking(outbound, tracker)
		admit := withRateLimitAdmission(outbound, tracker)
		tracking.OnOutboundRawError(t.Context(), &httpclient.Error{StatusCode: 429, Headers: http.Header{"Retry-After": {"900"}}})
		time.Sleep(6 * time.Minute)
		_, err := admit.OnOutboundRawRequest(t.Context(), &httpclient.Request{})
		require.Error(t, err)
		require.Equal(t, 9*time.Minute, holdRetryAfter(err, time.Now()))
		tracking.OnOutboundRawError(t.Context(), err)
		time.Sleep(9*time.Minute + time.Millisecond)
		_, err = admit.OnOutboundRawRequest(t.Context(), &httpclient.Request{})
		require.NoError(t, err)
	})
}

func TestProviderCooldownSwitchesToHealthyPeerImmediately(t *testing.T) {
	tracker := NewChannelRequestTracker()
	tracker.SetCooldown(1, time.Now().Add(5*time.Minute))

	first := duduFailoverCandidate(t, 1, "https://cooling.invalid", channel.TypeOpenai)
	second := duduFailoverCandidate(t, 2, "https://healthy.invalid", channel.TypeOpenai)
	state, inbound, outbound, executor := newDuduFailoverFixture(t, first, second)
	state.preOutput = &preOutputRoutes{}
	executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
		return duduFailoverResponse(req, buildMockOpenAIResponse("ok", "fixture", "healthy peer answer", 1, 1)), nil
	}

	pipe := pipeline.NewFactory(executor).Pipeline(
		inbound,
		outbound,
		pipeline.WithErrorInterception(),
		pipeline.WithRetry(1, 2, 200*time.Millisecond),
		pipeline.WithMiddlewares(withRateLimitAdmission(outbound.PersistentOutboundTransformer, tracker)),
	)
	start := time.Now()
	result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
	require.NoError(t, err)
	require.Contains(t, string(result.Response.Body), "healthy peer answer")
	require.Equal(t, []int{2}, executor.calls)
	require.Less(t, time.Since(start), 150*time.Millisecond, "skipping a cooling channel must not sleep retryDelay")
}

func TestPreOutputScopeExpansionPreservesOrderPastTopK(t *testing.T) {
	makeCandidate := func(id, weight int, scope string) *ChannelModelsCandidate {
		c := configuredHoldCandidate(t, id, false)
		c.Channel.OrderingWeight = weight
		c.Channel.Tags = []string{"recovery-scope:" + scope}
		return c
	}
	pool := preOutputPool{
		makeCandidate(1, 100, "nofx"),
		makeCandidate(2, 100, "nofx"),
		makeCandidate(3, 100, "nofx"),
		makeCandidate(4, 95, "qingxiang"),
		makeCandidate(5, 90, "linxi"),
		makeCandidate(6, 85, "superapi"),
	}
	for _, tc := range []struct {
		name      string
		strategy  string
		preOutput bool
		spill     bool
		wantLen   int
	}{
		{"failover_spill_preoutput", biz.LoadBalancerStrategyFailover, true, true, 6},
		{"adaptive_preoutput", biz.LoadBalancerStrategyAdaptive, true, false, 6},
		{"failover_spill_no_preoutput", biz.LoadBalancerStrategyFailover, false, true, 3},
		{"adaptive_no_preoutput", biz.LoadBalancerStrategyAdaptive, false, false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			systemPolicy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{
				Enabled:              true,
				MaxChannelRetries:    2,
				LoadBalancerStrategy: tc.strategy,
				TraceStickyMode:      biz.TraceStickyDisabled,
			}}
			effectivePolicy := EffectiveRoutingPolicy{}
			lb := NewLoadBalancer(systemPolicy, nil, NewWeightStrategy())
			selector := WithRoutingPolicyLoadBalancedSelector(
				pool,
				map[string]*LoadBalancer{tc.strategy: lb},
				systemPolicy,
				nil,
				nil,
				&effectivePolicy,
			)
			selector.preOutput = tc.preOutput
			selector.captureCapacityOrder = tc.spill

			got, err := selector.Select(t.Context(), &llm.Request{Model: "any"})
			require.NoError(t, err)
			require.Len(t, got, tc.wantLen)
			if tc.wantLen == 6 {
				require.Equal(t, 4, got[3].Channel.ID)
				require.Equal(t, 5, got[4].Channel.ID)
				require.Equal(t, 6, got[5].Channel.ID)
			}
		})
	}
}

func TestPreOutput403And404SweepUntouchedTailIncludingSameSiteWithoutSleeping(t *testing.T) {
	balance403 := &httpclient.Error{
		StatusCode: http.StatusForbidden,
		Body:       []byte(`{"code":"INSUFFICIENT_BALANCE","message":"Insufficient account balance"}`),
	}
	model404 := &httpclient.Error{
		StatusCode: http.StatusNotFound,
		Body:       []byte(`{"error":{"type":"model_not_found","message":"Model \"gpt-6.2-astra\" is not supported by any configured account in this group"}}`),
	}

	t.Run("tail_succeeds_without_sleeping", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			pool := preOutputPool{
				duduFailoverCandidate(t, 1, "https://nofx.invalid", channel.TypeOpenai),
				duduFailoverCandidate(t, 2, "https://nofx.invalid", channel.TypeOpenai),
				duduFailoverCandidate(t, 3, "https://qx.invalid", channel.TypeOpenai),
				duduFailoverCandidate(t, 4, "https://backup.invalid", channel.TypeOpenai),
			}
			state, inbound, outbound, executor := newDuduFailoverFixture(t, pool...)
			state.preOutput = &preOutputRoutes{}
			selector := recoveryCandidateSelector{base: pool, routes: state.preOutput}
			_, err := selector.Select(t.Context(), &llm.Request{})
			require.NoError(t, err)

			ctx, h := newHoldRecoveryFixture(t, t.Context(), 10)
			h.state, h.outbound = state, outbound.PersistentOutboundTransformer
			h.selectCandidates = pipeline.OnLlmRequest("untouched-tail", func(ctx context.Context, req *llm.Request) (*llm.Request, error) {
				c, err := selector.Select(ctx, req)
				state.ChannelModelsCandidates = c
				return req, err
			})
			executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
				switch id {
				case 1:
					return nil, balance403
				case 2, 3:
					return nil, model404
				case 4:
					return duduFailoverResponse(req, buildMockOpenAIResponse("ok", "fixture", "tail backup answer", 1, 1)), nil
				default:
					return nil, fmt.Errorf("unexpected channel %d", id)
				}
			}
			pipe := pipeline.NewFactory(executor).Pipeline(
				inbound,
				outbound,
				pipeline.WithErrorInterception(),
				pipeline.WithRetry(2, 0, 0),
				pipeline.WithExhaustedRecovery(h.recover),
			)
			start := time.Now()
			result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", false))
			require.NoError(t, err)
			require.Contains(t, string(result.Response.Body), "tail backup answer")
			require.Equal(t, []int{1, 2, 3, 4}, executor.calls)
			require.Zero(t, time.Since(start), "sweeping untouched routes including same-site peers must not sleep")
			h.finish()
		})
	})

	t.Run("all_failed_backs_off_then_recovers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			pool := preOutputPool{
				duduFailoverCandidate(t, 1, "https://nofx.invalid", channel.TypeOpenai),
				duduFailoverCandidate(t, 2, "https://nofx.invalid", channel.TypeOpenai),
			}
			state, inbound, outbound, executor := newDuduFailoverFixture(t, pool...)
			state.preOutput = &preOutputRoutes{}
			selector := recoveryCandidateSelector{base: pool, routes: state.preOutput}
			_, err := selector.Select(t.Context(), &llm.Request{})
			require.NoError(t, err)

			ctx, h := newHoldRecoveryFixture(t, t.Context(), 10)
			h.state, h.outbound = state, outbound.PersistentOutboundTransformer
			h.selectCandidates = pipeline.OnLlmRequest("untouched-tail", func(ctx context.Context, req *llm.Request) (*llm.Request, error) {
				c, err := selector.Select(ctx, req)
				state.ChannelModelsCandidates = c
				return req, err
			})
			calls := 0
			executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
				calls++
				if calls == 1 {
					return nil, balance403
				}
				if calls == 2 {
					return nil, model404
				}
				return duduFailoverResponse(req, buildMockOpenAIResponse("ok", "fixture", "recovered after backoff", 1, 1)), nil
			}
			pipe := pipeline.NewFactory(executor).Pipeline(
				inbound,
				outbound,
				pipeline.WithErrorInterception(),
				pipeline.WithRetry(1, 0, 0),
				pipeline.WithExhaustedRecovery(h.recover),
			)
			start := time.Now()
			result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", false))
			require.NoError(t, err)
			require.Contains(t, string(result.Response.Body), "recovered after backoff")
			require.Equal(t, []int{1, 2, 1}, executor.calls)
			require.Equal(t, holdRecoveryDelay, time.Since(start), "after every route failed once, hold backs off before retrying")
			h.finish()
		})
	})
}
