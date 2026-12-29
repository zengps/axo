package orchestrator

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	geminioai "github.com/looplj/axonhub/llm/transformer/gemini/openai"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// Keep the persistent transformer and pipeline retry loop real. Only I/O is
// replaced, at the same dispatch boundary as the guarded Dudu transport.
type duduFailoverOutbound struct {
	*PersistentOutboundTransformer
	executor pipeline.Executor
}

func (o *duduFailoverOutbound) CustomizeExecutor(pipeline.Executor) pipeline.Executor { return o.executor }

type duduFailoverExecutor struct {
	outbound    *PersistentOutboundTransformer
	calls       []int
	localErrors map[int]error
	do          func(context.Context, *httpclient.Request, int) (*httpclient.Response, error)
	doStream    func(context.Context, *httpclient.Request, int) (streams.Stream[*httpclient.StreamEvent], error)
}

func (e *duduFailoverExecutor) dispatch(request *httpclient.Request) (int, error) {
	ch := e.outbound.GetCurrentChannel()
	if ch == nil || ch.Channel == nil {
		return 0, errors.New("fixture lost its selected candidate")
	}
	if err := e.localErrors[ch.ID]; err != nil {
		return ch.ID, err
	}
	e.calls = append(e.calls, ch.ID)
	if axo.DuduAdmissionApplies(ch.Channel, request.URL) {
		e.outbound.markDuduDispatched()
	}
	return ch.ID, nil
}

func (e *duduFailoverExecutor) Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
	id, err := e.dispatch(request)
	if err != nil {
		return nil, err
	}
	if e.do != nil {
		return e.do(ctx, request, id)
	}
	return duduFailoverResponse(request, buildMockOpenAIResponse("fixture", "fixture", "backup answer", 1, 1)), nil
}

func (e *duduFailoverExecutor) DoStream(ctx context.Context, request *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	id, err := e.dispatch(request)
	if err != nil {
		return nil, err
	}
	if e.doStream != nil {
		return e.doStream(ctx, request, id)
	}
	return streams.SliceStream([]*httpclient.StreamEvent{
		{Data: []byte(`{"id":"backup","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"backup answer"},"finish_reason":"stop"}]}`)},
		{Data: []byte("[DONE]")},
	}), nil
}

const duduEmptyResponseBody = `{"id":"fixture","object":"chat.completion","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":0,"total_tokens":1}}`

func duduFailoverResponse(request *httpclient.Request, body []byte) *httpclient.Response {
	return &httpclient.Response{StatusCode: http.StatusOK, Headers: http.Header{"Content-Type": {"application/json"}}, Body: body, Request: request}
}

func duduFailoverCandidate(t *testing.T, id int, baseURL string, kind channel.Type, tags ...string) *ChannelModelsCandidate {
	t.Helper()
	outbound, err := openai.NewOutboundTransformer(baseURL, "synthetic-credential")
	require.NoError(t, err)
	return &ChannelModelsCandidate{
		Channel: &biz.Channel{Channel: &ent.Channel{ID: id, Name: "synthetic channel", Type: kind, BaseURL: baseURL, Tags: tags}, Outbound: outbound},
		Models: []biz.ChannelModelEntry{{RequestModel: "fixture", ActualModel: "fixture"}},
		APIFormat: llm.APIFormatOpenAIChatCompletion.String(),
	}
}

func newDuduFailoverFixture(t *testing.T, candidates ...*ChannelModelsCandidate) (*PersistenceState, *PersistentInboundTransformer, *duduFailoverOutbound, *duduFailoverExecutor) {
	t.Helper()
	state := &PersistenceState{OriginalModel: "fixture", ChannelModelsCandidates: candidates}
	inbound, persistent := NewPersistentTransformers(state, openai.NewInboundTransformer())
	executor := &duduFailoverExecutor{outbound: persistent}
	outbound := &duduFailoverOutbound{PersistentOutboundTransformer: persistent, executor: executor}
	return state, inbound, outbound, executor
}

