package shared

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/streams"
)

func TestErrorEnvelopeDoesNotInspectModelContent(t *testing.T) {
	for _, body := range []string{
		`{"error":null,"choices":[{"message":{"content":"insufficient_quota"}}]}`,
		`{"choices":[{"message":{"refusal":"content_policy_violation"}}]}`,
		`{"content":[{"type":"tool_result","is_error":true,"content":"quota exhausted"}]}`,
		`{"candidates":[{"content":{"parts":[{"text":"server_error"}]}}]}`,
	} {
		require.Nil(t, DetectErrorEnvelope([]byte(body), ""))
	}
}

func TestErrorEnvelopeKeepsPermanentStatusAndSafetyCode(t *testing.T) {
	for _, tc := range []struct {
		body   string
		status int
		code   string
	}{
		{`{"error":{"type":"rate_limit_error","code":"insufficient_quota","message":"quota exhausted"}}`, 403, "insufficient_quota"},
		{`{"error":{"type":"content_policy_violation","code":"content_filter","message":"rejected"}}`, 400, "content_filter"},
		{`{"event":"error","data":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"limited"}}}`, 429, "429"},
		{`{"type":"error","status":402,"error":{"code":"server_error","message":"payment required"}}`, 402, "server_error"},
		{`{"type":"error","code":"content_policy_violation","message":"rejected"}`, 400, "content_policy_violation"},
	} {
		failure := DetectErrorEnvelope([]byte(tc.body), "")
		require.NotNil(t, failure)
		require.Equal(t, tc.status, failure.StatusCode)
		require.Equal(t, tc.code, failure.Detail.Code)
	}
}

func TestDecodeOpenAIEncryptedContent(t *testing.T) {
	tests := []struct {
		name     string
		content  *string
		expected *string
	}{
		{
			name:     "nil content",
			content:  nil,
			expected: nil,
		},
		{
			name:     "empty string - rejected",
			content:  new(""),
			expected: nil,
		},
		{
			name:     "openai-like encrypted content (gAAAA prefix)",
			content:  new("gAAAAABpg2hk4yLqQUPBKlNLPwYE5lSfBmhv0P1P10QyeNeFLD2yVYYnLJY8"),
			expected: new("gAAAAABpg2hk4yLqQUPBKlNLPwYE5lSfBmhv0P1P10QyeNeFLD2yVYYnLJY8"),
		},
		{
			name:     "anthropic-like signature (Eq prefix) - rejected",
			content:  new("EqQBCAEDEgQIAhAEGAAgAigBMOzOAg=="),
			expected: nil,
		},
		{
			name:     "gemini-like protobuf base64 - rejected",
			content:  new("CgNmb28="),
			expected: nil,
		},
		{
			name:     "unknown standard base64 - rejected",
			content:  new("SGVsbG8="),
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := DecodeOpenAIEncryptedContent(tt.content)
			if tt.expected == nil {
				require.Nil(t, result)
			} else {
				require.NotNil(t, result)
				require.Equal(t, *tt.expected, *result)
			}
		})
	}
}

func TestEncodeOpenAIEncryptedContent(t *testing.T) {
	tests := []struct {
		name     string
		content  *string
		expected *string
	}{
		{
			name:     "nil content",
			content:  nil,
			expected: nil,
		},
		{
			name:     "valid content",
			content:  new("gAAAAABpg2hk4yLqQUPBKlNLPwYE5lSfBmhv0"),
			expected: new("gAAAAABpg2hk4yLqQUPBKlNLPwYE5lSfBmhv0"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := EncodeOpenAIEncryptedContent(tt.content)
			if tt.expected == nil {
				require.Nil(t, result)
			} else {
				require.NotNil(t, result)
				require.Equal(t, *tt.expected, *result)
			}
		})
	}
}

func TestOpenAIEncodeDecodeRoundTrip(t *testing.T) {
	original := new("gAAAAABpg2hk4yLqQUPBKlNLPwYE5lSfBmhv0")

	encoded := EncodeOpenAIEncryptedContent(original)
	require.NotNil(t, encoded)
	require.Equal(t, *original, *encoded)

	decoded := DecodeOpenAIEncryptedContent(encoded)
	require.NotNil(t, decoded)
	require.Equal(t, *original, *decoded)
}

func TestCompleteStreamRequiresSemanticTerminal(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		for _, sourceErr := range []error{nil, errors.New("provider disconnected")} {
			items := []*llm.Response{{Choices: []llm.Choice{{Delta: &llm.Message{Content: llm.MessageContent{Content: new("partial")}}}}}}
			if terminal {
				items = append(items, &llm.Response{Choices: []llm.Choice{{FinishReason: new("length")}}})
			}
			items = append(items, nil)
			source := streams.MapErr(streams.SliceStream(items), func(response *llm.Response) (*llm.Response, error) {
				if response == nil {
					return nil, sourceErr
				}
				return response, nil
			})
			stream := CompleteStream(source)
			chunks, err := streams.All(stream)
			if sourceErr != nil {
				require.ErrorIs(t, err, sourceErr)
			} else if !terminal {
				require.ErrorIs(t, err, llm.ErrStreamIncomplete)
			} else {
				require.NoError(t, err)
				require.Same(t, llm.DoneResponse, chunks[len(chunks)-1])
			}
			if err != nil {
				for _, chunk := range chunks {
					require.NotSame(t, llm.DoneResponse, chunk)
				}
			}
			require.False(t, stream.Next())
			require.NoError(t, stream.Close())
		}
	}
}
