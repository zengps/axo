package shared

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// DetectErrorEnvelope recognizes protocol error envelopes, never error-like text
// inside model content, tool arguments or refusals. The original wire body stays
// in the cause so normalization cannot erase the provider's diagnostic.
func DetectErrorEnvelope(body []byte, eventType string) *llm.ResponseError {
	root := gjson.ParseBytes(body)
	explicit := eventType == "error" || root.Get("type").String() == "error" || root.Get("event").String() == "error"
	candidate := root
	if root.Get("event").String() == "error" && root.Get("data").IsObject() {
		candidate = root.Get("data")
	}
	errObj := candidate.Get("error")
	if !explicit && (!errObj.Exists() || errObj.Type == gjson.Null) {
		return nil
	}
	if !explicit && !gjson.ValidBytes(body) {
		return nil
	}
	detail := llm.ErrorDetail{
		Type:      errObj.Get("type").String(),
		Code:      errObj.Get("code").String(),
		Message:   errObj.Get("message").String(),
		Param:     errObj.Get("param").String(),
		RequestID: candidate.Get("request_id").String(),
	}
	if detail.Code == "" {
		detail.Code = candidate.Get("code").String()
	}
	if detail.Type == "" {
		detail.Type = errObj.Get("status").String()
	}
	if detail.Type == "" && candidate.Get("type").String() != "error" {
		detail.Type = candidate.Get("type").String()
	}
	if detail.RequestID == "" {
		detail.RequestID = errObj.Get("request_id").String()
	}
	if detail.Message == "" && errObj.Type == gjson.String {
		detail.Message = errObj.String()
	}
	if detail.Message == "" {
		detail.Message = candidate.Get("message").String()
	}
	if detail.Message == "" {
		detail.Message = "upstream protocol error"
	}
	status := 0
	for _, value := range [...]gjson.Result{candidate.Get("status_code"), candidate.Get("status"), errObj.Get("status_code"), errObj.Get("status"), errObj.Get("code"), candidate.Get("code")} {
		if value.Type == gjson.Number && value.Int() >= 400 && value.Int() <= 599 {
			status = int(value.Int())
			break
		}
	}
	if status == 0 {
		status = errorEnvelopeStatus(detail)
	}
	if detail.Type == "" {
		detail.Type = "api_error"
	}
	return &llm.ResponseError{
		StatusCode: status,
		Detail:     detail,
		Cause:      &httpclient.Error{StatusCode: http.StatusOK, Body: body},
	}
}

// DetectResponseError also keeps the response's actual status and Retry-After.
func DetectResponseError(response *httpclient.Response) *llm.ResponseError {
	if response == nil {
		return nil
	}
	failure := DetectErrorEnvelope(response.Body, "")
	if failure != nil {
		raw := failure.Cause.(*httpclient.Error)
		raw.StatusCode = response.StatusCode
		raw.Headers = response.Headers
		if response.Request != nil {
			raw.Method = response.Request.Method
			raw.URL = response.Request.URL
		}
	}
	return failure
}

// DetectHTMLResponse recognizes a successful HTTP response whose body is an
// HTML page rather than the protocol's JSON. Gateways and edge protections
// answer with a 200 page; reporting that as a protocol mismatch keeps the page
// out of API clients and lets routing treat it as an upstream failure.
func DetectHTMLResponse(response *httpclient.Response) *llm.ResponseError {
	if response == nil {
		return nil
	}
	body := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(response.Body), []byte("\xef\xbb\xbf")))
	if len(body) == 0 || body[0] != '<' {
		return nil
	}
	if !strings.HasPrefix(strings.ToLower(response.Headers.Get("Content-Type")), "text/html") &&
		!strings.HasPrefix(http.DetectContentType(body), "text/html") {
		return nil
	}
	return &llm.ResponseError{
		StatusCode: http.StatusBadGateway,
		Detail: llm.ErrorDetail{
			Type:    "upstream_error",
			Code:    "upstream_html_response",
			Message: "Upstream returned an HTML page instead of a protocol JSON response.",
		},
		Cause: &httpclient.Error{
			StatusCode: response.StatusCode,
			Body:       response.Body,
			Headers:    response.Headers,
		},
	}
}

func errorEnvelopeStatus(detail llm.ErrorDetail) int {
	for _, code := range [...]string{detail.Code, detail.Type} {
		switch strings.ToLower(code) {
		case "invalid_api_key", "authentication_error", "unauthorized", "unauthenticated":
			return http.StatusUnauthorized
		case "permission_denied", "permission_error", "forbidden", "insufficient_quota", "billing_hard_limit_reached", "billing_not_active":
			return http.StatusForbidden
		case "model_not_found", "not_found", "not_found_error":
			return http.StatusNotFound
		case "invalid_request_error", "invalid_request", "invalid_value", "invalid_argument", "bad_request", "context_length_exceeded", "unsupported_parameter", "content_policy_violation", "content_filter", "safety_violation":
			return http.StatusBadRequest
		case "rate_limit_exceeded", "rate_limit_error", "rate_limit", "too_many_requests", "resource_exhausted":
			return http.StatusTooManyRequests
		case "overloaded_error", "overloaded", "service_unavailable", "temporarily_unavailable", "unavailable":
			return http.StatusServiceUnavailable
		case "timeout", "timeout_error", "request_timeout", "gateway_timeout", "deadline_exceeded":
			return http.StatusGatewayTimeout
		case "server_error", "internal_error", "internal_server_error", "internal":
			return http.StatusInternalServerError
		}
	}
	return http.StatusBadGateway
}
