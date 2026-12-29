package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestUpstreamPolicyRejection_HTTPPresentation(t *testing.T) {
	for _, mode := range []string{biz.UpstreamErrorModeHidden, biz.UpstreamErrorModeCustom, biz.UpstreamErrorModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: mode, CustomMessage: "Contact the gateway administrator."})
			ctx = contexts.WithRequestID(ctx, "gateway-policy-request")
			for _, detail := range []llm.ErrorDetail{
				{Type: "invalid_request_error", Message: "Request blocked by our safety systems; server=private account=secret"},
				{Type: "invalid_request_error", Code: "content_filter", Message: "server=private account=secret"},
				{Type: "content_policy_violation", Message: "server=private account=secret"},
				{Type: "invalid_request_error", Code: "safety_violation", Message: "server=private account=secret"},
			} {
				for _, inbound := range []transformer.Inbound{anthropic.NewInboundTransformer(), openai.NewInboundTransformer(), responses.NewInboundTransformer()} {
					body, err := json.Marshal(map[string]any{"error": detail})
					require.NoError(t, err)
					rawHTTP := &httpclient.Error{StatusCode: http.StatusBadRequest, Body: body}
					raw := &llm.ResponseError{StatusCode: http.StatusBadRequest, Detail: detail, Cause: rawHTTP}
					upstream := fmt.Errorf("execution failed: %w", pipeline.WrapUpstreamError(raw))
					require.True(t, pipeline.IsUpstreamPolicyRejection(upstream))
					presented := transformOrchestratorError(ctx, upstream, &orchestrator.ChatCompletionOrchestrator{Inbound: inbound, SystemService: service})
					require.Equal(t, http.StatusBadRequest, presented.StatusCode)
					switch mode {
					case biz.UpstreamErrorModeHidden:
						require.Equal(t, upstreamPolicyRejectionMessage, gjson.GetBytes(presented.Body, "error.message").String())
						require.NotContains(t, string(presented.Body), "Please try again later")
						require.NotContains(t, string(presented.Body), "private")
						require.NotContains(t, string(presented.Body), "secret")
						require.Equal(t, "gateway-policy-request", gjson.GetBytes(presented.Body, "error.request_id").String())
					case biz.UpstreamErrorModeCustom:
						require.Equal(t, "Contact the gateway administrator.", gjson.GetBytes(presented.Body, "error.message").String())
						require.NotContains(t, string(presented.Body), "gateway-policy-request")
					case biz.UpstreamErrorModePassthrough:
						require.Contains(t, string(presented.Body), detail.Message)
					}
					require.Equal(t, detail, raw.Detail)
					require.Equal(t, body, rawHTTP.Body)
					require.Same(t, rawHTTP, raw.Cause)
				}
			}
		})
	}
}

func TestUpstreamPolicyRejection_Correlation(t *testing.T) {
	baseCtx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden})
	for _, tt := range []struct {
		name       string
		gatewayID  string
		upstreamID string
		body       string
		header     http.Header
		wantID     string
	}{
		{name: "no fabricated ID"},
		{name: "gateway fallback", gatewayID: "gateway-id", wantID: "gateway-id"},
		{name: "upstream detail wins", gatewayID: "gateway-id", upstreamID: "upstream-id", wantID: "upstream-id"},
		{name: "wire ID wins", gatewayID: "gateway-id", body: `{"error":{"request_id":"wire-id"}}`, wantID: "wire-id"},
		{name: "wire header wins", gatewayID: "gateway-id", header: http.Header{"X-Request-Id": []string{"header-id"}}, wantID: "header-id"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := contexts.WithRequestID(baseCtx, tt.gatewayID)
			raw := &llm.ResponseError{
				StatusCode: http.StatusBadRequest,
				Detail:     llm.ErrorDetail{Code: "safety_violation", Type: "invalid_request_error", Message: "private account diagnostic", RequestID: tt.upstreamID},
				Cause:      &httpclient.Error{StatusCode: http.StatusBadRequest, Body: []byte(tt.body), Headers: tt.header},
			}
			for _, inbound := range []transformer.Inbound{anthropic.NewInboundTransformer(), openai.NewInboundTransformer(), responses.NewInboundTransformer()} {
				presented := transformOrchestratorError(ctx, pipeline.WrapUpstreamError(raw), &orchestrator.ChatCompletionOrchestrator{Inbound: inbound, SystemService: service})
				require.Equal(t, tt.wantID, gjson.GetBytes(presented.Body, "error.request_id").String())
				require.Equal(t, http.StatusBadRequest, presented.StatusCode)
			}
			require.Equal(t, tt.upstreamID, raw.Detail.RequestID)
		})
	}
}

