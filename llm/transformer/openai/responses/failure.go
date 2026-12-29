package responses

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// rawFailureFields deliberately excludes output: inspecting a provider failure
// must not decode or convert the content that preceded it.
type rawFailureFields struct {
	Type              string                     `json:"type"`
	Status            json.RawMessage            `json:"status"`
	StatusCode        int                        `json:"status_code"`
	Code              json.RawMessage            `json:"code"`
	Message           string                     `json:"message"`
	Param             string                     `json:"param"`
	RequestID         string                     `json:"request_id"`
	Error             json.RawMessage            `json:"error"`
	IncompleteDetails *ResponseIncompleteDetails `json:"incomplete_details"`
}

type rawFailureEnvelope struct {
	rawFailureFields
	Response *rawFailureFields `json:"response"`
}

// DetectResponseError inspects a raw Responses body before success conversion or
// persistence. Length-limited and filtered responses remain normal results;
// provider cancellation and explicit operational incomplete reasons are failures.
// It does not inspect model output and returns nil for malformed ordinary JSON.
func DetectResponseError(body []byte) *llm.ResponseError {
	return detectRawFailure(body, "")
}

// DetectStreamError inspects one raw Responses SSE/WebSocket event. Both the SSE
// event name and JSON type are honored, including failure events without a body.
// A caller must stop the stream on a non-nil result, not synthesize a finish.
func DetectStreamError(event *httpclient.StreamEvent) *llm.ResponseError {
	if event == nil {
		return nil
	}

	return detectRawFailure(event.Data, event.Type)
}

func detectRawFailure(body []byte, eventType string) *llm.ResponseError {
	var envelope rawFailureEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		if isFailureEvent(eventType) {
			failure := newResponseFailure(0, llm.ErrorDetail{Type: failureEventErrorType(eventType), Code: terminalFailureCode("", eventType, nil)})
			failure.Cause = &httpclient.Error{StatusCode: http.StatusOK, Body: body}
			return failure
		}
		return nil
	}

	code := rawTerminalFailureCode(&envelope.rawFailureFields, eventType)
	failed := isFailureEvent(eventType) || isFailureEvent(envelope.Type) || hasRawError(envelope.Error) || isFailureStatus(envelope.Status)
	if envelope.Response != nil {
		failed = failed || hasRawError(envelope.Response.Error) || isFailureStatus(envelope.Response.Status)
		if nestedCode := rawTerminalFailureCode(envelope.Response, envelope.Type); nestedCode != "" {
			code = nestedCode
		} else if nestedCode := rawTerminalFailureCode(envelope.Response, eventType); nestedCode != "" {
			code = nestedCode
		}
	}
	if !failed && code == "" {
		return nil
	}

	detail := llm.ErrorDetail{Type: failureEventErrorType(eventType), Code: code}
	status := mergeRawFailure(&detail, &envelope.rawFailureFields)
	if envelope.Response != nil {
		if nestedStatus := mergeRawFailure(&detail, envelope.Response); status == 0 && nestedStatus != 0 {
			status = nestedStatus
		}
	}
	failure := newResponseFailure(status, detail)
	failure.Cause = &httpclient.Error{StatusCode: http.StatusOK, Body: body}
	return failure
}

func isFailureEvent(eventType string) bool {
	return eventType == "error" || eventType == "response.failed" || eventType == "response.error" ||
		eventType == "response.cancelled" || eventType == "response.canceled"
}

func failureEventErrorType(eventType string) string {
	if eventType == "error" {
		return "error"
	}
	return ""
}

