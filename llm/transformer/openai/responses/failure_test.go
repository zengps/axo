package responses

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestDetectResponseError(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{name: "failed despite output", body: `{"id":"resp_failed","status":"failed","error":{"code":"server_error","message":"upstream failed"},"output":[{"type":"function_call","call_id":"call_1","name":"run","arguments":"{}"}]}`, status: http.StatusInternalServerError, code: "server_error"},
		{name: "failed without detail", body: `{"status":"failed"}`, status: http.StatusBadGateway},
		{name: "error status", body: `{"status":"error"}`, status: http.StatusBadGateway},
		{name: "successful HTTP error envelope", body: `{"error":{"type":"invalid_request_error","code":"invalid_value","message":"invalid input","param":"input"}}`, status: http.StatusBadRequest, code: "invalid_value"},
		{name: "string error envelope", body: `{"error":"upstream failed"}`, status: http.StatusBadGateway},
		{name: "numeric code preserves permanent type", body: `{"error":{"type":"invalid_request_error","code":1234,"message":"bad input"}}`, status: http.StatusBadRequest, code: "1234"},
		{name: "authentication", body: `{"error":{"code":"invalid_api_key","message":"bad key"}}`, status: http.StatusUnauthorized, code: "invalid_api_key"},
		{name: "quota is permanent despite rate limit type", body: `{"error":{"type":"rate_limit_error","code":"insufficient_quota","message":"quota exhausted"}}`, status: http.StatusForbidden, code: "insufficient_quota"},
		{name: "temporary rate limit", body: `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`, status: http.StatusTooManyRequests, code: "rate_limit_exceeded"},
		{name: "temporary overload", body: `{"error":{"type":"overloaded_error","message":"busy"}}`, status: http.StatusServiceUnavailable},
		{name: "explicit status wins", body: `{"type":"error","status":403,"error":{"code":"server_error","message":"denied"}}`, status: http.StatusForbidden, code: "server_error"},
		{name: "outer explicit status wins over nested status", body: `{"type":"error","status":403,"error":{"status":500,"code":"server_error","message":"denied"}}`, status: http.StatusForbidden, code: "server_error"},
		{name: "nested failure snapshot", body: `{"type":"response.completed","response":{"status":"failed","error":{"code":"server_error","message":"failed"}}}`, status: http.StatusInternalServerError, code: "server_error"},
		{name: "completed with error", body: `{"status":"completed","error":{"code":"invalid_value","message":"bad input"}}`, status: http.StatusBadRequest, code: "invalid_value"},
		{name: "incomplete", body: `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}`},
		{name: "filtered incomplete", body: `{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}`},
		{name: "normal refusal", body: `{"status":"completed","error":null,"output":[{"type":"message","content":[{"type":"refusal","refusal":"No"}]}]}`},
		{name: "normal tool only", body: `{"status":"completed","output":[{"type":"function_call","call_id":"call_1","name":"run","arguments":"{}"}]}`},
		{name: "malformed ordinary payload", body: `{"status":`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responseErr := DetectResponseError([]byte(tt.body))
			if tt.status == 0 {
				require.Nil(t, responseErr)
				return
			}
			require.NotNil(t, responseErr)
			require.Equal(t, tt.status, responseErr.StatusCode)
			require.Equal(t, tt.code, responseErr.Detail.Code)
			require.NotEmpty(t, responseErr.Detail.Type)
			require.NotEmpty(t, responseErr.Detail.Message)
		})
	}
}

