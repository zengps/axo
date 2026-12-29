package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/dumper"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

// ErrStreamIncomplete reports an upstream stream that ended without a terminal
// event and without an aggregated complete response. The same value is persisted
// on the request and delivered to the client, so both sides agree on the reason.
var ErrStreamIncomplete = errors.New("stream ended without terminal event or completed response")

// InboundPersistentStream wraps a stream and tracks all responses for final saving to database.
// It implements the streams.Stream interface and handles persistence in the Close method.
//
//nolint:containedctx // Checked.
type InboundPersistentStream struct {
	ctx            context.Context
	stream         streams.Stream[*httpclient.StreamEvent]
	request        *ent.Request
	requestExec    *ent.RequestExecution
	requestService *biz.RequestService
	transformer    transformer.Inbound
	perf           *biz.PerformanceRecord
	responseChunks []*httpclient.StreamEvent
	closed         bool
	state          *PersistenceState
	terminalError  error
}

var _ streams.Stream[*httpclient.StreamEvent] = (*InboundPersistentStream)(nil)

func NewInboundPersistentStream(
	ctx context.Context,
	stream streams.Stream[*httpclient.StreamEvent],
	request *ent.Request,
	requestExec *ent.RequestExecution,
	requestService *biz.RequestService,
	transformer transformer.Inbound,
	perf *biz.PerformanceRecord,
	state *PersistenceState,
) *InboundPersistentStream {
	s := &InboundPersistentStream{
		ctx:            ctx,
		stream:         stream,
		request:        request,
		requestExec:    requestExec,
		requestService: requestService,
		transformer:    transformer,
		perf:           perf,
		responseChunks: make([]*httpclient.StreamEvent, 0),
		closed:         false,
		state:          state,
	}

	return s
}

func (ts *InboundPersistentStream) Next() bool {
	return ts.terminalError == nil && ts.stream.Next()
}

func (ts *InboundPersistentStream) Current() *httpclient.StreamEvent {
	event := ts.stream.Current()
	if event != nil {
		// For raw binary audio chunks (TTS stream_format=audio), persist only a size
		// summary to avoid buffering the full audio payload in memory.
		ts.responseChunks = append(ts.responseChunks, httpclient.SummarizeBinaryChunk(event))
		if ts.terminalError != nil {
			return event
		}
		if ts.state.LlmRequest != nil {
			if failure := detectRawStreamFailure(event, ts.state.LlmRequest.APIFormat); failure != nil {
				ts.terminalError = failure
				ts.state.StreamCompleted = false
				return event
			}
		}
		if IsTerminalStreamEvent(event) {
			ts.state.StreamCompleted = true
		}
	}

	return event
}

// IsTerminalStreamEvent checks both SSE metadata and JSON data for a successful
// protocol-level or semantic completion marker. The SSE writers use it to decide
// whether the client actually received a completion marker, so this must stay the
// single source of truth for "the stream ended properly".
func IsTerminalStreamEvent(event *httpclient.StreamEvent) bool {
	if event == nil {
		return false
	}

	// For chat completions, check for [DONE] event
	if bytes.Equal(event.Data, llm.DoneStreamEvent.Data) ||
		// For Responses API, check for response.completed event
		event.Type == "response.completed" ||
		// For Anthropic Messages API, check for message_stop event
		event.Type == "message_stop" ||
		// For OpenAI audio APIs (TTS sse / STT stream) which have no [DONE] sentinel:
		// rely on the terminal *.done event surfaced as StreamEvent.Type.
		event.Type == "speech.audio.done" ||
		event.Type == "transcript.text.done" ||
		event.Type == httpclient.BinaryStreamDoneEventType {
		return true
	}

	// Compatible SSE providers do not always populate the SSE `event` field and
	// instead carry the event type only in the JSON data. Also recognize a chat
	// completion's finish_reason as semantic completion: clients commonly close
	// the connection immediately after consuming that final useful chunk, before
	// the trailing [DONE] marker is read by the server.
	eventType := gjson.GetBytes(event.Data, "type").String()
	switch eventType {
	case "response.completed", "message_stop", "speech.audio.done", "transcript.text.done":
		return true
	}

	if event.Type == "response.incomplete" || eventType == "response.incomplete" {
		status := gjson.GetBytes(event.Data, "response.status").Str
		return (status == "" || status == "incomplete") && gjson.GetBytes(event.Data, "response.incomplete_details.reason").Str == "max_output_tokens"
	}
	if event.Type == "message_delta" || eventType == "message_delta" {
		return gjson.GetBytes(event.Data, "delta.stop_reason").Str != ""
	}

	if completed, failed := chatFinishOutcome(event.Data); completed || failed != "" {
		return completed
	}

	// Gemini generateContent streams have no [DONE] sentinel. Completion is
	// signaled by candidates[].finishReason (e.g. STOP, MAX_TOKENS, SAFETY).
	return hasNonEmptyJSONStringField(event.Data, "candidates", "finishReason")
}

