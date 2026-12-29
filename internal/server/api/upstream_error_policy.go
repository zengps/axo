package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const upstreamPolicyRejectionMessage = "The upstream provider declined this request under its policy. This request will not be retried automatically. Review the request or contact support with the request ID."

// This internal transformation marker is consumed by the WebSocket presenter;
// API writers serialize the error body, not these internal headers.
const hiddenPolicyRejectionHeader = "X-AxonHub-Hidden-Policy-Rejection"

func transformOrchestratorError(ctx context.Context, err error, orch *orchestrator.ChatCompletionOrchestrator) *httpclient.Error {
	if raw := preservedUpstreamErrorForPresentation(ctx, err, orch); raw != nil {
		return raw
	}
	if errors.Is(err, biz.ErrManagedRouteDenied) && orch != nil {
		return orch.Inbound.TransformError(ctx, &llm.ResponseError{
			StatusCode: http.StatusForbidden,
			Detail:     llm.ErrorDetail{Type: "permission_error", Code: "channel_access_denied", Message: biz.ErrManagedRouteDenied.Error()},
		})
	}
	if managedCaller(ctx) && orch != nil && (pipeline.IsUpstreamError(err) || pipeline.PreservedHTTPError(err) != nil || orchestrator.LocalAdmissionError(err)) {
		return orch.Inbound.TransformError(ctx, managedUpstreamFailure(err))
	}
	err = wrapQuotaExhaustedAsResponseError(err)
	err = orchestrator.ClassifyUpstreamTransportError(err)
	upstreamFailure := pipeline.IsUpstreamError(err)

	if orch != nil {
		presentationErr := applyUpstreamErrorPolicy(ctx, err, orch.SystemService)
		if upstreamFailure {
			presentationErr = normalizeStatuslessUpstreamError(presentationErr)
		}
		httpErr := orch.Inbound.TransformError(ctx, presentationErr)
		// Some inbound protocols omit the structured error's correlation field.
		// Attach it only for this hidden terminal outcome, without mutating raw errors.
		var failure *llm.ResponseError
		if isHiddenUpstreamPolicyRejection(ctx, err, orch.SystemService) && errors.As(presentationErr, &failure) {
			copy := *httpErr
			copy.Headers = httpErr.Headers.Clone()
			if copy.Headers == nil {
				copy.Headers = make(http.Header, 1)
			}
			copy.Headers.Set(hiddenPolicyRejectionHeader, "true")
			if failure.Detail.RequestID != "" {
				copy.Body, _ = sjson.SetBytes(httpErr.Body, "error.request_id", failure.Detail.RequestID)
			}
			return &copy
		}
		return httpErr
	}

	return &httpclient.Error{
		StatusCode: http.StatusInternalServerError,
		Status:     http.StatusText(http.StatusInternalServerError),
		Body:       []byte(`{"error":{"message":"internal server error","type":"internal_server_error"}}`),
	}
}

// Explicit wire-preservation remains authoritative except for hidden presentation
// of a policy rejection already recognized by the pipeline.
func preservedUpstreamErrorForPresentation(ctx context.Context, err error, orch *orchestrator.ChatCompletionOrchestrator) *httpclient.Error {
	if errors.Is(err, orchestrator.ErrClientTransportOnly) || managedCaller(ctx) {
		return nil
	}
	raw := pipeline.PreservedHTTPError(err)
	if raw != nil && orch != nil && isHiddenUpstreamPolicyRejection(ctx, err, orch.SystemService) {
		return nil
	}
	return raw
}

func managedCaller(ctx context.Context) bool {
	key, _ := contexts.GetAPIKey(ctx)
	return key != nil && key.ManagedRecipientID != nil
}

// A provider diagnostic can contain gateway configuration or credentials.
// Keep it in operator logs, not in responses to managed recipients.
func managedUpstreamFailure(err error) *llm.ResponseError {
	status := orchestrator.ExtractStatusCodeFromError(err)
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	return &llm.ResponseError{StatusCode: status, Detail: llm.ErrorDetail{
		Type: "upstream_error", Code: "upstream_error", Message: biz.DefaultUpstreamErrorMessage,
	}}
}

func protectedManagedError(ctx context.Context, err error) error {
	if !managedCaller(ctx) || errors.Is(err, orchestrator.ErrClientTransportOnly) || errors.Is(err, biz.ErrManagedRouteDenied) {
		return err
	}
	if pipeline.IsUpstreamPolicyRejection(err) {
		return managedPolicyRejection(ctx, err)
	}
	if orchestrator.LocalAdmissionError(err) {
		return managedLocalAdmissionError(err)
	}
	return err
}

