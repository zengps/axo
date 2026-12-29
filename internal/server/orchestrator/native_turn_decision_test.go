package orchestrator

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

func TestNativeTurnDecisionMatrix(t *testing.T) {
	const message = "This conversation has reached 50 model turns. Run /compact to continue."
	const detail = `{"type":"invalid_request_error","code":"session_turn_limit_exceeded","message":"` + message + `"}`
	response := func(status int, body string) error {
		return &httpclient.Error{StatusCode: status, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)}
	}
	for _, code := range []int{400, 409} {
		require.True(t, nativeTurnHTTPError(response(code, `{"error":`+detail+`}`)))
	}
	for _, code := range []int{200, 401, 402, 403, 429, 500} {
		require.False(t, nativeTurnHTTPError(response(code, `{"error":`+detail+`}`)))
	}
	for _, key := range []string{"insufficient_balance", "invalid_api_key", "context_length_exceeded", "content_policy_violation"} {
		require.False(t, nativeTurnHTTPError(response(400, `{"error":`+strings.Replace(detail, "session_turn_limit_exceeded", key, 1)+`}`)))
	}
	for _, body := range []string{
		`{"output":[{"text":"` + message + `"}]}`, `{"error":` + detail + `,"error":` + detail + `}`,
		`{"error":` + detail + `,"status_code":403}`, `{"error":` + strings.Replace(detail, "This conversation", "Invalid parameter quotes: This conversation", 1) + `}`,
	} {
		require.False(t, nativeTurnHTTPError(response(400, body)))
	}
	prelude := &httpclient.StreamEvent{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"object":"response","id":"r","status":"in_progress","output":[],"error":null,"usage":null,"tools":[],"background":false,"instructions":"` + message + `"}}`)}
	require.True(t, nativeTurnPrelude(prelude))
	failed := &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","output":[],"error":` + detail + `}}`)}
	require.True(t, nativeTurnSSEError(failed))
	failed.Data = []byte(strings.Replace(string(failed.Data), `"output":[]`, `"output":[{"type":"function_call"}]`, 1))
	require.False(t, nativeTurnSSEError(failed))
	flat := &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"error","code":"session_turn_limit_exceeded","message":"` + message + `"}`)}
	require.True(t, nativeTurnSSEError(flat))
	flat.Type = "response.output_text.delta"
	require.False(t, nativeTurnSSEError(flat))
}

func TestNativeTurnLimitWithoutNumberNeedsExplicitAdvice(t *testing.T) {
	for _, code := range []string{"session_turn_limit_exceeded", "conversation_turn_limit_exceeded", "max_turns_exceeded", "maximum_turns_exceeded"} {
		for _, tc := range []struct {
			message string
			allow   bool
		}{
			{"Run /compact to continue.", true},
			{"This conversation has reached its model turn limit. Run /compact to continue with a summarized context.", true},
			{"Conversation turn limit reached. Start a new session.", false},
			{"Other clients must start a new session. Run /compact to continue.", false},
			{"", false},
		} {
			detail := `{"code":"` + code + `","message":"` + tc.message + `"}`
			httpErr := &httpclient.Error{StatusCode: 409, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"error":` + detail + `}`)}
			require.Equal(t, tc.allow, nativeTurnHTTPError(httpErr), "%s / %s", code, tc.message)
			event := &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","output":[],"error":` + detail + `}}`)}
			require.Equal(t, tc.allow, nativeTurnSSEError(event), "%s / %s", code, tc.message)
			require.True(t, nativeTurnHTTPStop(httpErr), "typed refusal must not fall through to ordinary retries")
			require.True(t, nativeTurnSSEStop(event), "typed stream refusal must not restart the turn")
			_, numeric := nativeTurnLimitCount(tc.message)
			require.False(t, numeric, "never infer a missing limit")
		}
	}
	for _, msg := range []string{"Please start a new session.", "Run /compact to continue."} {
		detail := `{"type":"conversation_turn_limit_exceeded","message":"` + msg + `"}`
		httpErr := &httpclient.Error{StatusCode: 409, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"error":` + detail + `}`)}
		event := &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","output":[],"error":` + detail + `}}`)}
		require.Equal(t, nativeStopOnly, nativeHTTPDecision(httpErr), "type alone can stop an ordinary retry, not authorize a paid compact")
		require.Equal(t, nativeStopOnly, nativeSSEDecision(event))
	}
	for _, detail := range []string{`{"message":"Run /compact to continue."}`, `{"code":"insufficient_quota","message":"Run /compact to continue."}`} {
		httpErr := &httpclient.Error{StatusCode: 400, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"error":` + detail + `}`)}
		require.False(t, nativeTurnHTTPError(httpErr))
	}
}
