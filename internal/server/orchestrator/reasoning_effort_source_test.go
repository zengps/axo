package orchestrator

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func TestReasoningEffortSourceOverrides(t *testing.T) {
	chat := llm.APIFormatOpenAIChatCompletion
	responses := llm.APIFormatOpenAIResponse
	messages := llm.APIFormatAnthropicMessage
	gemini := llm.APIFormatGeminiContents
	fixed := biz.ReasoningEffortFixed
	passthrough := biz.ReasoningEffortPassthrough
	const chatBody = `{"model":"alias","reasoning_effort":"high"}`
	const responsesBody = `{"model":"alias","reasoning":{"effort":"high"}}`

	for _, test := range []struct {
		name, model, body, ops, wantEffort string
		format                            llm.APIFormat
		pass                              bool
		wantSource                        biz.ReasoningEffortSource
	}{
		{"equal but transformed", "gpt-5", chatBody, "", "high", chat, false, ""},
		{"raw copy", "gpt-5", chatBody, "", "high", chat, true, passthrough},
		{"legacy scalar overrides identical copied value", "gpt-5", chatBody, `{"reasoning_effort":"high"}`, "high", chat, true, fixed},
		{"final unconditional wins", "gpt-5", chatBody, `[{"op":"set","path":"reasoning_effort","value":"medium","condition":"true"},{"op":"set","path":"reasoning_effort","value":"low"}]`, "low", chat, false, fixed},
		{"later conditional assignment of same value", "gpt-5", chatBody, `[{"op":"set","path":"reasoning_effort","value":"low"},{"op":"set","path":"reasoning_effort","value":"low","condition":"{{if eq .Model \"gpt-5\"}}true{{end}}"}]`, "low", chat, true, ""},
		{"later condition skipped for selected model", "gpt-5", chatBody, `[{"op":"set","path":"reasoning_effort","value":"low"},{"op":"set","path":"reasoning_effort","value":"max","condition":"{{if eq .Model \"other\"}}true{{end}}"}]`, "low", chat, true, fixed},
		{"later template", "gpt-5", chatBody, `[{"op":"set","path":"reasoning_effort","value":"high"},{"op":"set","path":"reasoning_effort","value":"{{.ReasoningEffort}}"}]`, "high", chat, true, ""},
		{"set_if_absent does not replace client value", "gpt-5", chatBody, `[{"op":"set_if_absent","path":"reasoning_effort","value":"low"}]`, "high", chat, true, passthrough},
		{"set_if_absent supplies default", "gpt-5", `{"model":"alias"}`, `[{"op":"set_if_absent","path":"reasoning_effort","value":"low"}]`, "low", chat, true, ""},
		{"copy reads effort but doesn't replace it", "gpt-5", chatBody, `[{"op":"copy","from":"reasoning_effort","to":"label"}]`, "high", chat, true, passthrough},
		{"copy replaces effort with same value", "gpt-5", `{"model":"alias","reasoning_effort":"high","label":"high"}`, `[{"op":"copy","from":"label","to":"reasoning_effort"}]`, "high", chat, true, ""},
		{"wrong protocol field", "gpt-5", responsesBody, `{"reasoning_effort":"max"}`, "high", responses, true, passthrough},
		{"responses nested set", "gpt-5", responsesBody, `{"reasoning.effort":"low"}`, "low", responses, false, fixed},
		{"responses ultra", "gpt-6.3-astra", responsesBody, `{"reasoning.effort":"ultra"}`, "ultra", responses, false, fixed},
		{"mixed channel 6.3", "gpt-6.3-astra", `{"model":"gpt-6.3-astra"}`, `[{"op":"set","path":"reasoning_effort","value":"ultra","condition":"{{eq .Model \"gpt-6.3-astra\"}}"}]`, "ultra", chat, false, fixed},
		{"mixed channel 6.2", "gpt-6.2-sol", `{"model":"gpt-6.2-sol"}`, `[{"op":"set","path":"reasoning.effort","value":"xhigh"},{"op":"set","path":"reasoning.effort","value":"max","condition":"{{eq .Model \"gpt-6.3-astra\"}}"}]`, "xhigh", responses, false, fixed},
		{"messages do not inherit OpenAI ultra", "claude", `{}`, `{"output_config.effort":"ultra"}`, "ultra", messages, false, ""},
		{"responses overwritten by parent", "gpt-5", responsesBody, `[{"op":"set","path":"reasoning.effort","value":"high"},{"op":"set","path":"reasoning","value":"{\"effort\":\"high\"}"}]`, "high", responses, true, ""},
		{"messages adaptive", "claude-sonnet-4-6", `{"thinking":{"type":"adaptive"}}`, `{"output_config.effort":"low"}`, "low", messages, false, fixed},
		{"messages disabled", "claude-sonnet-4-6", `{"thinking":{"type":"disabled"}}`, `{"output_config.effort":"low"}`, "low", messages, false, ""},
		{"messages budget controls thinking", "claude-sonnet-4-6", `{"thinking":{"type":"enabled","budget_tokens":1024}}`, `{"output_config.effort":"low"}`, "low", messages, false, ""},
		{"native Gemini 3", "gemini-3.1-pro-preview", `{}`, `{"generationConfig.thinkingConfig.thinkingLevel":"high"}`, "high", gemini, false, fixed},
		{"Gemini conflicting budget", "gemini-3.1-pro-preview", `{"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`, `{"generationConfig.thinkingConfig.thinkingLevel":"high"}`, "high", gemini, false, ""},
		{"unrecognized literal", "gpt-5", chatBody, `{"reasoning_effort":"bogus"}`, "bogus", chat, true, ""},
		{"delete removes effort", "gpt-5", chatBody, `[{"op":"delete","path":"reasoning_effort"}]`, "", chat, true, ""},
		{"duplicate effort cannot prove direct copy", "gpt-5", `{"model":"alias","reasoning_effort":"high","reasoning_effort":"low"}`, "", "high", chat, true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{
				OverrideParameters: test.ops, PassThroughBody: &test.pass,
			}}}
			state := &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{Channel: ch},
				LlmRequest: &llm.Request{
					Model: test.model, APIFormat: test.format, ReasoningEffort: "high",
					RawRequest: &httpclient.Request{Body: []byte(test.body), APIFormat: test.format.String()},
				},
			}
			out := &PersistentOutboundTransformer{state: state}
			raw := &httpclient.Request{Body: []byte(test.body), APIFormat: test.format.String()}
			ctx := context.Background()
			raw, err := applyPassThroughRequestBody(out, nil).OnOutboundRawRequest(ctx, raw)
			require.NoError(t, err)
			raw, err = applyOverrideRequestBody(out).OnOutboundRawRequest(ctx, raw)
			require.NoError(t, err)
			require.Equal(t, test.wantEffort, gjson.GetBytes(raw.Body, biz.OutboundReasoningEffortPath(test.format, raw)).String())
			require.Equal(t, test.wantSource, state.reasoningEffortSource.sourceFor(raw, test.format, test.model))
			if test.wantSource != "" {
				// Model a finalizer removing the effort after override middleware.
				path := biz.OutboundReasoningEffortPath(test.format, raw)
				raw.Body, err = sjson.DeleteBytes(raw.Body, path)
				require.NoError(t, err)
				require.Empty(t, state.reasoningEffortSource.sourceFor(raw, test.format, test.model))
			}
		})
	}
}