// A failed choice vetoes the entire frame, even alongside a successful choice
// or output. Inspect only protocol fields, not deltas, tool arguments or text.
func chatFinishOutcome(data []byte) (completed bool, failed string) {
	reasons := gjson.GetBytes(data, "choices.#.finish_reason")
	if !reasons.IsArray() {
		return false, ""
	}
	reasons.ForEach(func(_, reason gjson.Result) bool {
		switch reason.Str {
		case "error", "cancelled", "canceled", "failed":
			failed = reason.Str
			return false
		case "":
		default:
			completed = true
		}
		return true
	})
	return completed && failed == "", failed
}

func hasNonEmptyJSONStringField(data []byte, arrayPath, field string) bool {
	arr := gjson.GetBytes(data, arrayPath)
	if !arr.IsArray() {
		return false
	}

	completed := false
	arr.ForEach(func(_, item gjson.Result) bool {
		value := item.Get(field)
		completed = value.Type == gjson.String && value.String() != ""

		return !completed
	})

	return completed
}

func (ts *InboundPersistentStream) Err() error {
	if ts.terminalError != nil {
		return ts.terminalError
	}
	return ts.stream.Err()
}

func (ts *InboundPersistentStream) Close() error {
	if ts.closed {
		return nil
	}

	ts.closed = true
	streamErr := ts.Err()
	if ts.state.rejectedAggregate {
		// The failed private stream belongs to one attempt, not the whole
		// request. Process owns the terminal error after retries are over.
		ts.state.StreamCompleted = false
		return ts.stream.Close()
	}
	ctx := ts.ctx

	log.Debug(ctx, "Closing persistent stream", log.Int("chunk_count", len(ts.responseChunks)), log.Bool("received_done", ts.state.StreamCompleted))

	ctxErr := ctx.Err()

	// If we received the [DONE] event, treat the stream as successfully completed
	// even if there's a context cancellation error. This handles the case where
	// the client disconnects immediately after receiving the last chunk.
	if ts.state.StreamCompleted && (streamErr == nil || errors.Is(streamErr, context.Canceled) || httpclient.IsContextDeadline(streamErr)) {
		// Stream completed successfully - perform final persistence
		log.Debug(ctx, "Stream completed successfully (received terminal event), performing final persistence")
		ts.persistResponseChunks(ctx)

		return ts.stream.Close()
	}

	// If there's an explicit stream error (not just context cancellation), treat as failure
	// regardless of what chunks we have. Stream errors indicate the upstream response
	// was incomplete or corrupted.
	if streamErr != nil && !errors.Is(streamErr, context.Canceled) && !httpclient.IsContextDeadline(streamErr) {
		ts.persistFailure(streamErr)
		return ts.stream.Close()
	}

	// If we haven't received a terminal event, check if the chunks we DO have form a complete response.
	// This handles models that aggregate internally (like Codex) or upstream proxy hung connections
	// where the provider sent the full JSON payload but failed to send [DONE] before dropping.
	var responseBody []byte
	var meta llm.ResponseMeta
	var aggErr error

	if len(ts.responseChunks) > 0 && !ts.state.StreamCompleted {
		responseBody, meta, aggErr = ts.transformer.AggregateStreamChunks(context.WithoutCancel(ctx), ts.responseChunks)
		interruptedChat := ts.state.LlmRequest != nil && ts.state.LlmRequest.APIFormat == llm.APIFormatOpenAIChatCompletion &&
			(ts.state.preOutput != nil || ctxErr != nil || streamErr != nil) && !meta.Completed
		if aggErr == nil && !interruptedChat && meta.ID != "" && len(responseBody) > 0 && isCompletedAggregated(meta) {
			log.Debug(ctx, "Stream has valid complete response without terminal event, treating as completed")
			ts.state.StreamCompleted = true
		}
	}

	if !ts.state.StreamCompleted {
		// A clean EOF without completion is still a failed stream.
		cause := ctxErr
		if cause == nil {
			cause = streamErr
		}
		if cause == nil {
			cause = ErrStreamIncomplete
		}
		ts.persistFailure(cause)
		return ts.stream.Close()
	}

	// Stream completed successfully - perform final persistence
	log.Debug(ctx, "Stream completed successfully, performing final persistence")

	// We already aggregated the chunks above, so pass them directly to avoid double-aggregation
	if len(responseBody) > 0 {
		ts._persistResponse(context.WithoutCancel(ctx), responseBody, meta)
	} else {
		ts.persistResponseChunks(ctx)
	}

	return ts.stream.Close()
}

