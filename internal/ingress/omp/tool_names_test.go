package omp

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const allToolDeclarations = `{"tools":[{"name":"read"},{"name":"write"},{"name":"edit"},{"name":"bash"},{"name":"glob"},{"name":"grep"}]}`

// Simulate the selected-candidate boundary, not an ingress default.
func selectedTools(enabled bool, next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		raw, _ := io.ReadAll(c.Request.Body)
		prepared, undo, err := PrepareToolNames(raw, enabled)
		if err != nil {
			c.AbortWithStatus(500)
			return
		}
		raw = prepared
		ToolNamesFromContext(c.Request.Context()).SetAttempt(enabled, true, undo)
		setBody(c.Request, raw)
		next(c)
	}
}

func TestSelectedToolNamesOffLeavesDeclarationsHistoryAndReplies(t *testing.T) {
	const body = `{"tools":[{"name":"read"},{"name":"Read"}],"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"write","input":{"file_path":"opaque"}}]}]}`
	const reply = `{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"keep"}}]}`
	var seen seen
	response := post(newEngine(opts(), "omp", selectedTools(false, capture(&seen, "application/json", reply))), "/v1/messages", []byte(body), nil)
	for _, field := range []string{"tools", "messages"} {
		if gjson.GetBytes(seen.body, field).Raw != gjson.Get(body, field).Raw {
			// Ingress metadata may re-encode whitespace, but never names or inputs.
			sameJSON(t, field, decode(t, seen.body)[field], gjson.Get(body, field).Raw)
		}
	}
	if response.Body.String() != reply {
		t.Fatalf("disabled JSON response changed: %s", response.Body.String())
	}
	stream := strings.ReplaceAll(toolCall("Read", `{"file_`, `path":"keep"}`), "\n", "\r\n")
	response = post(newEngine(opts(), "omp", selectedTools(false, capture(&seen, "text/event-stream", stream))), "/v1/messages", []byte(body), nil)
	if response.Body.String() != stream {
		t.Fatal("disabled SSE response changed")
	}
}

func TestMessagesAliasRestoresOnlySelectedToolNames(t *testing.T) {
	const path = "/anthropic/v1/messages"
	const body = `{"tools":[{"name":"read"}]}`
	const reply = `{"content":[{"type":"tool_use","id":"t","name":"Read","input":{"file_path":"note"}}]}`
	var s seen
	options := Options{Salt: testSalt, AnyKeys: func() []string {
		t.Fatal("reply restoration must not prepare request metadata on the alias")
		return nil
	}}
	w := post(newEngine(options, "omp", selectedTools(true, capture(&s, "application/json", reply))), path, []byte(body), nil)
	if !s.called || gjson.GetBytes(s.body, "tools.0.name").String() != "Read" || s.header.Get("Anthropic-Beta") != "" {
		t.Fatal("alias did not retain candidate-local mapping and its original request headers")
	}
	sameJSON(t, "alias JSON reply", decode(t, w.Body.Bytes()), `{"content":[{"type":"tool_use","id":"t","name":"read","input":{"path":"note"}}]}`)
	stream := toolCall("Read", `{"file_`, `path":"note"}`)
	w = post(newEngine(options, "omp", selectedTools(true, capture(&s, "text/event-stream", stream))), path, []byte(body), nil)
	if nameOf(w.Body.String()) != "read" || gjson.Get(argsOf(w.Body.String()), "path").String() != "note" {
		t.Fatalf("unrestored alias SSE reply: %s", w.Body.String())
	}
	w = post(newEngine(options, "omp", selectedTools(false, capture(&s, "application/json", reply))), path, []byte(body), nil)
	if w.Body.String() != reply {
		t.Fatalf("disabled candidate changed alias reply: %s", w.Body.String())
	}
}

