package claude

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/looplj/axonhub/internal/egress"
	"github.com/looplj/axonhub/internal/ingress/omp"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type toolReplySender struct {
	request *egress.Request
	stream  bool
}

func (s *toolReplySender) Send(_ context.Context, request *egress.Request) (*http.Response, error) {
	s.request = request
	contentType := "application/json"
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"tool_use","id":"toolu_new","name":"Read","input":{"file_path":"returned"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
	if s.stream {
		contentType = "text/event-stream"
		body = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_new\",\"name\":\"Read\",\"input\":{}}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"file_\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"path\\\":\\\"returned\\\"}\"}}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}
func (*toolReplySender) CloseIdleConnections()   {}
func (*toolReplySender) Stats() egress.PoolStats { return egress.PoolStats{} }

func TestOMPResponsesClaudeGateToolSwitch(t *testing.T) {
	for _, gate := range []string{"any", "ag", "basic"} {
		for _, client := range []string{"omp-on", "omp-off", "ordinary"} {
			for _, mode := range []string{"json", "stream", "fold"} {
				if gate == "basic" && mode == "fold" {
					continue // Only Any/AG force upstream streaming for a non-stream client.
				}
				t.Run(fmt.Sprintf("%s/%s/%s", gate, client, mode), func(t *testing.T) {
					ctx := context.Background()
					if client != "ordinary" {
						ctx = omp.WithToolNameState(ctx)
						omp.ToolNamesFromContext(ctx).SetAttempt(client == "omp-on", false, nil)
					}
					input := fmt.Sprintf(`{"model":"m","stream":%t,"tools":[{"type":"function","name":"read","parameters":{"type":"object"}},{"type":"function","name":"Write","parameters":{"type":"object"}}],"input":[{"type":"function_call","call_id":"toolu_old","name":"read","arguments":"{\"path\":\"old\"}"},{"type":"function_call_output","call_id":"toolu_old","output":"done"}]}`, mode == "stream")
					provider, err := anthropic.NewOutboundTransformer("https://upstream.invalid", "synthetic-key")
					require.NoError(t, err)
					sender := &toolReplySender{stream: mode != "json"}
					transport, err := New(Options{Profile: &Profile{HeaderOrder: []egress.Header{{Name: "x-api-key"}, {Name: "host"}, {Name: "content-length"}}}, Seed: &Seed{raw: bytes.Repeat([]byte{0x2a}, 32)}, Namespace: "synthetic", Gate: gate, Auth: "x-api-key", Sender: sender})
					require.NoError(t, err)
					defer transport.Close()
					httpClient := httpclient.NewHttpClientWithClient(&http.Client{Transport: transport})
					p := pipeline.NewFactory(httpClient).Pipeline(responses.NewInboundTransformer(), provider)
					result, err := p.Process(ctx, &httpclient.Request{Method: http.MethodPost, URL: "/v1/responses", Headers: http.Header{"Content-Type": {"application/json"}}, ContentType: "application/json", Body: []byte(input), APIFormat: llm.APIFormatOpenAIResponse.String()})
					require.NoError(t, err)
					on := gate != "basic" && client != "omp-off"
					wantRequest, wantResponse, wantArg := "read", "Read", "file_path"
					if on {
						wantRequest, wantResponse, wantArg = "Read", "read", "path"
					}
					require.Equal(t, wantRequest, gjson.GetBytes(sender.request.Body, "tools.0.name").String())
					require.Equal(t, "Write", gjson.GetBytes(sender.request.Body, "tools.1.name").String())
					require.Equal(t, wantRequest, gjson.GetBytes(sender.request.Body, "messages.0.content.0.name").String())
					require.True(t, gjson.GetBytes(sender.request.Body, "metadata.user_id").Exists(), "tool switch must not disable identity")
					if gate != "basic" {
						require.Contains(t, string(sender.request.Body), identityText)
						require.True(t, gjson.GetBytes(sender.request.Body, "stream").Bool(), "tool switch must not disable forced streaming")
					}
					if !result.Stream {
						item := gjson.GetBytes(result.Response.Body, "output.0")
						require.Equal(t, "function_call", item.Get("type").String())
						require.Equal(t, wantResponse, item.Get("name").String())
						require.Equal(t, "returned", gjson.Get(item.Get("arguments").String(), wantArg).String())
						return
					}
					defer result.EventStream.Close()
					var name, arguments string
					for result.EventStream.Next() {
						event := result.EventStream.Current()
						value := gjson.ParseBytes(event.Data)
						if event.Type == "response.output_item.added" {
							name = value.Get("item.name").String()
						}
						if event.Type == "response.function_call_arguments.delta" {
							arguments += value.Get("delta").String()
						}
					}
					require.NoError(t, result.EventStream.Err())
					require.Equal(t, wantResponse, name)
					require.Equal(t, "returned", gjson.Get(arguments, wantArg).String())
				})
			}
		}
	}
}

func TestOMPGateOffKeepsFillerAndAGBillingAdaptation(t *testing.T) {
	for _, gate := range []string{"any", "ag"} {
		body, err := parseObject([]byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: original"}],"messages":[]}`))
		require.NoError(t, err)
		transport := &transport{gate: gate}
		require.Empty(t, transport.gateRequest(body, false))
		encoded, err := marshalJSON(body, false, false, false)
		require.NoError(t, err)
		if gate == "any" {
			require.Equal(t, 6, len(gjson.GetBytes(encoded, "tools").Array()))
			require.Equal(t, "none", gjson.GetBytes(encoded, "tool_choice.type").String())
		} else {
			require.NotContains(t, string(encoded), billingPrefix)
		}
	}
}