// Protected managed callers still need a real policy refusal, not a retryable
// looking outage or any provider text/metadata. Keep only gateway correlation.
func managedPolicyRejection(ctx context.Context, err error) *llm.ResponseError {
	status := clientFailureStatus(err)
	if status < 400 || status >= 500 {
		status = http.StatusBadRequest
	}
	return &llm.ResponseError{StatusCode: status, Detail: llm.ErrorDetail{
		Type: "invalid_request_error", Code: "content_filter", Message: upstreamPolicyRejectionMessage,
		RequestID: streamErrorRequestID(ctx, ""),
	}}
}

func managedLocalAdmissionError(err error) *llm.ResponseError {
	status := clientFailureStatus(err)
	if status == 0 {
		status = http.StatusServiceUnavailable
	}
	return &llm.ResponseError{StatusCode: status, Detail: llm.ErrorDetail{
		Type: "local_admission_error", Code: "local_admission_error",
		Message: "The gateway did not send this request because its routing policy did not admit it. Contact the gateway administrator.",
	}}
}

func isHiddenUpstreamPolicyRejection(ctx context.Context, err error, systemService *biz.SystemService) bool {
	return systemService != nil && pipeline.IsUpstreamPolicyRejection(err) &&
		upstreamErrorPolicy(ctx, systemService).Mode == biz.UpstreamErrorModeHidden
}

func applyUpstreamErrorPolicy(ctx context.Context, err error, systemService *biz.SystemService) error {
	if err == nil || systemService == nil {
		return err
	}

	var quotaErr *orchestrator.QuotaExhaustedError
	if errors.As(err, &quotaErr) {
		return err
	}

	return rewriteUpstreamError(ctx, err, upstreamErrorPolicy(ctx, systemService))
}

func upstreamErrorPolicy(ctx context.Context, systemService *biz.SystemService) biz.UpstreamErrorPolicy {
	// The API caller need not have settings-read scope. A cold policy cache must
	// not silently turn hidden/custom mode into the default passthrough mode.
	return systemService.RetryPolicyOrDefault(authz.WithSystemBypass(ctx, "upstream-error-presentation-policy")).UpstreamErrorPolicy
}

func rewriteUpstreamError(ctx context.Context, err error, policy biz.UpstreamErrorPolicy) error {
	if policy.Mode == biz.UpstreamErrorModePassthrough || policy.Mode == "" {
		return err
	}

	if !pipeline.IsUpstreamError(err) {
		return err
	}

	message := upstreamErrorMessage(policy)
	policyRejection := policy.Mode == biz.UpstreamErrorModeHidden && pipeline.IsUpstreamPolicyRejection(err)
	if policyRejection {
		message = upstreamPolicyRejectionMessage
	}

	var respErr *llm.ResponseError
	if errors.As(err, &respErr) {
		if respErr.Detail.Code == errCodeQuotaExhausted || respErr.Detail.Type == errTypeQuotaExhausted {
			return err
		}

		requestID := respErr.Detail.RequestID
		if policyRejection {
			requestID = policyRejectionRequestID(ctx, err, requestID)
		}

		// This is a presentation-only value: retaining the raw Cause would let
		// HTTP-first inbound transformers discover and return its original body.
		return &llm.ResponseError{
			StatusCode: respErr.StatusCode,
			Detail: llm.ErrorDetail{
				Message:   message,
				Type:      firstNonEmpty(respErr.Detail.Type, "upstream_error"),
				Code:      respErr.Detail.Code,
				Param:     respErr.Detail.Param,
				RequestID: requestID,
			},
		}
	}

	var httpErr *httpclient.Error
	if errors.As(err, &httpErr) {
		requestID := upstreamRequestIDFromHTTP(httpErr)
		if policyRejection {
			requestID = policyRejectionRequestID(ctx, err, requestID)
		}
		return &llm.ResponseError{
			StatusCode: httpErr.StatusCode,
			Detail: llm.ErrorDetail{
				Message:   message,
				Type:      upstreamErrorTypeFromHTTP(httpErr),
				Code:      upstreamErrorCodeFromHTTP(httpErr),
				RequestID: requestID,
			},
		}
	}

	return &llm.ResponseError{
		StatusCode: http.StatusBadGateway,
		Detail: llm.ErrorDetail{
			Message: message,
			Type:    "upstream_error",
		},
	}
}

