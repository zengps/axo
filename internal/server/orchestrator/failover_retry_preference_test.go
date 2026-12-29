package orchestrator

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

// Mirrors the observed any/gpt -> claude-opus-5-5 operational failures,
// followed by another eligible Opus route. No live credentials or I/O.
func TestFailoverOperationalErrorRetriesBeforeSwitch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprintf("stream=%t/status=%d", stream, status), func(t *testing.T) {
				first := duduFailoverCandidate(t, 12, "https://first.invalid", channel.TypeOpenai)
				second := duduFailoverCandidate(t, 20, "https://second.invalid", channel.TypeOpenai)
				last := duduFailoverCandidate(t, 55, "https://last.invalid", channel.TypeOpenai)
				for _, candidate := range []*ChannelModelsCandidate{first, second, last} {
					candidate.Models[0].RequestModel = "any"
					candidate.Models[0].ActualModel = "claude-opus-5-5"
				}
				state, inbound, outbound, executor := newDuduFailoverFixture(t, first, second, last)
				state.OriginalModel = "any"
				state.preOutput = &preOutputRoutes{}
				state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
				raw := &httpclient.Error{StatusCode: status, Body: []byte(`{"error":{"type":"api_error","message":"No available accounts"}}`)}
				executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
					if id != 55 {
						return nil, raw
					}
					return duduFailoverResponse(req, buildMockOpenAIResponse("answer", "claude-opus-5-5", "backup answer", 1, 1)), nil
				}
				executor.doStream = func(_ context.Context, _ *httpclient.Request, id int) (streams.Stream[*httpclient.StreamEvent], error) {
					if id != 55 {
						return nil, raw
					}
					return streams.SliceStream([]*httpclient.StreamEvent{
						{Data: []byte(`{"id":"answer","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"backup answer"},"finish_reason":"stop"}]}`)},
						{Data: []byte("[DONE]")},
					}), nil
				}
				pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(2, 2, 0), pipeline.WithErrorInterception())
				result, err := pipe.Process(t.Context(), buildTestRequest("any", "fixture", stream))
				require.NoError(t, err)
				require.Equal(t, []int{12, 12, 12, 20, 20, 20, 55}, executor.calls)
				if stream {
					var output []byte
					for result.EventStream.Next() {
						output = append(output, result.EventStream.Current().Data...)
					}
					require.NoError(t, result.EventStream.Err())
					require.NoError(t, result.EventStream.Close())
					require.Contains(t, string(output), "backup answer")
					require.NotContains(t, string(output), "No available accounts")
				} else {
					require.Contains(t, string(result.Response.Body), "backup answer")
					require.NotContains(t, string(result.Response.Body), "No available accounts")
				}
			})
		}
	}
}

func TestFailoverPreferencePreservesRetryAndRouteBounds(t *testing.T) {
	for _, mode := range []string{"single", "zero_switch_budget", "switch_budget_exhausted", "different_model", "same_channel_association", "cooldown", "adaptive", "no_interception", "upstream_403", "upstream_502_quota", "upstream_503_policy", "mixed_failures"} {
		t.Run(mode, func(t *testing.T) {
			first := duduFailoverCandidate(t, 1, "https://first.invalid", channel.TypeOpenai)
			second := duduFailoverCandidate(t, 2, "https://second.invalid", channel.TypeOpenai)
			third := duduFailoverCandidate(t, 3, "https://third.invalid", channel.TypeOpenai)
			candidates := []*ChannelModelsCandidate{first, second, third}
			switches := 1
			want := []int{1, 1, 1, 2}
			wantFailure := false
			status, body := 503, `{"error":{"type":"api_error","message":"No available accounts"}}`
			switch mode {
			case "single", "zero_switch_budget", "cooldown":
				want, wantFailure = []int{1, 1, 1}, true
				if mode == "single" {
					candidates = candidates[:1]
				} else if mode == "zero_switch_budget" {
					switches = 0
				}
			case "switch_budget_exhausted":
				// The second route still has its own retries, but the third is out of budget.
				want, wantFailure = []int{1, 1, 1, 2, 2, 2}, true
			case "different_model":
				second.Models[0].ActualModel = "another-model"
			case "same_channel_association":
				// A duplicate mapping is resolved before ranking. It must not buy
				// another set of retries or use up the switch to the independent peer.
				candidates = aggregateChannelModelCandidates([]*resolvedAssociationCandidate{
					{channel: first.Channel, models: first.Models},
					{channel: first.Channel, models: first.Models, priority: 1},
					{channel: third.Channel, models: third.Models},
				}, "fixture")
				want = []int{1, 1, 1, 3}
			case "upstream_403":
				status, body = 403, `{"error":{"type":"api_error","message":"Forbidden"}}`
			case "upstream_502_quota":
				status, body = 502, `{"error":{"code":"insufficient_quota","message":"Limit reached"}}`
			case "upstream_503_policy":
				body = `{"error":{"code":"content_policy_violation","message":"Rejected"}}`
			}
			state, inbound, outbound, executor := newDuduFailoverFixture(t, candidates...)
			state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
			opts := []pipeline.Option{pipeline.WithRetry(switches, 2, 0)}
			if mode != "no_interception" {
				state.preOutput = &preOutputRoutes{}
				opts = append(opts, pipeline.WithErrorInterception())
			}
			if mode == "cooldown" {
				state.preOutput.cooldowns = map[int]time.Time{2: time.Now().Add(time.Hour), 3: time.Now().Add(time.Hour)}
			}
			if mode == "adaptive" {
				state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyAdaptive
			}
			executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
				if mode == "mixed_failures" && id == 1 {
					switch len(executor.calls) {
					case 1:
						return nil, &httpclient.Error{StatusCode: 429}
					case 2:
						return nil, fmt.Errorf("upstream closed before replying")
					}
				}
				if id == 1 || (mode == "switch_budget_exhausted" && id == 2) {
					return nil, &httpclient.Error{StatusCode: status, Body: []byte(body)}
				}
				return duduFailoverResponse(req, buildMockOpenAIResponse("answer", "fixture", "backup answer", 1, 1)), nil
			}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, opts...)
			result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
			require.Equal(t, want, executor.calls)
			if wantFailure {
				require.Error(t, err)
				require.Nil(t, result)
				require.Equal(t, status, ExtractStatusCodeFromError(err))
			} else {
				require.NoError(t, err)
				require.Contains(t, string(result.Response.Body), "backup answer")
			}
		})
	}
}

