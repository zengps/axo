package pipeline

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// UpstreamError marks errors that originate from the upstream provider path.
type UpstreamError struct {
	Err error
}

func (e *UpstreamError) Error() string {
	if e == nil || e.Err == nil {
		return "upstream error"
	}

	return e.Err.Error()
}

func (e *UpstreamError) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.Err
}

func WrapUpstreamError(err error) error {
	if err == nil {
		return nil
	}

	var upstreamErr *UpstreamError
	if errors.As(err, &upstreamErr) {
		return err
	}

	return &UpstreamError{Err: err}
}

func IsUpstreamError(err error) bool {
	var upstreamErr *UpstreamError
	return errors.As(err, &upstreamErr)
}

// IsUpstreamPolicyRejection identifies a refusal for presentation and pinned
// operations. It does not decide whether an independent channel can serve a turn.
func IsUpstreamPolicyRejection(err error) bool {
	return isUpstreamPolicyRejection(err)
}

// Inspect the provider error only, never ordinary answer text.
func isUpstreamPolicyRejection(err error) bool {
	if failure, ok := errors.AsType[*llm.ResponseError](err); ok && isPolicyDetail(failure.Detail) {
		return true
	}
	// A protocol adapter may normalize the provider's code to api_error.
	// Consult its actual error envelope too; never scan successful content.
	raw := PreservedHTTPError(err)
	if raw == nil && IsUpstreamError(err) {
		raw, _ = errors.AsType[*httpclient.Error](err)
	}
	if raw == nil {
		return false
	}
	// Some in-band failures retain the entire HTTP-200 response as a cause.
	// Only the failure detail, never preceding model output, classifies it.
	if raw.StatusCode >= 400 && !json.Valid(raw.Body) && bytes.Contains(raw.Body, []byte("blocked by our safety systems")) {
		return true
	}
	var envelope struct {
		Error llm.ErrorDetail `json:"error"`
	}
	return json.Unmarshal(raw.Body, &envelope) == nil && isPolicyDetail(envelope.Error)
}

func isPolicyDetail(detail llm.ErrorDetail) bool {
	for _, code := range [...]string{detail.Code, detail.Type} {
		switch strings.ToLower(code) {
		case "content_filter", "content_policy_violation", "safety_violation", "moderation_blocked", "image_content_policy_violation":
			return true
		}
	}
	return strings.Contains(detail.Message, "blocked by our safety systems")
}
