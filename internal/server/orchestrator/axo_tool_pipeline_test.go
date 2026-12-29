package orchestrator

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ingress/omp"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAXOToolNamesRealRetryAndClientSSE(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "axo.json"), []byte(`{"version":1,"next_account_id":1,"accounts":{},"api_key_profiles":{"1":"omp"}}`), 0600))
	require.NoError(t, axo.Initialize(filepath.Join(root, "egress")))
	t.Cleanup(axo.Shutdown)
	const body = `{"model":"client","max_tokens":64,"stream":true,"tools":[{"name":"read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}],"messages":[{"role":"user","content":"read a file"}]}`
	const upstreamStream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_final\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"upstream\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_final\",\"name\":\"Read\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"file_path\\\":\\\"final\\\"}\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	const responsesStream = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_final\",\"object\":\"response\",\"created_at\":1,\"model\":\"upstream\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_final\",\"type\":\"function_call\",\"call_id\":\"toolu_final\",\"name\":\"Read\",\"arguments\":\"\",\"status\":\"in_progress\"}}\n\n" +
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":0,\"item_id\":\"fc_final\",\"delta\":\"{\\\"file_path\\\":\\\"final\\\"}\"}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"fc_final\",\"type\":\"function_call\",\"call_id\":\"toolu_final\",\"name\":\"Read\",\"arguments\":\"{\\\"file_path\\\":\\\"final\\\"}\",\"status\":\"completed\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_final\",\"object\":\"response\",\"created_at\":1,\"model\":\"upstream\",\"status\":\"completed\",\"output\":[{\"id\":\"fc_final\",\"type\":\"function_call\",\"call_id\":\"toolu_final\",\"name\":\"Read\",\"arguments\":\"{\\\"file_path\\\":\\\"final\\\"}\",\"status\":\"completed\"}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n"
	for _, tc := range []struct {
		name, route            string
		switchToOff, responses bool
	}{
		{"on-client-sse", "/v1/messages", false, false},
		{"same-retry-then-off-client-sse", "/v1/messages", true, false},
		{"messages-to-responses-client-sse", "/v1/messages", false, true},
		{"alias-client-sse", "/anthropic/v1/messages", false, false},
		{"alias-retry-then-off-client-sse", "/anthropic/v1/messages", true, false},
	} {
		switchToOff := tc.switchToOff
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var observed []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				mu.Lock()
				observed = append(observed, gjson.GetBytes(raw, "tools.0.name").String())
				mu.Unlock()
				if switchToOff && strings.HasPrefix(r.URL.Path, "/first") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(503)
					_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"first candidate failed"}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				stream := upstreamStream
				if tc.responses {
					stream = responsesStream
				}
				_, _ = io.WriteString(w, stream)
			}))
			defer upstream.Close()
			router := gin.New()
			router.Use(func(c *gin.Context) { c.Set("client_profile", "omp"); c.Next() })
			router.Use(omp.Middleware(omp.Options{Salt: []byte(strings.Repeat("ab", 32)), AnyKeys: func() []string { return nil }}))
			router.POST(tc.route, func(c *gin.Context) {
				rawBody, err := io.ReadAll(c.Request.Body)
				require.NoError(t, err)
				raw := &httpclient.Request{Method: http.MethodPost, URL: c.Request.URL.String(), ContentType: "application/json", Headers: c.Request.Header.Clone(), Body: rawBody, APIFormat: llm.APIFormatAnthropicMessage.String()}
				original := *raw
				original.Body = bytes.Clone(raw.Body)
				original.Headers = raw.Headers.Clone()
				state := &PersistenceState{APIKey: &ent.APIKey{ID: 1}, OriginalModel: "client", AXOOriginalRaw: &original}
				flags := []bool{true}
				if switchToOff {
					flags = append(flags, false)
				}
				for i, enabled := range flags {
					path := "/first"
					if i > 0 {
						path = "/second"
					}
					channel := &biz.Channel{Channel: &ent.Channel{ID: i + 1, Name: path, Settings: &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{OMPToolNameRewrite: enabled}}}}}
					apiFormat := llm.APIFormatAnthropicMessage.String()
					if tc.responses {
						channel.Outbound, err = responses.NewOutboundTransformer(upstream.URL+path, "local-only")
						apiFormat = llm.APIFormatOpenAIResponse.String()
					} else {
						channel.Outbound, err = anthropic.NewOutboundTransformer(upstream.URL+path, "local-only")
					}
					require.NoError(t, err)
					state.ChannelModelsCandidates = append(state.ChannelModelsCandidates, &ChannelModelsCandidate{
						Channel: channel,
						Models:  []biz.ChannelModelEntry{{RequestModel: "client", ActualModel: "upstream", Source: "direct"}}, APIFormat: apiFormat,
					})
				}
				inbound, outbound := NewPersistentTransformers(state, anthropic.NewInboundTransformer())
				p := pipeline.NewFactory(httpclient.NewHttpClient()).Pipeline(inbound, outbound, pipeline.WithRetry(1, 1, 0), pipeline.WithMiddlewares(applyPassThroughRequestBody(outbound, nil)))
				result, err := p.Process(c.Request.Context(), raw)
				require.NoError(t, err)
				defer result.EventStream.Close()
				c.Header("Content-Type", "text/event-stream")
				for result.EventStream.Next() {
					event := result.EventStream.Current()
					c.SSEvent(event.Type, event.Data)
					c.Writer.Flush()
				}
				require.NoError(t, result.EventStream.Err())
				require.Equal(t, "read", gjson.GetBytes(original.Body, "tools.0.name").String())
			})
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, tc.route, strings.NewReader(body)).WithContext(context.Background())
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(response, request)
			require.Equal(t, 200, response.Code)
			var name, arguments string
			for _, line := range strings.Split(response.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				event := gjson.Parse(strings.TrimSpace(line[5:]))
				if event.Get("type").String() == "content_block_start" {
					name = event.Get("content_block.name").String()
				}
				arguments += event.Get("delta.partial_json").String()
			}
			mu.Lock()
			defer mu.Unlock()
			if switchToOff {
				require.Equal(t, []string{"Read", "Read", "read"}, observed)
				require.Equal(t, "Read", name)
				require.Equal(t, "final", gjson.Get(arguments, "file_path").String())
			} else {
				require.Equal(t, []string{"Read"}, observed)
				require.Equal(t, "read", name)
				require.Equal(t, "final", gjson.Get(arguments, "path").String())
			}
		})
	}
}