func policyRejectionRequestID(ctx context.Context, err error, requestID string) string {
	var raw *httpclient.Error
	if requestID == "" && errors.As(err, &raw) {
		requestID = firstNonEmpty(upstreamRequestIDFromHTTP(raw), gjson.GetBytes(raw.Body, "error.request_id").String(),
			raw.Headers.Get("X-Request-Id"), raw.Headers.Get("Request-Id"))
	}
	return streamErrorRequestID(ctx, requestID)
}

// clientTransportStream inspects the original result before presentation can
// replace an operational error with a client-facing message. The pipeline
// already isolated failed attempts before handoff; do not buffer live content.
type clientTransportStream struct {
	streams.Stream[*httpclient.StreamEvent]
	current, pendingTerminal *httpclient.StreamEvent
	terminalSeen, done       bool
	err                      error
}

func newClientTransportStream(stream streams.Stream[*httpclient.StreamEvent]) streams.Stream[*httpclient.StreamEvent] {
	return &clientTransportStream{Stream: stream}
}

func isInterceptedResultStream(stream streams.Stream[*httpclient.StreamEvent]) bool {
	if presented, ok := stream.(*upstreamErrorStream); ok {
		stream = presented.stream
	}
	_, ok := stream.(*clientTransportStream)
	return ok
}

func (s *clientTransportStream) Next() bool {
	if s.done {
		return false
	}
	for s.Stream.Next() {
		event := s.Stream.Current()
		if event == nil {
			continue
		}
		if failure := interceptedStreamFailure(event); failure != nil {
			s.pendingTerminal = nil
			if !pipeline.IsUpstreamPolicyRejection(failure) {
				s.err = errors.Join(orchestrator.ErrClientTransportOnly, failure)
				s.done = true
				return false
			}
			s.terminalSeen = true // an explicit safety refusal is not an outage
		}
		if interceptedStreamTerminal(event) {
			s.terminalSeen = true
		}
		if definitiveStreamTerminal(event) {
			// A finish marker is not proof that the transport drained. Do not
			// let success win over a failure revealed by the next read or Err.
			// [DONE] ends Chat, but must not replace a pending Responses or
			// Messages terminal (which may carry the final output and usage).
			if s.pendingTerminal == nil || !bytes.Equal(event.Data, llm.DoneStreamEvent.Data) {
				s.pendingTerminal = event
			}
			continue
		}
		s.current = event
		return true
	}

	s.done = true
	s.err = s.Stream.Err()
	if s.err != nil {
		if !errors.Is(s.err, orchestrator.ErrClientTransportOnly) && !pipeline.IsUpstreamPolicyRejection(s.err) &&
			!orchestrator.LocalAdmissionError(s.err) && (pipeline.IsUpstreamError(s.err) ||
			orchestrator.IsUpstreamTransportError(s.err) || errors.Is(s.err, context.DeadlineExceeded) ||
			errors.Is(s.err, context.Canceled) || errors.Is(s.err, httpclient.ErrStreamEventTooLarge)) {
			s.err = errors.Join(orchestrator.ErrClientTransportOnly, s.err)
		}
		return false
	}
	if !s.terminalSeen {
		s.err = errors.Join(orchestrator.ErrClientTransportOnly, orchestrator.ErrStreamIncomplete)
		return false
	}
	s.current = s.pendingTerminal
	return s.current != nil
}

func (s *clientTransportStream) Current() *httpclient.StreamEvent { return s.current }
func (s *clientTransportStream) Err() error                       { return s.err }

func definitiveStreamTerminal(event *httpclient.StreamEvent) bool {
	if bytes.Equal(event.Data, llm.DoneStreamEvent.Data) {
		return true
	}
	switch downstreamEventType(event) {
	case "response.completed", "response.incomplete", "message_stop":
		return true
	default:
		return false
	}
}

func downstreamEventType(event *httpclient.StreamEvent) string {
	if event.Type != "" && event.Type != "message" {
		return event.Type
	}
	return gjson.GetBytes(event.Data, "type").String()
}

func normalResponsesIncomplete(data []byte) bool {
	switch gjson.GetBytes(data, "response.incomplete_details.reason").String() {
	case "", "max_output_tokens", "content_filter":
		return true
	default:
		return false
	}
}

