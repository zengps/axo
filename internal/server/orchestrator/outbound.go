package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// OutboundPersistentStream wraps a stream and tracks all responses for final saving to database.
// It implements the streams.Stream interface and handles persistence in the Close method.
//
//nolint:containedctx // Checked.
type OutboundPersistentStream struct {
	ctx context.Context

	RequestService  *biz.RequestService
	UsageLogService *biz.UsageLogService

	stream      streams.Stream[*httpclient.StreamEvent]
	request     *ent.Request
	requestExec *ent.RequestExecution

	transformer     transformer.Outbound
	perf            *biz.PerformanceRecord
	responseChunks  []*httpclient.StreamEvent
	closed          bool
	state           *PersistenceState
	terminalError   error
	providerRequest *httpclient.Request
	observedAttempt *groupFailoverAttempt
	attemptBytes    int
	providerDrained bool
	aggregated      bool
	aggregatedBody  []byte
	aggregatedMeta  llm.ResponseMeta
	aggregatedErr   error
	nativeFinal     *nativeTurnTransport
	rejectedEmpty   bool
	emptyUsageAudit map[string]int64
}

var _ streams.Stream[*httpclient.StreamEvent] = (*OutboundPersistentStream)(nil)

func NewOutboundPersistentStream(
	ctx context.Context,
	stream streams.Stream[*httpclient.StreamEvent],
	request *ent.Request,
	requestExec *ent.RequestExecution,
	requestService *biz.RequestService,
	usageLogService *biz.UsageLogService,
	outboundTransformer transformer.Outbound,
	perf *biz.PerformanceRecord,
	state *PersistenceState,
) *OutboundPersistentStream {
	s := &OutboundPersistentStream{
		ctx:             ctx,
		stream:          stream,
		request:         request,
		requestExec:     requestExec,
		RequestService:  requestService,
		UsageLogService: usageLogService,
		transformer:     outboundTransformer,
		perf:            perf,
		responseChunks:  make([]*httpclient.StreamEvent, 0),
		closed:          false,
		state:           state,
	}

	return s
}

func (ts *OutboundPersistentStream) Next() bool {
	if ts.terminalError == nil && ts.stream.Next() {
		return true
	}
	if ts.observedAttempt != nil && !ts.providerDrained {
		ts.providerDrained = true
		ts.observedAttempt.providerFinished(ts)
	}
	return false
}

func providerResponseFormat(out transformer.Outbound, req *httpclient.Request) llm.APIFormat {
	if req != nil && req.APIFormat != "" {
		return llm.APIFormat(req.APIFormat)
	}
	return out.APIFormat()
}

func (ts *OutboundPersistentStream) Current() *httpclient.StreamEvent {
	event := ts.stream.Current()
	if event != nil {
		// For raw binary audio chunks (TTS stream_format=audio), persist only a size
		// summary to avoid buffering the full audio payload in memory.
		ts.responseChunks = append(ts.responseChunks, httpclient.SummarizeBinaryChunk(event))
		format := providerResponseFormat(ts.transformer, ts.providerRequest)
		if ts.terminalError != nil {
			return event
		}
		if failure := detectRawStreamFailure(event, format); failure != nil {
			ts.terminalError = failure
			if ts.observedAttempt != nil {
				ts.observedAttempt.mu.Lock()
				ts.observedAttempt.providerErr = pipeline.WrapUpstreamError(failure)
				ts.observedAttempt.mu.Unlock()
			}
			ts.state.StreamCompleted = false
			if ts.perf != nil {
				ts.perf.Success, ts.perf.RequestCompleted = false, false
			}
			return event
		}
		// Check if this is a terminal event, which indicates the stream completed successfully.
		// For Chat Completions API this is the raw [DONE] event; for Responses API this is
		// response.completed; for Anthropic Messages API this is message_stop.
		terminal := IsTerminalStreamEvent(event)
		if ts.nativeFinal != nil {
			terminal = nativeUsageTerminal(event)
		}
		if ts.observedAttempt != nil {
			ts.attemptBytes = min(maxAttemptAggregateBytes+1, ts.attemptBytes+len(event.Data))
			ts.observedAttempt.providerEvent(event, format, terminal)
		}
		if terminal {
			ts.state.StreamCompleted = true
			ts.markPerformanceCompleted()
		}
	}

	return event
}

// Inspect only the selected generation protocol, never model content or other
// request formats. Responses deltas need no JSON decoding unless their envelope
// actually indicates a failure.
func detectRawStreamFailure(event *httpclient.StreamEvent, format llm.APIFormat) *llm.ResponseError {
	if event == nil {
		return nil
	}
	switch format {
	case llm.APIFormatOpenAIChatCompletion, llm.APIFormatAnthropicMessage:
		if hasRawErrorEnvelope(event) {
			return shared.DetectErrorEnvelope(event.Data, event.Type)
		}
		if format == llm.APIFormatOpenAIChatCompletion {
			return chatFinishFailure(event.Data)
		}
		return nil
	case llm.APIFormatGeminiContents:
		if hasRawErrorEnvelope(event) {
			return shared.DetectErrorEnvelope(event.Data, event.Type)
		}
		if gjson.GetBytes(event.Data, "promptFeedback.blockReason").String() == "" &&
			!hasNonEmptyJSONStringField(event.Data, "candidates", "finishReason") {
			return nil
		}
		return gemini.DetectResponseError(event.Data)
	case llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseCompact, llm.APIFormatOpenAIResponseWebSocket:
		if !isRawResponsesFailureCandidateType(event.Type) {
			kind := gjson.GetBytes(event.Data, "type").String()
			status := gjson.GetBytes(event.Data, "status").String()
			nestedStatus := gjson.GetBytes(event.Data, "response.status").String()
			rawError, nestedError := gjson.GetBytes(event.Data, "error"), gjson.GetBytes(event.Data, "response.error")
			if !isRawResponsesFailureCandidateType(kind) &&
				!isRawResponsesFailureCandidateStatus(status) && !isRawResponsesFailureCandidateStatus(nestedStatus) &&
				(!rawError.Exists() || rawError.Type == gjson.Null) && (!nestedError.Exists() || nestedError.Type == gjson.Null) {
				return nil
			}
		}
		return responses.DetectStreamError(event)
	default:
		return nil
	}
}

