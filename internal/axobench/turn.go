package axobench

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// Codex can generate a title in a parallel thread while the main turn is
// still writing files. This is real traffic, but not a reply to the task.
func isTitleTurn(body []byte) bool {
	meta := gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata")
	return gjson.Get(meta.String(), "thread_source").Str == "thread_title"
}

// Read protocol markers as they pass through. Neither transcripts nor tool
// payloads are retained. A heartbeat, an HTTP 200 or a partial stream is not
// evidence that a model finished its turn.
type toolCallTracker struct {
	nextSlot            int
	byID                map[string]int
	unidentifiedByIndex map[int]int
	anyAtIndex          map[int]int
	unknown             bool
}

func (t *toolCallTracker) record(id, callID string, hasIndex bool, index int) {
	if id != "" || callID != "" {
		slot, found := -1, false
		if callID != "" && t.byID != nil {
			slot, found = t.byID["call:"+callID]
		}
		if !found && id != "" && t.byID != nil {
			slot, found = t.byID["id:"+id]
		}
		if !found && hasIndex && t.unidentifiedByIndex != nil {
			if s, ok := t.unidentifiedByIndex[index]; ok {
				slot, found = s, true
				delete(t.unidentifiedByIndex, index)
			}
		}
		if !found {
			slot = t.nextSlot
			t.nextSlot++
		}
		if t.byID == nil {
			t.byID = make(map[string]int, 4)
		}
		if callID != "" {
			t.byID["call:"+callID] = slot
		}
		if id != "" {
			t.byID["id:"+id] = slot
		}
		if hasIndex {
			if t.anyAtIndex == nil {
				t.anyAtIndex = make(map[int]int, 4)
			}
			t.anyAtIndex[index] = slot
		}
		return
	}
	if hasIndex {
		if t.anyAtIndex != nil {
			if _, ok := t.anyAtIndex[index]; ok {
				return
			}
		}
		if t.unidentifiedByIndex == nil {
			t.unidentifiedByIndex = make(map[int]int, 4)
		}
		if t.anyAtIndex == nil {
			t.anyAtIndex = make(map[int]int, 4)
		}
		slot := t.nextSlot
		t.nextSlot++
		t.unidentifiedByIndex[index] = slot
		t.anyAtIndex[index] = slot
		return
	}
	t.unknown = true
}

type turnWriter struct {
	http.ResponseWriter
	status            int
	complete, tools   bool
	requireText, text bool
	truncated, failed bool
	writeFailed       bool
	line              []byte
	event             string
	skipLine          bool
	jsonBuf           []byte
	jsonOverflow      bool
	toolTracker       toolCallTracker
}

type turnResult struct {
	status          int
	complete, tools bool
	toolCalls       int
	toolCallsKnown  bool
	problem         string
}

func (w *turnWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *turnWriter) Flush()                      { _ = w.FlushError() }
func (w *turnWriter) FlushError() error {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	err := http.NewResponseController(w.ResponseWriter).Flush()
	w.writeFailed = w.writeFailed || err != nil
	return err
}
func (w *turnWriter) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *turnWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	if err != nil || n != len(p) {
		w.writeFailed = true
	}
	if n > 0 && w.status < 300 {
		if strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
			w.scanSSE(p[:n])
		} else if strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			const maxJSONBody = 1 << 20
			if !w.jsonOverflow {
				if len(w.jsonBuf)+n <= maxJSONBody {
					w.jsonBuf = append(w.jsonBuf, p[:n]...)
				} else {
					w.jsonOverflow = true
					w.jsonBuf = nil
					w.toolTracker.unknown = true
				}
			}
		}
	}
	return n, err
}

// The writer may split a line at any byte. Carry only a bounded partial line;
// process complete lines directly so tool arguments and token deltas aren't copied.
func (w *turnWriter) scanSSE(p []byte) {
	const maxPartial = 256 << 10
	for len(p) > 0 {
		line, rest, whole := bytes.Cut(p, []byte{'\n'})
		if !w.skipLine {
			switch {
			case whole && len(w.line) == 0:
				w.scanLine(line)
			case len(w.line)+len(line) <= maxPartial:
				w.line = append(w.line, line...)
				if whole {
					w.scanLine(w.line)
				}
			default:
				w.skipLine = true
				if w.event == "" || w.event == "content_block_start" || w.event == "response.output_item.added" {
					w.toolTracker.unknown = true
				}
			}
		}
		if whole {
			w.line, w.skipLine = w.line[:0], false
		}
		p = rest
	}
}

func (w *turnWriter) scanLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		w.event = ""
	} else if event, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		// Native SSE may carry the type only in the event field. Do not
		// count an event header with no response data as a finished turn.
		event = bytes.TrimSpace(event)
		if len(event) <= 64 {
			w.event = string(event)
		} else {
			w.event = ""
		}
	} else if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
		w.scanJSON(bytes.TrimSpace(data), w.event)
	}
}