type preservedPolicyHTTPError struct {
	raw *httpclient.Error
}

func (e *preservedPolicyHTTPError) Error() string { return e.raw.Error() }
func (e *preservedPolicyHTTPError) Unwrap() error { return e.raw }

func (*preservedPolicyHTTPError) PreserveHTTPError() bool { return true }

func TestUpstreamPolicyRejection_PreservedHTTPPresentation(t *testing.T) {
	for _, mode := range []string{biz.UpstreamErrorModeHidden, biz.UpstreamErrorModeCustom, biz.UpstreamErrorModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: mode, CustomMessage: "custom"})
			ctx = contexts.WithRequestID(ctx, "gateway-id")
			orch := &orchestrator.ChatCompletionOrchestrator{Inbound: openai.NewInboundTransformer(), SystemService: service}
			raw := &httpclient.Error{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"type":"invalid_request_error","code":"content_filter","message":"private server account diagnostic","request_id":"wire-id"}}`)}
			originalBody := string(raw.Body)
			err := pipeline.WrapUpstreamError(&preservedPolicyHTTPError{raw: raw})
			require.True(t, pipeline.IsUpstreamPolicyRejection(err))
			presented := transformOrchestratorError(ctx, err, orch)
			require.Equal(t, http.StatusBadRequest, presented.StatusCode)
			if mode == biz.UpstreamErrorModeHidden {
				require.Nil(t, preservedUpstreamErrorForPresentation(ctx, err, orch), "handler must reach presentation")
				require.Equal(t, upstreamPolicyRejectionMessage, gjson.GetBytes(presented.Body, "error.message").String())
				require.Equal(t, "wire-id", gjson.GetBytes(presented.Body, "error.request_id").String())
				require.NotContains(t, string(presented.Body), "private")
			} else {
				require.Same(t, raw, preservedUpstreamErrorForPresentation(ctx, err, orch))
				require.Same(t, raw, presented)
			}
			require.Equal(t, originalBody, string(raw.Body))
			ordinary := &httpclient.Error{StatusCode: http.StatusServiceUnavailable, Body: []byte(`{"error":{"message":"ordinary outage"}}`)}
			require.Same(t, ordinary, preservedUpstreamErrorForPresentation(ctx, pipeline.WrapUpstreamError(&preservedPolicyHTTPError{raw: ordinary}), orch))
		})
	}
}

func TestUpstreamPolicyRejection_SSETerminalDelivery(t *testing.T) {
	for _, heartbeat := range []bool{false, true} {
		for _, event := range []*httpclient.StreamEvent{
			{Type: "error", Data: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"content_filter","message":"private account diagnostic","debug":"private server"}}`)},
			{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"type":"invalid_request_error","code":"content_filter","message":"private account diagnostic"}}}`)},
		} {
			t.Run(fmt.Sprintf("%t/%s", heartbeat, event.Type), func(t *testing.T) {
				ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden})
				ctx = contexts.WithRequestID(ctx, "gateway-id")
				raw := string(event.Data)
				failure := upstreamFailureStreamEvent(event)
				require.NotNil(t, failure)
				require.True(t, pipeline.IsUpstreamPolicyRejection(failure))
				for _, tt := range []struct {
					name       string
					err        error
					wantEvents int
				}{
					{name: "event only", wantEvents: 1},
					{name: "same terminal event and Err", err: pipeline.WrapUpstreamError(failure), wantEvents: 1},
					{name: "different policy failure remains", err: &llm.ResponseError{StatusCode: http.StatusBadRequest, Detail: llm.ErrorDetail{Type: "invalid_request_error", Code: "content_filter", Message: "different rejection", RequestID: "different-id"}}, wantEvents: 2},
					{name: "different ordinary failure remains", err: &llm.ResponseError{StatusCode: http.StatusServiceUnavailable, Detail: llm.ErrorDetail{Type: "server_error", Message: "different outage"}}, wantEvents: 2},
				} {
					t.Run(tt.name, func(t *testing.T) {
						inner := &errorAfterStream{items: []*httpclient.StreamEvent{event}, err: tt.err}
						stream := newUpstreamErrorStream(ctx, inner, service)
						w := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(w)
						c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
						writeSSEStream(c, stream, FormatStreamError, SSEKeepAliveConfig{Enabled: heartbeat, Interval: time.Hour}, sseHeartbeatOpenAI)
						body := w.Body.String()
						require.Equal(t, tt.wantEvents, strings.Count(body, "event:"))
						require.Contains(t, body, upstreamPolicyRejectionMessage)
						require.Contains(t, body, "gateway-id")
						require.NotContains(t, body, "private")
						require.NotContains(t, body, "[DONE]")
						require.NotContains(t, body, "response.completed")
						require.Equal(t, raw, string(event.Data))
						require.Equal(t, tt.err, inner.Err(), "persistence retains the raw failure")
						require.False(t, orchestrator.IsTerminalStreamEvent(event), "not a successful persisted outcome")
					})
				}
			})
		}
	}
}

func TestUpstreamPolicyRejection_StreamErrAndConvertedEvent(t *testing.T) {
	for _, mode := range []string{biz.UpstreamErrorModeHidden, biz.UpstreamErrorModeCustom, biz.UpstreamErrorModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: mode, CustomMessage: "custom policy message"})
			ctx = contexts.WithRequestID(ctx, "gateway-id")
			for _, convert := range []bool{false, true} {
				rawEvent := &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"Request blocked by our safety systems; private server account"}}`)}
				outbound, err := anthropic.NewOutboundTransformer("https://fixture.invalid", "fixture-key")
				require.NoError(t, err)
				llmStream, err := outbound.TransformStream(ctx, nil, streams.SliceStream([]*httpclient.StreamEvent{rawEvent}))
				require.NoError(t, err)
				var source streams.Stream[*httpclient.StreamEvent]
				if convert {
					source, err = responses.NewInboundTransformer().TransformStream(ctx, llmStream)
					require.NoError(t, err)
				} else {
					for llmStream.Next() {
						_ = llmStream.Current()
					}
					require.Error(t, llmStream.Err())
					source = &errorAfterStream{err: llmStream.Err()}
				}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
				WriteSSEStream(c, newUpstreamErrorStream(ctx, source, service))
				body := w.Body.String()
				require.Equal(t, 1, strings.Count(body, "event:error"))
				switch mode {
				case biz.UpstreamErrorModeHidden:
					require.Contains(t, body, upstreamPolicyRejectionMessage)
					require.Contains(t, body, "gateway-id")
					require.NotContains(t, body, "private")
				case biz.UpstreamErrorModeCustom:
					require.Contains(t, body, "custom policy message")
				case biz.UpstreamErrorModePassthrough:
					require.Contains(t, body, "blocked by our safety systems")
				}
				require.ErrorContains(t, llmStream.Err(), "blocked by our safety systems")
				require.Contains(t, string(rawEvent.Data), "private server account")
			}
		})
	}
}