func hasRawError(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func isFailureStatus(raw json.RawMessage) bool {
	var status string
	return json.Unmarshal(raw, &status) == nil && (status == "failed" || status == "error" || status == "cancelled" || status == "canceled")
}

func rawTerminalFailureCode(fields *rawFailureFields, eventType string) string {
	var status string
	_ = json.Unmarshal(fields.Status, &status)
	if code := terminalFailureCode(status, fields.Type, fields.IncompleteDetails); code != "" {
		return code
	}
	return terminalFailureCode(status, eventType, fields.IncompleteDetails)
}

func terminalFailureCode(status, eventType string, details *ResponseIncompleteDetails) string {
	if status == "cancelled" || status == "canceled" || eventType == "response.cancelled" || eventType == "response.canceled" {
		return "response_cancelled"
	}
	if (status == "incomplete" || eventType == "response.incomplete") && details != nil {
		switch details.Reason {
		case "", "max_output_tokens", "content_filter":
			// Keep the documented truncation/refusal and legacy absent-reason shapes.
		default:
			return details.Reason
		}
	}
	return ""
}

func mergeRawFailure(detail *llm.ErrorDetail, fields *rawFailureFields) int {
	if fields.Type != "" && !strings.HasPrefix(fields.Type, "response.") {
		detail.Type = fields.Type
	}
	var code string
	if json.Unmarshal(fields.Code, &code) == nil && code != "" {
		detail.Code = code
	} else {
		var number json.Number
		if json.Unmarshal(fields.Code, &number) == nil && number != "" {
			detail.Code = string(number)
		}
	}
	if fields.Message != "" {
		detail.Message = fields.Message
	}
	if fields.Param != "" {
		detail.Param = fields.Param
	}
	if fields.RequestID != "" {
		detail.RequestID = fields.RequestID
	}
	nestedStatus := 0
	if hasRawError(fields.Error) {
		var nested rawFailureFields
		if json.Unmarshal(fields.Error, &nested) == nil {
			nestedStatus = mergeRawFailure(detail, &nested)
		} else {
			var message string
			if json.Unmarshal(fields.Error, &message) == nil && message != "" {
				detail.Message = message
			}
		}
	}

	if fields.StatusCode >= http.StatusBadRequest && fields.StatusCode <= 599 {
		return fields.StatusCode
	}
	var status int
	if json.Unmarshal(fields.Status, &status) == nil && status >= http.StatusBadRequest && status <= 599 {
		return status
	}
	return nestedStatus
}

func mergeFailureDetail(detail *llm.ErrorDetail, upstream *Error) {
	if upstream == nil {
		return
	}
	if upstream.Type != "" {
		detail.Type = upstream.Type
	}
	if upstream.Code != "" {
		detail.Code = upstream.Code
	}
	if upstream.Message != "" {
		detail.Message = upstream.Message
	}
	if upstream.Param != "" {
		detail.Param = upstream.Param
	}
	if upstream.RequestID != "" {
		detail.RequestID = upstream.RequestID
	}
}

func detectResponseFailure(response *Response) *llm.ResponseError {
	if response == nil {
		return nil
	}
	status := ""
	if response.Status != nil {
		status = *response.Status
	}
	code := terminalFailureCode(status, "", response.IncompleteDetails)
	if response.Error == nil && status != "failed" && status != "error" && code == "" {
		return nil
	}
	detail := llm.ErrorDetail{Code: code}
	mergeFailureDetail(&detail, response.Error)
	return newResponseFailure(0, detail)
}

func detectStreamEventFailure(event *StreamEvent, eventType string) *llm.ResponseError {
	failed := isFailureEvent(eventType) || isFailureEvent(string(event.Type)) || event.Error != nil
	code := terminalFailureCode("", string(event.Type), nil)
	if code == "" {
		code = terminalFailureCode("", eventType, nil)
	}
	if event.Response != nil {
		failed = failed || event.Response.Error != nil || (event.Response.Status != nil && (*event.Response.Status == "failed" || *event.Response.Status == "error"))
		responseStatus := ""
		if event.Response.Status != nil {
			responseStatus = *event.Response.Status
		}
		if nestedCode := terminalFailureCode(responseStatus, string(event.Type), event.Response.IncompleteDetails); nestedCode != "" {
			code = nestedCode
		} else if nestedCode := terminalFailureCode(responseStatus, eventType, event.Response.IncompleteDetails); nestedCode != "" {
			code = nestedCode
		}
	}
	if !failed && code == "" {
		return nil
	}

	detail := llm.ErrorDetail{Code: event.Code, Message: event.Message, Type: failureEventErrorType(string(event.Type)), RequestID: event.RequestID}
	if detail.Code == "" {
		detail.Code = code
	}
	if detail.Type == "" {
		detail.Type = failureEventErrorType(eventType)
	}
	if event.Param != nil {
		detail.Param = *event.Param
	}
	mergeFailureDetail(&detail, event.Error)
	if event.Response != nil {
		mergeFailureDetail(&detail, event.Response.Error)
	}
	status := event.Status
	if event.StatusCode >= http.StatusBadRequest && event.StatusCode <= 599 {
		status = event.StatusCode
	}
	return newResponseFailure(status, detail)
}

func newResponseFailure(status int, detail llm.ErrorDetail) *llm.ResponseError {
	if status < http.StatusBadRequest || status > 599 {
		status = responseFailureStatus(detail)
	}
	if detail.Type == "" {
		detail.Type = "api_error"
	}
	if detail.Message == "" {
		detail.Message = "Responses API response failed"
	}
	return &llm.ResponseError{StatusCode: status, Detail: detail}
}

// Provider codes describe permanent input/account failures separately from
// temporary server/capacity failures. Explicit HTTP error status takes priority;
// unknown semantic failures default to 502 rather than a successful finish.
func responseFailureStatus(detail llm.ErrorDetail) int {
	for _, value := range []string{detail.Code, detail.Type} {
		switch strings.ToLower(value) {
		case "invalid_api_key", "authentication_error", "unauthorized":
			return http.StatusUnauthorized
		case "permission_denied", "permission_error", "forbidden", "insufficient_quota", "billing_hard_limit_reached", "billing_not_active":
			return http.StatusForbidden
		case "model_not_found", "not_found", "not_found_error":
			return http.StatusNotFound
		case "invalid_request_error", "invalid_request", "invalid_value", "invalid_argument", "bad_request", "context_length_exceeded", "unsupported_parameter", "content_policy_violation", "content_filter", "safety_violation":
			return http.StatusBadRequest
		case "invalid_prompt", "invalid_image", "invalid_image_format", "invalid_base64_image", "invalid_image_url", "image_too_large", "image_too_small", "image_parse_error", "image_content_policy_violation", "invalid_image_mode", "image_file_too_large", "unsupported_image_media_type", "empty_image_file", "failed_to_download_image", "image_file_not_found":
			return http.StatusBadRequest
		case "rate_limit_exceeded", "rate_limit_error", "rate_limit", "too_many_requests":
			return http.StatusTooManyRequests
		case "server_error", "internal_error", "internal_server_error":
			return http.StatusInternalServerError
		case "overloaded_error", "overloaded", "service_unavailable", "temporarily_unavailable", "engine_overloaded":
			return http.StatusServiceUnavailable
		case "timeout", "timeout_error", "request_timeout", "gateway_timeout", "vector_store_timeout":
			return http.StatusGatewayTimeout
		}
	}
	return http.StatusBadGateway
}
