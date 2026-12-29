package gemini

import (
	"net/http"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// DetectResponseError checks native wire failures without decoding model content
// or tool arguments. Raw audit/presentation paths can share the transformer's
// terminal semantics; conversion paths use the already-decoded response below.
func DetectResponseError(body []byte) *llm.ResponseError {
	if failure := shared.DetectErrorEnvelope(body, ""); failure != nil {
		return failure
	}
	if reason := gjson.GetBytes(body, "promptFeedback.blockReason").String(); reason != "" && reason != "BLOCK_REASON_UNSPECIFIED" {
		return generationFailure(reason, "content_filter", http.StatusBadRequest, body)
	}
	var failure *llm.ResponseError
	gjson.GetBytes(body, "candidates").ForEach(func(_, candidate gjson.Result) bool {
		failure = failedGenerationTerminal(candidate.Get("finishReason").String(), body)
		return failure == nil
	})
	return failure
}

// Native failed terminals must not be normalized into a successful stop, even
// when the same candidate carries text or a partial function call.
func detectFailedGeneration(response *GenerateContentResponse, body []byte) *llm.ResponseError {
	if response.PromptFeedback != nil && response.PromptFeedback.BlockReason != "" && response.PromptFeedback.BlockReason != "BLOCK_REASON_UNSPECIFIED" {
		return generationFailure(response.PromptFeedback.BlockReason, "content_filter", http.StatusBadRequest, body)
	}
	for _, candidate := range response.Candidates {
		if candidate != nil {
			if failure := failedGenerationTerminal(candidate.FinishReason, body); failure != nil {
				return failure
			}
		}
	}
	return nil
}

func failedGenerationTerminal(reason string, body []byte) *llm.ResponseError {
	switch reason {
	case "UNEXPECTED_TOOL_CALL", "MISSING_THOUGHT_SIGNATURE":
		return generationFailure(reason, "invalid_request_error", http.StatusBadRequest, body)
	case "MALFORMED_FUNCTION_CALL", "TOO_MANY_TOOL_CALLS", "IMAGE_OTHER", "NO_IMAGE", "OTHER", "LANGUAGE":
		return generationFailure(reason, "generation_error", http.StatusBadGateway, body)
	}
	return nil
}

func generationFailure(code, kind string, status int, body []byte) *llm.ResponseError {
	return &llm.ResponseError{
		StatusCode: status,
		Detail:     llm.ErrorDetail{Code: code, Type: kind, Message: "Gemini generation ended: " + code},
		Cause:      &httpclient.Error{StatusCode: http.StatusOK, Body: body},
	}
}