func TestDuduAdmissionEmpty200IsOneShotWithoutChangingOrdinaryRetry(t *testing.T) {
	for _, dudu := range []bool{true, false} {
		name, primaryURL := "ordinary", "https://ordinary.invalid/v1"
		var tags []string
		if dudu {
			name, primaryURL = "Dudu", "https://wududu.edu.kg/v1"
			tags = []string{"gemini-tool-continuity"}
		}
		t.Run(name, func(t *testing.T) {
			state, inbound, outbound, executor := newDuduFailoverFixture(t,
				duduFailoverCandidate(t, 1, primaryURL, channel.TypeGeminiOpenai, tags...),
				duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai),
			)
			executor.do = func(_ context.Context, request *httpclient.Request, _ int) (*httpclient.Response, error) {
				if len(executor.calls) == 1 {
					return duduFailoverResponse(request, []byte(duduEmptyResponseBody)), nil
				}
				return duduFailoverResponse(request, buildMockOpenAIResponse("fixture", "fixture", "backup answer", 1, 1)), nil
			}
			recoveries := 0
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 1, 0), pipeline.WithEmptyResponseDetection(), pipeline.WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
				recoveries++
				return false, nil
			}))
			result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, result.Response)
			require.Equal(t, "backup answer", gjson.GetBytes(result.Response.Body, "choices.0.message.content").String())
			if dudu {
				require.Equal(t, []int{1, 3}, executor.calls, "Dudu may fail over, but cannot be sent twice")
				require.Equal(t, 1, state.CurrentCandidateIndex)
			} else {
				require.Equal(t, []int{1, 1}, executor.calls, "an ordinary provider keeps its same-channel retry")
				require.Zero(t, state.CurrentCandidateIndex)
			}
			require.Zero(t, recoveries)
		})
	}
}

func TestDuduAdmissionSkipsSameHostClonesWithinHostRetryBudget(t *testing.T) {
	for _, clone := range []struct {
		name string
		kind channel.Type
		tags []string
		url  string
	}{
		{"tagged", channel.TypeGeminiOpenai, []string{"gemini-tool-continuity"}, "https://wududu.edu.kg/v1"},
		{"untagged", channel.TypeGeminiOpenai, nil, "https://wududu.edu.kg/v1"},
		{"different_adapter", channel.TypeOpenai, nil, "https://wududu.edu.kg/v1"},
		{"host_case_and_path", channel.TypeOpenai, nil, "https://WUDUDU.EDU.KG/other"},
	} {
		t.Run(clone.name, func(t *testing.T) {
			state, inbound, outbound, executor := newDuduFailoverFixture(t,
				duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"),
				duduFailoverCandidate(t, 2, clone.url, clone.kind, clone.tags...),
				duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"),
			)
			executor.do = func(_ context.Context, request *httpclient.Request, id int) (*httpclient.Response, error) {
				if id == 1 {
					return duduFailoverResponse(request, []byte(duduEmptyResponseBody)), nil
				}
				return duduFailoverResponse(request, buildMockOpenAIResponse("fixture", "fixture", "backup answer", 1, 1)), nil
			}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 3, 0), pipeline.WithEmptyResponseDetection())
			result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
			require.NoError(t, err)
			require.NotNil(t, result.Response)
			require.Equal(t, []int{1, 3}, executor.calls, "skipping a clone must not spend the independent channel-switch budget")
			require.Equal(t, 2, state.CurrentCandidateIndex)
		})
	}
}

func TestDuduAdmissionDoesNotPoisonIndependentBackupRetry(t *testing.T) {
	state, inbound, outbound, executor := newDuduFailoverFixture(t,
		duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"),
		duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai),
	)
	executor.do = func(_ context.Context, request *httpclient.Request, _ int) (*httpclient.Response, error) {
		if len(executor.calls) <= 2 {
			return duduFailoverResponse(request, []byte(duduEmptyResponseBody)), nil
		}
		return duduFailoverResponse(request, buildMockOpenAIResponse("fixture", "fixture", "backup answer", 1, 1)), nil
	}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 1, 0), pipeline.WithEmptyResponseDetection())
	result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
	require.NoError(t, err)
	require.NotNil(t, result.Response)
	require.Equal(t, []int{1, 3, 3}, executor.calls)
	require.Equal(t, 1, state.CurrentCandidateIndex)
}