func TestDetectStreamErrorHonorsBothEventNamesAndPreservesDetails(t *testing.T) {
	tests := []struct {
		name  string
		event *httpclient.StreamEvent
	}{
		{name: "JSON event type", event: &httpclient.StreamEvent{Data: []byte(`{"type":"response.failed","response":{"error":{"type":"server_error","code":"server_error","message":"upstream failed","param":"input","request_id":"req_1"}}}`)}},
		{name: "SSE event type", event: &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"response":{"error":{"type":"server_error","code":"server_error","message":"upstream failed","param":"input","request_id":"req_1"}}}`)}},
		{name: "completed failed snapshot", event: &httpclient.StreamEvent{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"failed","error":{"type":"server_error","code":"server_error","message":"upstream failed","param":"input","request_id":"req_1"}}}`)}},
		{name: "nested error envelope", event: &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"error","status":500,"error":{"type":"server_error","code":"server_error","message":"upstream failed","param":"input","request_id":"req_1"}}`)}},
		{name: "flattened error envelope", event: &httpclient.StreamEvent{Data: []byte(`{"type":"error","status":500,"code":"server_error","message":"upstream failed","param":"input","request_id":"req_1","error":{"type":"server_error"}}`)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := DetectStreamError(tt.event)
			require.NotNil(t, err)
			require.Equal(t, http.StatusInternalServerError, err.StatusCode)
			require.Equal(t, llm.ErrorDetail{Type: "server_error", Code: "server_error", Message: "upstream failed", Param: "input", RequestID: "req_1"}, err.Detail)
		})
	}

	for _, eventType := range []string{"response.failed", "response.error", "error"} {
		err := DetectStreamError(&httpclient.StreamEvent{Type: eventType})
		require.NotNil(t, err)
		require.Equal(t, http.StatusBadGateway, err.StatusCode)
	}
	require.Nil(t, DetectStreamError(nil))
	require.Nil(t, DetectStreamError(&httpclient.StreamEvent{Type: "response.incomplete", Data: []byte(`{"type":"response.incomplete","response":{"status":"incomplete"}}`)}))
	require.Nil(t, DetectStreamError(&httpclient.StreamEvent{Data: []byte("[DONE]")}))
}

func TestTransformResponseRejectsFailuresBeforeSuccessConversion(t *testing.T) {
	trans, err := NewOutboundTransformer("https://api.openai.com", "local-fake-key")
	require.NoError(t, err)

	for _, requestType := range []llm.RequestType{llm.RequestTypeChat, llm.RequestTypeImage, llm.RequestTypeCompact} {
		t.Run(string(requestType), func(t *testing.T) {
			response, err := trans.TransformResponse(t.Context(), &httpclient.Response{
				StatusCode: http.StatusOK,
				Request:    &httpclient.Request{RequestType: string(requestType)},
				Body:       []byte(`{"id":"resp_failed","model":"fake","status":"failed","error":{"code":"invalid_value","type":"invalid_request_error","message":"invalid input"},"output":[{"type":"function_call","call_id":"call_1","name":"run","arguments":"{}"}]}`),
			})
			require.Nil(t, response)
			var responseErr *llm.ResponseError
			require.ErrorAs(t, err, &responseErr)
			require.Equal(t, http.StatusBadRequest, responseErr.StatusCode)
			require.Equal(t, "invalid_value", responseErr.Detail.Code)
		})
	}

	response, err := trans.TransformResponse(t.Context(), &httpclient.Response{
		StatusCode: http.StatusForbidden,
		Body:       []byte(`{"error":{"message":"denied","type":"permission_error"}}`),
	})
	require.Nil(t, response)
	var responseErr *llm.ResponseError
	require.ErrorAs(t, err, &responseErr)
	require.Equal(t, http.StatusForbidden, responseErr.StatusCode)
}

func TestTransformResponseRejectsUpstreamHTML(t *testing.T) {
	trans, err := NewOutboundTransformer("https://example.invalid", "local-fake-key")
	require.NoError(t, err)
	for _, tc := range []struct{ contentType, body string }{
		{"text/html; charset=utf-8", `<meta name="secret-page-token">`},
		{"application/json", "\xef\xbb\xbf \n<!doctype html><html>secret-page-token</html>"},
	} {
		res, err := trans.TransformResponse(t.Context(), &httpclient.Response{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"Content-Type": {tc.contentType}},
			Body:       []byte(tc.body),
		})
		require.Nil(t, res)
		var failure *llm.ResponseError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusBadGateway, failure.StatusCode)
		require.Equal(t, "upstream_html_response", failure.Detail.Code)
		require.Contains(t, failure.Detail.Message, "HTML page")
		require.NotContains(t, failure.Error(), "secret-page-token")
	}
}

func TestTransformResponseKeepsNormalTerminalContent(t *testing.T) {
	trans, err := NewOutboundTransformer("https://api.openai.com", "local-fake-key")
	require.NoError(t, err)

	tests := []struct {
		name   string
		body   string
		finish string
	}{
		{name: "length", body: `{"id":"resp_length","model":"fake","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}]}]}`, finish: "length"},
		{name: "refusal", body: `{"id":"resp_refusal","model":"fake","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"No"}]}]}`, finish: "stop"},
		{name: "tool only", body: `{"id":"resp_tool","model":"fake","status":"completed","output":[{"type":"function_call","call_id":"call_1","name":"run","arguments":"{}"}]}`, finish: "tool_calls"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, err := trans.TransformResponse(t.Context(), &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(tt.body)})
			require.NoError(t, err)
			require.Len(t, response.Choices, 1)
			require.Equal(t, tt.finish, lo.FromPtr(response.Choices[0].FinishReason))
			if tt.name == "refusal" {
				require.Equal(t, "No", response.Choices[0].Message.Refusal)
			}
			if tt.name == "tool only" {
				require.Len(t, response.Choices[0].Message.ToolCalls, 1)
			}
		})
	}
}

