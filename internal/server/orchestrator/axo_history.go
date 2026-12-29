package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ingress/omp"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func isAXOOMP(state *PersistenceState) bool {
	return state != nil && state.APIKey != nil && axo.ClientProfile(state.APIKey.ID) == "omp"
}

func historyResponseError(err *omp.HistoryError) error {
	return &llm.ResponseError{StatusCode: err.StatusCode(), Detail: llm.ErrorDetail{
		Type: "invalid_request_error", Code: "history_compatibility_error", Message: err.Error(),
	}, Cause: err}
}

// prepareAXOHistory derives each candidate from immutable inbound bytes. Parsed
// messages and provider sidecars belong to one attempt, never a later retry.
func (p *PersistentOutboundTransformer) prepareAXOHistory(ctx context.Context, source *llm.Request) (*llm.Request, error) {
	s := p.state
	s.AXORoundRaw = nil
	names := omp.ToolNamesFromContext(ctx)
	if !isAXOOMP(s) || s.AXOOriginalRaw == nil {
		names.SetAttempt(false, false, nil)
		return source, nil
	}
	raw := s.AXOOriginalRaw
	config := axo.ChannelConfigFor(s.CurrentCandidate.Channel.Channel)
	names.SetAttempt(config.OMPToolNameRewrite, raw.APIFormat == llm.APIFormatAnthropicMessage.String(), nil)
	if raw.APIFormat != llm.APIFormatOpenAIResponse.String() && raw.APIFormat != llm.APIFormatAnthropicMessage.String() {
		return source, nil
	}
	if config.OMPHistoryCompatibility {
		if !s.AXOHistoryPrepared {
			s.AXOHistoryPrepared = true
			body, ferr := omp.FilterHistory(raw.Body, raw.Headers.Get("Content-Encoding"), raw.APIFormat == llm.APIFormatAnthropicMessage.String())
			if ferr != nil {
				s.AXOHistoryError = historyResponseError(ferr)
			} else {
				filtered := *raw
				filtered.Body = body
				filtered.Headers = raw.Headers.Clone()
				filtered.Headers.Del("Content-Encoding")
				filtered.Headers.Del("Content-Length")
				s.AXOFilteredRaw = &filtered
			}
		}
		if s.AXOHistoryError != nil {
			return nil, s.AXOHistoryError
		}
		raw = s.AXOFilteredRaw
	}
	protectedRaw, protectionErr := protectAXORawHistory(ctx, s, raw)
	if protectionErr != nil {
		s.AXOHistoryError = protectionErr
		return nil, protectionErr
	}
	raw = protectedRaw
	if raw.APIFormat == llm.APIFormatAnthropicMessage.String() {
		body, undo, err := omp.PrepareToolNames(raw.Body, config.OMPToolNameRewrite)
		if err != nil {
			s.AXOHistoryError = &llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Type: "invalid_request_error", Code: "tool_name_compatibility_error", Message: err.Error()}, Cause: err}
			return nil, s.AXOHistoryError
		}
		names.SetAttempt(config.OMPToolNameRewrite, true, undo)
		if !bytes.Equal(body, raw.Body) {
			renamed := *raw
			renamed.Body = body
			renamed.Headers = raw.Headers.Clone()
			renamed.Headers.Del("Content-Length")
			raw = &renamed
		}
	}
	var parser transformer.Inbound
	if raw.APIFormat == llm.APIFormatAnthropicMessage.String() {
		parser = anthropic.NewInboundTransformer()
	} else {
		parser = responses.NewInboundTransformer()
	}
	parsed, err := parser.TransformRequest(ctx, raw)
	if err != nil {
		s.AXOHistoryError = &llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Type: "invalid_request_error", Code: "history_compatibility_error", Message: err.Error()}, Cause: err}
		return nil, s.AXOHistoryError
	}
	// The ingress-selected prompt rules must not change with an upstream alias.
	if len(s.AXORoundPrompts) > 0 {
		parsed = biz.NewPromptMatcher().ApplyPrompts(parsed, s.AXORoundPrompts)
	}
	out := *source
	out.Messages = parsed.Messages
	out.ProviderExtensions = parsed.ProviderExtensions
	out.Tools = parsed.Tools
	out.ToolChoice = parsed.ToolChoice
	out.RawRequest = raw
	if source.StreamOptions != nil {
		opts := *source.StreamOptions
		out.StreamOptions = &opts
	}
	s.AXORoundRaw = raw
	s.LlmRequest = &out
	return &out, nil
}