func TestSelectedToolNamesActualMapAndOpaqueInputs(t *testing.T) {
	const input = `{"tools":[{"name":"read"},{"name":"write"},{"name":"edit"},{"name":"bash"},{"name":"glob"},{"name":"grep"}],"tool_choice":{"type":"tool","name":"read"},"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"edit","input": { "type":"tool_use", "name":"Read", "id":9007199254740993,"file_path":"untouched" }}]}]}`
	body, undo := RewriteToolNames([]byte(input))
	if len(undo) != 6 || gjson.GetBytes(body, "tool_choice.name").String() != "Read" {
		t.Fatalf("missing actual map or named choice: %s %#v", body, undo)
	}
	if gjson.GetBytes(body, "messages.0.content.0.input").Raw != gjson.Get(input, "messages.0.content.0.input").Raw {
		t.Fatal("opaque edit input was re-encoded")
	}
	const reply = `{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"a"}},{"type":"tool_use","name":"Write","input":{"file_path":"b"}},{"type":"tool_use","name":"Edit","input":{"type":"tool_use","name":"Read","file_path":"opaque","n":9007199254740993}}]}`
	restored, changed := rewriteJSON([]byte(reply), undo)
	if !changed || gjson.GetBytes(restored, "content.0.input.path").String() != "a" || gjson.GetBytes(restored, "content.1.input.path").String() != "b" || gjson.GetBytes(restored, "content.2.input.name").String() != "Read" || gjson.GetBytes(restored, "content.2.input.file_path").String() != "opaque" {
		t.Fatalf("incorrect restoration: %s", restored)
	}
}

func TestSelectedToolNamesNativeNamesAreNeverReverseMapped(t *testing.T) {
	for _, input := range []string{
		`{"tools":[{"name":"Read"},{"name":"write"}]}`,
		`{"tools":[{"name":"read"},{"name":"Read"},{"name":"write"}]}`,
	} {
		body, undo := RewriteToolNames([]byte(input))
		if _, exists := undo["Read"]; exists {
			t.Fatalf("native Read was claimed: %s", body)
		}
		const response = `{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"native"}}]}`
		got, changed := rewriteJSON([]byte(response), undo)
		if changed || string(got) != response {
			t.Fatalf("native response changed: %s", got)
		}
		for _, name := range []string{"Read", "read"} {
			stream := toolCall(name, `{"file_`, `path":"native"}`)
			var out bytes.Buffer
			r := newSSERewriter(&out, undo)
			if err := r.feed([]byte(stream)); err != nil {
				t.Fatal(err)
			}
			if err := r.finish(); err != nil {
				t.Fatal(err)
			}
			if out.String() != stream {
				t.Fatalf("unmapped %s SSE was normalized: %s", name, out.String())
			}
		}
	}
}

func TestToolNamesHistoryNormalizesBeforeSyntheticDeclarations(t *testing.T) {
	const input = `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"u","name":"read","input":{"path":"past"}}]}]}`
	for _, enabled := range []bool{false, true} {
		var seen seen
		response := post(newEngine(opts(), "omp", selectedTools(enabled, capture(&seen, "application/json", `{}`))), "/v1/messages", []byte(input), nil)
		if response.Code != 200 {
			t.Fatal(response.Body.String())
		}
		want := "read"
		if enabled {
			want = "Read"
		}
		if got := gjson.GetBytes(seen.body, "messages.0.content.0.name").String(); got != want {
			t.Fatalf("history name=%s, want %s", got, want)
		}
		if gjson.GetBytes(seen.body, "tools.#").Int() != 6 || gjson.GetBytes(seen.body, "tool_choice.type").String() != "none" {
			t.Fatalf("switch changed reserved tool adaptation: %s", seen.body)
		}
		if gjson.GetBytes(seen.body, "messages.0.content.0.input.path").String() != "past" {
			t.Fatal("history input changed")
		}
	}
}

func TestHistoricalCliNameDoesNotReserveCurrentDeclaration(t *testing.T) {
	const input = `{"tools":[{"name":"read"}],"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"Read","input":{}}]}]}`
	const reply = `{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"current"}}]}`
	var seen seen
	response := post(newEngine(opts(), "omp", selectedTools(true, capture(&seen, "application/json", reply))), "/v1/messages", []byte(input), nil)
	if gjson.GetBytes(seen.body, "tools.0.name").String() != "Read" || gjson.GetBytes(response.Body.Bytes(), "content.0.name").String() != "read" || gjson.GetBytes(response.Body.Bytes(), "content.0.input.path").String() != "current" {
		t.Fatalf("historical spelling incorrectly reserved native declaration: request=%s response=%s", seen.body, response.Body.String())
	}
}