func TestTransformStreamFailuresNeverEmitSyntheticFinish(t *testing.T) {
	trans, err := NewOutboundTransformer("https://api.openai.com", "local-fake-key")
	require.NoError(t, err)

	failures := []struct {
		name  string
		event *httpclient.StreamEvent
	}{
		{name: "response failed", event: &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"upstream failed"}}}`)}},
		{name: "failed completed snapshot", event: &httpclient.StreamEvent{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"failed","error":{"code":"server_error","message":"upstream failed"}}}`)}},
		{name: "completed error envelope", event: &httpclient.StreamEvent{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","error":{"code":"server_error","message":"upstream failed"}}}`)}},
		{name: "top level error", event: &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"error","code":"server_error","message":"upstream failed"}`)}},
		{name: "SSE only failure type", event: &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"response":{"error":{"code":"server_error","message":"upstream failed"}}}`)}},
		{name: "response error", event: &httpclient.StreamEvent{Type: "response.error", Data: []byte(`{"type":"response.error","error":{"code":"server_error","message":"upstream failed"}}`)}},
	}
	prefixes := []struct {
		name   string
		events []*httpclient.StreamEvent
	}{
		{name: "before content"},
		{name: "after text", events: []*httpclient.StreamEvent{{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","delta":"partial"}`)}}},
		{name: "after tool", events: []*httpclient.StreamEvent{{Type: "response.output_item.added", Data: []byte(`{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"run","arguments":""}}`)}}},
	}
	for _, failure := range failures {
		for _, prefix := range prefixes {
			t.Run(failure.name+"/"+prefix.name, func(t *testing.T) {
				events := []*httpclient.StreamEvent{{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_1","model":"fake","status":"in_progress"}}`)}}
				events = append(events, prefix.events...)
				events = append(events, failure.event,
					&httpclient.StreamEvent{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed"}}`)},
					&httpclient.StreamEvent{Data: []byte("[DONE]")},
				)
				stream, err := trans.TransformStream(t.Context(), nil, streams.SliceStream(events))
				require.NoError(t, err)
				count := 0
				for stream.Next() {
					response := stream.Current()
					require.NotSame(t, llm.DoneResponse, response)
					for _, choice := range response.Choices {
						require.Nil(t, choice.FinishReason, "a failed attempt must not become stop, end_turn, or tool_calls")
					}
					count++
				}
				require.Equal(t, 1+len(prefix.events), count)
				var responseErr *llm.ResponseError
				require.ErrorAs(t, stream.Err(), &responseErr)
				require.Equal(t, http.StatusInternalServerError, responseErr.StatusCode)
				require.Equal(t, "server_error", responseErr.Detail.Code)
				require.False(t, stream.Next(), "a later successful event cannot revive the failed stream")
			})
		}
	}
}

func TestAggregateStreamChunksPreservesFailuresAndIncompleteStatus(t *testing.T) {
	tests := []struct {
		name       string
		data       string
		status     string
		wantError  bool
		wantReason string
	}{
		{name: "failed completed snapshot", data: `{"type":"response.completed","response":{"status":"failed","error":{"code":"server_error","message":"upstream failed"}}}`, status: "failed", wantError: true},
		{name: "failed event without details", data: `{"type":"response.failed"}`, status: "failed", wantError: true},
		{name: "top level error", data: `{"type":"error","error":{"type":"invalid_request_error","message":"bad input"}}`, status: "failed", wantError: true},
		{name: "incomplete completed snapshot", data: `{"type":"response.completed","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`, status: "incomplete", wantReason: "max_output_tokens"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, _, err := AggregateStreamChunks(t.Context(), []*httpclient.StreamEvent{{Data: []byte(tt.data)}})
			if tt.wantError {
				require.Nil(t, body, "failed stream must not produce a successful aggregate")
				var responseErr *llm.ResponseError
				require.ErrorAs(t, err, &responseErr)
				require.GreaterOrEqual(t, responseErr.StatusCode, http.StatusBadRequest)
				return
			}
			require.NoError(t, err)
			var response Response
			require.NoError(t, json.Unmarshal(body, &response))
			require.Equal(t, tt.status, lo.FromPtr(response.Status))
			require.Nil(t, DetectResponseError(body))
			require.NotNil(t, response.IncompleteDetails)
			require.Equal(t, tt.wantReason, response.IncompleteDetails.Reason)
		})
	}
}

func TestBuildImageResponseRejectsFailedStatusWithImageResult(t *testing.T) {
	response, err := BuildImageResponse(&Response{
		Status: lo.ToPtr("failed"),
		Error:  &Error{Code: "invalid_value", Message: "bad input"},
		Output: []Item{{Type: "image_generation_call", Result: lo.ToPtr("aW1hZ2U=")}},
	}, nil)
	require.Nil(t, response)
	var responseErr *llm.ResponseError
	require.ErrorAs(t, err, &responseErr)
	require.Equal(t, http.StatusBadRequest, responseErr.StatusCode)
}

func TestTopLevelWebSocketErrorWithoutStatusIsStructured(t *testing.T) {
	err := TopLevelWebSocketError([]*httpclient.StreamEvent{{Data: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"invalid_value","message":"bad input"}}`)}})
	var responseErr *llm.ResponseError
	require.ErrorAs(t, err, &responseErr)
	require.Equal(t, http.StatusBadRequest, responseErr.StatusCode)
	require.Equal(t, "invalid_value", responseErr.Detail.Code)
}

func TestTransformStreamKeepsRefusalAsSuccessfulContent(t *testing.T) {
	trans, err := NewOutboundTransformer("https://api.openai.com", "local-fake-key")
	require.NoError(t, err)
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.created","response":{"id":"resp_refusal","model":"fake","status":"in_progress"}}`)},
		{Data: []byte(`{"type":"response.output_item.added","item":{"id":"msg_1","type":"message","role":"assistant"},"output_index":0}`)},
		{Data: []byte(`{"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":""}}`)},
		{Data: []byte(`{"type":"response.refusal.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"No"}`)},
		{Data: []byte(`{"type":"response.refusal.done","item_id":"msg_1","output_index":0,"content_index":0,"refusal":"No"}`)},
		{Data: []byte(`{"type":"response.output_item.done","item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"No"}]},"output_index":0}`)},
		{Data: []byte(`{"type":"response.completed","response":{"status":"completed"}}`)},
	}
	stream, err := trans.TransformStream(t.Context(), nil, streams.SliceStream(events))
	require.NoError(t, err)
	responses, err := streams.All(stream)
	require.NoError(t, err)
	refusal := ""
	var finishes []string
	for _, response := range responses {
		for _, choice := range response.Choices {
			if choice.Delta != nil {
				refusal += choice.Delta.Refusal
			}
			if choice.FinishReason != nil {
				finishes = append(finishes, *choice.FinishReason)
			}
		}
	}
	require.Equal(t, "No", refusal)
	require.Equal(t, []string{"stop"}, finishes)
	require.Same(t, llm.DoneResponse, responses[len(responses)-1])

	body, _, err := AggregateStreamChunks(t.Context(), events)
	require.NoError(t, err)
	require.Nil(t, DetectResponseError(body))
	response, err := trans.TransformResponse(t.Context(), &httpclient.Response{StatusCode: http.StatusOK, Body: body})
	require.NoError(t, err)
	require.Equal(t, "No", response.Choices[0].Message.Refusal)
}

func TestTransformStreamIncompleteEventsRemainNormalFinishes(t *testing.T) {
	trans, err := NewOutboundTransformer("https://api.openai.com", "local-fake-key")
	require.NoError(t, err)
	for _, reason := range []string{"max_output_tokens", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			data, err := json.Marshal(StreamEvent{Type: StreamEventTypeResponseIncomplete, Response: &Response{
				Status:            lo.ToPtr("incomplete"),
				IncompleteDetails: &ResponseIncompleteDetails{Reason: reason},
			}})
			require.NoError(t, err)
			stream, err := trans.TransformStream(t.Context(), nil, streams.SliceStream([]*httpclient.StreamEvent{{Data: data}}))
			require.NoError(t, err)
			responses, err := streams.All(stream)
			require.NoError(t, err)
			require.Len(t, responses, 2)
			finish := "length"
			if reason == "content_filter" {
				finish = "content_filter"
			}
			require.Equal(t, finish, lo.FromPtr(responses[0].Choices[0].FinishReason))
			require.Same(t, llm.DoneResponse, responses[1])
		})
	}
}

