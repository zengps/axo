package claude

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRestorerRetainsIncompleteArgumentsAcrossStreamEndings(t *testing.T) {
	const fragment = `{"file_path":"x","con`
	start := "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"name\":\"Write\"}}\n\n"
	delta := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":" + strconv.Quote(fragment) + "}}\n\n"
	for _, tc := range []struct{ name, suffix, terminal string }{
		{"block-stop", "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n", "content_block_stop"},
		{"eof", "", ""},
		{"error", "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"server_error\"}}\n\n", "error"},
		{"message-stop", "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "message_stop"},
		{"reused-index", start, "content_block_start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restorer := newResponseRestorer(map[string]string{"Write": "write"}, true)
			output := append(restorer.feed([]byte(start+delta+tc.suffix)), restorer.finish()...)
			var arguments []string
			argumentAt, terminalAt, eventAt := -1, -1, 0
			for _, line := range strings.Split(string(output), "\n") {
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				var event struct {
					Type  string `json:"type"`
					Delta struct {
						PartialJSON string `json:"partial_json"`
					} `json:"delta"`
				}
				if err := json.Unmarshal([]byte(strings.TrimSpace(line[5:])), &event); err != nil {
					t.Fatal(err)
				}
				if event.Type == "content_block_delta" {
					arguments = append(arguments, event.Delta.PartialJSON)
					argumentAt = eventAt
				}
				if eventAt > 0 && event.Type == tc.terminal {
					terminalAt = eventAt
				}
				eventAt++
			}
			if len(arguments) != 1 || arguments[0] != fragment {
				t.Fatalf("stream ending lost or changed incomplete arguments: %#v", arguments)
			}
			if tc.terminal != "" && (terminalAt < 0 || argumentAt >= terminalAt) {
				t.Fatalf("arguments emitted after terminal/replacement frame: %s", output)
			}
		})
	}
}

func TestRestorerRewritesRootArray(t *testing.T) {
	restorer := newResponseRestorer(map[string]string{"Read": "read"}, false)
	restorer.buffer = []byte(`[{"type":"tool_use","name":"Read","input":{"file_path":"x"}}]`)
	output := restorer.finish()
	value, err := decodeOrderedJSON(output)
	if err != nil {
		t.Fatal(err)
	}
	items, ok := value.([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("restored value is not a one-item array: %s", output)
	}
	item := orderedObjectValue(items[0])
	name, _ := item.get("name")
	if name != "read" {
		t.Fatalf("tool name=%v, want read", name)
	}
}

func TestToolIDUsesRuneLengthForNonASCIITail(t *testing.T) {
	seed := &Seed{raw: bytes.Repeat([]byte{0x42}, 32)}
	transport := &transport{seed: seed, namespace: "synthetic"}
	id := transport.toolID("toolu_😀")
	if !strings.HasPrefix(id, "toolu_") || utf8.RuneCountInString(strings.TrimPrefix(id, "toolu_")) != 1 {
		t.Fatalf("tool id tail has wrong rune length: %q", id)
	}
}