func TestReasoningEffortSourcePersistsPerRetry(t *testing.T) {
	var mu sync.Mutex
	var upstreamEfforts []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		upstreamEfforts = append(upstreamEfforts, gjson.GetBytes(body, "reasoning_effort").String())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/first/") || strings.HasPrefix(r.URL.Path, "/second/") {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"retry local fixture","type":"server_error"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"chatcmpl-local","object":"chat.completion","created":1,"model":"gpt-5","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(upstream.Close)

	db := enttest.NewEntClient(t, "sqlite3", "file:reasoning_effort_per_retry?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: db})
	require.NoError(t, system.SetStoragePolicy(ctx, &biz.StoragePolicy{StoreRequestBody: false, StoreResponseBody: false}))
	requests := biz.NewRequestService(db, system.CacheConfig, system, nil, nil, biz.NewLiveStreamRegistry())
	state := &PersistenceState{
		RequestService: requests, SystemService: system, OriginalModel: "client-model",
		Request: db.Request.Create().SetModelID("client-model").SetRequestBody([]byte(`{}`)).
			SetStatus(request.StatusProcessing).SaveX(ctx),
	}
	format := llm.APIFormatOpenAIChatCompletion
	for _, fixture := range []struct {
		name     string
		settings *objects.ChannelSettings
	}{
		{"first", &objects.ChannelSettings{
			PassThroughBody: lo.ToPtr(true),
			BodyOverrideOperations: []objects.OverrideOperation{
				{Op: objects.OverrideOpSet, Path: "reasoning_effort", Value: "high"},
			},
		}},
		{"second", &objects.ChannelSettings{
			PassThroughBody: lo.ToPtr(true), OverrideParameters: `{"reasoning_effort":"max"}`,
			BodyOverrideOperations: []objects.OverrideOperation{}, // explicit [] suppresses legacy overrides
		}},
		{"third", &objects.ChannelSettings{
			PassThroughBody: lo.ToPtr(false),
			TransformOptions: objects.TransformOptions{
				ReasoningEffortMapping: []llm.ReasoningEffortMapping{{From: "high", To: "max"}},
			},
		}},
	} {
		baseURL := upstream.URL + "/" + fixture.name
		entity := db.Channel.Create().SetName(fixture.name).SetType(channel.TypeOpenai).
			SetStatus(channel.StatusEnabled).SetBaseURL(baseURL).SetDefaultTestModel("gpt-5").
			SetSupportedModels([]string{"gpt-5"}).SetCredentials(objects.ChannelCredentials{APIKey: "local"}).SaveX(ctx)
		entity.Settings = fixture.settings
		transformer, err := openai.NewOutboundTransformer(baseURL, "local")
		require.NoError(t, err)
		state.ChannelModelsCandidates = append(state.ChannelModelsCandidates, &ChannelModelsCandidate{
			Channel: &biz.Channel{Channel: entity, Outbound: transformer}, APIFormat: format.String(),
			Models: []biz.ChannelModelEntry{{RequestModel: "client-model", ActualModel: "gpt-5"}},
		})
	}

	inbound, outbound := NewPersistentTransformers(state, openai.NewInboundTransformer())
	httpClient := httpclient.NewHttpClientWithProxy(&httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled})
	p := pipeline.NewFactory(httpClient).Pipeline(inbound, outbound,
		pipeline.WithRetry(2, 0, 0),
		pipeline.WithMiddlewares(applyPassThroughRequestBody(outbound, nil), applyOverrideRequestBody(outbound),
			finalizeTransportRequest(outbound), persistRequestExecution(outbound)))
	_, err := p.Process(ctx, &httpclient.Request{
		Method: http.MethodPost, APIFormat: format.String(), ContentType: "application/json",
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body: []byte(`{"model":"client-model","reasoning_effort":"high","messages":[{"role":"user","content":"local fixture"}]}`),
	})
	require.NoError(t, err)
	mu.Lock()
	observed := upstreamEfforts
	mu.Unlock()
	require.Equal(t, []string{"high", "high", "max"}, observed)

	attempts := db.RequestExecution.Query().Where(requestexecution.RequestID(state.Request.ID)).Order(ent.Asc(requestexecution.FieldID)).AllX(ctx)
	require.Len(t, attempts, 3)
	require.Equal(t, lo.ToPtr("fixed"), attempts[0].ReasoningEffortSource)
	require.Equal(t, lo.ToPtr("passthrough"), attempts[1].ReasoningEffortSource)
	require.Nil(t, attempts[2].ReasoningEffortSource)
	require.Equal(t, lo.ToPtr("max"), attempts[2].ReasoningEffort)
	for _, attempt := range attempts {
		require.JSONEq(t, "{}", string(attempt.RequestBody))
		require.JSONEq(t, "{}", string(attempt.RequestHeaders))
	}
}
