package orchestrator

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ingress/omp"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAXOToolNamesCandidateHTTPBoundary(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "axo.json"), []byte(`{"version":1,"next_account_id":1,"accounts":{},"api_key_profiles":{"1":"omp"}}`), 0600))
	require.NoError(t, axo.Initialize(filepath.Join(root, "egress")))
	t.Cleanup(axo.Shutdown)
	const input = `{"model":"client","max_tokens":64,"tools":[{"name":"read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},{"name":"Write","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_old","name":"read","input":{"path":"old"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_old","content":"done"}]}]}`
	for _, tc := range []struct {
		name string
		profile bool
		flags []bool
		passthrough bool
		upstream llm.APIFormat
	}{
		{"off-pass-through", true, []bool{false}, true, llm.APIFormatAnthropicMessage},
		{"on-pass-through", true, []bool{true}, true, llm.APIFormatAnthropicMessage},
		{"off-generated-response-nil-settings", true, []bool{false}, false, llm.APIFormatAnthropicMessage},
		{"on-generated-response", true, []bool{true}, false, llm.APIFormatAnthropicMessage},
		{"messages-to-responses", true, []bool{true}, false, llm.APIFormatOpenAIResponse},
		{"non-omp", false, []bool{true}, false, llm.APIFormatAnthropicMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := gin.New()
			router.Use(func(c *gin.Context) {
				if tc.profile { c.Set("client_profile", "omp") }
				c.Next()
			})
			router.Use(omp.Middleware(omp.Options{Salt: []byte(strings.Repeat("ab", 32)), AnyKeys: func() []string { return nil }}))
			router.POST("/v1/messages", func(c *gin.Context) {
				ctx := c.Request.Context()
				body, err := io.ReadAll(c.Request.Body)
				require.NoError(t, err)
				raw := &httpclient.Request{Body: body, ContentType: "application/json", Headers: c.Request.Header.Clone(), APIFormat: llm.APIFormatAnthropicMessage.String()}
				state := &PersistenceState{OriginalModel: "client"}
				if tc.profile {
					state.APIKey = &ent.APIKey{ID: 1}
					original := *raw
					original.Body = bytes.Clone(raw.Body)
					original.Headers = raw.Headers.Clone()
					state.AXOOriginalRaw = &original
				}
				clientTransformer := anthropic.NewInboundTransformer()
				inbound := &PersistentInboundTransformer{wrapped: clientTransformer, state: state}
				source, err := inbound.TransformRequest(ctx, raw)
				require.NoError(t, err)
				for i, enabled := range tc.flags {
					var provider transformer.Outbound
					if tc.upstream == llm.APIFormatOpenAIResponse {
						provider, err = responses.NewOutboundTransformer("http://127.0.0.1:1/v1", "local-only")
					} else {
						provider, err = anthropic.NewOutboundTransformer("http://127.0.0.1:1/v1", "local-only")
					}
					require.NoError(t, err)
					// An unconfigured candidate with nil Settings is a real off
					// retry target, not a special getter-only fixture.
					var settings *objects.ChannelSettings
					if enabled {
						settings = &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{OMPToolNameRewrite: true}}}
					}
					if tc.passthrough {
						if settings == nil { settings = &objects.ChannelSettings{} }
						settings.PassThroughBody = &tc.passthrough
					}
					state.ChannelModelsCandidates = append(state.ChannelModelsCandidates, &ChannelModelsCandidate{
						Channel: &biz.Channel{Channel: &ent.Channel{ID: i+1, Name: "candidate", Settings: settings}, Outbound: provider},
						APIFormat: tc.upstream.String(), Models: []biz.ChannelModelEntry{{RequestModel: "client", ActualModel: "upstream"}},
					})
				}
				outbound := &PersistentOutboundTransformer{state: state}
				for i, enabled := range tc.flags {
					state.CurrentCandidateIndex = i
					request, err := outbound.TransformRequest(ctx, source)
					require.NoError(t, err)
					request, err = applyPassThroughRequestBody(outbound, nil).OnOutboundRawRequest(ctx, request)
					require.NoError(t, err)
					want := "read"
					if enabled && tc.profile { want = "Read" }
					require.Equal(t, want, gjson.GetBytes(request.Body, "tools.0.name").String())
					if tc.upstream == llm.APIFormatAnthropicMessage {
						require.Equal(t, want, gjson.GetBytes(request.Body, "messages.0.content.0.name").String())
					}
					require.Equal(t, "Write", gjson.GetBytes(request.Body, "tools.1.name").String())
					require.Equal(t, "read", gjson.GetBytes(raw.Body, "tools.0.name").String(), "retry source changed")
					if i != len(tc.flags)-1 { continue }
					providerJSON := `{"id":"msg_1","type":"message","role":"assistant","model":"upstream","content":[{"type":"tool_use","id":"toolu_new","name":"Read","input":{"file_path":"new"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
					if tc.upstream == llm.APIFormatOpenAIResponse {
						providerJSON = `{"id":"resp_1","object":"response","status":"completed","model":"upstream","output":[{"type":"function_call","id":"fc_new","call_id":"toolu_new","name":"Read","arguments":"{\"file_path\":\"new\"}","status":"completed"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
					}
					providerResponse := &httpclient.Response{StatusCode: 200, Body: []byte(providerJSON), Headers: http.Header{"Content-Type": {"application/json"}}}
					_, err = captureRawProviderResponse(outbound, nil).OnOutboundRawResponse(ctx, providerResponse)
					require.NoError(t, err)
					neutral, err := outbound.TransformResponse(ctx, providerResponse)
					require.NoError(t, err)
					client, err := clientTransformer.TransformResponse(ctx, neutral)
					require.NoError(t, err)
					client, err = applyPassThroughResponse(outbound, nil).OnInboundRawResponse(ctx, client)
					require.NoError(t, err)
					c.Data(200, "application/json", client.Body)
				}
			})
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(input))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(response, request)
			require.Equal(t, 200, response.Code)
			enabled := tc.profile && tc.flags[len(tc.flags)-1]
			if enabled {
				require.Equal(t, "read", gjson.GetBytes(response.Body.Bytes(), "content.0.name").String())
				require.Equal(t, "new", gjson.GetBytes(response.Body.Bytes(), "content.0.input.path").String())
			} else {
				require.Equal(t, "Read", gjson.GetBytes(response.Body.Bytes(), "content.0.name").String())
				require.Equal(t, "new", gjson.GetBytes(response.Body.Bytes(), "content.0.input.file_path").String())
			}
		})
	}
}