func (w *turnWriter) scanJSON(p []byte, event string) {
	kind := gjson.GetBytes(p, "type").Str
	if kind == "" && event != "message" {
		kind = event
	}
	if kind != "" && (len(p) == 0 || p[0] != '{') {
		return
	}
	w.mark(kind)
	if w.requireText && !w.text {
		switch kind {
		case "response.output_text.delta":
			w.text = strings.TrimSpace(gjson.GetBytes(p, "delta").Str) != ""
		case "response.output_text.done":
			w.text = strings.TrimSpace(gjson.GetBytes(p, "text").Str) != ""
		case "response.output_item.done":
			w.markText(gjson.GetBytes(p, "item"))
		case "content_block_start":
			w.markText(gjson.GetBytes(p, "content_block"))
		case "content_block_delta":
			w.markText(gjson.GetBytes(p, "delta"))
		}
	}
	switch kind {
	case "response.output_item.added", "response.output_item.done":
		idxRes := gjson.GetBytes(p, "output_index")
		hasIndex := idxRes.Exists() && idxRes.Type == gjson.Number
		w.markToolItem(gjson.GetBytes(p, "item"), hasIndex, int(idxRes.Int()))
	case "response.completed":
		w.markOutput(gjson.GetBytes(p, "response.output"))
	case "content_block_start":
		idxRes := gjson.GetBytes(p, "index")
		hasIndex := idxRes.Exists() && idxRes.Type == gjson.Number
		w.markToolItem(gjson.GetBytes(p, "content_block"), hasIndex, int(idxRes.Int()))
	case "message_delta":
		w.markStop(gjson.GetBytes(p, "delta.stop_reason").Str)
	case "message": // Non-streaming Messages API.
		if reason := gjson.GetBytes(p, "stop_reason").Str; reason != "" {
			w.complete = true
			w.markStop(reason)
			w.markOutput(gjson.GetBytes(p, "content"))
		}
	case "": // Non-streaming Responses API.
		if gjson.GetBytes(p, "object").Str == "response" {
			switch gjson.GetBytes(p, "status").Str {
			case "completed":
				w.complete = true
				w.markOutput(gjson.GetBytes(p, "output"))
			case "incomplete":
				w.truncated = true
			case "failed", "cancelled", "canceled":
				w.failed = true
			}
		}
	}
}

func (w *turnWriter) mark(kind string) {
	switch kind {
	case "response.completed", "message_stop":
		w.complete = true
	case "response.incomplete":
		w.truncated = true
	case "error", "response.failed", "response.cancelled", "response.canceled":
		w.failed = true
	}
}
func (w *turnWriter) markStop(reason string) {
	switch reason {
	case "max_tokens", "model_context_window_exceeded":
		w.truncated = true
	case "refusal":
		w.failed = true
	case "tool_use", "pause_turn":
		w.tools = true
	}
}
func isToolKind(kind string) bool {
	switch kind {
	case "function_call", "custom_tool_call", "local_shell_call", "shell_call", "apply_patch_call",
		"tool_use", "server_tool_use", "mcp_call", "mcp_tool_use":
		return true
	default:
		return false
	}
}

func (w *turnWriter) markToolItem(item gjson.Result, hasIndex bool, index int) {
	if !isToolKind(item.Get("type").Str) {
		return
	}
	w.tools = true
	w.toolTracker.record(item.Get("id").Str, item.Get("call_id").Str, hasIndex, index)
}

func (w *turnWriter) markText(item gjson.Result) {
	switch item.Get("type").Str {
	case "text", "output_text", "text_delta":
		w.text = strings.TrimSpace(item.Get("text").Str) != ""
	case "message":
		item.Get("content").ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").Str == "output_text" && strings.TrimSpace(part.Get("text").Str) != "" {
				w.text = true
			}
			return !w.text
		})
	}
}
func (w *turnWriter) markOutput(items gjson.Result) {
	idx := 0
	items.ForEach(func(_, item gjson.Result) bool {
		w.markToolItem(item, true, idx)
		if w.requireText && !w.text {
			w.markText(item)
		}
		idx++
		return true
	})
}

func (w *turnWriter) result() turnResult {
	if len(w.jsonBuf) > 0 {
		w.scanJSON(w.jsonBuf, "")
		w.jsonBuf = nil
	}
	r := turnResult{
		status:         w.status,
		tools:          w.tools,
		toolCalls:      w.toolTracker.nextSlot,
		toolCallsKnown: !w.toolTracker.unknown && (!w.tools || w.toolTracker.nextSlot > 0),
	}
	if !r.toolCallsKnown {
		r.toolCalls = 0
	}
	switch {
	case w.status >= 400:
		r.problem = httpProblem(w.status)
	case w.writeFailed:
		r.problem = "原生客户端连接中断"
	case w.failed:
		r.problem = "上游返回流式错误，详情见原生客户端或请求记录"
	case w.truncated:
		r.problem = "模型输出未完整结束，详情见原生客户端"
	case w.status < 200 || w.status >= 300 || !w.complete:
		r.problem = "未收到模型的完整结束信号"
	case w.requireText && !w.tools && !w.text:
		r.problem = "模型结束但未返回正文"
	default:
		r.complete = true
	}
	return r
}

func httpProblem(status int) string {
	reason := "请求失败"
	switch {
	case status == 400 || status == 422:
		reason = "请求参数、模型或协议被拒"
	case status == 401 || status == 403:
		reason = "鉴权、权限或额度检查失败"
	case status == 409:
		reason = "渠道配置已改变，请重新启动"
	case status == 429:
		reason = "触发上游限流或并发限制"
	case status == 408 || status == 504:
		reason = "请求超时"
	case status >= 500:
		reason = "上游或传输发生错误"
	}
	return fmt.Sprintf("HTTP %d · %s，详情见原生客户端或请求记录", status, reason)
}