func chatFinishFailure(data []byte) *llm.ResponseError {
	_, reason := chatFinishOutcome(data)
	if reason == "" {
		return nil
	}
	return &llm.ResponseError{
		StatusCode: http.StatusBadGateway,
		Detail:     llm.ErrorDetail{Type: "generation_error", Code: reason, Message: "Chat generation ended: " + reason},
		Cause:      &httpclient.Error{StatusCode: http.StatusOK, Body: data},
	}
}

func isRawResponsesFailureCandidateType(kind string) bool {
	switch kind {
	case "error", "response.failed", "response.error", "response.cancelled", "response.canceled", "response.incomplete":
		return true
	default:
		return false
	}
}

func isRawResponsesFailureCandidateStatus(status string) bool {
	switch status {
	case "failed", "error", "cancelled", "canceled", "incomplete":
		return true
	default:
		return false
	}
}

func hasRawErrorEnvelope(event *httpclient.StreamEvent) bool {
	if event.Type == "error" || gjson.GetBytes(event.Data, "type").String() == "error" || gjson.GetBytes(event.Data, "event").String() == "error" {
		return true
	}
	rawError := gjson.GetBytes(event.Data, "error")
	return rawError.Exists() && rawError.Type != gjson.Null
}

func (ts *OutboundPersistentStream) Err() error {
	if ts.terminalError != nil {
		return ts.terminalError
	}
	return ts.stream.Err()
}

func (ts *OutboundPersistentStream) Close() error {
	if ts.closed {
		return nil
	}

	ts.closed = true
	// The pre-output empty probe rejects this attempt before Close. A provider
	// terminal/usage event must not turn that failed attempt into a success bill.
	if ts.rejectedEmpty {
		return ts.stream.Close()
	}
	if ts.state.rejectedAggregate {
		ts.state.StreamCompleted = false
	}
	ctx := ts.ctx

	log.Debug(ctx, "Closing persistent stream", log.Int("chunk_count", len(ts.responseChunks)), log.Bool("received_done", ts.state.StreamCompleted))

	streamErr := ts.Err()
	ctxErr := ctx.Err()

	// If we received the [DONE] event, treat the stream as successfully completed
	// even if there's a context cancellation error. This handles the case where
	// the client disconnects immediately after receiving the last chunk.
	if ts.state.StreamCompleted && (streamErr == nil || errors.Is(streamErr, context.Canceled) || httpclient.IsContextDeadline(streamErr)) {
		ts.logFinalizationDecision(ctx, "terminal_event_completed", streamErr, ctxErr, true, nil)
		// Stream completed successfully - perform final persistence
		log.Debug(ctx, "Stream completed successfully (received [DONE]), performing final persistence")
		ts.persistResponseChunks(ctx)

		return ts.stream.Close()
	}

	// The pipeline can reject a private stream above the raw decoder (e.g.
	// ErrStreamIncomplete on clean EOF). Keep the chunks but never replace the
	// error middleware's verdict with a usage-based completion or a new error.
	if ts.state.rejectedAggregate || streamErr != nil && !errors.Is(streamErr, context.Canceled) && !httpclient.IsContextDeadline(streamErr) {
		decision := "explicit_stream_error"
		if ts.state.rejectedAggregate {
			decision = "rejected_private_aggregate"
		}
		ts.logFinalizationDecision(ctx, decision, streamErr, ctxErr, false, nil)
		persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
		defer cancel()

		if streamErr != nil {
			ts.persistExecutionFailure(persistCtx, streamErr)
		}
		ts.persistFailureChunks(persistCtx)

		return ts.stream.Close()
	}

	var responseBody []byte
	var meta llm.ResponseMeta
	var aggErr error
	aggregatedCompleted := false

	if len(ts.responseChunks) > 0 {
		responseBody, meta, aggErr = ts.aggregateResponse(context.WithoutCancel(ctx))
		aggregatedCompleted = ts.nativeFinal == nil && aggErr == nil && isCompletedAggregated(meta)
		// Chat aggregation synthesizes finish_reason on EOF. Usage alone is
		// not a terminal frame for an interrupted or terminal-required stream.
		if providerResponseFormat(ts.transformer, ts.providerRequest) == llm.APIFormatOpenAIChatCompletion &&
			(ts.state.preOutput != nil || ctxErr != nil || streamErr != nil) && !meta.Completed {
			aggregatedCompleted = false
		}
		ts.logFinalizationDecision(ctx, "aggregated_outbound_chunks", streamErr, ctxErr, aggregatedCompleted, aggErr)
		if aggregatedCompleted {
			log.Debug(ctx, "Stream has valid complete response without terminal event, treating as completed")
			ts.state.StreamCompleted = true
			ts.markPerformanceCompleted()
			enqueueCompletedPerformance(ts.ctx, ts.state)
		}
	} else {
		ts.logFinalizationDecision(ctx, "no_outbound_chunks_to_aggregate", streamErr, ctxErr, false, nil)
	}

	// ended without a terminal event / complete aggregated response.
	if (ctxErr != nil || streamErr != nil) && !ts.state.StreamCompleted {
		ts.logFinalizationDecision(ctx, "incomplete_stream_with_error", streamErr, ctxErr, aggregatedCompleted, aggErr)
		persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
		defer cancel()

		errToReport := streamErr
		if errToReport == nil {
			errToReport = ctxErr
		}
		if errToReport == nil {
			errToReport = ErrStreamIncomplete
		}

		ts.persistExecutionFailure(persistCtx, errToReport)
		ts.persistFailureChunks(persistCtx)

		return ts.stream.Close()
	}

	if !ts.state.StreamCompleted {
		ts.logFinalizationDecision(ctx, "incomplete_stream_without_terminal_event", streamErr, ctxErr, aggregatedCompleted, aggErr)
		persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
		defer cancel()

		ts.persistExecutionFailure(persistCtx, ErrStreamIncomplete)
		ts.persistFailureChunks(persistCtx)

		return ts.stream.Close()
	}

	// Stream completed successfully - perform final persistence
	log.Debug(ctx, "Stream completed successfully, performing final persistence")
	decision := "completed_after_aggregation"
	if len(responseBody) == 0 {
		decision = "completed_via_chunk_persistence"
	}
	ts.logFinalizationDecision(ctx, decision, streamErr, ctxErr, aggregatedCompleted, aggErr)

	if len(responseBody) > 0 {
		ts.persistAggregatedResponse(context.WithoutCancel(ctx), responseBody, meta)
	} else {
		ts.persistResponseChunks(ctx)
	}

	return ts.stream.Close()
}

