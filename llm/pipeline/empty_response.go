package pipeline

import (
	"context"
	"errors"

	"github.com/looplj/axonhub/llm"
)

// ErrEmptyResponse indicates the response contains no meaningful content.
// This error triggers channel retry when empty response detection is enabled.
var ErrEmptyResponse = errors.New("empty response detected")

// ErrStreamFirstEventTimeout indicates a streaming response did not produce the first event in time.
var ErrStreamFirstEventTimeout = errors.New("stream first event timeout")

// ErrPreCommitBufferExceeded indicates that a retryable stream produced too
// many or too many bytes of non-meaningful events before reaching a safe
// commitment boundary.
// The attempt is failed without exposing its buffered events to the caller.
var ErrPreCommitBufferExceeded = errors.New("pre-commit stream buffer limit exceeded")

// ErrNonStreamResponseTimeout indicates a non-streaming response did not complete in time.
var ErrNonStreamResponseTimeout = errors.New("non-stream response timeout")

// ErrEmptyStreamChunks indicates an auto-upgraded streaming request produced no inbound chunks.
var ErrEmptyStreamChunks = errors.New("empty stream chunks")

// ErrEmptyAggregatedBody indicates inbound chunk aggregation produced an empty body.
var ErrEmptyAggregatedBody = errors.New("empty aggregated body")

type inboundFormatKey struct{}

// Capture the client format before the outbound transformer selects a provider
// protocol. The inbound transformer itself may be wrapped for persistence.
func withInboundFormat(ctx context.Context, format llm.APIFormat) context.Context {
	switch format {
	case llm.APIFormatGeminiContents:
		return context.WithValue(ctx, geminiToolsKey{}, &GeminiStreamTools{})
	case llm.APIFormatOpenAIChatCompletion:
		return context.WithValue(ctx, inboundFormatKey{}, format)
	default:
		return ctx
	}
}

func hasMessageContent(msg *llm.Message) bool {
	return hasMessageOutput(msg, false)
}

func hasChatMessageContent(msg *llm.Message) bool {
	return hasMessageOutput(msg, true)
}

// Chat omits opaque signatures and compaction parts, even when they accompany
// a successful finish reason. Other protocols can carry them back to the client.
func hasMessageOutput(msg *llm.Message, chat bool) bool {
	if msg == nil {
		return false
	}

	if msg.Content.Content != nil && *msg.Content.Content != "" {
		return true
	}

	if len(msg.Content.MultipleContent) > 0 {
		for _, part := range msg.Content.MultipleContent {
			if chat && (part.Type == "compaction" || part.Type == "compaction_summary") {
				continue
			}
			if part.Type == "text" && (part.Text == nil || *part.Text == "") {
				continue
			}

			return true
		}
	}

	if len(msg.ToolCalls) > 0 {
		return true
	}

	if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
		return true
	}

	if msg.Reasoning != nil && *msg.Reasoning != "" {
		return true
	}

	if !chat && msg.ReasoningSignature != nil && *msg.ReasoningSignature != "" {
		return true
	}

	if msg.Refusal != "" {
		return true
	}

	if msg.Audio != nil {
		return true
	}

	return false
}

// HasResponseContent reports whether the decoded response carries meaningful output.
func HasResponseContent(resp *llm.Response) bool {
	return hasResponseOutput(resp, hasMessageContent)
}

func hasResponseOutput(resp *llm.Response, hasOutput func(*llm.Message) bool) bool {
	if resp == nil || resp == llm.DoneResponse || resp.Object == "[DONE]" {
		return false
	}

	if resp.Moderation != nil && len(resp.Moderation.Results) > 0 {
		return true
	}

	if resp.Embedding != nil && len(resp.Embedding.Data) > 0 {
		return true
	}

	if resp.Rerank != nil && len(resp.Rerank.Results) > 0 {
		return true
	}

	if resp.Image != nil && len(resp.Image.Data) > 0 {
		return true
	}

	if resp.Video != nil &&
		(resp.Video.ID != "" || resp.Video.Status != "" || resp.Video.VideoURL != "" || resp.Video.Error != nil) {
		return true
	}

	if resp.Compact != nil && len(resp.Compact.Output) > 0 {
		return true
	}

	if resp.Speech != nil && len(resp.Speech.Audio) > 0 {
		return true
	}

	if resp.Transcription != nil && (resp.Transcription.Text != "" || len(resp.Transcription.Raw) > 0) {
		return true
	}

	// Only audio deltas count as content. A bare "speech.audio.done" event with
	// no audio chunks must still be treated as empty so empty-response detection
	// can retry instead of completing a request with audio_bytes=0.
	if resp.SpeechStreamEvent != nil && resp.SpeechStreamEvent.AudioBase64 != "" {
		return true
	}

	if resp.SpeechAudioChunk != nil && len(resp.SpeechAudioChunk.Audio) > 0 {
		return true
	}

	if resp.TranscriptionStreamEvent != nil && (resp.TranscriptionStreamEvent.Delta != "" || resp.TranscriptionStreamEvent.Text != "" || resp.TranscriptionStreamEvent.Type != "") {
		return true
	}

	if resp.AlphaSearch != nil && len(resp.AlphaSearch.Body) > 0 {
		return true
	}

	if resp.Completion != nil {
		for _, choice := range resp.Completion.Choices {
			if choice.Text != "" {
				return true
			}
		}
	}

	for _, choice := range resp.Choices {
		// An explicit safety refusal is an answer, not an empty attempt that
		// permits retrying the same rejected prompt on another provider.
		if choice.FinishReason != nil && *choice.FinishReason == "content_filter" {
			return true
		}
		if hasOutput(choice.Delta) || hasOutput(choice.Message) {
			return true
		}
	}

	return false
}
