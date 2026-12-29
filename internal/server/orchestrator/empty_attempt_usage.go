package orchestrator

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unsafe"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/pipeline"
)

const emptyAttemptUsageMarker = "\n[empty_attempt_usage_audit_only] "

type emptyAttemptUsage struct {
	executionID int
	tokens      map[string]int64
}

func (p *PersistentOutboundTransformer) emptyAttemptUsageFor(executionID int) map[string]int64 {
	if p.emptyAttemptUsage.executionID != executionID {
		return nil
	}
	return p.emptyAttemptUsage.tokens
}

// Keep provider field names rather than converting to llm.Usage: conversion may
// infer totals, add cached inputs, or combine candidate and thinking tokens.
// Signed integer values are provider-reported audit counters, not billable usage.
func emptyAttemptTokenPaths(format llm.APIFormat) []string {
	switch format {
	case llm.APIFormatOpenAIChatCompletion:
		return []string{
			"usage.prompt_tokens", "usage.completion_tokens", "usage.total_tokens",
			"usage.prompt_tokens_details.cached_tokens", "usage.prompt_tokens_details.audio_tokens",
			"usage.completion_tokens_details.reasoning_tokens", "usage.completion_tokens_details.audio_tokens",
			"usage.completion_tokens_details.accepted_prediction_tokens", "usage.completion_tokens_details.rejected_prediction_tokens",
		}
	case llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseCompact:
		return []string{
			"usage.input_tokens", "usage.output_tokens", "usage.total_tokens",
			"usage.input_tokens_details.cached_tokens", "usage.output_tokens_details.reasoning_tokens",
		}
	case llm.APIFormatAnthropicMessage:
		return []string{
			"usage.input_tokens", "usage.output_tokens", "usage.cache_creation_input_tokens",
			"usage.cache_read_input_tokens", "usage.cached_tokens",
			"usage.cache_creation.ephemeral_5m_input_tokens", "usage.cache_creation.ephemeral_1h_input_tokens",
		}
	case llm.APIFormatGeminiContents:
		return []string{
			"usageMetadata.promptTokenCount", "usageMetadata.candidatesTokenCount", "usageMetadata.totalTokenCount",
			"usageMetadata.cachedContentTokenCount", "usageMetadata.thoughtsTokenCount", "usageMetadata.toolUsePromptTokenCount",
		}
	default:
		return nil
	}
}

func explicitEmptyAttemptTokens(body []byte, format llm.APIFormat) map[string]int64 {
	return collectExplicitEmptyAttemptTokens(nil, body, format, "")
}

func collectExplicitEmptyAttemptTokens(tokens map[string]int64, body []byte, format llm.APIFormat, prefix string) map[string]int64 {
	paths := emptyAttemptTokenPaths(format)
	if len(paths) == 0 || !gjson.ValidBytes(body) {
		return tokens
	}
	// Borrow the response only during the scan. The result retains integers, not
	// a string/byte view into any provider content.
	root := gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
	for _, path := range paths {
		value := uniqueEmptyAttemptField(root, prefix+path)
		if value.Type != gjson.Number {
			continue
		}
		count, err := strconv.ParseInt(value.Raw, 10, 64)
		if err != nil {
			continue
		}
		if tokens == nil {
			tokens = make(map[string]int64)
		}
		tokens[path] = count
	}
	return tokens
}

// Duplicate or case-ambiguous keys cannot identify a unique provider count.
func uniqueEmptyAttemptField(value gjson.Result, path string) gjson.Result {
	for name := range strings.SplitSeq(path, ".") {
		if !value.IsObject() {
			return gjson.Result{}
		}
		var child gjson.Result
		seen, ambiguous := false, false
		value.ForEach(func(key, candidate gjson.Result) bool {
			if !strings.EqualFold(key.String(), name) {
				return true
			}
			if seen || key.String() != name {
				ambiguous = true
				return false
			}
			seen, child = true, candidate
			return true
		})
		if !seen || ambiguous {
			return gjson.Result{}
		}
		value = child
	}
	return value
}

func emptyAttemptFailure(err error) bool {
	return errors.Is(err, pipeline.ErrEmptyResponse)
}

func appendEmptyAttemptUsageAudit(message string, tokens map[string]int64) string {
	if len(tokens) == 0 {
		return message
	}
	// Both keys and values come exclusively from the fixed numeric whitelist.
	encoded, _ := json.Marshal(tokens)
	return message + emptyAttemptUsageMarker + string(encoded)
}

func (p *PersistentOutboundTransformer) RejectEmptyResponse() {
	if p.state != nil {
		p.state.StreamCompleted = false
		p.state.rejectedAggregate = p.state.OriginalRequestStream == nil || !*p.state.OriginalRequestStream
		if p.state.Perf != nil {
			p.state.Perf.Success = false
			p.state.Perf.RequestCompleted = false
		}
	}
	stream := p.emptyResponseStream
	if stream == nil {
		return
	}
	stream.rejectedEmpty = true
	if stream.requestExec == nil {
		return
	}
	format := llm.APIFormat(stream.requestExec.Format)
	for _, event := range stream.responseChunks {
		if event == nil {
			continue
		}
		prefix := ""
		if format == llm.APIFormatOpenAIResponse {
			prefix = "response."
		} else if format == llm.APIFormatAnthropicMessage && event.Type == "message_start" {
			prefix = "message."
		}
		// Updates are cumulative provider snapshots, never sums of stream frames.
		stream.emptyUsageAudit = collectExplicitEmptyAttemptTokens(stream.emptyUsageAudit, event.Data, format, prefix)
	}
}