func TestDuduAdmissionTemporaryFailuresBeforeOutputCanUseIndependentBackup(t *testing.T) {
	for _, mode := range []string{"nonstream", "stream", "auto_aggregate"} {
		for _, failure := range []string{"429", "503", "empty_200", "invalid_200"} {
			t.Run(mode+"/"+failure, func(t *testing.T) {
				primary := duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity")
				backup := duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai)
				if mode == "auto_aggregate" {
					primary.Channel.Policies.Stream = objects.CapabilityPolicyRequire
					backup.Channel.Policies.Stream = objects.CapabilityPolicyRequire
				}
				_, inbound, outbound, executor := newDuduFailoverFixture(t, primary, backup)
				status := http.StatusTooManyRequests
				if failure == "503" {
					status = http.StatusServiceUnavailable
				}
				rawFailure := &httpclient.Error{StatusCode: status, Status: http.StatusText(status), Headers: http.Header{"Retry-After": {"900"}}, Body: []byte("original station failure")}
				executor.do = func(_ context.Context, request *httpclient.Request, id int) (*httpclient.Response, error) {
					if id != 1 {
						return duduFailoverResponse(request, buildMockOpenAIResponse("backup", "fixture", "backup answer", 1, 1)), nil
					}
					if failure == "429" || failure == "503" {
						return nil, rawFailure
					}
					body := []byte(duduEmptyResponseBody)
					if failure == "invalid_200" {
						body = []byte("{invalid JSON")
					}
					return duduFailoverResponse(request, body), nil
				}
				executor.doStream = func(_ context.Context, _ *httpclient.Request, id int) (streams.Stream[*httpclient.StreamEvent], error) {
					if id != 1 {
						return streams.SliceStream([]*httpclient.StreamEvent{
							{Data: []byte(`{"id":"backup","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"backup answer"},"finish_reason":"stop"}]}`)},
							{Data: []byte("[DONE]")},
						}), nil
					}
					if failure == "429" || failure == "503" {
						return nil, rawFailure
					}
					if failure == "invalid_200" {
						return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte("{invalid JSON")}}), nil
					}
					return streams.SliceStream([]*httpclient.StreamEvent{
						{Data: []byte(`{"id":"Dudu","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":"stop"}]}`)},
						{Data: []byte("[DONE]")},
					}), nil
				}
				pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 2, 0), pipeline.WithEmptyResponseDetection())
				result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", mode == "stream"))
				require.NoError(t, err)
				require.NotNil(t, result)
				if mode == "stream" {
					var body []byte
					for result.EventStream.Next() {
						body = append(body, result.EventStream.Current().Data...)
					}
					require.NoError(t, result.EventStream.Err())
					require.NoError(t, result.EventStream.Close())
					require.Contains(t, string(body), "backup answer")
					require.NotContains(t, string(body), `"id":"Dudu"`, "pre-output metadata from the failed stream must remain private")
				} else {
					require.NotNil(t, result.Response)
					require.Contains(t, string(result.Response.Body), "backup answer")
				}
				require.Equal(t, []int{1, 3}, executor.calls)
			})
		}
	}
}

func TestDuduAdmissionLocalCooldownSkipsSameStationWithoutSending(t *testing.T) {
	for _, backupAvailable := range []bool{false, true} {
		name := "no_backup"
		if backupAvailable {
			name = "independent_backup"
		}
		t.Run(name, func(t *testing.T) {
			candidates := []*ChannelModelsCandidate{
				duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"),
				duduFailoverCandidate(t, 2, "https://wududu.edu.kg/v1", channel.TypeOpenai),
			}
			if backupAvailable {
				candidates = append(candidates, duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai))
			}
			_, inbound, outbound, executor := newDuduFailoverFixture(t, candidates...)
			local := axo.NewDuduAdmissionError("dudu_local_wait", "Dudu was not sent: rolling send interval", nil)
			local.HTTPError.StatusCode = http.StatusTooManyRequests
			local.HTTPError.Headers.Set("Retry-After", "900")
			executor.localErrors = map[int]error{1: local}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 3, 0))
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", false))
			if backupAvailable {
				require.NoError(t, err)
				require.NotNil(t, result.Response)
				require.Equal(t, []int{3}, executor.calls)
			} else {
				require.ErrorIs(t, err, local)
				require.Same(t, local.HTTPError, pipeline.PreservedHTTPError(err))
				require.Equal(t, "900", pipeline.PreservedHTTPError(err).Headers.Get("Retry-After"))
				require.Nil(t, result)
				require.Empty(t, executor.calls)
			}
		})
	}
}

