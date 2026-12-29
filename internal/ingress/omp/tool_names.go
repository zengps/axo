package omp

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type toolNameStateKey struct{}

type toolNameAttempt struct {
	enabled  bool
	messages bool
	undo     map[string]string
}

// ToolNameState is request-local. Each candidate publishes a new immutable
// snapshot; a response writer never uses a previous attempt's inverse mapping.
type ToolNameState struct {
	attempt atomic.Pointer[toolNameAttempt]
}

func WithToolNameState(ctx context.Context) context.Context {
	if ToolNamesFromContext(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, toolNameStateKey{}, &ToolNameState{})
}

func ToolNamesFromContext(ctx context.Context) *ToolNameState {
	state, _ := ctx.Value(toolNameStateKey{}).(*ToolNameState)
	return state
}

// SetAttempt is called only after selecting the actual candidate. Disabled
// attempts intentionally replace, rather than merge with, the previous map.
func (s *ToolNameState) SetAttempt(enabled, messages bool, undo map[string]string) {
	if s != nil {
		s.attempt.Store(&toolNameAttempt{enabled: enabled, messages: messages, undo: undo})
	}
}

func (s *ToolNameState) inverse() map[string]string {
	if s == nil {
		return nil
	}
	if attempt := s.attempt.Load(); attempt != nil {
		return attempt.undo
	}
	return nil
}

// GateToolNamesEnabled leaves ordinary clients' gate behavior unchanged. OMP
// Messages were already handled per candidate; Responses still use gate mapping.
func GateToolNamesEnabled(ctx context.Context) bool {
	state := ToolNamesFromContext(ctx)
	if state == nil {
		return true
	}
	attempt := state.attempt.Load()
	return attempt != nil && attempt.enabled && !attempt.messages
}

// RewriteToolNames changes only Anthropic name fields, never opaque tool input.
// The inverse contains only names changed in this attempt. Native CLI names
// reserve their spelling so read+Read cannot become an ambiguous declaration.
func RewriteToolNames(raw []byte) ([]byte, map[string]string) {
	if !gjson.ValidBytes(raw) {
		return raw, nil
	}
	body, undo, _ := renameOut(raw)
	return body, undo
}

// PrepareToolNames normalizes names before adding synthetic reserved tools.
// Filler remains independent of the switch and never rewrites opaque input.
func PrepareToolNames(raw []byte, enabled bool) ([]byte, map[string]string, error) {
	if !gjson.ValidBytes(raw) || !gjson.ParseBytes(raw).IsObject() {
		return raw, nil, nil
	}
	body := raw
	var undo map[string]string
	if enabled {
		body, undo, _ = renameOut(body)
	}
	tools := gjson.GetBytes(body, "tools")
	hasTools := false
	switch tools.Type {
	case gjson.True:
		hasTools = true
	case gjson.Number:
		hasTools = tools.Num != 0
	case gjson.String:
		hasTools = tools.Str != ""
	case gjson.JSON:
		hasTools = strings.TrimSpace(tools.Raw[1:len(tools.Raw)-1]) != ""
	}
	if hasTools {
		return body, undo, nil
	}
	filler := objVal()
	addFiller(filler)
	body, err := sjson.SetRawBytes(body, "tools", encodeJSON(filler.get("tools")))
	if err != nil {
		return nil, nil, err
	}
	body, err = sjson.SetRawBytes(body, "tool_choice", encodeJSON(filler.get("tool_choice")))
	return body, undo, err
}

func renameOut(raw []byte) ([]byte, map[string]string, int) {
	type nameField struct {
		path, name  string
		declaration bool
	}
	var fields []nameField
	reserved := make(map[string]bool)
	add := func(path string, value gjson.Result, declaration bool) {
		if value.Type == gjson.String {
			fields = append(fields, nameField{path, value.String(), declaration})
			if declaration {
				reserved[value.String()] = true
			}
		}
	}
	for i, tool := range gjson.GetBytes(raw, "tools").Array() {
		add(fmt.Sprintf("tools.%d.name", i), tool.Get("name"), true)
	}
	for i, message := range gjson.GetBytes(raw, "messages").Array() {
		for j, block := range message.Get("content").Array() {
			if block.Get("type").String() == "tool_use" {
				add(fmt.Sprintf("messages.%d.content.%d.name", i, j), block.Get("name"), false)
			}
		}
	}
	if gjson.GetBytes(raw, "tool_choice.type").String() == "tool" {
		add("tool_choice.name", gjson.GetBytes(raw, "tool_choice.name"), false)
	}
	body := raw
	var undo map[string]string
	count := 0
	for _, field := range fields {
		wanted, ok := toCLI[field.name]
		if !ok || reserved[wanted] {
			continue
		}
		changed, err := sjson.SetBytes(body, field.path, wanted)
		if err != nil {
			continue
		}
		body = changed
		if undo == nil {
			undo = make(map[string]string)
		}
		undo[wanted] = field.name
		if field.declaration {
			count++
		}
	}
	return body, undo, count
}