func (ts *InboundPersistentStream) persistResponseChunks(ctx context.Context) {
	defer func() {
		if cause := recover(); cause != nil {
			log.Warn(ctx, "Failed to persist inbound response chunks", log.Any("cause", cause))
		}
	}()

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx := context.WithoutCancel(ctx)

	// Aggregate stream chunks first, then delegate to _persistResponse
	responseBody, meta, err := ts.transformer.AggregateStreamChunks(persistCtx, ts.responseChunks)
	if err != nil {
		log.Warn(persistCtx, "Failed to aggregate chunks for main request", log.Cause(err))
		dumper.DumpStreamEvents(persistCtx, ts.responseChunks, "response_chunks.json")
	}

	ts._persistResponse(persistCtx, responseBody, meta)
}

func (ts *InboundPersistentStream) persistFailure(cause error) {
	if ts.request == nil {
		return
	}
	// Publish the status before optional chunk storage can spend the deadline.
	ctx, cancel := xcontext.DetachWithTimeout(ts.ctx, 10*time.Second)
	defer cancel()
	if err := ts.requestService.UpdateRequestStatusFromError(ctx, ts.request.ID, cause); err != nil {
		log.Warn(ctx, "Failed to update request status from error", log.Cause(err))
	}
	if len(ts.responseChunks) > 0 {
		if err := ts.requestService.SaveRequestChunks(ctx, ts.request.ID, ts.responseChunks); err != nil {
			log.Warn(ctx, "Failed to save request chunks after stream failure", log.Cause(err))
		}
	}
}