func TestDuduAdmissionNoIndependentFallbackReturnsOriginalFailure(t *testing.T) {
	for _, scenario := range []string{"no_backup", "same_station_only", "zero_switch_budget"} {
		for _, failure := range []string{"429", "empty_200", "invalid_200"} {
			t.Run(scenario+"/"+failure, func(t *testing.T) {
				candidates := []*ChannelModelsCandidate{duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity")}
				if scenario == "same_station_only" {
					candidates = append(candidates, duduFailoverCandidate(t, 2, "https://wududu.edu.kg/v1", channel.TypeOpenai))
				}
				if scenario == "zero_switch_budget" {
					candidates = append(candidates, duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai))
				}
				_, inbound, outbound, executor := newDuduFailoverFixture(t, candidates...)
				rawFailure := &httpclient.Error{StatusCode: http.StatusTooManyRequests, Status: "429 original station status", Headers: http.Header{"Retry-After": {"900"}, "X-Station": {"Dudu"}}, Body: []byte("original station failure\n")}
				executor.do = func(_ context.Context, request *httpclient.Request, _ int) (*httpclient.Response, error) {
					if failure == "429" {
						return nil, rawFailure
					}
					body := []byte(duduEmptyResponseBody)
					if failure == "invalid_200" {
						body = []byte("{invalid JSON")
					}
					return duduFailoverResponse(request, body), nil
				}
				budget := 1
				if scenario == "zero_switch_budget" {
					budget = 0
				}
				pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(budget, 3, 0), pipeline.WithEmptyResponseDetection())
				result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
				require.Error(t, err)
				require.Nil(t, result)
				if failure == "429" {
					var raw *httpclient.Error
					require.ErrorAs(t, err, &raw)
					require.Same(t, rawFailure, raw)
					require.Same(t, rawFailure, pipeline.PreservedHTTPError(err))
					require.Equal(t, "429 original station status", raw.Status)
					require.Equal(t, "900", raw.Headers.Get("Retry-After"))
					require.Equal(t, "original station failure\n", string(raw.Body))
				} else if failure == "empty_200" {
					require.ErrorIs(t, err, pipeline.ErrEmptyResponse)
				} else {
					require.ErrorContains(t, err, "failed to unmarshal chat completion response")
				}
				require.Equal(t, []int{1}, executor.calls)
			})
		}
	}
}

func TestDuduAdmissionCommittedStreamNeverStartsIndependentBackup(t *testing.T) {
	_, inbound, outbound, executor := newDuduFailoverFixture(t,
		duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"),
		duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai),
	)
	executor.doStream = func(context.Context, *httpclient.Request, int) (streams.Stream[*httpclient.StreamEvent], error) {
		return &errorAfterEventsStream{items: []*httpclient.StreamEvent{
			{Data: []byte(`{"id":"Dudu","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"already delivered"}}]}`)},
		}, err: io.ErrUnexpectedEOF}, nil
	}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 3, 0), pipeline.WithEmptyResponseDetection())
	result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", true))
	require.NoError(t, err)
	require.NotNil(t, result.EventStream)
	var body []byte
	for result.EventStream.Next() {
		body = append(body, result.EventStream.Current().Data...)
	}
	require.Contains(t, string(body), "already delivered")
	require.ErrorIs(t, result.EventStream.Err(), io.ErrUnexpectedEOF)
	require.NoError(t, result.EventStream.Close())
	require.Equal(t, []int{1}, executor.calls)
}

func TestDuduAdmissionCancellationAndTerminalErrorsNeverFailOver(t *testing.T) {
	for _, failure := range []string{"canceled", "authorization_401", "authorization_403", "policy", "tool_history"} {
		t.Run(failure, func(t *testing.T) {
			_, inbound, outbound, executor := newDuduFailoverFixture(t,
				duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"),
				duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai),
			)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			cause := errors.New("client stopped the request")
			raw := &httpclient.Error{StatusCode: http.StatusUnauthorized, Body: []byte(`{"error":{"code":"invalid_api_key","message":"client authorization refused"}}`)}
			if failure == "authorization_403" {
				raw.StatusCode = http.StatusForbidden
			}
			if failure == "policy" {
				raw.StatusCode = http.StatusServiceUnavailable
				raw.Body = []byte(`{"error":{"code":"content_policy_violation","message":"blocked by our safety systems"}}`)
			}
			executor.do = func(_ context.Context, req *httpclient.Request, id int) (*httpclient.Response, error) {
				if id == 3 {
					return duduFailoverResponse(req, buildMockOpenAIResponse("backup", "fixture", "independent backup answer", 1, 1)), nil
				}
				switch failure {
				case "canceled":
					cancel(cause)
					return nil, context.Canceled
				case "tool_history":
					return nil, geminioai.ErrToolSignatureHistory
				default:
					return nil, raw
				}
			}
			recoveries := 0
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 3, 0), pipeline.WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
				recoveries++
				return false, nil
			}))
			result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", false))
			if failure == "canceled" || failure == "tool_history" {
				require.Error(t, err)
				require.Nil(t, result)
				if failure == "canceled" {
					require.True(t, errors.Is(err, cause) || errors.Is(err, context.Canceled))
				} else {
					require.ErrorIs(t, err, geminioai.ErrToolSignatureHistory)
				}
				require.Equal(t, []int{1}, executor.calls)
				require.Zero(t, recoveries)
				return
			}
			require.NoError(t, err)
			require.Contains(t, string(result.Response.Body), "independent backup answer")
			require.Equal(t, []int{1, 3}, executor.calls)
			require.Zero(t, recoveries)
		})
	}
}