func TestFailoverPreferenceLoopbackHTTP(t *testing.T) {
	for _, mode := range []string{"single", "multi", "third_attempt", "denial", "committed", "canceled", "configured400", "configured400Stream", "unconfigured400", "invalid400"} {
		t.Run(mode, func(t *testing.T) {
			stream := mode == "configured400Stream"
			var firstCalls, secondCalls atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			firstServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := firstCalls.Add(1)
				if mode == "canceled" {
					cancel()
					return
				}
				if mode == "committed" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"id\":\"answer\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"delivered content\"},\"finish_reason\":null}]}\n\n")
					w.(http.Flusher).Flush()
					fmt.Fprint(w, "data: {\"error\":{\"type\":\"api_error\",\"message\":\"service unavailable\"}}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if mode == "denial" {
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `{"error":{"type":"api_error","message":"Forbidden"}}`)
					return
				}
				switch mode {
				case "configured400", "configured400Stream", "unconfigured400":
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"message":"Model request failed; see the request log for details","code":"penguin_upstream_error","type":"invalid_request_error"}}`)
					return
				case "invalid400":
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"message":"Invalid messages: Model request failed; see the request log for details","code":"penguin_upstream_error","type":"invalid_request_error"}}`)
					return
				}
				if attempt == 1 || (mode == "third_attempt" && attempt == 2) {
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, `{"error":{"type":"api_error","message":"No available accounts"}}`)
					return
				}
				_, _ = w.Write(buildMockOpenAIResponse("answer", "fixture", "same service recovered", 1, 1))
			}))
			defer firstServer.Close()
			secondServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				secondCalls.Add(1)
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, `data: {"id":"backup","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"independent answer"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(buildMockOpenAIResponse("answer", "fixture", "independent answer", 1, 1))
			}))
			defer secondServer.Close()
			candidates := []*ChannelModelsCandidate{duduFailoverCandidate(t, 1, firstServer.URL, channel.TypeOpenai)}
			if mode != "single" {
				candidates = append(candidates, duduFailoverCandidate(t, 2, secondServer.URL, channel.TypeOpenai))
			}
			if mode == "configured400" || stream || mode == "invalid400" {
				candidates[0].Channel.Settings = &objects.ChannelSettings{RetryableErrorPatterns: []objects.RetryableErrorPattern{{
					Pattern: `^(Model request failed; see the request log for details|.*Request failed: Bad Request, error: Model request failed; see the request log for details, code: penguin_upstream_error, type: invalid_request_error)$`, Regex: true,
				}}}
			}
			state, inbound, outbound, _ := newDuduFailoverFixture(t, candidates...)
			state.preOutput = &preOutputRoutes{}
			state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
			outbound.executor = httpclient.NewHttpClient()
			pipe := pipeline.NewFactory(outbound.executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 2, 0), pipeline.WithErrorInterception())
			result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", mode == "committed" || stream))
			switch mode {
			case "configured400Stream":
				require.NoError(t, err)
				var output []byte
				for result.EventStream.Next() {
					output = append(output, result.EventStream.Current().Data...)
				}
				require.NoError(t, result.EventStream.Err())
				require.NoError(t, result.EventStream.Close())
				require.Contains(t, string(output), "independent answer")
				require.NotContains(t, string(output), "Model request failed")
				require.EqualValues(t, 3, firstCalls.Load())
				require.EqualValues(t, 1, secondCalls.Load())
			case "canceled":
				require.Error(t, err)
				require.Nil(t, result)
				require.EqualValues(t, 1, firstCalls.Load())
				require.Zero(t, secondCalls.Load())
			case "committed":
				require.NoError(t, err)
				var output []byte
				for result.EventStream.Next() {
					output = append(output, result.EventStream.Current().Data...)
				}
				_ = result.EventStream.Close()
				require.Contains(t, string(output), "delivered content")
				require.EqualValues(t, 1, firstCalls.Load())
				require.Zero(t, secondCalls.Load())
			case "single", "multi", "third_attempt":
				require.NoError(t, err)
				require.Contains(t, string(result.Response.Body), "same service recovered")
				if mode == "third_attempt" {
					require.EqualValues(t, 3, firstCalls.Load())
				} else {
					require.EqualValues(t, 2, firstCalls.Load())
				}
				require.Zero(t, secondCalls.Load())
			default:
				require.NoError(t, err)
				require.Contains(t, string(result.Response.Body), "independent answer")
				require.EqualValues(t, 3, firstCalls.Load())
				require.EqualValues(t, 1, secondCalls.Load())
			}
		})
	}
}
