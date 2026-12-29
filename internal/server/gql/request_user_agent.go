package gql

import (
	"encoding/json"
	"strings"
)

// Decode only the recorded inbound User-Agent. JSON struct field matching is
// case-insensitive; unrelated headers are skipped, not returned or logged.
func savedRequestUserAgent(raw []byte) *string {
	var headers struct {
		UserAgent json.RawMessage `json:"User-Agent"`
	}
	if json.Unmarshal(raw, &headers) != nil || len(headers.UserAgent) == 0 {
		return nil
	}

	var value string
	switch headers.UserAgent[0] {
	case '"': // Older records stored a scalar.
		if json.Unmarshal(headers.UserAgent, &value) != nil {
			return nil
		}
	case '[': // http.Header stores values in arrival order. Use the first nonblank UA.
		var values []string
		if json.Unmarshal(headers.UserAgent, &values) != nil {
			return nil
		}
		for _, s := range values {
			if strings.TrimSpace(s) != "" {
				return &s
			}
		}
	}
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}
