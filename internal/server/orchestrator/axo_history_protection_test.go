package orchestrator

import (
	"context"
	"testing"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type axoRuleProtector struct{ rules []*ent.PromptProtectionRule }

func (p axoRuleProtector) Protect(_ context.Context, req *llm.Request) (*llm.Request, error) {
	result := biz.ApplyPromptProtectionRules(req, p.rules)
	if result.Rejected {
		return nil, biz.ErrPromptProtectionRejected
	}
	return result.Request, nil
}

func TestAXORawHistoryProtectionPreservesOpaqueFields(t *testing.T) {
	for _, tc := range []struct{ name, format, body, path string }{
		{"responses", llm.APIFormatOpenAIResponse.String(), `{"model":"m","business":9007199254740993,"input":[{"role":"user","content":"secret-123"},{"type":"reasoning","encrypted_content":"secret-123"},{"type":"function_call","call_id":"secret-123","name":"read","arguments":"{}"}]}`, "input.0.content"},
		{"messages", llm.APIFormatAnthropicMessage.String(), `{"model":"m","business":9007199254740993,"messages":[{"role":"user","content":[{"type":"text","text":"secret-123"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"secret-123","signature":"opaque"}]}]}`, "messages.0.content.0.text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := &ent.PromptProtectionRule{Pattern: `secret-[0-9]+`, Settings: &objects.PromptProtectionSettings{Action: objects.PromptProtectionActionMask, Replacement: "secret-123[MASK]", Scopes: []objects.PromptProtectionScope{objects.PromptProtectionScopeUser}}}
			prompt := &ent.Prompt{Role: "user", Content: "secret-123"}
			state := &PersistenceState{PromptProtecter: axoRuleProtector{[]*ent.PromptProtectionRule{rule}}, AXOPrompts: []*ent.Prompt{prompt}}
			raw := &httpclient.Request{Body: []byte(tc.body), APIFormat: tc.format}
			for range 2 {
				result, err := protectAXORawHistory(context.Background(), state, raw)
				require.NoError(t, err)
				require.Equal(t, "secret-123[MASK]", gjson.GetBytes(result.Body, tc.path).String())
				require.Equal(t, "9007199254740993", gjson.GetBytes(result.Body, "business").Raw)
				if tc.name == "responses" {
					require.Equal(t, "secret-123", gjson.GetBytes(result.Body, "input.1.encrypted_content").String())
					require.Equal(t, "secret-123", gjson.GetBytes(result.Body, "input.2.call_id").String())
				} else {
					require.Equal(t, "opaque", gjson.GetBytes(result.Body, "messages.1.content.0.signature").String())
				}
				require.Equal(t, "secret-123[MASK]", state.AXORoundPrompts[0].Content)
				require.Equal(t, "secret-123", prompt.Content)
				require.Equal(t, tc.body, string(raw.Body))
			}
			rule.Settings.Action = objects.PromptProtectionActionReject
			_, err := protectAXORawHistory(context.Background(), state, raw)
			var responseError *llm.ResponseError
			require.ErrorAs(t, err, &responseError)
			require.Equal(t, 400, responseError.StatusCode)
		})
	}
}
