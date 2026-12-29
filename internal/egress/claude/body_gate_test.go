package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/looplj/axonhub/internal/egress"
	"github.com/stretchr/testify/require"
)

type bodyGateSender struct {
	request     *egress.Request
	status      int
	contentType string
	body        string
}

func (s *bodyGateSender) Send(_ context.Context, request *egress.Request) (*http.Response, error) {
	s.request = request
	return &http.Response{StatusCode: s.status, Header: http.Header{"Content-Type": {s.contentType}}, Body: io.NopCloser(strings.NewReader(s.body))}, nil
}
func (s *bodyGateSender) CloseIdleConnections()   {}
func (s *bodyGateSender) Stats() egress.PoolStats { return egress.PoolStats{} }

func TestCCBodyGatePreservesInstructionsAndTools(t *testing.T) {
	for _, system := range []string{`"Original instructions"`, `[{"type":"text","text":"Original instructions","cache_control":{"type":"ephemeral"}}]`, `[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"Original instructions"}]`} {
		t.Run(system, func(t *testing.T) {
			body, err := parseObject([]byte(`{"system":` + system + `,"tools":[{"name":"read","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"original","name":"read","input":{"path":"a"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"original","content":"retained"}]}]}`))
			require.NoError(t, err)
			tr := &transport{gate: "cc"}
			require.Empty(t, tr.gateRequest(body, true))
			first, err := marshalJSON(body, true, false, false)
			require.NoError(t, err)
			tr.gateRequest(body, true)
			second, err := marshalJSON(body, true, false, false)
			require.NoError(t, err)
			require.Equal(t, string(first), string(second), "identity is not duplicated")
			var actual map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(first, &actual))
			require.JSONEq(t, `[{"name":"read","input_schema":{"type":"object"}}]`, string(actual["tools"]))
			require.JSONEq(t, `[{"role":"assistant","content":[{"type":"tool_use","id":"original","name":"read","input":{"path":"a"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"original","content":"retained"}]}]`, string(actual["messages"]))
			require.Contains(t, string(actual["system"]), "Original instructions")
			require.Equal(t, 1, strings.Count(string(actual["system"]), identityText))
			if strings.Contains(system, "cache_control") {
				require.Contains(t, string(actual["system"]), `"cache_control":{"type":"ephemeral"}`)
			}
		})
	}
	body, err := parseObject([]byte(`{"system":"original","messages":[]}`))
	require.NoError(t, err)
	tr := &transport{gate: "cc"}
	tr.gateRequest(body, false)
	_, tools := body.get("tools")
	require.False(t, tools, "no dummy tools")
	require.Equal(t, "original-beta", tr.gateBeta("original-beta"))
}

func TestCCBodyGateNonStreamAndErrors(t *testing.T) {
	stream := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_test\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"fixture\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"answer\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, tc := range []struct {
		name, gate, contentType, response string
		status                            int
		wireStream                        bool
	}{
		{"cc-fold", "cc", "text/event-stream", stream, 200, true},
		{"cc-error", "cc", "application/json", `{"error":{"message":"client restricted"}}`, 403, true},
		{"basic", "basic", "application/json", `{"content":[{"type":"text","text":"answer"}]}`, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &bodyGateSender{status: tc.status, contentType: tc.contentType, body: tc.response}
			tr, err := New(Options{Profile: &Profile{HeaderOrder: []egress.Header{{Name: "x-api-key"}, {Name: "host"}, {Name: "content-length"}}}, Seed: &Seed{raw: bytes.Repeat([]byte{42}, 32)}, Namespace: "test", Gate: tc.gate, Auth: "x-api-key", Sender: s})
			require.NoError(t, err)
			defer tr.Close()
			req, err := http.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", strings.NewReader(`{"model":"fixture","system":"original","messages":[{"role":"user","content":"hello"}],"stream":false}`))
			require.NoError(t, err)
			req.Header.Set("x-api-key", "fixture-key")
			resp, err := tr.RoundTrip(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.status, resp.StatusCode)
			var sent map[string]any
			require.NoError(t, json.Unmarshal(s.request.Body, &sent))
			require.Equal(t, tc.wireStream, sent["stream"])
			require.NotContains(t, sent, "tools")
			if tc.gate == "basic" {
				require.Equal(t, "original", sent["system"])
			}
			if tc.status == 403 {
				require.JSONEq(t, tc.response, string(got))
			} else {
				var result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				}
				require.NoError(t, json.Unmarshal(got, &result))
				require.Len(t, result.Content, 1)
				require.Equal(t, "answer", result.Content[0].Text)
				require.NotContains(t, resp.Header.Get("Content-Type"), "text/event-stream")
			}
		})
	}
}