func TestUpstreamPolicyRejection_OrdinaryContentUnchanged(t *testing.T) {
	ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden})
	for _, data := range []string{
		`{"choices":[{"delta":{"content":"blocked by our safety systems"}}]}`,
		`{"type":"response.refusal.delta","delta":"blocked by our safety systems"}`,
		`{"choices":[{"delta":{},"finish_reason":"content_filter"}]}`,
		`{"type":"response.completed","response":{"status":"completed","error":null,"output":[{"type":"refusal","refusal":"blocked by our safety systems"}]}}`,
	} {
		event := &httpclient.StreamEvent{Data: []byte(data)}
		stream := newUpstreamErrorStream(ctx, streams.SliceStream([]*httpclient.StreamEvent{event}), service)
		require.True(t, stream.Next())
		require.Nil(t, upstreamFailureStreamEvent(event))
		require.Same(t, event, stream.Current())
	}
	ordinary := pipeline.WrapUpstreamError(&llm.ResponseError{StatusCode: http.StatusBadRequest, Detail: llm.ErrorDetail{Type: "invalid_request_error", Message: "policy documentation was unavailable"}})
	presented := applyUpstreamErrorPolicy(ctx, ordinary, service)
	var responseErr *llm.ResponseError
	require.ErrorAs(t, presented, &responseErr)
	require.Equal(t, biz.DefaultUpstreamErrorMessage, responseErr.Detail.Message)
}

