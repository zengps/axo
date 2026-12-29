package orchestrator

import (
	"context"
	"regexp"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
)

// Precompiled regex patterns for sanitizeResponseBody to avoid recompiling on each call.
var (
	tokenRegex  = regexp.MustCompile(`(?i)(bearer[\s:=]+)[a-zA-Z0-9_\-\.]+`)
	apiKeyRegex = regexp.MustCompile(`(api[keyK]ey|API[keyK]ey)["']?\s*[:=]\s*["']?([a-zA-Z0-9_\-\.]{8,})["']?`)
	emailRegex  = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)
)

// sanitizeResponseBody redacts obvious secrets and truncates the body for safe logging.
func sanitizeResponseBody(body []byte, maxLen int) []byte {
	if len(body) == 0 {
		return body
	}

	str := string(body)

	// Redact bearer tokens (case-insensitive), preserving the bearer prefix
	str = tokenRegex.ReplaceAllString(str, "${1}[REDACTED]")

	// Redact API keys (common patterns)
	str = apiKeyRegex.ReplaceAllString(str, "$1=[REDACTED]")

	// Redact email addresses
	str = emailRegex.ReplaceAllString(str, "[EMAIL REDACTED]")

	// Truncate if too long
	if len(str) > maxLen {
		str = str[:maxLen] + "..."
	}

	return []byte(str)
}

// persistRequestExecutionMiddleware ensures a request execution exists and handles error updates.
type persistRequestExecutionMiddleware struct {
	pipeline.DummyMiddleware

	outbound *PersistentOutboundTransformer

	rawResponse            *httpclient.Response
	llmResponse            *llm.Response
	rawResponseExecutionID int
}

func persistRequestExecution(outbound *PersistentOutboundTransformer) pipeline.Middleware {
	return &persistRequestExecutionMiddleware{
		outbound: outbound,
	}
}

func (m *persistRequestExecutionMiddleware) Name() string {
	return "persist-request-execution"
}

func (m *persistRequestExecutionMiddleware) OnOutboundRawRequest(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	// Middleware instances survive retries; provider evidence never does.
	m.rawResponse, m.llmResponse, m.rawResponseExecutionID = nil, nil, 0
	m.outbound.emptyResponseStream = nil
	m.outbound.emptyAttemptUsage = emptyAttemptUsage{}
	state := m.outbound.state
	if state == nil || state.RequestExec != nil {
		return request, nil
	}

	channel := m.outbound.GetCurrentChannel()
	if channel == nil {
		return request, nil
	}

	candidate := state.ChannelModelsCandidates[state.CurrentCandidateIndex]
	entry := candidate.Models[state.CurrentModelIndex]

	// Prefer the API format of the actual outbound request: transformers may emit
	// multiple formats (e.g. OpenAI outbound also builds audio speech/transcription
	// requests) while APIFormat() only reports the primary one.
	format := outboundReasoningEffortFormat(m.outbound, request)

	requestExec, err := state.RequestService.CreateRequestExecution(
		ctx,
		channel,
		entry.ActualModel,
		state.Request,
		*request,
		format,
		state.PassThroughApplied,
		state.reasoningEffortSource.sourceFor(request, format, entry.ActualModel),
	)
	if err != nil {
		return nil, err
	}

	// The execution already exists. Error handling must be able to close it
	// even if cancellation or a storage error interrupts the channel update.
	state.RequestExec = requestExec

	// Update request with channel ID after channel selection
	if state.Request != nil && state.Request.ChannelID != channel.ID {
		err := state.RequestService.UpdateRequestChannelID(ctx, state.Request.ID, channel.ID)
		if err != nil {
			return nil, err
		}
		// Update the in-memory state to prevent duplicate updates and ensure consistency
		state.Request.ChannelID = channel.ID
		if state.RoutingPolicy.LoadBalancerStrategy != biz.LoadBalancerStrategyFailover {
			state.RequestService.RememberSelectedChannel(ctx, state.Request)
		}
	}

	return request, nil
}

