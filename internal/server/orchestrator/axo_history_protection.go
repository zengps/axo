package orchestrator

import (
	"context"
	"errors"
	"fmt"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Protect only protocol text fields, using the host's role-scoped rules. Opaque
// reasoning, tool IDs/arguments, unknown fields and JSON numbers are not decoded
// into a generic map. Each retry starts from the original prompts and raw bytes.
func protectAXORawHistory(ctx context.Context, state *PersistenceState, raw *httpclient.Request) (*httpclient.Request, error) {
	state.AXORoundPrompts = state.AXOPrompts
	if state.PromptProtecter == nil {
		return raw, nil
	}
	type textField struct {
		path, text string
		prompt     int
	}
	var fields []textField
	projected := &llm.Request{Model: state.OriginalModel}
	add := func(path, role string, value gjson.Result) {
		if value.Type != gjson.String || value.String() == "" {
			return
		}
		text := value.String()
		fields = append(fields, textField{path: path, text: text, prompt: -1})
		projected.Messages = append(projected.Messages, llm.Message{Role: role, Content: llm.MessageContent{Content: &text}})
	}
	var content func(string, string)
	content = func(path, role string) {
		value := gjson.GetBytes(raw.Body, path)
		if value.Type == gjson.String {
			add(path, role, value)
			return
		}
		for i, part := range value.Array() {
			base := fmt.Sprintf("%s.%d", path, i)
			switch part.Get("type").String() {
			case "text", "input_text", "output_text":
				add(base+".text", role, part.Get("text"))
			case "tool_result":
				content(base+".content", "tool")
			}
		}
	}
	messages := "input"
	if raw.APIFormat == llm.APIFormatAnthropicMessage.String() {
		messages = "messages"
		content("system", "system")
	} else {
		content("instructions", "system")
	}
	input := gjson.GetBytes(raw.Body, messages)
	if input.Type == gjson.String {
		add(messages, "user", input)
	}
	for i, message := range input.Array() {
		base := fmt.Sprintf("%s.%d", messages, i)
		switch message.Get("type").String() {
		case "", "message":
			content(base+".content", message.Get("role").String())
		case "function_call_output", "custom_tool_call_output":
			content(base+".output", "tool")
		}
	}
	for i, prompt := range state.AXOPrompts {
		fields = append(fields, textField{text: prompt.Content, prompt: i})
		projected.Messages = append(projected.Messages, llm.Message{Role: prompt.Role, Content: llm.MessageContent{Content: &prompt.Content}})
	}
	if len(fields) == 0 {
		return raw, nil
	}
	protected, err := state.PromptProtecter.Protect(ctx, projected)
	if err != nil {
		if errors.Is(err, biz.ErrPromptProtectionRejected) {
			return nil, &llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Type: "invalid_request_error", Code: "prompt_protection_rejected", Message: promptProtectionRejectedMessage}, Cause: err}
		}
		// Match the existing protectPrompts middleware's policy for rule-store errors.
		log.Warn(ctx, "failed to protect prompts", log.Cause(err))
		return raw, nil
	}
	if protected == nil {
		return raw, nil
	}
	if len(protected.Messages) != len(fields) {
		return nil, errors.New("prompt protection changed the text projection shape")
	}
	body := raw.Body
	changed := false
	copiedPrompts := false
	for i, field := range fields {
		value := protected.Messages[i].Content.Content
		if value == nil {
			return nil, errors.New("prompt protection removed a projected text field")
		}
		if *value == field.text {
			continue
		}
		if field.prompt >= 0 {
			if !copiedPrompts {
				state.AXORoundPrompts = append([]*ent.Prompt(nil), state.AXOPrompts...)
				copiedPrompts = true
			}
			prompt := *state.AXOPrompts[field.prompt]
			prompt.Content = *value
			state.AXORoundPrompts[field.prompt] = &prompt
		} else {
			body, err = sjson.SetBytes(body, field.path, *value)
			if err != nil {
				return nil, err
			}
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}
	result := *raw
	result.Body = body
	result.Headers = raw.Headers.Clone()
	result.Headers.Del("Content-Length")
	return &result, nil
}