func TestUpstreamPolicyRejection_WebSocketTerminalDelivery(t *testing.T) {
	for _, sameFailure := range []bool{true, false} {
		t.Run(fmt.Sprint(sameFailure), func(t *testing.T) {
			ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden})
			ctx = contexts.WithRequestID(ctx, "gateway-ws-id")
			event := &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"type":"invalid_request_error","code":"content_filter","message":"private server account"}}}`)}
			failure := upstreamFailureStreamEvent(event)
			require.NotNil(t, failure)
			var streamErr error = pipeline.WrapUpstreamError(failure)
			if !sameFailure {
				streamErr = pipeline.WrapUpstreamError(&llm.ResponseError{StatusCode: http.StatusServiceUnavailable, Detail: llm.ErrorDetail{Type: "server_error", Message: "different outage"}})
			}
			inner := &errorAfterStream{items: []*httpclient.StreamEvent{event}, err: streamErr}
			orch := &orchestrator.ChatCompletionOrchestrator{Inbound: responses.NewInboundTransformer(), SystemService: service}
			server := newResponsesWebSocketTestServer(t,
				func(_ context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
					if strings.Contains(string(request.Body), "next request") {
						return orchestrator.ChatCompletionResult{ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{
							{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"next-request","status":"completed"}}`)},
						})}, nil
					}
					return orchestrator.ChatCompletionResult{ChatCompletionStream: inner}, nil
				},
				func(_ context.Context, err error) *httpclient.Error { return transformOrchestratorError(ctx, err, orch) },
			)
			conn := dialResponsesWebSocket(t, server.URL, nil)
			defer conn.Close()
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
			require.NoError(t, conn.WriteJSON(map[string]any{"type": "response.create", "model": "fixture-model", "input": "fixture", "stream_id": "policy-lane"}))
			_, data, err := conn.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, "response.failed", gjson.GetBytes(data, "type").String())
			require.Equal(t, "failed", gjson.GetBytes(data, "response.status").String())
			require.Equal(t, "policy-lane", gjson.GetBytes(data, "stream_id").String())
			require.Equal(t, upstreamPolicyRejectionMessage, gjson.GetBytes(data, "response.error.message").String())
			require.Equal(t, "gateway-ws-id", gjson.GetBytes(data, "request_id").String())
			require.NotContains(t, string(data), "private")
			if !sameFailure {
				_, data, err = conn.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, "error", gjson.GetBytes(data, "type").String())
				require.Equal(t, int64(http.StatusServiceUnavailable), gjson.GetBytes(data, "status").Int())
			}
			// A second request on the same ordered lane proves no duplicate rejection
			// was queued after the first event, without relying on a timeout assertion.
			require.NoError(t, conn.WriteJSON(map[string]any{"type": "response.create", "model": "fixture-model", "input": "next request", "stream_id": "policy-lane"}))
			_, data, err = conn.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, "response.completed", gjson.GetBytes(data, "type").String())
			require.Equal(t, "next-request", gjson.GetBytes(data, "response.id").String())
			require.Contains(t, string(event.Data), "private server account")
		})
	}
}