func TestDuduAdmissionHoldRefreshDoesNotReturnToConsumedStation(t *testing.T) {
	for _, independent := range []bool{false, true} {
		name := "only_Dudu_remains"
		if independent {
			name = "new_independent_backup"
		}
		t.Run(name, func(t *testing.T) {
			state, inbound, outbound, executor := newDuduFailoverFixture(t,
				duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"),
				duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai),
			)
			backupFailure := &httpclient.Error{StatusCode: http.StatusServiceUnavailable, Body: []byte("independent backup temporarily unavailable")}
			executor.do = func(_ context.Context, request *httpclient.Request, id int) (*httpclient.Response, error) {
				if id == 1 {
					return duduFailoverResponse(request, []byte(duduEmptyResponseBody)), nil
				}
				if id == 3 {
					return nil, backupFailure
				}
				return duduFailoverResponse(request, buildMockOpenAIResponse("recovered", "fixture", "recovered answer", 1, 1)), nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			ctx, hold := newHoldRecoveryFixture(t, ctx, 0)
			hold.state = state
			hold.initialDelay = time.Millisecond
			hold.outbound = outbound.PersistentOutboundTransformer
			refreshes := 0
			hold.selectCandidates = pipeline.OnLlmRequest("offline-hold-selection", func(_ context.Context, request *llm.Request) (*llm.Request, error) {
				refreshes++
				state.ChannelModelsCandidates = []*ChannelModelsCandidate{
					duduFailoverCandidate(t, 2, "https://wududu.edu.kg/v1", channel.TypeOpenai),
				}
				if independent {
					state.ChannelModelsCandidates = append(state.ChannelModelsCandidates, duduFailoverCandidate(t, 4, "https://recovered.invalid/v1", channel.TypeOpenai))
				}
				return request, nil
			})
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 0, 0), pipeline.WithEmptyResponseDetection(), pipeline.WithExhaustedRecovery(hold.recover))
			result, err := pipe.Process(ctx, buildTestRequest("fixture", "fixture", false))
			if independent {
				require.NoError(t, err)
				require.NotNil(t, result.Response)
				require.Contains(t, string(result.Response.Body), "recovered answer")
				require.Equal(t, []int{1, 3, 4}, executor.calls)
			} else {
				require.Nil(t, result)
				var raw *httpclient.Error
				require.ErrorAs(t, err, &raw)
				require.Same(t, backupFailure, raw, "hold must preserve the last real backup failure, not replace it with a Dudu refusal")
				require.Equal(t, []int{1, 3}, executor.calls)
			}
			require.Equal(t, 1, refreshes, "only-consumed-station refresh must terminate, not wait for its cooldown")
		})
	}
}