func interceptedStreamTerminal(event *httpclient.StreamEvent) bool {
	if event == nil {
		return false
	}
	if reason := gjson.GetBytes(event.Data, "promptFeedback.blockReason").String(); reason != "" && reason != "BLOCK_REASON_UNSPECIFIED" {
		return true // Gemini can block a prompt without a single candidate.
	}
	return orchestrator.IsTerminalStreamEvent(event) ||
		downstreamEventType(event) == "response.incomplete" && normalResponsesIncomplete(event.Data)
}

func interceptedStreamFailure(event *httpclient.StreamEvent) *llm.ResponseError {
	if event.IsBinaryAudioChunk() {
		return nil
	}
	// Only inspect structured error/terminal fields. Text, reasoning and tool
	// arguments may legitimately mention any of these words.
	if event.Type == "error" || bytes.Contains(event.Data, []byte(`"error"`)) {
		if failure := shared.DetectErrorEnvelope(event.Data, event.Type); failure != nil {
			return failure
		}
	}
	if failure := upstreamFailureStreamEvent(event); failure != nil {
		return failure
	}
	if bytes.Contains(event.Data, []byte(`"finishReason"`)) || bytes.Contains(event.Data, []byte(`"promptFeedback"`)) {
		if failure := gemini.DetectResponseError(event.Data); failure != nil {
			return failure
		}
	}
	// Explicit unsuccessful terminal statuses were classified above. A
	// response.completed event wrapping in_progress is itself a protocol fault.
	operationalTerminal := downstreamEventType(event) == "response.completed" && gjson.GetBytes(event.Data, "response.status").String() == "in_progress"
	if operationalTerminal {
		return &llm.ResponseError{StatusCode: http.StatusBadGateway, Detail: llm.ErrorDetail{
			Code: orchestrator.ErrCodeUpstreamStreamInterrupted, Message: orchestrator.ErrStreamIncomplete.Error(),
		}}
	}
	return nil
}

type upstreamErrorStream struct {
	stream                   streams.Stream[*httpclient.StreamEvent]
	ctx                      context.Context
	systemService            *biz.SystemService
	policyRejectionPresented *llm.ResponseError
}

func newUpstreamErrorStream(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent], systemService *biz.SystemService) streams.Stream[*httpclient.StreamEvent] {
	if stream == nil || (systemService == nil && !managedCaller(ctx)) {
		return stream
	}

	return &upstreamErrorStream{
		stream:        stream,
		ctx:           ctx,
		systemService: systemService,
	}
}

func (s *upstreamErrorStream) Next() bool {
	return s.stream.Next()
}

func (s *upstreamErrorStream) Current() *httpclient.StreamEvent {
	event := s.stream.Current()
	failure := upstreamFailureStreamEvent(event)
	if failure == nil {
		return event
	}
	if managedCaller(s.ctx) {
		if isInterceptedResultStream(s.stream) && pipeline.IsUpstreamPolicyRejection(failure) {
			s.policyRejectionPresented = failure
			return managedPolicyRejectionEvent(event)
		}
		return managedUpstreamFailureEvent(event)
	}
	policy := upstreamErrorPolicy(s.ctx, s.systemService)
	if policy.Mode == "" || policy.Mode == biz.UpstreamErrorModePassthrough {
		return event
	}
	message := upstreamErrorMessage(policy)
	requestID := ""
	if policy.Mode == biz.UpstreamErrorModeHidden && pipeline.IsUpstreamPolicyRejection(failure) {
		message = upstreamPolicyRejectionMessage
		requestID = streamErrorRequestID(s.ctx, failure.Detail.RequestID)
		s.policyRejectionPresented = failure
	}

	// Presentation is outside the persistence wrappers. Never mutate the event
	// shared with the raw execution record or live administrative preview.
	copy := *event
	copy.Data = rewriteUpstreamFailureEvent(event, message, requestID)
	return &copy
}

