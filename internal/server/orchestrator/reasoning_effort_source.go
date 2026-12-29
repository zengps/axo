package orchestrator

import (
	"strings"
	"unsafe"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// Only the last proven writer is carried across the body middleware; never retain a
// second payload or infer who wrote a value by comparing two transformed requests.
type reasoningEffortEvidence struct {
	source biz.ReasoningEffortSource
	value  string
	path   string
}

func outboundReasoningEffortFormat(outbound *PersistentOutboundTransformer, request *httpclient.Request) llm.APIFormat {
	if request.APIFormat != "" {
		return llm.APIFormat(request.APIFormat)
	}
	if outbound.wrapped != nil {
		return outbound.APIFormat()
	}
	return ""
}

func clientReasoningEffortEvidence(clientBody []byte, outbound *httpclient.Request) reasoningEffortEvidence {
	format := llm.APIFormat(outbound.APIFormat)
	path := biz.OutboundReasoningEffortPath(format, outbound)
	if effort := uniqueReasoningEffort(clientBody, path); knownEffort(format, effort) {
		return reasoningEffortEvidence{source: biz.ReasoningEffortPassthrough, value: effort, path: path}
	}
	return reasoningEffortEvidence{}
}

func (e reasoningEffortEvidence) sourceFor(request *httpclient.Request, format llm.APIFormat, model string) biz.ReasoningEffortSource {
	if e.source == "" || e.path != biz.OutboundReasoningEffortPath(format, request) ||
		!knownEffort(format, e.value) || !bodyOverrideSupported(request) ||
		uniqueReasoningEffort(request.Body, e.path) != e.value {
		return ""
	}
	// A competing protocol control can disable or replace the level, even when
	// the nominal effort string survived the finalizer. Don't claim evidence in
	// these cases (providers need not agree on conflict resolution).
	switch format {
	case llm.APIFormatOpenAIChatCompletion:
		if gjson.GetBytes(request.Body, "thinking.type").String() == "disabled" ||
			gjson.GetBytes(request.Body, "chat_template_kwargs.enable_thinking").Type == gjson.False ||
			gjson.GetBytes(request.Body, "extra_body.google.thinking_config").Exists() {
			return ""
		}
	case llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseCompact:
		if gjson.GetBytes(request.Body, "reasoning.max_tokens").Exists() {
			return ""
		}
	case llm.APIFormatAnthropicMessage:
		if thinking := gjson.GetBytes(request.Body, "thinking"); thinking.Exists() &&
			(thinking.Get("type").String() != "adaptive" || thinking.Get("budget_tokens").Exists()) {
			return ""
		}
	case llm.APIFormatGeminiContents:
		if !(strings.HasPrefix(model, "gemini-3-") || strings.HasPrefix(model, "gemini-3.")) ||
			strings.Contains(model, "-image") ||
			gjson.GetBytes(request.Body, "generationConfig.thinkingConfig.thinkingBudget").Exists() ||
			gjson.GetBytes(request.Body, "generationConfig.thinkingConfig.thinking_budget").Exists() ||
			gjson.GetBytes(request.Body, "generation_config").Exists() ||
			gjson.GetBytes(request.Body, "generationConfig.thinking_config").Exists() ||
			gjson.GetBytes(request.Body, "generationConfig.thinkingConfig.thinking_level").Exists() {
			return ""
		}
	}
	return e.source
}

func knownEffort(format llm.APIFormat, effort string) bool {
	switch format {
	case llm.APIFormatAnthropicMessage:
		switch effort {
		case "low", "medium", "high", "xhigh", "max":
			return true
		}
	case llm.APIFormatGeminiContents:
		switch strings.ToLower(effort) {
		case "minimal", "low", "medium", "high":
			return true
		}
	case llm.APIFormatOpenAIChatCompletion, llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseCompact:
		switch effort {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
			return true
		}
	}
	return false
}

// Reject ambiguous duplicate keys along the effort path. gjson and a provider's
// decoder may otherwise choose different copies of the same field.
func uniqueReasoningEffort(body []byte, path string) string {
	if path == "" {
		return ""
	}
	// Borrow the bytes only while scanning; clone the selected value so the
	// attempt state never retains a view into the full body.
	value := gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
	for name := range strings.SplitSeq(path, ".") {
		if !value.IsObject() {
			return ""
		}
		var child gjson.Result
		seen, duplicate := false, false
		value.ForEach(func(key, v gjson.Result) bool {
			if key.String() != name {
				// Some typed provider decoders match keys case-insensitively.
				if strings.EqualFold(key.String(), name) {
					duplicate = true
					return false
				}
				return true
			}
			if seen {
				duplicate = true
				return false
			}
			seen, child = true, v
			return true
		})
		if !seen || duplicate {
			return ""
		}
		value = child
	}
	if value.Type != gjson.String {
		return ""
	}
	return strings.Clone(value.String())
}

// Check writes, not merely their resulting values. Reading from the effort path
// via copy does not replace it; renaming away from it does. Conditions are
// evaluated by the real override engine before calling this function.
func reasoningEffortWrittenBy(body []byte, op objects.OverrideOperation, path string) bool {
	switch op.Op {
	case objects.OverrideOpSetIfAbsent:
		if !touchesEffortPath(op.Path, path) {
			return false
		}
		existing := gjson.GetBytes(body, op.Path)
		return !existing.Exists()
	case objects.OverrideOpSet, objects.OverrideOpDelete,
		objects.OverrideOpArrayRemove, objects.OverrideOpArrayAppend, objects.OverrideOpArrayPrepend, objects.OverrideOpArrayInsert:
		return touchesEffortPath(op.Path, path)
	case objects.OverrideOpRename, objects.OverrideOpCopy:
		writesEffort := touchesEffortPath(op.To, path) || (op.Op == objects.OverrideOpRename && touchesEffortPath(op.From, path))
		return writesEffort && gjson.GetBytes(body, op.From).Exists()
	default:
		return false
	}
}

func touchesEffortPath(writePath, effortPath string) bool {
	// sjson supports escapes, forced object keys, wildcards and query paths.
	// Unrecognized syntax may alias the evidence path even if its value is equal.
	if strings.ContainsAny(writePath, `\:#*?@|`) {
		return true
	}
	return writePath == effortPath || strings.HasPrefix(writePath, effortPath+".") || strings.HasPrefix(effortPath, writePath+".")
}
