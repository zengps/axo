package orchestrator

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestNativeTurnFinalEventMustMatchSnapshot(t *testing.T) {
	const text = `{"type":"response.output_text.delta","delta":"already received"}`
	for _, tc := range []struct {
		name, event, status, details string
		valid                        bool
	}{
		{"completed", "response.completed", "completed", "", true},
		{"complete-null-details", "response.completed", "completed", `,"incomplete_details":null`, true},
		{"incomplete-with-length", "response.incomplete", "incomplete", `,"incomplete_details":{"reason":"max_output_tokens"}`, true},
		{"incomplete-with-filter", "response.incomplete", "incomplete", `,"incomplete_details":{"reason":"content_filter"}`, true},
		{"contradictory-without-reason", "response.completed", "incomplete", "", false},
		{"contradictory-with-length", "response.completed", "incomplete", `,"incomplete_details":{"reason":"max_output_tokens"}`, false},
		{"incomplete-without-reason", "response.incomplete", "incomplete", "", false},
		{"incomplete-unknown-reason", "response.incomplete", "incomplete", `,"incomplete_details":{"reason":"unknown"}`, false},
		{"incomplete-claims-completed", "response.incomplete", "completed", "", false},
		{"completed-with-error", "response.completed", "completed", `,"error":{"code":"failed"}`, false},
		{"completed-with-incomplete-details", "response.completed", "completed", `,"incomplete_details":{"reason":"content_filter"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := fmt.Sprintf(`{"id":"resp_local","object":"response","status":%q,"output":[{"type":"message"}]%s}`, tc.status, tc.details)
			if tc.event == "response."+tc.status {
				require.Equal(t, tc.valid, nativeTerminalEnvelope(gjson.Parse(snapshot), ""), "JSON uses the same terminal contract")
			}
			first := &httpclient.StreamEvent{Type: "response.output_text.delta", Data: []byte(text)}
			last := &httpclient.StreamEvent{Type: tc.event, Data: []byte(fmt.Sprintf(`{"type":%q,"response":%s}`, tc.event, snapshot))}
			out := nativeContinuationStream{Stream: streams.SliceStream([]*httpclient.StreamEvent{first, last})}
			defer out.Close()
			require.True(t, out.Next())
			require.Same(t, first, out.Current(), "do not retract a delivered delta")
			require.Equal(t, tc.valid, out.Next(), "never expose a contradictory terminal")
			if tc.valid {
				require.Same(t, last, out.Current(), "a genuine incomplete is not rewritten as completed")
				require.False(t, out.Next())
				require.NoError(t, out.Err())
			} else {
				require.Error(t, out.Err())
				require.False(t, out.Next())
			}
		})
	}
}