// Same-protocol history stays lossless. Apply host prompts and explicit channel
// transforms without round-tripping the original input through the neutral model.
func (p *PersistentOutboundTransformer) applyAXORawHistory(ctx context.Context, request *httpclient.Request) (bool, error) {
	s := p.state
	if s.AXORoundRaw == nil || request.APIFormat != s.AXORoundRaw.APIFormat {
		return false, nil
	}
	if !p.allowPassThroughBody(ctx, s.LlmRequest, request) {
		return false, nil
	}
	raw := s.AXORoundRaw
	body, err := mergePassThroughRequestBody(raw.Body, llm.APIFormat(raw.APIFormat), s.LlmRequest.Model)
	if err != nil {
		return true, err
	}
	if s.LlmRequest.Stream != nil {
		body, err = sjson.SetBytes(body, "stream", *s.LlmRequest.Stream)
		if err != nil {
			return true, err
		}
	}
	// These generated controls include auto effort and the current channel's
	// effort mapping. Keep sibling fields and opaque business data verbatim.
	effortPath := biz.OutboundReasoningEffortPath(llm.APIFormat(request.APIFormat), request)
	effortReplaced := false
	for _, field := range []string{"reasoning.effort", "output_config.effort", "thinking", "stream_options.include_usage"} {
		if value := gjson.GetBytes(request.Body, field); value.Exists() {
			effortReplaced = effortReplaced || field == effortPath
			body, err = sjson.SetRawBytes(body, field, []byte(value.Raw))
			if err != nil {
				return true, err
			}
		}
	}
	isMessages := raw.APIFormat == llm.APIFormatAnthropicMessage.String()
	inputField, systemField := "input", "instructions"
	if isMessages {
		inputField, systemField = "messages", "system"
	}
	var prefix, suffix []json.RawMessage
	systemChanged := s.LlmRequest.TransformOptions.ArrayInstructions != nil && *s.LlmRequest.TransformOptions.ArrayInstructions
	for _, prompt := range s.AXORoundPrompts {
		if prompt.Role == "system" || (isMessages && prompt.Role == "developer") {
			systemChanged = true
			continue
		}
		message, marshalErr := json.Marshal(struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{prompt.Role, prompt.Content})
		if marshalErr != nil {
			return true, marshalErr
		}
		if prompt.Settings.Action.Type == objects.PromptActionTypeAppend {
			suffix = append(suffix, message)
		} else {
			prefix = append(prefix, message)
		}
	}
	if systemChanged {
		if value := gjson.GetBytes(request.Body, systemField); value.Exists() {
			body, err = sjson.SetRawBytes(body, systemField, []byte(value.Raw))
			if err != nil {
				return true, err
			}
		}
	}
	input := gjson.GetBytes(body, inputField)
	forceArray := !isMessages && s.LlmRequest.TransformOptions.ArrayInputs != nil && *s.LlmRequest.TransformOptions.ArrayInputs
	if len(prefix)+len(suffix) > 0 || (forceArray && input.Type == gjson.String) {
		items := prefix
		if input.Type == gjson.String {
			message, marshalErr := json.Marshal(struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}{"user", input.String()})
			if marshalErr != nil {
				return true, marshalErr
			}
			items = append(items, message)
		} else {
			for _, item := range input.Array() {
				items = append(items, json.RawMessage(item.Raw))
			}
		}
		items = append(items, suffix...)
		body, err = sjson.SetBytes(body, inputField, items)
		if err != nil {
			return true, err
		}
	}
	if settings := s.CurrentCandidate.Channel.Settings; settings != nil && settings.TransformOptions.ReplaceDeveloperRoleWithSystem {
		for i, item := range gjson.GetBytes(body, inputField).Array() {
			if item.Get("role").String() == "developer" {
				body, err = sjson.SetBytes(body, fmt.Sprintf("%s.%d.role", inputField, i), "system")
				if err != nil {
					return true, err
				}
			}
		}
	}
	request.Body = body
	s.PassThroughApplied = true
	if !effortReplaced && s.AXOOriginalRaw != nil && s.AXOOriginalRaw.APIFormat == request.APIFormat {
		s.reasoningEffortSource = clientReasoningEffortEvidence(s.AXOOriginalRaw.Body, request)
	}
	return true, nil
}