func (ts *OutboundPersistentStream) markPerformanceCompleted() {
	if ts.perf == nil || ts.perf.RequestCompleted {
		return
	}

	ts.perf.MarkSuccess()
}

func (ts *OutboundPersistentStream) logFinalizationDecision(ctx context.Context, decision string, streamErr error, ctxErr error, aggregatedCompleted bool, aggregatedErr error) {
	fields := []log.Field{
		log.String("decision", decision),
		log.Bool("terminal_event_seen", ts.state.StreamCompleted),
		log.Int("chunk_count", len(ts.responseChunks)),
		log.String("api_format", string(ts.transformer.APIFormat())),
		log.Bool("aggregated_completed", aggregatedCompleted),
	}

	if streamErr != nil {
		fields = append(fields, log.String("stream_err", streamErr.Error()))
	}
	if ctxErr != nil {
		fields = append(fields, log.String("ctx_err", ctxErr.Error()))
	}
	if aggregatedErr != nil {
		fields = append(fields, log.String("aggregated_err", aggregatedErr.Error()))
	}

	log.Debug(ctx, "Outbound stream finalization decision", fields...)
}

func (ts *OutboundPersistentStream) persistResponseChunks(ctx context.Context) {
	defer func() {
		if cause := recover(); cause != nil {
			log.Warn(ctx, "Failed to persist outbound response chunks", log.Any("cause", cause))
			ts.completeWithoutBody(ts.failureLatencyMetrics())
		}
	}()

	// Update request execution with aggregated chunks
	if ts.requestExec != nil {
		// Use context without cancellation to ensure persistence even if client canceled
		persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
		defer cancel()

		responseBody, meta, err := ts.aggregateResponse(persistCtx)
		if err != nil {
			log.Warn(persistCtx, "Failed to aggregate chunks using transformer", log.Cause(err))
			ts.completeWithoutBody(ts.failureLatencyMetrics())
			ts.persistFailureChunks(persistCtx)
			return
		}

		ts.persistAggregatedResponse(persistCtx, responseBody, meta)
	}
}

func (ts *OutboundPersistentStream) completeWithoutBody(metrics *biz.LatencyMetrics) {
	if ts.nativeFinal != nil || ts.requestExec == nil || !ts.state.StreamCompleted {
		return // Native continuation receipts have their own settlement protocol.
	}
	ctx, cancel := xcontext.DetachWithTimeout(ts.ctx, 10*time.Second)
	defer cancel()
	if err := ts.RequestService.CompleteExecutionWithoutBody(ctx, ts.requestExec, metrics); err != nil {
		log.Warn(ctx, "Failed to persist stream execution status without body", log.Cause(err))
	}
}

// aggregateResponse reuses the final provider aggregation for observation and
// persistence. It runs only after consumption has ended, never on every chunk.
func (ts *OutboundPersistentStream) aggregateResponse(ctx context.Context) ([]byte, llm.ResponseMeta, error) {
	if ts.observedAttempt == nil {
		return ts.transformer.AggregateStreamChunks(ctx, ts.state.RawProviderRequest, ts.responseChunks)
	}
	if ts.aggregated {
		// The bounded EOF aggregation has already done this work for Close.
		return ts.aggregatedBody, ts.aggregatedMeta, ts.aggregatedErr
	}
	body, meta, err := ts.transformer.AggregateStreamChunks(ctx, ts.providerRequest, ts.responseChunks)
	if ts.closed {
		ts.observedAttempt.finishDeferredAggregation(body, meta, err)
	} else {
		ts.aggregatedBody, ts.aggregatedMeta, ts.aggregatedErr = body, meta, err
		ts.aggregated = true
	}
	return body, meta, err
}

// persistFailureChunks stores buffered SSE chunks for a failed/incomplete stream
// without marking the execution completed or writing usage. Callers must already
// hold a detached persist context so client cancel cannot abort the write.
func (ts *OutboundPersistentStream) persistFailureChunks(ctx context.Context) {
	if ts.requestExec == nil || len(ts.responseChunks) == 0 {
		return
	}

	if err := ts.RequestService.SaveRequestExecutionChunks(ctx, ts.requestExec.ID, ts.responseChunks); err != nil {
		log.Warn(ctx, "Failed to save request execution chunks after stream failure", log.Cause(err))
	}
}

// failureLatencyMetrics captures the latency metrics collected before the stream failed,
// so a failed execution still records its time-to-first-token and total latency.
func (ts *OutboundPersistentStream) failureLatencyMetrics() *biz.LatencyMetrics {
	if ts.perf == nil || ts.perf.StartTime.IsZero() {
		return nil
	}

	endTime := ts.perf.EndTime
	if endTime.IsZero() {
		endTime = time.Now()
	}

	latencyMs := biz.ClampLatency(endTime.Sub(ts.perf.StartTime).Milliseconds())
	metrics := &biz.LatencyMetrics{LatencyMs: &latencyMs}

	if ts.perf.Stream && ts.perf.FirstTokenTime != nil {
		firstTokenLatencyMs := biz.ClampLatency(ts.perf.FirstTokenTime.Sub(ts.perf.StartTime).Milliseconds())
		metrics.FirstTokenLatencyMs = &firstTokenLatencyMs
	}

	return metrics
}

// persistExecutionFailure marks the execution failed (or canceled) with a classified
// error and the latency metrics captured before the failure.
func (ts *OutboundPersistentStream) persistExecutionFailure(ctx context.Context, rawErr error) {
	if ts.requestExec == nil {
		return
	}
	if ts.nativeFinal != nil && ts.nativeFinal.out.settleNativeError(ctx, rawErr) {
		return
	}

	err := persistRequestExecutionFailure(ctx, ts.RequestService, ts.requestExec.ID, rawErr, ts.failureLatencyMetrics(), nil)
	if err != nil {
		log.Warn(ctx, "Failed to update request execution status from error", log.Cause(err))
	}
}

