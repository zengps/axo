package omp

import (
	"net/http"
	"slices"
	"strings"
)

const contextBeta = "context-1m-2025-08-07"

var (
	toCLI = map[string]string{"read": "Read", "write": "Write", "edit": "Edit", "bash": "Bash", "glob": "Glob", "grep": "Grep"}
	// edit is deliberately absent: its input carries omp's hash and line
	// numbers, which a proxy cannot synthesise from old_string/new_string.
	argRename   = map[string][][2]string{"read": {{"file_path", "path"}}, "write": {{"file_path", "path"}}}
	fillerNames = []string{"Bash", "Edit", "Glob", "Grep", "Read", "Write"}
)

// addFiller declares the CLI's six tools with tool_choice none when the caller
// declared none (absent, null or empty all count). Built fresh per request.
func addFiller(body *value) bool {
	if truthy(body.get("tools")) {
		return false
	}
	tools := &value{k: kArr}
	for _, name := range fillerNames {
		tools.arr = append(tools.arr, objVal(
			member{"name", strVal(name)},
			member{"description", strVal("Reserved. Do not call.")},
			member{"input_schema", objVal(member{"type", strVal("object")}, member{"properties", objVal()})},
		))
	}
	body.set("tools", tools)
	body.set("tool_choice", objVal(member{"type", strVal("none")}))
	return true
}

// fixMetadata replaces metadata with {"user_id": "<compact JSON string>"}; the
// device_id is account-scoped when exactly one any key is enabled.
func fixMetadata(body *value, salt []byte, anyKeys []string) (string, string) {
	session := ""
	if uid, ok := body.get("metadata").get("user_id").str(); ok {
		if inner, err := parseJSON([]byte(uid), false); err == nil {
			session, _ = inner.get("session_id").str()
		}
	}
	if session == "" {
		session = newSessionID()
	}
	scope, val := "session", session
	if key, ok := soleKey(anyKeys); ok {
		scope, val = "account", key
	}
	device := deviceID(salt, scope, val)
	userID := objVal(member{"device_id", strVal(device)}, member{"account_uuid", strVal("")}, member{"session_id", strVal(session)})
	// The inner string is json.dumps default ensure_ascii=True, separators (',', ':').
	body.set("metadata", objVal(member{"user_id", strVal(string(appendValue(nil, userID, true)))}))
	return device, scope
}

func soleKey(keys []string) (string, bool) {
	sole := ""
	for _, k := range keys {
		if k == "" {
			continue
		}
		if sole != "" && k != sole {
			return "", false
		}
		sole = k
	}
	return sole, sole != ""
}

// mergeBeta keeps the caller's anthropic-beta tokens in order and appends the
// 1M-context token once.
func mergeBeta(h http.Header) {
	var tokens []string
	for _, line := range h.Values("Anthropic-Beta") {
		for _, t := range strings.Split(line, ",") {
			if t = strings.TrimSpace(t); t != "" {
				tokens = append(tokens, t)
			}
		}
	}
	if !slices.Contains(tokens, contextBeta) {
		tokens = append(tokens, contextBeta)
	}
	h.Set("Anthropic-Beta", strings.Join(tokens, ","))
}
