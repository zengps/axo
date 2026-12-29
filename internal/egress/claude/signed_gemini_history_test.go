package claude

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/looplj/axonhub/internal/egress"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSignedGeminiToolContinuation(t *testing.T) {
	const model = "gemini-4-neon-cc-format"
	const signed = `{"type":"thinking","thinking":"","signature":"fixture-provider-seal"}`
	cases := []struct {
		name, model, role, block string
		preserve                 bool
	}{
		{"signed-empty-thinking", model, "assistant", signed, true},
		{"signed-visible-thinking", model, "assistant", `{"type":"thinking","thinking":"step","signature":"opaque"}`, true},
		{"unsigned-thinking", model, "assistant", `{"type":"thinking","thinking":"step","signature":""}`, false},
		{"text-with-signature", model, "assistant", `{"type":"text","text":"ok","signature":"not-a-seal"}`, false},
		{"wrong-role", model, "user", signed, false},
		{"nested-signature", model, "user", `{"type":"tool_result","tool_use_id":"other","content":[{"type":"thinking","signature":"data"}]}`, false},
		{"different-model", "deepseek-v4.1-flash", "assistant", signed, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := &toolReplySender{stream: true}
			tr, err := New(Options{Profile: &Profile{HeaderOrder: []egress.Header{{Name: "x-api-key"}}}, Seed: &Seed{raw: bytes.Repeat([]byte{42}, 32)}, Namespace: "test", Gate: "any", Auth: "x-api-key", Sender: sender})
			require.NoError(t, err)
			t.Cleanup(tr.Close)
			const call = "call_8472001741"
			// The signed block is in a later assistant turn. A one-pass incremental
			// decision would have already rewritten the earlier call/result.
			payload := fmt.Sprintf(`{"model":%q,"stream":true,"tools":[{"name":"fixture_echo","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"question"},{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"fixture_echo","input":{"n":9007199254740993}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"returned"}]},{"role":%q,"content":[%s]}]}`, tc.model, call, call, tc.role, tc.block)
			req, err := http.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", strings.NewReader(payload))
			require.NoError(t, err)
			req.Header.Set("x-api-key", "test-only")
			res, err := tr.RoundTrip(req)
			require.NoError(t, err)
			defer res.Body.Close()
			_, err = io.Copy(io.Discard, res.Body)
			require.NoError(t, err)
			require.NotNil(t, sender.request)
			wire := sender.request.Body
			use := gjson.GetBytes(wire, "messages.1.content.0.id").String()
			require.NotEmpty(t, use)
			require.Equal(t, use, gjson.GetBytes(wire, "messages.2.content.0.tool_use_id").String())
			if tc.preserve {
				require.Equal(t, call, use)
				require.Equal(t, gjson.Get(tc.block, "signature").String(), gjson.GetBytes(wire, "messages.3.content.0.signature").String())
			} else {
				require.NotEqual(t, call, use)
			}
			require.Equal(t, "9007199254740993", gjson.GetBytes(wire, "messages.1.content.0.input.n").Raw)
			require.Equal(t, "returned", gjson.GetBytes(wire, "messages.2.content.0.content").String())
		})
	}
}