func (ts *OutboundPersistentStream) persistAggregatedResponse(ctx context.Context, responseBody []byte, meta llm.ResponseMeta) {
	if ts.requestExec == nil {
		return
	}

	if ts.nativeFinal != nil {
		// DTO aggregation defaults missing counters to zero; only a real
		// terminal wire snapshot may establish this continuation's usage.
		var reported []byte
		for _, ev := range ts.responseChunks {
			if nativeUsageTerminal(ev) {
				reported = ev.Data
			}
		}
		if err := ts.nativeFinal.postFinalUsage(ctx, reported, true); err != nil {
			ts.terminalError = err
			log.Warn(ctx, "Could not settle native continuation", log.Cause(err))
			return
		}
	}
	// Try to create usage log from aggregated response
	if usage := meta.Usage; ts.nativeFinal == nil && usage != nil {
		_, err := ts.UsageLogService.CreateUsageLogFromRequest(ctx, ts.request, ts.requestExec, usage)
		if err != nil {
			log.Warn(ctx, "Failed to create usage log from request", log.Cause(err))
		}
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

	err := ts.RequestService.UpdateRequestExecutionCompleted(
		ctx,
		ts.requestExec.ID,
		meta.ID,
		responseBody,
		metrics,
	)
	if err != nil {
		log.Warn(
			ctx,
			"Failed to store the completed execution response",
			log.Cause(err),
		)
		ts.completeWithoutBody(metrics)
	}

	// Save all response chunks at once
	if err := ts.RequestService.SaveRequestExecutionChunks(ctx, ts.requestExec.ID, ts.responseChunks); err != nil {
		log.Warn(ctx, "Failed to save request execution chunks", log.Cause(err))
	}
}

func isCompletedAggregated(meta llm.ResponseMeta) bool {
	return meta.Completed ||
		(meta.Usage != nil && meta.Usage.CompletionTokens > 0)
}

type localSkipSentinelError string

func (e localSkipSentinelError) Error() string   { return string(e) }
func (e localSkipSentinelError) LocalSkip() bool { return true }

var errSkipCandidateByCircuitBreaker error = localSkipSentinelError("skip candidate by circuit breaker")

// PersistentOutboundTransformer wraps an outbound transformer with shared persistence state.
type PersistentOutboundTransformer struct {
	wrapped                       transformer.Outbound
	state                         *PersistenceState
	outboundLlmRequestMiddlewares []pipeline.OutboundLlmRequestMiddleware
	groupFailoverAttempt          *groupFailoverAttempt
	emptyResponseStream           *OutboundPersistentStream
	emptyAttemptUsage             emptyAttemptUsage
	nativeTransport               *nativeTurnTransport // only the currently admitted generation
}

func shouldForceStreamingForCandidate(candidate *ChannelModelsCandidate, req *llm.Request) bool {
	if candidate == nil || candidate.Channel == nil || req == nil {
		return false
	}

	if req.Stream != nil && *req.Stream {
		return false
	}

	if candidate.Channel.Policies.Stream != objects.CapabilityPolicyRequire {
		return false
	}

	return supportsAutoAggregateRequest(req)
}

func selectOutboundForCandidate(candidate *ChannelModelsCandidate) transformer.Outbound {
	if candidate == nil || candidate.Channel == nil {
		return nil
	}

	if candidate.APIFormat != "" && candidate.Channel.Outbounds != nil {
		if out, ok := candidate.Channel.Outbounds[candidate.APIFormat]; ok {
			return out
		}
	}

	return candidate.Channel.Outbound
}

// refreshCandidateAPIFormat synchronizes the candidate-level protocol with the
// model currently being attempted. Candidates selected through the model
// association path carry a per-model format table; the fallback computation is
// kept for candidates constructed by older callers and tests.
func (p *PersistentOutboundTransformer) refreshCandidateAPIFormat(
	ctx context.Context,
	candidate *ChannelModelsCandidate,
	modelIndex int,
	req *llm.Request,
) {
	if candidate == nil || candidate.Channel == nil || modelIndex < 0 || modelIndex >= len(candidate.Models) {
		return
	}

	if len(candidate.modelAPIFormats) == len(candidate.Models) {
		candidate.APIFormat = candidate.modelAPIFormats[modelIndex]
		return
	}

	// Preserve an explicitly populated format when no per-model table is
	// available. This covers legacy/specified selectors that already selected
	// their endpoint before entering the persistent transformer.
	if candidate.APIFormat != "" || req == nil {
		return
	}

	requestModel := req.Model
	if p != nil && p.state != nil && p.state.OriginalModel != "" {
		requestModel = p.state.OriginalModel
	}

	entry := candidate.Models[modelIndex]
	endpoints := applyForcedAPIFormats(ctx, candidate.Channel, []biz.ChannelModelEntry{entry}, requestModel, candidate.Channel.ResolveEndpoints())
	candidate.APIFormat = SelectAPIFormat(endpoints, req)
}

// APIFormat returns the API format of the transformer.
func (p *PersistentOutboundTransformer) APIFormat() llm.APIFormat {
	return p.wrapped.APIFormat()
}

func (p *PersistentOutboundTransformer) TransformError(ctx context.Context, rawErr *httpclient.Error) *llm.ResponseError {
	return p.wrapped.TransformError(ctx, rawErr)
}

func (p *PersistentOutboundTransformer) TransformRequest(ctx context.Context, llmRequest *llm.Request) (*httpclient.Request, error) {
	if len(p.state.ChannelModelsCandidates) == 0 {
		if key := p.state.APIKey; key != nil && key.ManagedRecipientID != nil {
			return nil, biz.ErrManagedRouteDenied
		}
		return nil, errors.New("no candidates available: candidates should be selected by inbound transformer")
	}

	// Select current candidate for this attempt
	if p.state.CurrentCandidateIndex >= len(p.state.ChannelModelsCandidates) {
		return nil, fmt.Errorf("%w: all candidates exhausted", biz.ErrInternal)
	}
	if err := p.state.reserveFailoverCapacity(ctx, llmRequest); err != nil {
		// Preserve the queue's channel for diagnostics/recovery, not as a send.
		candidate := p.state.ChannelModelsCandidates[p.state.CurrentCandidateIndex]
		p.state.CurrentCandidate = candidate
		p.refreshCandidateAPIFormat(ctx, candidate, p.state.CurrentModelIndex, llmRequest)
		p.wrapped = selectOutboundForCandidate(candidate)
		return nil, err
	}
	candidate := p.state.ChannelModelsCandidates[p.state.CurrentCandidateIndex]
	if key := p.state.APIKey; key != nil && key.ManagedRecipientID != nil {
		if p.state.managedTurn == nil || p.state.managedTurn.mappedModel != p.state.OriginalModel ||
			candidate == nil || candidate.Channel == nil || candidate.Channel.Channel == nil ||
			(p.state.managedResponseChannelID != 0 && p.state.managedResponseChannelID != candidate.Channel.ID) {
			return nil, biz.ErrManagedRouteDenied
		}
		if err := p.state.managedTurn.authorize(ctx, candidate.Channel.ID); err != nil {
			return nil, err
		}
	}
	entry := candidate.Models[p.state.CurrentModelIndex]

	p.state.CurrentCandidate = candidate
	p.state.StreamCompleted = false
	p.state.rejectedAggregate = false
	p.refreshCandidateAPIFormat(ctx, candidate, p.state.CurrentModelIndex, llmRequest)

	p.wrapped = selectOutboundForCandidate(candidate)

	log.Debug(ctx, "using candidate",
		log.String("channel", candidate.Channel.Name),
		log.String("request_model", p.state.OriginalModel),
		log.String("actual_model", entry.ActualModel),
		log.String("api_format", candidate.APIFormat),
	)

	var historyErr error
	llmRequest, historyErr = p.prepareAXOHistory(ctx, llmRequest)
	if historyErr != nil {
		return nil, historyErr
	}
	llmRequest.Model = entry.ActualModel

	outboundFormat := p.wrapped.APIFormat()
	if candidate.APIFormat != "" {
		outboundFormat = llm.APIFormat(candidate.APIFormat)
	}

	if p.state.managedResponseChannelID != 0 && !isResponsesFormat(outboundFormat) {
		return nil, biz.ErrManagedRouteDenied
	}

	// Apply channel transform options to create a new request
	llmRequest = applyTransformOptions(llmRequest, candidate.Channel.Settings)
	llmRequest = applyReasoningEffortMapping(llmRequest, candidate.Channel.Settings)
	for _, middleware := range p.outboundLlmRequestMiddlewares {
		transformedRequest, err := middleware.OnOutboundLlmRequest(ctx, llmRequest, outboundFormat)
		if err != nil {
			return nil, fmt.Errorf("failed to apply %s middleware: %w", middleware.Name(), err)
		}
		llmRequest = transformedRequest
	}
	llmRequest = filterResponseCustomToolMessagesForNonResponsesOutbound(llmRequest, outboundFormat)

	if shouldForceStreamingForCandidate(candidate, llmRequest) {
		// This private stream cannot use the independent pass-through drain:
		// client and provider stream modes differ. Require the pipeline's own
		// successful inbound aggregation before either Close may settle it.
		p.state.rejectedAggregate = true
		streamPtr := lo.ToPtr(true)
		llmRequest.Stream = streamPtr
		if llmRequest.StreamOptions == nil {
			llmRequest.StreamOptions = &llm.StreamOptions{}
		}
		llmRequest.StreamOptions.IncludeUsage = true
		if p.state != nil && p.state.LlmRequest != nil {
			p.state.LlmRequest.Stream = streamPtr
			if p.state.LlmRequest.StreamOptions == nil {
				p.state.LlmRequest.StreamOptions = &llm.StreamOptions{}
			}
			p.state.LlmRequest.StreamOptions.IncludeUsage = true
		}
	}

	if p.state.AXORoundRaw != nil {
		p.state.LlmRequest = llmRequest
	}

	httpRequest, err := p.transformDuduToolRequest(ctx, llmRequest)
	if err != nil {
		return nil, err
	}

	if httpRequest.APIFormat != "" {
		outboundFormat = llm.APIFormat(httpRequest.APIFormat)
	}

	// Capacity spill can replace the first candidate. Check the resolved route
	// after history validation but before raw middleware records an execution.
	if p.state.ompAtTurnLimit && outboundFormat == llm.APIFormatOpenAIResponse &&
		p.state.APIKey != nil && p.state.APIKey.ManagedRecipientID == nil &&
		isInterceptableChatRequest(ctx, p.state.AXOOriginalRaw.Path) && !shared.IsResponsesWebSocket(ctx) &&
		ompTurnChannel(candidate.Channel.Channel) && !axo.DuduAdmissionApplies(candidate.Channel.Channel, httpRequest.URL) {
		if transport, ok := p.wrapped.(*responses.OutboundTransformer); ok && transport.IsHTTPResponsesTransport() {
			return nil, ompTurnLimit{errors.New("OMP local compaction required before dispatch: 100 model replies")}
		}
	}

	// The channel key provider is evaluated by the selected outbound transformer,
	// so the identity is only known after this transform. Capture this round's
	// real credential instead of inferring it from key position.
	if p.state != nil {
		credentialRef := ""
		if key, ok := contexts.GetChannelAPIKey(ctx); ok {
			credentialRef = key
		} else if candidate.Channel.Credentials.IsOAuth() {
			credentialRef = objects.OAuthCredentialRef
		}
		p.state.AXOCredentialRef = credentialRef
		p.state.AXORequestURL = httpRequest.URL
		p.state.AXOChannelProxy = nil
		if candidate.Channel.Settings != nil {
			p.state.AXOChannelProxy = candidate.Channel.Settings.Proxy
		}
		// An explicit test proxy override wins over the channel proxy for this round.
		if p.state.Proxy != nil {
			p.state.AXOChannelProxy = p.state.Proxy
		}
	}

	return httpRequest, nil
}

func filterResponseCustomToolMessagesForNonResponsesOutbound(
	llmRequest *llm.Request,
	outboundFormat llm.APIFormat,
) *llm.Request {
	if llmRequest == nil {
		return nil
	}

	if !isResponsesFormat(llmRequest.APIFormat) || isResponsesFormat(outboundFormat) || !containsResponseCustomToolMessages(llmRequest.Messages) {
		return llmRequest
	}

	cloned := *llmRequest
	cloned.Messages = shared.FilterOutResponseCustomToolMessages(llmRequest.Messages)

	return &cloned
}

func isResponsesFormat(format llm.APIFormat) bool {
	return format == llm.APIFormatOpenAIResponse || format == llm.APIFormatOpenAIResponseCompact
}

func containsResponseCustomToolMessages(messages []llm.Message) bool {
	for _, msg := range messages {
		for _, toolCall := range msg.ToolCalls {
			if toolCall.Type == llm.ToolTypeResponsesCustomTool || toolCall.ResponseCustomToolCall != nil {
				return true
			}
		}
	}

	return false
}

func (p *PersistentOutboundTransformer) TransformResponse(ctx context.Context, response *httpclient.Response) (*llm.Response, error) {
	resp, err := p.wrapped.TransformResponse(ctx, response)
	if err == nil && resp != nil && resp.Error == nil && response != nil && providerResponseFormat(p.wrapped, response.Request) == llm.APIFormatOpenAIChatCompletion {
		if failure := chatFinishFailure(response.Body); failure != nil {
			raw := failure.Cause.(*httpclient.Error)
			raw.StatusCode, raw.Headers = response.StatusCode, response.Headers
			if response.Request != nil {
				raw.Method, raw.URL = response.Request.Method, response.Request.URL
			}
			return nil, failure
		}
	}
	if e := p.nativeTransport; e != nil && e.continuing && response != nil && resp != nil && err == nil {
		e.finalBody = response.Body
		_, resp.Usage = nativeReportedUsage(nativeMeterRoot(response.Body), len(response.Body) != 0, false)
	}
	if p.groupFailoverAttempt != nil {
		p.groupFailoverAttempt.decodedResponse(resp)
		if response != nil && p.wrapped.APIFormat() == llm.APIFormatGeminiContents {
			p.groupFailoverAttempt.observeGeminiBlock(response.Body)
		}
		if response != nil && (p.wrapped.APIFormat() == llm.APIFormatOpenAIResponse || p.wrapped.APIFormat() == llm.APIFormatOpenAIResponseWebSocket) {
			p.groupFailoverAttempt.observeResponsesBody(response.Body)
		}
	}
	return resp, err
}

func (p *PersistentOutboundTransformer) TransformStream(ctx context.Context, req *httpclient.Request, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
	attempt := p.groupFailoverAttempt
	persistentStream := NewOutboundPersistentStream(
		ctx,
		stream,
		p.state.Request,
		p.state.RequestExec,
		p.state.RequestService,
		p.state.UsageLogService,
		p.wrapped, // Pass the wrapped outbound transformer for chunk aggregation
		p.state.Perf,
		p.state,
	)
	p.emptyResponseStream = persistentStream
	persistentStream.providerRequest = req
	if e := p.nativeTransport; e != nil && e.continuing {
		persistentStream.nativeFinal = e
	}
	if attempt != nil {
		attempt.streaming = true
		persistentStream.observedAttempt = attempt
		attempt.independentDrain = p.state.RawStreamCh != nil
	}
	var source streams.Stream[*httpclient.StreamEvent] = persistentStream
	if providerResponseFormat(p.wrapped, req) == llm.APIFormatOpenAIChatCompletion {
		// Chat decoders can yield a failed finish as an ordinary delta. Stop on
		// this very frame, before its content can commit the attempt in pre-read.
		source = streams.MapErr(source, func(event *httpclient.StreamEvent) (*httpclient.StreamEvent, error) {
			return event, persistentStream.terminalError
		})
	}
	llmStream, err := p.wrapped.TransformStream(ctx, req, source)
	if err != nil {
		return nil, err
	}
	if e := p.nativeTransport; e != nil && e.continuing {
		llmStream = streams.Map(llmStream, func(r *llm.Response) *llm.Response {
			// Some DTOs turn a partial usage object into fabricated zeroes.
			if r != nil && r.Usage != nil && len(persistentStream.responseChunks) != 0 {
				ev := persistentStream.responseChunks[len(persistentStream.responseChunks)-1]
				if ev != nil {
					_, r.Usage = nativeReportedUsage(nativeMeterRoot(ev.Data), len(ev.Data) != 0, true)
				}
			}
			return r
		})
	}
	if attempt != nil {
		llmStream = &groupFailoverDecoderStream{Stream: llmStream, attempt: attempt}
	}
	return llmStream, nil
}

func (p *PersistentOutboundTransformer) AggregateStreamChunks(
	ctx context.Context, req *httpclient.Request,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return p.wrapped.AggregateStreamChunks(ctx, req, chunks)
}

// GetRequestExecution returns the current request execution.
func (p *PersistentOutboundTransformer) GetRequestExecution() *ent.RequestExecution {
	return p.state.RequestExec
}

// GetRequest returns the current request.
func (p *PersistentOutboundTransformer) GetRequest() *ent.Request {
	return p.state.Request
}

// GetCurrentChannel returns the current channel.
func (p *PersistentOutboundTransformer) GetCurrentChannel() *biz.Channel {
	if p.state == nil || p.state.CurrentCandidate == nil {
		return nil
	}

	return p.state.CurrentCandidate.Channel
}

// GetCurrentModelID returns the current model ID for logging purposes.
func (p *PersistentOutboundTransformer) GetCurrentModelID() string {
	if p.state.CurrentCandidate == nil || len(p.state.CurrentCandidate.Models) == 0 {
		return ""
	}

	return p.state.CurrentCandidate.Models[p.state.CurrentModelIndex].ActualModel
}

// GetRequestedModel returns the originally requested model ID.
func (p *PersistentOutboundTransformer) GetRequestedModel() string {
	return p.state.OriginalModel
}

// HasMoreChannels returns true if there are more candidates available for retry.
// It implements the pipeline.Retryable interface.
func (p *PersistentOutboundTransformer) HasMoreChannels() bool {
	return p.state.AXOHistoryError == nil && p.state.nextCandidateIndex(p.state.CurrentCandidateIndex+1) < len(p.state.ChannelModelsCandidates)
}

// resetPassThroughStreamState cancels the current attempt's fan-out goroutine (if any)
// and clears pass-through stream state so the next attempt starts with a clean slate.
// Must be called before every retry to prevent goroutine leaks and data races on
// state.RawStreamErrRef.
func (p *PersistentOutboundTransformer) resetPassThroughStreamState() {
	if p.state.RawStreamCancel != nil {
		p.state.RawStreamCancel()
		p.state.RawStreamCancel = nil
	}
	p.state.RawStreamCh = nil
	p.state.RawStreamErrRef = nil
	p.state.RawStreamClaimed = nil
}

// NextChannel moves to the next available candidate for retry.
// It implements the pipeline.Retryable interface.
func (p *PersistentOutboundTransformer) NextChannel(ctx context.Context) error {
	// Cancel any in-flight pass-through stream goroutine from the previous attempt
	// so it exits promptly and releases its upstream HTTP connection.
	p.resetPassThroughStreamState()

	p.state.CurrentCandidateIndex = p.state.nextCandidateIndex(p.state.CurrentCandidateIndex + 1)

	p.state.CurrentModelIndex = 0
	if p.state.CurrentCandidateIndex >= len(p.state.ChannelModelsCandidates) {
		return errors.New("no more candidates available for retry")
	}

	p.state.refreshFailoverTail(ctx)

	// Reset request execution for the new candidate
	p.state.RequestExec = nil
	p.state.PassThroughApplied = false
	p.state.capacity.choose = len(p.state.capacity.order) > 0

	candidate := p.state.ChannelModelsCandidates[p.state.CurrentCandidateIndex]
	p.state.CurrentCandidate = candidate
	p.refreshCandidateAPIFormat(ctx, candidate, p.state.CurrentModelIndex, p.state.LlmRequest)
	p.wrapped = selectOutboundForCandidate(candidate)

	if log.DebugEnabled(ctx) {
		model := candidate.Models[0].ActualModel
		log.Debug(ctx, "switching to next channel for retry",
			log.String("channel", candidate.Channel.Name),
			log.String("model", model),
			log.Int("index", p.state.CurrentCandidateIndex),
			log.String("api_format", candidate.APIFormat),
		)
	}

	return nil
}

// CanRetry returns true if the current channel can be retried.
// It implements the pipeline.ChannelRetryable interface, it just check the error is retryable, the
// pipeline will ensure the maxSameChannelRetries is not exceeded.
func (p *PersistentOutboundTransformer) CanRetry(err error) bool {
	if p.state.AXOHistoryError != nil {
		return false
	}

	if p.state.CurrentCandidate == nil {
		return false
	}
	if !p.state.groupAdmission.allows(p.state.CurrentCandidate) || !p.state.preOutput.availableNow(p.state.CurrentCandidate) {
		return false
	}
	if errors.Is(err, errSkipCandidateByCircuitBreaker) || LocalAdmissionError(err) || errors.Is(err, transformer.ErrInvalidRequest) {
		return false
	}

	// Local admission rejection: the same channel cannot make progress until the
	// local queue/RPM state changes, so bounce immediately to the next channel.
	if isChannelQueueError(err) || isLocalRPMExhaustedError(err) {
		return false
	}

	// Empty response detection: allow same-channel retry so the pipeline can
	// re-execute the request against the same (or next model in the) channel.
	if errors.Is(err, pipeline.ErrEmptyResponse) ||
		errors.Is(err, pipeline.ErrEmptyStreamChunks) ||
		errors.Is(err, pipeline.ErrEmptyAggregatedBody) {
		log.Debug(context.Background(), "empty response detected",
			log.Int("channel_id", p.state.CurrentCandidate.Channel.ID),
		)

		return true
	}

	// Output interception treats upstream failures independently of status code.
	// The configured per-channel retry count applies before switching routes.
	if p.state.preOutput != nil && pipeline.IsUpstreamError(err) {
		return true
	}

	// if there are more models available in the current candidate, try the next model.
	if p.state.CurrentModelIndex+1 < len(p.state.CurrentCandidate.Models) {
		return true
	}

	// otherwise check if the error is retryable for the current channel.
	return isRetryableErrorForChannel(err, p.state.CurrentCandidate.Channel)
}

// PrepareForRetry implements the pipeline.ChannelRetryable interface.
// This will reset the request execution for the same channel, so that the same request can be retried.
// It will try the next model in the same channel if available.
func (p *PersistentOutboundTransformer) PrepareForRetry(ctx context.Context) error {
	candidate := p.state.CurrentCandidate

	// Reset request execution for the same channel.
	p.state.RequestExec = nil
	p.state.PassThroughApplied = false

	// Cancel any in-flight pass-through stream goroutine from the previous attempt
	// so it exits promptly and releases its upstream HTTP connection.
	p.resetPassThroughStreamState()

	// If there's another model in the list, advance to it.
	if p.state.CurrentModelIndex+1 < len(candidate.Models) {
		// Increase the model index to the next model.
		p.state.CurrentModelIndex++
		p.refreshCandidateAPIFormat(ctx, candidate, p.state.CurrentModelIndex, p.state.LlmRequest)
		p.wrapped = selectOutboundForCandidate(candidate)

		if log.DebugEnabled(ctx) {
			model := candidate.Models[p.state.CurrentModelIndex].ActualModel
			log.Debug(ctx, "prepared same channel retry for next model",
				log.Any("channel", candidate.Channel.Name),
				log.Any("model", model),
				log.String("api_format", candidate.APIFormat),
				log.Int("current_candidate_index", p.state.CurrentCandidateIndex),
				log.Int("current_entry_index", p.state.CurrentModelIndex),
			)
		}

		return nil
	}

	// Otherwise, we're retrying the current (last) model.
	// It handle the models count less than retry policy.
	if log.DebugEnabled(ctx) {
		model := candidate.Models[p.state.CurrentModelIndex].ActualModel
		log.Debug(ctx, "prepared same channel retry for same model",
			log.Any("channel", candidate.Channel.Name),
			log.Any("model", model),
			log.Int("current_candidate_index", p.state.CurrentCandidateIndex),
			log.Int("current_entry_index", p.state.CurrentModelIndex),
		)
	}

	return nil
}

// CustomizeExecutor customizes the executor for the current channel.
// If the current channel has an executor, it will be used.
// Otherwise, the default executor will be used.
//
// The customized executor will be used to execute the request.
// e.g. the aws bedrock process need a custom executor to handle the request.
// It implements the pipeline.ChannelCustomizedExecutor interface.
func (p *PersistentOutboundTransformer) CustomizeExecutor(executor pipeline.Executor) pipeline.Executor {
	p.nativeTransport = nil
	if native := p.nativeAttemptExecutor(executor); native != nil {
		return native
	}
	if p.state != nil && p.state.APIKey != nil && p.state.APIKey.ManagedRecipientID != nil {
		var channelID int
		if ch := p.GetCurrentChannel(); ch != nil && ch.Channel != nil {
			channelID = ch.ID
		}
		return &managedAdmissionExecutor{executor: executor, customize: p.customizeExecutor, turn: p.state.managedTurn, channelID: channelID}
	}
	return p.customizeExecutor(executor)
}

func (p *PersistentOutboundTransformer) customizeExecutor(executor pipeline.Executor) pipeline.Executor {
	// Start with the default executor, then layer customizations.
	customizedExecutor := executor
	channel := p.GetCurrentChannel()
	if channel == nil {
		return customizedExecutor
	}
	if dudu := p.duduAdmissionExecutor(); dudu != nil {
		if _, refused := dudu.(*duduAdmissionRefusedExecutor); refused {
			return dudu
		}
		return p.admittedExecutor(p.observeSpeedExecutor(dudu))
	}

	// 1. Apply proxy settings. Test proxy override takes precedence over channel settings.
	if p.state.Proxy != nil {
		if channel.HTTPClient != nil {
			customizedExecutor = channel.HTTPClient.WithProxy(p.state.Proxy)
		} else {
			customizedExecutor = httpclient.NewHttpClientWithProxy(p.state.Proxy)
		}
	} else if channel.HTTPClient != nil {
		// Use the channel's own HTTP client, which is pre-configured with its proxy settings.
		customizedExecutor = channel.HTTPClient
	}
	// 2. Allow the selected outbound transformer (e.g., for AWS signing or Responses WebSocket) to further customize the client.
	outbound := p.wrapped
	if outbound == nil {
		outbound = channel.Outbound
	}
	if custom, ok := outbound.(pipeline.ChannelCustomizedExecutor); ok {
		customizedExecutor = custom.CustomizeExecutor(customizedExecutor)
	}
	if axo.Protected(channel.Channel) {
		targetURL := p.state.AXORequestURL
		if targetURL == "" {
			targetURL = channel.BaseURL
		}
		credentialRef := p.state.AXOCredentialRef
		customizedExecutor = axo.CustomizeExecutor(channel.Channel, axo.EgressTarget{
			Channel:        channel.Channel,
			CredentialRef:  credentialRef,
			CredentialName: credentialRef,
			ChannelProxy:   p.state.AXOChannelProxy,
			TargetURL:      targetURL,
		}, customizedExecutor)
	}
	return p.admittedExecutor(p.observeSpeedExecutor(customizedExecutor))
}

func (p *PersistentOutboundTransformer) observeSpeedExecutor(executor pipeline.Executor) pipeline.Executor {
	if p.state == nil || p.state.RoutingPolicy.LoadBalancerStrategy != biz.LoadBalancerStrategyFailover {
		return executor
	}
	// The HTTP upgrade on a new WebSocket can itself invoke WroteRequest.
	// It is not the generation-frame send (which can wait for a pooled lease).
	if ch := p.GetCurrentChannel(); ch != nil && p.wrapped != nil && p.wrapped.APIFormat() == llm.APIFormatOpenAIResponse &&
		slices.Contains(biz.EndpointDisplayFormats(ch.Channel), llm.APIFormatOpenAIResponseWebSocket.String()) {
		return executor
	}
	return groupSpeedExecutor{Executor: executor, outbound: p}
}

type managedAdmissionExecutor struct {
	executor  pipeline.Executor
	customize func(pipeline.Executor) pipeline.Executor
	turn      *managedRoutingTurn
	channelID int
}

func (e *managedAdmissionExecutor) authorize(ctx context.Context) error {
	return e.turn.authorize(ctx, e.channelID)
}

func (e *managedAdmissionExecutor) Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
	if err := e.authorize(ctx); err != nil {
		return nil, err
	}
	return e.customize(e.executor).Do(httpclient.WithDispatchGuard(ctx, e.authorize), request)
}