// Capture only immutable IDs of the admitted API execution. A retry can replace
// both the selected channel and the request-scoped context values before Close.
func failoverAffinitySuccess(ctx context.Context, s *PersistenceState) func() {
	if s == nil || s.RoutingPolicy.LoadBalancerStrategy != biz.LoadBalancerStrategyFailover ||
		s.RequestService == nil || s.APIKey == nil || s.Request == nil || s.RequestExec == nil {
		return nil
	}
	req, exec := s.Request, s.RequestExec
	if req.TraceID <= 0 || req.APIKeyID <= 0 || req.APIKeyID != s.APIKey.ID ||
		exec.RequestID != req.ID || exec.ChannelID <= 0 {
		return nil
	}
	trace, ok := contexts.GetTrace(ctx)
	if !ok || trace.ID != req.TraceID || trace.ProjectID != req.ProjectID {
		return nil
	}
	service, traceID, threadID, channelID := s.RequestService, req.TraceID, trace.ThreadID, exec.ChannelID
	continuity, remember := s.ompContinuity(ctx, exec.ModelID)
	return func() {
		cacheCtx, cancel := xcontext.DetachWithTimeout(ctx, time.Second)
		defer cancel()
		service.RememberSuccessfulFailoverChannel(cacheCtx, traceID, threadID, channelID)
		if remember {
			service.RememberOMPChannel(cacheCtx, continuity, channelID)
		}
	}
}

func (m *persistRequestExecutionMiddleware) OnOutboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	m.rawResponse = response
	if state := m.outbound.state; state != nil && state.RequestExec != nil {
		m.rawResponseExecutionID = state.RequestExec.ID
	}
	return response, nil
}

func (m *persistRequestExecutionMiddleware) OnOutboundLlmResponse(ctx context.Context, llmResp *llm.Response) (*llm.Response, error) {
	m.llmResponse = llmResp
	return llmResp, nil
}

func (m *persistRequestExecutionMiddleware) OnInboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	llmResp := m.llmResponse
	if response == nil || llmResp == nil {
		return response, nil
	}
	m.llmResponse = nil
	state := m.outbound.state
	if state == nil || state.RequestExec == nil {
		return response, nil
	}

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Build latency metrics from performance record
	var metrics *biz.LatencyMetrics

	if state.Perf != nil && !state.Perf.StartTime.IsZero() {
		var (
			firstTokenLatencyMs int64
			requestLatencyMs    int64
		)

		if state.Perf.RequestCompleted && !state.Perf.EndTime.IsZero() {
			firstTokenLatencyMs, requestLatencyMs, _ = state.Perf.Calculate()
		} else {
			requestLatencyMs = time.Since(state.Perf.StartTime).Milliseconds()
			if state.Perf.Stream && state.Perf.FirstTokenTime != nil {
				firstTokenLatencyMs = state.Perf.FirstTokenTime.Sub(state.Perf.StartTime).Milliseconds()
			}

			requestLatencyMs = biz.ClampLatency(requestLatencyMs)
			firstTokenLatencyMs = biz.ClampLatency(firstTokenLatencyMs)
		}

		metrics = &biz.LatencyMetrics{
			LatencyMs: &requestLatencyMs,
		}
		if state.Perf.Stream && state.Perf.FirstTokenTime != nil {
			metrics.FirstTokenLatencyMs = &firstTokenLatencyMs
		}

		if state.Perf.Stream {
			reasoningDurationMs := state.Perf.CalculateReasoningDurationMs()
			if reasoningDurationMs > 0 {
				metrics.ReasoningDurationMs = &reasoningDurationMs
			}
		}
	}

	// Audio responses (binary TTS / non-JSON STT) must be converted to JSON-safe payloads
	// before persisting into the JSON response_body column.
	respBody := audioSafeResponseBody(llmResp.RequestType, m.rawResponse.Headers.Get("Content-Type"), m.rawResponse.Body)

	err := state.RequestService.UpdateRequestExecutionCompleted(
		persistCtx,
		state.RequestExec.ID,
		llmResp.ID,
		respBody,
		metrics,
	)
	if err != nil {
		log.Warn(persistCtx, "Failed to update request execution status to completed", log.Cause(err))
		if state.nativeTurn == nil || state.nativeTurn.final == nil {
			statusCtx, statusCancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
			defer statusCancel()
			if err := state.RequestService.CompleteExecutionWithoutBody(statusCtx, state.RequestExec, metrics); err != nil {
				log.Warn(statusCtx, "Failed to persist execution status without body", log.Cause(err))
			}
		}
	}

	return response, nil
}