func TestUpstreamPolicyRejection_TwoDistinctInBandFailures(t *testing.T) {
	ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden})
	events := []*httpclient.StreamEvent{
		{Type: "error", Data: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"content_filter","message":"first private rejection"},"request_id":"first-upstream-id"}`)},
		{Type: "error", Data: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"content_filter","message":"second private rejection"},"request_id":"second-upstream-id"}`)},
	}
	inner := &errorAfterStream{items: events, err: upstreamFailureStreamEvent(events[1])}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", nil)
	WriteSSEStream(c, newUpstreamErrorStream(ctx, inner, service))
	body := w.Body.String()
	require.Equal(t, 2, strings.Count(body, "event:error"))
	require.Equal(t, 2, strings.Count(body, upstreamPolicyRejectionMessage))
	require.Contains(t, body, "first-upstream-id")
	require.Contains(t, body, "second-upstream-id")
	require.NotContains(t, body, "private")
	require.ErrorContains(t, inner.Err(), "second private rejection")
}

func TestUpstreamPolicyRejection_WebSocketStreamErrModes(t *testing.T) {
	for _, mode := range []string{biz.UpstreamErrorModeHidden, biz.UpstreamErrorModeCustom, biz.UpstreamErrorModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			// Even a custom message identical to the hidden wording must not opt into
			// hidden correlation/deduplication semantics via a string comparison.
			ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: mode, CustomMessage: upstreamPolicyRejectionMessage})
			ctx = contexts.WithRequestID(ctx, "gateway-ws-id")
			raw := &llm.ResponseError{StatusCode: http.StatusBadRequest, Detail: llm.ErrorDetail{Type: "invalid_request_error", Code: "content_filter", Message: "private server account"}}
			orch := &orchestrator.ChatCompletionOrchestrator{Inbound: responses.NewInboundTransformer(), SystemService: service}
			server := newResponsesWebSocketTestServer(t,
				func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
					return orchestrator.ChatCompletionResult{ChatCompletionStream: &errorAfterStream{err: raw}}, nil
				},
				func(_ context.Context, err error) *httpclient.Error { return transformOrchestratorError(ctx, err, orch) },
			)
			conn := dialResponsesWebSocket(t, server.URL, nil)
			defer conn.Close()
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
			require.NoError(t, conn.WriteJSON(map[string]any{"type": "response.create", "model": "fixture-model", "input": "fixture"}))
			_, data, err := conn.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, "error", gjson.GetBytes(data, "type").String())
			require.Equal(t, int64(http.StatusBadRequest), gjson.GetBytes(data, "status").Int())
			if mode == biz.UpstreamErrorModeHidden {
				require.Equal(t, upstreamPolicyRejectionMessage, gjson.GetBytes(data, "error.message").String())
				require.Equal(t, "gateway-ws-id", gjson.GetBytes(data, "error.request_id").String())
			} else {
				require.Equal(t, raw.Detail.Message, gjson.GetBytes(data, "error.message").String(), "unmarked non-hidden stream errors retain existing semantics")
				require.False(t, gjson.GetBytes(data, "error.request_id").Exists())
			}
			require.Equal(t, "private server account", raw.Detail.Message)
		})
	}
}
