package gemini_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/gemini"
)

func TestMessagesToolResultsAndFollowupOnGeminiWire(t *testing.T) {
	const body = `{"model":"gemini-4-carbon","max_tokens":128,"stream":true,"messages":[
		{"role":"user","content":"Look up both records"},
		{"role":"assistant","content":[{"type":"tool_use","name":"lookup","id":"a","input":{"key":"A"}},{"type":"tool_use","name":"lookup","id":"b","input":{"key":"B"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"text","text":"{\"value\":9007199254740993}"}]},{"type":"tool_result","tool_use_id":"b","is_error":true,"content":[{"type":"text","text":"first"},{"type":"text","text":""},{"type":"text","text":"最后"}]}]},
		{"role":"user","content":"Compare the results"},
		{"role":"assistant","content":"Only A was found"},
		{"role":"user","content":"Thanks"}
	]}`
	in, err := anthropic.NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{
		Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body),
	})
	require.NoError(t, err)
	out, err := gemini.NewOutboundTransformer("http://127.0.0.1:1", "fixture")
	require.NoError(t, err)
	wire, err := out.TransformRequest(t.Context(), in)
	require.NoError(t, err)
	require.Contains(t, wire.URL, "gemini-4-carbon:streamGenerateContent")
	var sent gemini.GenerateContentRequest
	require.NoError(t, json.Unmarshal(wire.Body, &sent))
	require.Len(t, sent.Contents, 5)
	calls := sent.Contents[1]
	require.Equal(t, "model", calls.Role)
	require.Len(t, calls.Parts, 2)
	for i, want := range []string{"a", "b"} {
		call := calls.Parts[i].FunctionCall
		require.NotNil(t, call)
		require.Equal(t, want, call.ID)
		require.Equal(t, []string{"A", "B"}[i], call.Args["key"])
	}
	got := sent.Contents[2]
	require.Equal(t, "user", got.Role)
	require.Len(t, got.Parts, 3)
	for i := range calls.Parts {
		resp := got.Parts[i].FunctionResponse
		require.NotNil(t, resp)
		require.Equal(t, calls.Parts[i].FunctionCall.ID, resp.ID)
		require.Equal(t, "lookup", resp.Name)
	}
	require.Equal(t, map[string]any{"result": `{"value":9007199254740993}`}, got.Parts[0].FunctionResponse.Response)
	require.Equal(t, map[string]any{"error": []any{"first", "", "最后"}}, got.Parts[1].FunctionResponse.Response)
	require.Equal(t, "Compare the results", got.Parts[2].Text)
	require.Equal(t, "Only A was found", sent.Contents[3].Parts[0].Text)
	require.Equal(t, "Thanks", sent.Contents[4].Parts[0].Text)
}