func (m *persistRequestExecutionMiddleware) OnOutboundRawError(ctx context.Context, err error) {
	// Update request execution with the real error message when request fails
	state := m.outbound.state
	if state == nil || state.RequestExec == nil {
		return
	}
	if m.outbound.settleNativeError(ctx, err) {
		m.llmResponse = nil
		return
	}

	// Log error with channel information for better debugging
	channel := m.outbound.GetCurrentChannel()
	if channel != nil {
		logFields := []log.Field{
			log.Cause(err),
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
		}
		if modelID := m.outbound.GetCurrentModelID(); modelID != "" {
			logFields = append(logFields, log.String("model_id", modelID))
		}
		// Add response body for HTTP errors to help debug 400 errors (sanitized for PII)
		if httpErr, ok := xerrors.As[*httpclient.Error](err); ok && len(httpErr.Body) > 0 {
			sanitizedBody := sanitizeResponseBody(httpErr.Body, 1024)
			logFields = append(logFields, log.ByteString("response_body", sanitizedBody))
		}

		log.Warn(ctx, "request process failed", logFields...)
	}

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()

	failure := ClassifyUpstreamTransportError(err)
	errorMessage := ExtractErrorMessage(failure)
	if emptyAttemptFailure(err) {
		var tokens map[string]int64
		if m.rawResponse != nil && m.rawResponseExecutionID == state.RequestExec.ID {
			tokens = explicitEmptyAttemptTokens(m.rawResponse.Body, llm.APIFormat(state.RequestExec.Format))
		}
		if stream := m.outbound.emptyResponseStream; stream != nil && stream.requestExec != nil && stream.requestExec.ID == state.RequestExec.ID {
			tokens = stream.emptyUsageAudit
		}
		errorMessage = appendEmptyAttemptUsageAudit(errorMessage, tokens)
		m.outbound.emptyAttemptUsage = emptyAttemptUsage{executionID: state.RequestExec.ID, tokens: tokens}
	}
	m.llmResponse = nil

	updateErr := state.RequestService.UpdateRequestExecutionFailed(
		persistCtx,
		state.RequestExec.ID,
		errorMessage,
		ExtractErrorInfo(failure),
	)
	if updateErr != nil {
		log.Warn(persistCtx, "Failed to update request execution status to failed", log.Cause(updateErr))
	}
}

// ExtractErrorInfo extracts HTTP status code and sanitized response body from error.
func ExtractErrorInfo(err error) *biz.ExecutionErrorInfo {
	httpErr, ok := xerrors.As[*httpclient.Error](err)
	if !ok {
		// Classified errors (e.g. upstream transport failures) carry their own status code.
		if respErr, ok := xerrors.As[*llm.ResponseError](err); ok && respErr.StatusCode != 0 {
			statusCode := respErr.StatusCode

			return &biz.ExecutionErrorInfo{StatusCode: &statusCode}
		}

		return nil
	}
	// A successful HTTP transport can still carry a semantic protocol failure.
	// Keep genuine non-2xx wire status unchanged, but do not audit its 200 cause
	// as the failure status when the provider already supplied a classified one.
	if httpErr.StatusCode >= 200 && httpErr.StatusCode < 300 {
		if respErr, ok := xerrors.As[*llm.ResponseError](err); ok && respErr.StatusCode >= 400 && respErr.StatusCode <= 599 {
			statusCode := respErr.StatusCode
			return &biz.ExecutionErrorInfo{StatusCode: &statusCode}
		}
	}

	return &biz.ExecutionErrorInfo{
		StatusCode: &httpErr.StatusCode,
	}
}

// ExtractErrorMessage extracts HTTP error message from error.
func ExtractErrorMessage(err error) string {
	httpErr, ok := xerrors.As[*httpclient.Error](err)
	if !ok {
		// Prefer the structured message over ResponseError.Error(), which also
		// concatenates the status text, code and type.
		if respErr, ok := xerrors.As[*llm.ResponseError](err); ok && respErr.Detail.Message != "" {
			return respErr.Detail.Message
		}

		return err.Error()
	}

	if httpErr.StatusCode >= 200 && httpErr.StatusCode < 300 {
		if respErr, ok := xerrors.As[*llm.ResponseError](err); ok && respErr.Detail.Message != "" {
			return respErr.Detail.Message
		}
	}

	// Anthropic && OpenAI error format.
	message := gjson.GetBytes(httpErr.Body, "error.message")
	if message.Exists() && message.Type == gjson.String {
		return message.String()
	}

	// Other compatible error format.
	// Try errors.0.message first, then fall back to errors.message
	message1 := gjson.GetBytes(httpErr.Body, "errors.0.message")
	message2 := gjson.GetBytes(httpErr.Body, "errors.message")

	if message1.Exists() && message1.Type == gjson.String && message1.String() != "" {
		return message1.String()
	}

	if message2.Exists() && message2.Type == gjson.String {
		return message2.String()
	}

	return httpErr.Error()
}
