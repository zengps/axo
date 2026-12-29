package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAXOHistoryPerAttemptPreservesOriginal(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "axo.json"), []byte(`{"version":1,"next_account_id":1,"accounts":{},"api_key_profiles":{"1":"omp"}}`), 0600))
	require.NoError(t, axo.Initialize(filepath.Join(root, "egress")))
	t.Cleanup(axo.Shutdown)
	const input = `{"model":"client","reasoning":{"effort":"high"},"business":{"id":9007199254740993},"input":[{"type":"reasoning","id":"rs_original","encrypted_content":"opaque","summary":[{"type":"summary_text","text":"retain thought"}]},{"type":"function_call","id":"fc_old","call_id":"call_kept","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"call_kept","output":"done"},{"role":"user","content":"continue"}]}`
	raw := &httpclient.Request{Body: []byte(input)}
	inbound := &PersistentInboundTransformer{wrapped: responses.NewInboundTransformer(), state: &PersistenceState{AXOOriginalRaw: raw}}
	source, err := inbound.TransformRequest(context.Background(), raw)
	require.NoError(t, err)
	wrapped, err := responses.NewOutboundTransformer("http://127.0.0.1:1/v1", "local-only")
	require.NoError(t, err)
	prompts := []*ent.Prompt{
		{Role: "system", Content: "Host system rule"},
		{Role: "developer", Content: "Host developer rule"},
		{Role: "user", Content: "Host trailing prompt", Settings: objects.PromptSettings{Action: objects.PromptAction{Type: objects.PromptActionTypeAppend}}},
	}
	for _, order := range [][]int{{1, 2}, {2, 1}} {
		state := &PersistenceState{APIKey: &ent.APIKey{ID: 1}, AXOOriginalRaw: raw, LlmRequest: source, AXOPrompts: prompts}
		p := &PersistentOutboundTransformer{state: state, wrapped: wrapped}
		for _, id := range order {
			settings := &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{OMPHistoryCompatibility: id == 1, OMPToolNameRewrite: true}}}
			if id == 1 {
				settings.TransformOptions.ReasoningEffortMapping = []llm.ReasoningEffortMapping{{From: "high", To: "low"}}
			}
			state.CurrentCandidate = &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{ID: id, Settings: settings}}}
			round, err := p.prepareAXOHistory(context.Background(), source)
			require.NoError(t, err)
			round.Model = "upstream"
			round = applyReasoningEffortMapping(round, settings)
			state.LlmRequest = round
			output, err := wrapped.TransformRequest(context.Background(), round)
			require.NoError(t, err)
			applied, err := p.applyAXORawHistory(context.Background(), output)
			require.NoError(t, err)
			require.True(t, applied)
			text := string(output.Body)
			require.Contains(t, text, "9007199254740993")
			require.Contains(t, text, "call_kept")
			expectedEffort := "high"
			if id == 1 {
				expectedEffort = "low"
			}
			require.Equal(t, expectedEffort, gjson.GetBytes(output.Body, "reasoning.effort").String())
			require.Equal(t, biz.ReasoningEffortSource(""), state.reasoningEffortSource.sourceFor(output, llm.APIFormatOpenAIResponse, round.Model),
				"re-emitting the generated effort is not a raw client field copy, even when equal")
			require.Contains(t, gjson.GetBytes(output.Body, "instructions").String(), "Host system rule")
			require.Equal(t, 1, strings.Count(text, "Host trailing prompt"))
			require.Equal(t, "Host developer rule", gjson.GetBytes(output.Body, "input.0.content").String())
			require.Contains(t, text, "done")
			// Responses-to-Responses does not use the Messages name mapper,
			// even when this channel opted into OMP tool compatibility.
			for _, item := range gjson.GetBytes(output.Body, "input").Array() {
				if item.Get("type").String() == "function_call" {
					require.Equal(t, "read", item.Get("name").String())
				}
			}
			if id == 1 {
				require.NotContains(t, text, "opaque")
				require.NotContains(t, text, "rs_original")
				require.Equal(t, 1, strings.Count(text, "retain thought"))
			} else {
				require.Contains(t, text, "opaque")
				require.Contains(t, text, "rs_original")
			}
			require.Equal(t, input, string(raw.Body))
		}
	}
}

func TestAXOCompactionRefusalIsClientError(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "axo.json"), []byte(`{"version":1,"next_account_id":1,"accounts":{},"api_key_profiles":{"1":"omp"}}`), 0600))
	require.NoError(t, axo.Initialize(filepath.Join(root, "egress")))
	t.Cleanup(axo.Shutdown)
	state := &PersistenceState{APIKey: &ent.APIKey{ID: 1}, AXOOriginalRaw: &httpclient.Request{APIFormat: llm.APIFormatOpenAIResponse.String(), Body: []byte(`{"input":[{"type":"compaction","encrypted_content":"no loss"}]}`)}, CurrentCandidate: &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{ID: 1}}}}
	state.CurrentCandidate.Channel.Settings = &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{OMPHistoryCompatibility: true}}}
	state.ChannelModelsCandidates = []*ChannelModelsCandidate{state.CurrentCandidate, {Channel: &biz.Channel{Channel: &ent.Channel{ID: 2}}}}
	p := &PersistentOutboundTransformer{state: state}
	_, err := p.prepareAXOHistory(context.Background(), &llm.Request{})
	var responseError *llm.ResponseError
	require.True(t, errors.As(err, &responseError))
	require.Equal(t, 400, responseError.StatusCode)
	require.Equal(t, "history_compatibility_error", responseError.Detail.Code)
	require.False(t, p.CanRetry(err))
	require.False(t, p.HasMoreChannels())
}