func TestResponseFailureRetainsWireCause(t *testing.T) {
	body := []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"insufficient_quota","message":"quota exhausted"}}}`)
	failure := DetectResponseError(body)
	require.NotNil(t, failure)
	var wire *httpclient.Error
	require.ErrorAs(t, failure, &wire)
	require.Equal(t, http.StatusOK, wire.StatusCode)
	require.Equal(t, body, wire.Body)
}

func TestOperationalTerminalsFailBeforeResponsesConversion(t *testing.T) {
	outbound, err := NewOutboundTransformer("https://provider.invalid", "fixture")
	require.NoError(t, err)
	for _, tc := range []struct {
		status string
		reason string
		code   string
		want   int
	}{
		{"cancelled", "", "response_cancelled", http.StatusBadGateway},
		{"canceled", "", "response_cancelled", http.StatusBadGateway},
		{"incomplete", "server_error", "server_error", http.StatusInternalServerError},
		{"incomplete", "insufficient_quota", "insufficient_quota", http.StatusForbidden},
		{"incomplete", "upstream_disconnected", "upstream_disconnected", http.StatusBadGateway},
	} {
		t.Run(tc.status+"/"+tc.reason, func(t *testing.T) {
			snapshot := map[string]any{"id": "resp_failed_terminal", "status": tc.status, "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": "must not escape"}}}}}
			if tc.reason != "" {
				snapshot["incomplete_details"] = map[string]any{"reason": tc.reason}
			}
			body, err := json.Marshal(snapshot)
			require.NoError(t, err)
			response, err := outbound.TransformResponse(t.Context(), &httpclient.Response{StatusCode: http.StatusOK, Body: body})
			require.Nil(t, response)
			var failure *llm.ResponseError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.code, failure.Detail.Code)
			require.Equal(t, tc.want, failure.StatusCode)
			var raw *httpclient.Error
			require.ErrorAs(t, err, &raw)
			require.Equal(t, body, raw.Body)
			for _, eventType := range []string{"response." + tc.status, "response.completed"} {
				data, err := json.Marshal(map[string]any{"type": eventType, "request_id": "req_terminal", "response": snapshot})
				require.NoError(t, err)
				event := &httpclient.StreamEvent{Type: eventType, Data: data}
				rawFailure := DetectStreamError(event)
				require.NotNil(t, rawFailure)
				require.Equal(t, tc.code, rawFailure.Detail.Code)
				require.Equal(t, "req_terminal", rawFailure.Detail.RequestID)
				stream, err := outbound.TransformStream(t.Context(), nil, streams.SliceStream([]*httpclient.StreamEvent{event}))
				require.NoError(t, err)
				require.False(t, stream.Next(), "no normalized finish or accompanying output")
				require.ErrorAs(t, stream.Err(), &failure)
				require.Equal(t, rawFailure.Detail, failure.Detail)
				require.Equal(t, tc.want, failure.StatusCode)
				require.ErrorAs(t, stream.Err(), &raw)
				require.Equal(t, data, raw.Body)
				require.NoError(t, stream.Close())
				aggregate, _, err := AggregateStreamChunks(t.Context(), []*httpclient.StreamEvent{event})
				require.Nil(t, aggregate)
				require.ErrorAs(t, err, &failure)
				require.Equal(t, tc.code, failure.Detail.Code)
			}
		})
	}
}

func TestIncompleteSSENameWithoutJSONTypeRetainsOperationalReason(t *testing.T) {
	event := &httpclient.StreamEvent{Type: "response.incomplete", Data: []byte(`{"request_id":"req_incomplete","response":{"incomplete_details":{"reason":"server_error"}}}`)}
	failure := DetectStreamError(event)
	require.NotNil(t, failure)
	require.Equal(t, "server_error", failure.Detail.Code)
	require.Equal(t, "req_incomplete", failure.Detail.RequestID)
	for _, eventType := range []string{"response.cancelled", "response.canceled"} {
		failure := DetectStreamError(&httpclient.StreamEvent{Type: eventType})
		require.NotNil(t, failure)
		require.Equal(t, "response_cancelled", failure.Detail.Code)
	}
}

func TestNonstreamIncompletePreservesLengthAndSafetyWithToolOutput(t *testing.T) {
	outbound, err := NewOutboundTransformer("https://provider.invalid", "fixture")
	require.NoError(t, err)
	for _, reason := range []string{"", "max_output_tokens", "content_filter"} {
		body, err := json.Marshal(Response{Status: lo.ToPtr("incomplete"), IncompleteDetails: &ResponseIncompleteDetails{Reason: reason}, Output: []Item{{Type: "function_call", CallID: "call_1", Name: "run", Arguments: "{}"}}})
		require.NoError(t, err)
		response, err := outbound.TransformResponse(t.Context(), &httpclient.Response{StatusCode: http.StatusOK, Body: body})
		require.NoError(t, err)
		want := "length"
		if reason == "content_filter" {
			want = "content_filter"
		}
		require.Equal(t, want, *response.Choices[0].FinishReason)
	}
}