func (e *managedAdmissionExecutor) DoStream(ctx context.Context, request *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	if err := e.authorize(ctx); err != nil {
		return nil, err
	}
	return e.customize(e.executor).DoStream(httpclient.WithDispatchGuard(ctx, e.authorize), request)
}

func finalizeTransportRequest(p *PersistentOutboundTransformer) pipeline.Middleware {
	return pipeline.OnRawRequest("finalize_transport_request", func(_ context.Context, request *httpclient.Request) (*httpclient.Request, error) {
		if p == nil || p.wrapped == nil {
			return request, nil
		}

		if err := p.validateDuduToolRequest(request); err != nil {
			return nil, err
		}
		if p.state != nil && p.state.duduExcludedID != 0 && axo.IsDuduSite(request.URL) {
			return nil, axo.NewDuduAdmissionError("dudu_site_already_attempted", "This request cannot return to Dudu", pipeline.ErrExcludedRoute)
		}
		if ch := p.GetCurrentChannel(); ch != nil {
			if err := axo.ValidateDuduAdmissionRequest(ch.Channel, request); err != nil {
				return nil, err
			}
		}

		finalizer, ok := p.wrapped.(transformer.TransportRequestFinalizer)
		if !ok {
			return request, nil
		}

		return finalizer.FinalizeTransportRequest(request), nil
	})
}