func TestDuduAdmissionRoutedToolHistoryDoesNotFailOverOnTemporaryFailure(t *testing.T) {
	_, inbound, outbound, executor := newDuduFailoverFixture(t,
		duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"),
		duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai),
	)
	rawFailure := &httpclient.Error{StatusCode: http.StatusTooManyRequests, Headers: http.Header{"Retry-After": {"900"}}, Body: []byte("Dudu temporarily unavailable")}
	executor.do = func(context.Context, *httpclient.Request, int) (*httpclient.Response, error) {
		return nil, rawFailure
	}
	request := &httpclient.Request{Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{
		"model":"fixture","messages":[
			{"role":"user","content":"Weather?"},
			{"role":"assistant","tool_calls":[{"id":"station_bound_tool","type":"function","function":{"name":"weather","arguments":"{}"},"extra_content":{"google":{"thought_signature":"CgJBRQ=="}}}]},
			{"role":"tool","tool_call_id":"station_bound_tool","content":"18 C"}
		]
	}`)}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 3, 0))
	result, err := pipe.Process(t.Context(), request)
	require.Nil(t, result)
	var raw *httpclient.Error
	require.ErrorAs(t, err, &raw)
	require.Same(t, rawFailure, raw)
	require.Same(t, rawFailure, pipeline.PreservedHTTPError(err))
	require.Equal(t, []int{1}, executor.calls, "route-bound Google signature history cannot migrate to an independent provider")
}

func TestDuduAdmissionUnportableHistoryFailsBeforeAnyDispatch(t *testing.T) {
	_, inbound, outbound, executor := newDuduFailoverFixture(t,
		duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"),
		duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai),
	)
	request := &httpclient.Request{Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"model":"fixture","messages":[{"role":"assistant","tool_calls":[{"id":"call_axodudu_unavailable","type":"function","function":{"name":"weather","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_axodudu_unavailable","content":"18 C"}]}`)}
	pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(1, 3, 0))
	result, err := pipe.Process(t.Context(), request)
	require.Nil(t, result)
	require.ErrorIs(t, err, geminioai.ErrToolSignatureHistory)
	require.Empty(t, executor.calls)
}

type duduEndpointOverrideOutbound struct {
	transformer.Outbound
	targetURL string
}

func (o *duduEndpointOverrideOutbound) TransformRequest(ctx context.Context, req *llm.Request) (*httpclient.Request, error) {
	request, err := o.Outbound.TransformRequest(ctx, req)
	if err == nil {
		request.URL = o.targetURL
	}
	return request, err
}

func TestDuduAdmissionSkipsSameStationEndpointOverride(t *testing.T) {
	for _, scenario := range []string{"declared_endpoint", "effective_target_only", "effective_target_no_backup"} {
		t.Run(scenario, func(t *testing.T) {
			declared := scenario == "declared_endpoint"
			hasBackup := scenario != "effective_target_no_backup"
			clone := duduFailoverCandidate(t, 2, "https://alias.invalid/v1", channel.TypeOpenai)
			clone.Channel.Outbound = &duduEndpointOverrideOutbound{Outbound: clone.Channel.Outbound, targetURL: "https://wududu.edu.kg/v1/chat/completions"}
			if declared {
				clone.Channel.Endpoints = []objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIChatCompletion.String(), BaseURL: "https://wududu.edu.kg/v1"}}
			}
			candidates := []*ChannelModelsCandidate{
				duduFailoverCandidate(t, 1, "https://wududu.edu.kg/v1", channel.TypeGeminiOpenai, "gemini-tool-continuity"), clone,
			}
			if hasBackup {
				candidates = append(candidates, duduFailoverCandidate(t, 3, "https://backup.invalid/v1", channel.TypeOpenai))
			}
			_, inbound, outbound, executor := newDuduFailoverFixture(t, candidates...)
			executor.do = func(_ context.Context, request *httpclient.Request, id int) (*httpclient.Response, error) {
				if id == 1 {
					return duduFailoverResponse(request, []byte(duduEmptyResponseBody)), nil
				}
				return duduFailoverResponse(request, buildMockOpenAIResponse("backup", "fixture", "backup answer", 1, 1)), nil
			}
			budget := 1
			if !declared {
				budget = 2 // The opaque effective target is rejected only after its transform.
			}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithRetry(budget, 3, 0), pipeline.WithEmptyResponseDetection(), pipeline.WithMiddlewares(finalizeTransportRequest(outbound.PersistentOutboundTransformer)))
			result, err := pipe.Process(t.Context(), buildTestRequest("fixture", "fixture", false))
			if !hasBackup {
				require.ErrorIs(t, err, pipeline.ErrEmptyResponse, "rejecting a same-station clone must not overwrite the real failure")
				require.Nil(t, result)
				require.Equal(t, []int{1}, executor.calls)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result.Response)
			require.Equal(t, []int{1, 3}, executor.calls, "an endpoint override cannot disguise a second call to Dudu")
		})
	}
}