func (s *upstreamErrorStream) Err() error {
	err := s.stream.Err()
	if err == nil || errors.Is(err, orchestrator.ErrClientTransportOnly) {
		return err
	}
	// An in-band rejection already delivered the terminal outcome. Keep the
	// underlying stream's error intact for persistence, but do not deliver it twice.
	if sameUpstreamPolicyRejection(s.policyRejectionPresented, err) {
		return nil
	}

	if managedCaller(s.ctx) {
		if isInterceptedResultStream(s.stream) {
			switch {
			case pipeline.IsUpstreamPolicyRejection(err):
				return managedPolicyRejection(s.ctx, err)
			case orchestrator.LocalAdmissionError(err):
				return managedLocalAdmissionError(err)
			}
		}
		return managedUpstreamFailure(err)
	}

	// Classify transport-level interruptions before the policy runs so the stable
	// code and 502 semantics survive a hidden/custom message rewrite.
	if orchestrator.IsUpstreamTransportError(err) {
		err = orchestrator.ClassifyUpstreamTransportError(pipeline.WrapUpstreamError(err))
	}

	policy := upstreamErrorPolicy(s.ctx, s.systemService)
	if policy.Mode != "" && policy.Mode != biz.UpstreamErrorModePassthrough {
		return rewriteUpstreamError(s.ctx, pipeline.WrapUpstreamError(err), policy)
	}

	return err
}

func sameUpstreamPolicyRejection(presented *llm.ResponseError, err error) bool {
	if presented == nil || !pipeline.IsUpstreamPolicyRejection(err) {
		return false
	}
	var failure *llm.ResponseError
	if !errors.As(err, &failure) {
		if raw := pipeline.PreservedHTTPError(err); raw != nil {
			failure = responses.DetectResponseError(raw.Body)
		}
	}
	return failure != nil && failure.Detail == presented.Detail &&
		(failure.StatusCode == 0 || presented.StatusCode == 0 || failure.StatusCode == presented.StatusCode)
}

func (s *upstreamErrorStream) Close() error {
	return s.stream.Close()
}

func upstreamErrorMessage(policy biz.UpstreamErrorPolicy) string {
	if policy.Mode == biz.UpstreamErrorModeCustom {
		if message := strings.TrimSpace(policy.CustomMessage); message != "" {
			return message
		}
	}
	return biz.DefaultUpstreamErrorMessage
}

// normalizeStatuslessUpstreamError gives an in-band upstream failure (for example
// an Anthropic SSE error event, which carries no HTTP status) a client-appropriate
// status. Only the client-facing copy changes; routing and persistence keep the
// original error and status.
func normalizeStatuslessUpstreamError(err error) error {
	var respErr *llm.ResponseError
	if !errors.As(err, &respErr) || respErr.StatusCode >= http.StatusBadRequest && respErr.StatusCode <= 599 {
		return err
	}

	status := http.StatusBadGateway
	for _, value := range []string{respErr.Detail.Code, respErr.Detail.Type} {
		switch strings.ToLower(value) {
		case "invalid_request_error", "invalid_request", "invalid_value", "invalid_argument", "context_length_exceeded":
			status = http.StatusBadRequest
		case "authentication_error", "invalid_api_key", "unauthorized":
			status = http.StatusUnauthorized
		case "permission_error", "permission_denied", "forbidden":
			status = http.StatusForbidden
		case "model_not_found", "not_found_error":
			status = http.StatusNotFound
		case "rate_limit_error", "rate_limit_exceeded", "too_many_requests":
			status = http.StatusTooManyRequests
		case "overloaded_error", "service_unavailable":
			status = http.StatusServiceUnavailable
		}
		if status != http.StatusBadGateway {
			break
		}
	}

	copy := *respErr
	copy.StatusCode = status
	return &copy
}

func upstreamFailureStreamEvent(event *httpclient.StreamEvent) *llm.ResponseError {
	if event == nil || event.IsBinaryAudioChunk() {
		return nil
	}
	// Avoid decoding ordinary content events (and their potentially large output)
	// into the Responses failure envelope.
	if event.Type != "error" && event.Type != "response.failed" && event.Type != "response.error" &&
		event.Type != "response.cancelled" && event.Type != "response.canceled" && event.Type != "response.incomplete" &&
		!bytes.Contains(event.Data, []byte(`"error"`)) && !bytes.Contains(event.Data, []byte(`"failed"`)) &&
		!bytes.Contains(event.Data, []byte(`"cancelled"`)) && !bytes.Contains(event.Data, []byte(`"canceled"`)) && !bytes.Contains(event.Data, []byte(`"incomplete"`)) &&
		!bytes.Contains(event.Data, []byte(`"response.cancelled"`)) && !bytes.Contains(event.Data, []byte(`"response.canceled"`)) && !bytes.Contains(event.Data, []byte(`"response.incomplete"`)) &&
		!bytes.Contains(event.Data, []byte(`"response.failed"`)) && !bytes.Contains(event.Data, []byte(`"response.error"`)) {
		return nil
	}
	return responses.DetectStreamError(event)
}

