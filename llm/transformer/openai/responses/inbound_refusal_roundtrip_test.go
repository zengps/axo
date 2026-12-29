package responses_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

type refusalClient struct {
	name string
	in   transformer.Inbound
}

var refusalClients = []refusalClient{
	{"responses", responses.NewInboundTransformer()}, {"messages", anthropic.NewInboundTransformer()},
	{"gemini", gemini.NewInboundTransformer()}, {"chat", openai.NewInboundTransformer()},
}

func (c refusalClient) request(stream bool) *httpclient.Request {
	req := &httpclient.Request{Method: http.MethodPost, Headers: http.Header{"Content-Type": {"application/json"}}}
	switch c.name {
	case "responses":
		req.Path = "/v1/responses"
		req.Body = fmt.Appendf(nil, `{"model":"fixture","input":"example","stream":%t}`, stream)
	case "messages", "chat":
		req.Path = "/v1/messages"
		if c.name == "chat" {
			req.Path = "/v1/chat/completions"
		}
		req.Body = fmt.Appendf(nil, `{"model":"fixture","messages":[{"role":"user","content":"example"}],"max_tokens":64,"stream":%t}`, stream)
	case "gemini":
		req.Path = "/v1beta/models/fixture:generateContent"
		if stream {
			req.Path = "/v1beta/models/fixture:streamGenerateContent"
		}
		req.Body = []byte(`{"contents":[{"role":"user","parts":[{"text":"example"}]}]}`)
	}
	req.URL = req.Path
	return req
}

// Only the remote executor is synthetic. Run the actual pre-output checks,
// Responses decoder and client serializer; a second dispatch fails the test.
func (c refusalClient) process(t *testing.T, body *httpclient.Response, events ...*httpclient.StreamEvent) (*pipeline.Result, error) {
	t.Helper()
	up, err := responses.NewOutboundTransformer("https://example.invalid", "fixture")
	require.NoError(t, err)
	exec := pipeline.NewMockExecutor(t)
	if body != nil {
		exec.EXPECT().Do(mock.Anything, mock.Anything).Return(body, nil).Once()
	} else {
		exec.EXPECT().DoStream(mock.Anything, mock.Anything).Return(streams.SliceStream(events), nil).Once()
	}
	p := pipeline.NewFactory(exec).Pipeline(c.in, up, pipeline.WithEmptyResponseDetection(), pipeline.WithErrorInterception())
	return p.Process(t.Context(), c.request(body == nil))
}

const refusalText = " 不能\n这样做。 "

func responseFixture(text string) (item, body string) {
	content := fmt.Sprintf(`{"type":"refusal","refusal":%q}`, refusalText)
	if text != "" {
		content = fmt.Sprintf(`{"type":"output_text","text":%q,"annotations":[]},`, text) + content
	}
	item = `{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[` + content + `]}`
	body = `{"id":"resp_1","object":"response","model":"fixture","status":"completed","output":[` + item + `]}`
	return item, body
}

func wireEvent(data string) *httpclient.StreamEvent {
	return &httpclient.StreamEvent{Type: gjson.Get(data, "type").String(), Data: []byte(data)}
}

func refusalStreamFixture(text string) []*httpclient.StreamEvent {
	item, body := responseFixture(text)
	events := []*httpclient.StreamEvent{
		wireEvent(`{"type":"response.created","response":{"id":"resp_1","model":"fixture","status":"in_progress","output":[]}}`),
		wireEvent(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}`),
	}
	refusalIndex := 0
	if text != "" {
		events = append(events, wireEvent(fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":%q}`, text)))
		refusalIndex++
	}
	partEvent := func(fields string) *httpclient.StreamEvent {
		return wireEvent(fmt.Sprintf(`{"item_id":"msg_1","output_index":0,"content_index":%d,%s}`, refusalIndex, fields))
	}
	return append(events,
		partEvent(`"type":"response.content_part.added","part":{"type":"refusal","refusal":""}`),
		partEvent(`"type":"response.refusal.delta","delta":" 不"`),
		partEvent(`"type":"response.refusal.delta","delta":"能\n"`),
		// The last suffix arrives only in .done. The same completed text also
		// occurs in the part, item and response snapshots; none is another delta.
		partEvent(fmt.Sprintf(`"type":"response.refusal.done","refusal":%q`, refusalText)),
		partEvent(fmt.Sprintf(`"type":"response.refusal.done","refusal":%q`, refusalText)),
		partEvent(fmt.Sprintf(`"type":"response.content_part.done","part":{"type":"refusal","refusal":%q}`, refusalText)),
		wireEvent(`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`),
		wireEvent(`{"type":"response.completed","response":`+body+`}`),
		&httpclient.StreamEvent{Data: []byte("[DONE]")},
	)
}