// _persistResponse performs the actual persistence with pre-aggregated data.
// This avoids redundant aggregation when the data is already available.
func (ts *InboundPersistentStream) _persistResponse(ctx context.Context, responseBody []byte, meta llm.ResponseMeta) {
	if ts.request == nil {
		return
	}

	// Build latency metrics from performance record
	var metrics *biz.LatencyMetrics

	if ts.perf != nil {
		firstTokenLatencyMs, requestLatencyMs, _ := ts.perf.Calculate()

		metrics = &biz.LatencyMetrics{
			LatencyMs: &requestLatencyMs,
		}
		if ts.perf.Stream && ts.perf.FirstTokenTime != nil {
			metrics.FirstTokenLatencyMs = &firstTokenLatencyMs
		}
		if ts.perf.ReasoningStartTime != nil && ts.perf.ReasoningEndTime != nil {
			if reasoningDurationMs := ts.perf.CalculateReasoningDurationMs(); reasoningDurationMs > 0 {
				metrics.ReasoningDurationMs = &reasoningDurationMs
			}
		}
	}

	err := ts.requestService.UpdateRequestCompleted(ctx, ts.request.ID, meta.ID, responseBody, metrics)
	if err != nil {
		log.Warn(ctx, "Failed to update request status to completed", log.Cause(err))
	}

	// Save all response chunks at once
	if err := ts.requestService.SaveRequestChunks(ctx, ts.request.ID, ts.responseChunks); err != nil {
		log.Warn(ctx, "Failed to save request chunks", log.Cause(err))
	}
}

// PersistentInboundTransformer wraps an inbound transformer with enhanced capabilities.
type PersistentInboundTransformer struct {
	wrapped transformer.Inbound
	state   *PersistenceState
}

func (p *PersistentInboundTransformer) TransformError(ctx context.Context, rawErr error) *httpclient.Error {
	return p.wrapped.TransformError(ctx, rawErr)
}

func (p *PersistentInboundTransformer) TransformRequest(ctx context.Context, request *httpclient.Request) (*llm.Request, error) {
	llmRequest, err := p.wrapped.TransformRequest(ctx, request)
	if err != nil {
		return nil, err
	}

	if key := p.state.APIKey; key != nil && key.ManagedRecipientID != nil {
		var pin int
		if isResponsesFormat(llmRequest.APIFormat) {
			pin, err = managedResponsesChannel(ctx, key, request.Body)
			if err != nil {
				return nil, err
			}
		}
		turn, err := beginManagedRoutingTurn(ctx, key, llmRequest.Model, pin)
		if err != nil {
			return nil, err
		}
		// This state is per Process, even when the authenticated context is
		// shared by several WS lanes. Never replace the key on that context.
		p.state.APIKey, p.state.managedTurn, p.state.managedResponseChannelID = turn.key, turn, pin
	}

	if p.state.AXOOriginalRaw != nil {
		p.state.AXOOriginalRaw.APIFormat = llmRequest.APIFormat.String()
		p.state.ompAtTurnLimit = ompHistoryAtLimit(p.state.AXOOriginalRaw, llmRequest)
	}

	llmRequest.RawRequest = request
	p.state.RawRequest = request
	p.state.LlmRequest = llmRequest
	p.state.OriginalRequestStream = llmRequest.Stream

	return llmRequest, nil
}

func (p *PersistentInboundTransformer) TransformResponse(ctx context.Context, response *llm.Response) (*httpclient.Response, error) {
	return p.wrapped.TransformResponse(ctx, response)
}

func (p *PersistentInboundTransformer) SuppressStreamEvent(resp *llm.Response) bool {
	filter, ok := p.wrapped.(transformer.StreamEventFilter)
	return ok && filter.SuppressStreamEvent(resp)
}

func (p *PersistentInboundTransformer) TransformStream(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error) {
	channelStream, err := p.wrapped.TransformStream(ctx, stream)
	if err != nil {
		return nil, err
	}

	persistentStream := NewInboundPersistentStream(
		ctx,
		channelStream,
		p.state.Request,
		p.state.RequestExec,
		p.state.RequestService,
		p, // Use the PersistentInboundTransformer as the transformer
		p.state.Perf,
		p.state,
	)

	return persistentStream, nil
}

func (p *PersistentInboundTransformer) AggregateStreamChunks(ctx context.Context, chunks []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
	body, meta, err := p.wrapped.AggregateStreamChunks(ctx, chunks)
	// Only autoAggregateStream can reach this point while the private stream
	// is pending. Its subsequent empty-response check can still veto the body.
	if err == nil && len(body) > 0 && p.state.rejectedAggregate {
		p.state.rejectedAggregate = false
	}
	return body, meta, err
}