func managedUpstreamFailureEvent(event *httpclient.StreamEvent) *httpclient.StreamEvent {
	copy := httpclient.StreamEvent{Type: "error"}
	if event.Type == "response.failed" {
		// Rebuild the error envelope rather than retain provider-defined fields.
		copy.Type = "response.failed"
		copy.Data = []byte(`{"type":"response.failed","response":{"status":"failed","error":{"type":"upstream_error","message":"` + biz.DefaultUpstreamErrorMessage + `"}}}`)
	} else {
		copy.Data = []byte(`{"type":"error","error":{"type":"upstream_error","message":"` + biz.DefaultUpstreamErrorMessage + `"}}`)
	}
	return &copy
}

// Rebuild the envelope rather than copy arbitrary nested provider fields.
func managedPolicyRejectionEvent(event *httpclient.StreamEvent) *httpclient.StreamEvent {
	detail := llm.ErrorDetail{Type: "invalid_request_error", Code: "content_filter", Message: upstreamPolicyRejectionMessage}
	if downstreamEventType(event) == "response.failed" || gjson.GetBytes(event.Data, "response.status").String() == "failed" {
		body, _ := json.Marshal(map[string]any{
			"type": "response.failed", "response": map[string]any{"status": "failed", "error": detail},
		})
		return &httpclient.StreamEvent{Type: "response.failed", Data: body}
	}
	body, _ := json.Marshal(map[string]any{"type": "error", "error": detail})
	return &httpclient.StreamEvent{Type: "error", Data: body}
}

func rewriteUpstreamFailureEvent(event *httpclient.StreamEvent, message string, requestID string) []byte {
	if !json.Valid(event.Data) || !gjson.ParseBytes(event.Data).IsObject() {
		// Explicit malformed failure events still use a recognizable error shape,
		// but their arbitrary provider payload must not escape the policy.
		if event.Type == "response.failed" {
			body, _ := json.Marshal(map[string]any{
				"type":     event.Type,
				"response": map[string]any{"status": "failed", "error": llm.ErrorDetail{Type: "upstream_error", Message: message}},
			})
			return body
		}
		body, _ := json.Marshal(map[string]any{"type": event.Type, "error": llm.ErrorDetail{Type: "upstream_error", Message: message}})
		return body
	}

	body := event.Data
	encodedMessage, _ := json.Marshal(message)
	for _, path := range []string{"error", "response.error"} {
		value := gjson.GetBytes(body, path)
		if !value.Exists() || value.Type == gjson.Null {
			continue
		}
		// Keep protocol classification/correlation fields, not arbitrary provider
		// diagnostics embedded alongside the message in the error object.
		detail := map[string]json.RawMessage{"message": encodedMessage}
		for _, field := range []string{"type", "code", "param", "request_id"} {
			if v := value.Get(field); v.Exists() {
				detail[field] = json.RawMessage(v.Raw)
			}
		}
		body, _ = sjson.SetBytes(body, path, detail)
	}
	if event.Type == "response.failed" && !gjson.GetBytes(body, "response.error").Exists() {
		body, _ = sjson.SetBytes(body, "response.error", llm.ErrorDetail{Type: "upstream_error", Message: message})
	} else if gjson.GetBytes(body, "message").Exists() || bytes.Equal(body, event.Data) {
		body, _ = sjson.SetBytes(body, "message", message)
	}
	if requestID != "" {
		body, _ = sjson.SetBytes(body, "request_id", requestID)
	}
	return body
}

func upstreamErrorTypeFromHTTP(httpErr *httpclient.Error) string {
	if httpErr != nil && len(httpErr.Body) > 0 {
		if t := gjson.GetBytes(httpErr.Body, "error.type"); t.Exists() && t.Type == gjson.String && t.String() != "" {
			return t.String()
		}
	}

	return "upstream_error"
}

func upstreamErrorCodeFromHTTP(httpErr *httpclient.Error) string {
	if httpErr != nil && len(httpErr.Body) > 0 {
		if c := gjson.GetBytes(httpErr.Body, "error.code"); c.Exists() && c.Type == gjson.String && c.String() != "" {
			return c.String()
		}
	}

	return ""
}

func upstreamRequestIDFromHTTP(httpErr *httpclient.Error) string {
	if httpErr != nil && len(httpErr.Body) > 0 {
		if rid := gjson.GetBytes(httpErr.Body, "request_id"); rid.Exists() && rid.Type == gjson.String && rid.String() != "" {
			return rid.String()
		}
	}

	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}

	return ""
}