func (c refusalClient) assertBody(t *testing.T, body []byte, text string) {
	t.Helper()
	require.True(t, gjson.ValidBytes(body))
	require.False(t, gjson.GetBytes(body, "error").Exists())
	var visible strings.Builder
	switch c.name {
	case "responses":
		require.Equal(t, "completed", gjson.GetBytes(body, "status").String())
		parts := gjson.GetBytes(body, "output.0.content").Array()
		refusals := 0
		for _, part := range parts {
			if part.Get("type").String() == "refusal" {
				require.False(t, part.Get("text").Exists())
				require.False(t, part.Get("annotations").Exists())
				require.Equal(t, refusalText, part.Get("refusal").String())
				visible.WriteString(part.Get("refusal").String())
				refusals++
			} else {
				require.Equal(t, "output_text", part.Get("type").String())
				visible.WriteString(part.Get("text").String())
			}
		}
		require.Equal(t, 1, refusals)
	case "messages":
		require.Equal(t, "end_turn", gjson.GetBytes(body, "stop_reason").String())
		for _, part := range gjson.GetBytes(body, "content").Array() {
			require.Equal(t, "text", part.Get("type").String())
			visible.WriteString(part.Get("text").String())
		}
	case "gemini":
		require.Equal(t, "STOP", gjson.GetBytes(body, "candidates.0.finishReason").String())
		require.False(t, gjson.GetBytes(body, "promptFeedback.blockReason").Exists())
		for _, part := range gjson.GetBytes(body, "candidates.0.content.parts").Array() {
			require.False(t, part.Get("thought").Bool())
			visible.WriteString(part.Get("text").String())
		}
	case "chat":
		require.Equal(t, "stop", gjson.GetBytes(body, "choices.0.finish_reason").String())
		require.Equal(t, text, gjson.GetBytes(body, "choices.0.message.content").String())
		require.Equal(t, refusalText, gjson.GetBytes(body, "choices.0.message.refusal").String())
		visible.WriteString(gjson.GetBytes(body, "choices.0.message.content").String())
		visible.WriteString(gjson.GetBytes(body, "choices.0.message.refusal").String())
	}
	require.Equal(t, text+refusalText, visible.String())
}

// Inspect only incremental fields for display. Done/snapshot events are
// separately checked, never concatenated as though they were new text.
func (c refusalClient) display(events []*httpclient.StreamEvent) (text string, terminals int) {
	var visible strings.Builder
	for _, event := range events {
		data := gjson.ParseBytes(event.Data)
		switch c.name {
		case "responses":
			switch data.Get("type").String() {
			case "response.output_text.delta", "response.refusal.delta":
				visible.WriteString(data.Get("delta").String())
			case "response.completed":
				terminals++
			}
		case "messages":
			if data.Get("delta.type").String() == "text_delta" {
				visible.WriteString(data.Get("delta.text").String())
			}
			if data.Get("type").String() == "message_stop" {
				terminals++
			}
		case "gemini":
			for _, part := range data.Get("candidates.0.content.parts").Array() {
				visible.WriteString(part.Get("text").String())
			}
			if data.Get("candidates.0.finishReason").String() != "" {
				terminals++
			}
		case "chat":
			visible.WriteString(data.Get("choices.0.delta.content").String())
			visible.WriteString(data.Get("choices.0.delta.refusal").String())
			if data.Get("choices.0.finish_reason").String() != "" {
				terminals++
			}
		}
	}
	return visible.String(), terminals
}

func TestInboundRefusalJSONRoundTrip(t *testing.T) {
	for _, c := range refusalClients {
		for _, text := range []string{"", "ordinary text\n"} {
			t.Run(c.name+"/"+text, func(t *testing.T) {
				_, body := responseFixture(text)
				result, err := c.process(t, &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(body)})
				require.NoError(t, err)
				require.False(t, result.Stream)
				c.assertBody(t, result.Response.Body, text)
			})
		}
	}
}

func TestInboundRefusalStreamRoundTrip(t *testing.T) {
	for _, c := range refusalClients {
		for _, text := range []string{"", "ordinary text\n"} {
			for _, delivery := range []string{"delta-and-done", "done-only", "item-done-only"} {
				t.Run(c.name+"/"+text+"/"+delivery, func(t *testing.T) {
					var upstream []*httpclient.StreamEvent
					for _, event := range refusalStreamFixture(text) {
						if delivery != "delta-and-done" && event.Type == "response.refusal.delta" {
							continue
						}
						if delivery == "item-done-only" && event.Type == "response.refusal.done" {
							continue
						}
						upstream = append(upstream, event)
					}
					result, err := c.process(t, nil, upstream...)
					require.NoError(t, err)
					defer result.EventStream.Close()
					events, err := streams.All(result.EventStream)
					require.NoError(t, err)
					visible, terminals := c.display(events)
					require.Equal(t, text+refusalText, visible)
					require.Equal(t, 1, terminals)
					// The same client events are aggregated for non-stream requests
					// upgraded to a streaming-only provider by the pipeline.
					body, _, err := c.in.AggregateStreamChunks(t.Context(), events)
					require.NoError(t, err)
					c.assertBody(t, body, text)
					if c.name == "responses" {
						assertResponsesRefusalEvents(t, events, text)
					}
				})
			}
		}
	}
}

func assertResponsesRefusalEvents(t *testing.T, events []*httpclient.StreamEvent, text string) {
	t.Helper()
	index := 0
	if text != "" {
		index = 1
	}
	var lifecycle []string
	itemID := ""
	for seq, event := range events {
		data := gjson.ParseBytes(event.Data)
		require.Equal(t, int64(seq), data.Get("sequence_number").Int())
		require.Equal(t, event.Type, data.Get("type").String())
		switch event.Type {
		case "response.refusal.delta", "response.refusal.done":
			require.Equal(t, int64(index), data.Get("content_index").Int())
			require.Equal(t, itemID, data.Get("item_id").String())
			if event.Type == "response.refusal.done" {
				require.Equal(t, refusalText, data.Get("refusal").String())
				lifecycle = append(lifecycle, event.Type)
			}
		case "response.content_part.added", "response.content_part.done":
			if data.Get("part.type").String() == "refusal" {
				require.Equal(t, int64(index), data.Get("content_index").Int())
				require.False(t, data.Get("part.text").Exists())
				require.False(t, data.Get("part.annotations").Exists())
				if event.Type == "response.content_part.added" {
					itemID = data.Get("item_id").String()
					require.NotEmpty(t, itemID)
					require.Equal(t, "", data.Get("part.refusal").String())
				} else {
					require.Equal(t, refusalText, data.Get("part.refusal").String())
				}
				lifecycle = append(lifecycle, event.Type)
			}
		case "response.output_item.done":
			require.Equal(t, refusalText, data.Get(fmt.Sprintf("item.content.%d.refusal", index)).String())
		case "response.completed":
			refusalClients[0].assertBody(t, []byte(data.Get("response").Raw), text)
		}
	}
	require.Equal(t, []string{"response.content_part.added", "response.refusal.done", "response.content_part.done"}, lifecycle)
}

func TestInboundRefusalDoesNotTurnErrorsIntoContent(t *testing.T) {
	for _, c := range refusalClients {
		t.Run(c.name, func(t *testing.T) {
			body := &httpclient.Response{StatusCode: http.StatusForbidden, Body: []byte(`{"error":{"code":"content_policy_violation","message":"fixture denied"}}`)}
			result, err := c.process(t, body)
			require.Nil(t, result)
			var failure *llm.ResponseError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, http.StatusForbidden, failure.StatusCode)
			require.Contains(t, failure.Detail.Message, "fixture denied")
		})
	}
}

func TestInboundRefusalAfterDeliveryKeepsFailure(t *testing.T) {
	for _, c := range refusalClients {
		t.Run(c.name, func(t *testing.T) {
			// Drop the semantic terminal after all refusal fragments. They remain
			// delivered once, but an incomplete source must not become success.
			upstream := refusalStreamFixture("")
			upstream = upstream[:len(upstream)-2]
			result, err := c.process(t, nil, upstream...)
			require.NoError(t, err)
			defer result.EventStream.Close()
			events, err := streams.All(result.EventStream)
			// The intercepted pipeline reports the source error out of band,
			// even when the native encoder would serialize a failure event.
			require.ErrorIs(t, err, llm.ErrStreamIncomplete)
			require.True(t, pipeline.IsUpstreamError(err))
			for _, event := range events {
				require.NotEqual(t, "response.failed", event.Type)
				require.NotEqual(t, "error", event.Type)
			}
			visible, terminals := c.display(events)
			require.Equal(t, refusalText, visible)
			require.Zero(t, terminals)
		})
	}
}

// Outside the gateway interception layer the native Responses encoder must
// still serialize the failure with the already-delivered refusal, exactly once.
func TestInboundRefusalNativeEncoderKeepsFailure(t *testing.T) {
	up, err := responses.NewOutboundTransformer("https://example.invalid", "fixture")
	require.NoError(t, err)
	upstream := refusalStreamFixture("")
	source, err := up.TransformStream(t.Context(), nil, streams.SliceStream(upstream[:len(upstream)-2]))
	require.NoError(t, err)
	client := refusalClient{"responses", responses.NewInboundTransformer()}
	wire, err := client.in.TransformStream(t.Context(), source)
	require.NoError(t, err)
	defer wire.Close()
	events, err := streams.All(wire)
	require.NoError(t, err)
	require.NotEmpty(t, events)
	last := events[len(events)-1]
	require.Equal(t, "response.failed", last.Type)
	require.Equal(t, "failed", gjson.GetBytes(last.Data, "response.status").String())
	require.Equal(t, refusalText, gjson.GetBytes(last.Data, "response.output.0.content.0.refusal").String())
	for _, event := range events[:len(events)-1] {
		require.NotEqual(t, "response.failed", event.Type)
	}
	visible, terminals := client.display(events)
	require.Equal(t, refusalText, visible)
	require.Zero(t, terminals)
	_, _, aggregateErr := client.in.AggregateStreamChunks(t.Context(), events)
	require.Error(t, aggregateErr)
}

func TestInboundRefusalWithTextToolAndFinishInSameChunk(t *testing.T) {
	// Chat already has a native refusal field. Its decoder must not inject the
	// refusal into content as well; the clients consume that field exactly once.
	up, err := openai.NewOutboundTransformer("https://example.invalid", "fixture")
	require.NoError(t, err)
	data := `{"id":"fixture","model":"fixture","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"ordinary text\n","refusal":" 不能\n这样做。 ","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"example\"}"}}]},"finish_reason":"tool_calls"}]}`
	for _, c := range refusalClients {
		t.Run(c.name, func(t *testing.T) {
			normalized, err := up.TransformStream(t.Context(), nil, streams.SliceStream([]*httpclient.StreamEvent{wireEvent(data), {Data: []byte("[DONE]")}}))
			require.NoError(t, err)
			client, err := c.in.TransformStream(t.Context(), normalized)
			require.NoError(t, err)
			defer client.Close()
			events, err := streams.All(client)
			require.NoError(t, err)
			visible, terminals := c.display(events)
			require.Equal(t, "ordinary text\n"+refusalText, visible)
			require.Equal(t, 1, terminals)
			body, _, err := c.in.AggregateStreamChunks(t.Context(), events)
			require.NoError(t, err)
			switch c.name {
			case "responses":
				require.Equal(t, "completed", gjson.GetBytes(body, "status").String())
				require.Equal(t, "lookup", gjson.GetBytes(body, "output.1.name").String())
				require.JSONEq(t, `{"q":"example"}`, gjson.GetBytes(body, "output.1.arguments").String())
			case "messages":
				require.Equal(t, "tool_use", gjson.GetBytes(body, "stop_reason").String())
				require.Equal(t, "lookup", gjson.GetBytes(body, "content.1.name").String())
				require.JSONEq(t, `{"q":"example"}`, gjson.GetBytes(body, "content.1.input").Raw)
			case "gemini":
				require.Equal(t, "STOP", gjson.GetBytes(body, "candidates.0.finishReason").String())
				require.Equal(t, "lookup", gjson.GetBytes(body, "candidates.0.content.parts.1.functionCall.name").String())
				require.JSONEq(t, `{"q":"example"}`, gjson.GetBytes(body, "candidates.0.content.parts.1.functionCall.args").Raw)
			case "chat":
				require.Equal(t, "tool_calls", gjson.GetBytes(body, "choices.0.finish_reason").String())
				require.Equal(t, "lookup", gjson.GetBytes(body, "choices.0.message.tool_calls.0.function.name").String())
				require.JSONEq(t, `{"q":"example"}`, gjson.GetBytes(body, "choices.0.message.tool_calls.0.function.arguments").String())
				require.Equal(t, "ordinary text\n", gjson.GetBytes(body, "choices.0.message.content").String())
				require.Equal(t, refusalText, gjson.GetBytes(body, "choices.0.message.refusal").String())
			}
		})
	}
}

func TestInboundRefusalInterleavedTextParts(t *testing.T) {
	up, err := openai.NewOutboundTransformer("https://example.invalid", "fixture")
	require.NoError(t, err)
	events := []*httpclient.StreamEvent{
		wireEvent(`{"id":"fixture","model":"fixture","choices":[{"index":0,"delta":{"content":"before "}}]}`),
		wireEvent(`{"id":"fixture","model":"fixture","choices":[{"index":0,"delta":{"refusal":"not permitted"}}]}`),
		wireEvent(`{"id":"fixture","model":"fixture","choices":[{"index":0,"delta":{"content":" after"},"finish_reason":"stop"}]}`),
	}
	for _, c := range refusalClients {
		t.Run(c.name, func(t *testing.T) {
			normalized, err := up.TransformStream(t.Context(), nil, streams.SliceStream(events))
			require.NoError(t, err)
			client, err := c.in.TransformStream(t.Context(), normalized)
			require.NoError(t, err)
			defer client.Close()
			output, err := streams.All(client)
			require.NoError(t, err)
			visible, terminals := c.display(output)
			require.Equal(t, "before not permitted after", visible)
			require.Equal(t, 1, terminals)
			if c.name == "responses" {
				body, _, err := c.in.AggregateStreamChunks(t.Context(), output)
				require.NoError(t, err)
				parts := gjson.GetBytes(body, "output.0.content").Array()
				require.Len(t, parts, 3)
				require.Equal(t, "output_text", parts[0].Get("type").String())
				require.Equal(t, "before ", parts[0].Get("text").String())
				require.Equal(t, "refusal", parts[1].Get("type").String())
				require.Equal(t, "not permitted", parts[1].Get("refusal").String())
				require.Equal(t, "output_text", parts[2].Get("type").String())
				require.Equal(t, " after", parts[2].Get("text").String())
			}
		})
	}
}

func TestInboundRefusalJSONKeepsToolAndMultipartText(t *testing.T) {
	up, err := responses.NewOutboundTransformer("https://example.invalid", "fixture")
	require.NoError(t, err)
	item, _ := responseFixture("ordinary text\n")
	body := `{"id":"fixture","model":"fixture","status":"completed","output":[` + item + `,{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"example\"}"}]}`
	normalized, err := up.TransformResponse(t.Context(), &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(body)})
	require.NoError(t, err)
	for _, c := range refusalClients {
		t.Run(c.name, func(t *testing.T) {
			client, err := c.in.TransformResponse(t.Context(), normalized)
			require.NoError(t, err)
			data := gjson.ParseBytes(client.Body)
			switch c.name {
			case "responses":
				require.Equal(t, "lookup", data.Get("output.0.name").String())
				require.Equal(t, "ordinary text\n", data.Get("output.1.content.0.text").String())
				require.Equal(t, refusalText, data.Get("output.1.content.1.refusal").String())
			case "messages":
				require.Equal(t, "tool_use", data.Get("stop_reason").String())
				require.Equal(t, "ordinary text\n", data.Get("content.0.text").String())
				require.Equal(t, "lookup", data.Get("content.1.name").String())
				require.Equal(t, refusalText, data.Get("content.2.text").String())
			case "gemini":
				require.Equal(t, "ordinary text\n", data.Get("candidates.0.content.parts.0.text").String())
				require.Equal(t, "lookup", data.Get("candidates.0.content.parts.1.functionCall.name").String())
				require.Equal(t, refusalText, data.Get("candidates.0.content.parts.2.text").String())
			case "chat":
				require.Equal(t, "tool_calls", data.Get("choices.0.finish_reason").String())
				require.Equal(t, "ordinary text\n", data.Get("choices.0.message.content").String())
				require.Equal(t, "lookup", data.Get("choices.0.message.tool_calls.0.function.name").String())
				require.Equal(t, refusalText, data.Get("choices.0.message.refusal").String())
			}
		})
	}
}
