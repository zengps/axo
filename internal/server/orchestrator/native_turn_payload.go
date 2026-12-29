package orchestrator

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// nativeTurnPayload retains wire items, not an LLM-normalized conversation. In
// particular, client function results must survive without asking the client to
// execute an already completed call again.
type nativeTurnPayload struct {
	compactBody []byte
	generation  map[string]json.RawMessage
	leading     []json.RawMessage
	suffix      []json.RawMessage
	users       [][]string
	reservedIDs map[string]int
}

type nativeTurnHistory struct {
	items   []json.RawMessage
	leading int
	latest  int
	users   [][]string
	ids     map[string]int
}

func nativeCompactPlan(original, dispatched []byte) (*nativeTurnPayload, bool) {
	before, ok := nativeTurnRequest(original)
	if !ok {
		return nil, false
	}
	after, ok := nativeTurnRequest(dispatched)
	if !ok {
		return nil, false
	}
	// Model mapping and generation overrides have already run. They are retained
	// from the actual dispatch; conversation rewrites are not safe to recover.
	for _, key := range []string{"instructions", "tools"} {
		if !nativeTurnJSONEqual(before[key], after[key]) {
			return nil, false
		}
	}
	// Validate both histories before comparing. A normalizer dropping a failed
	// or incomplete status must never turn an unsafe original into a replay.
	originalHistory, ok := nativeTurnReadHistory(before["input"], nativeTurnToolNames(before["tools"]))
	if !ok {
		return nil, false
	}
	history, ok := nativeTurnReadHistory(after["input"], nativeTurnToolNames(after["tools"]))
	if !ok || !nativeTurnHistoriesEqual(originalHistory, history) {
		return nil, false
	}
	compact := map[string]json.RawMessage{
		"model": after["model"],
		"input": nativeTurnArray(history.items[:history.latest]),
	}
	// These are supported by the official compact endpoint. Tools and generation
	// parameters are deliberately not sent to an endpoint that cannot use them.
	for _, key := range []string{"instructions", "prompt_cache_key", "prompt_cache_retention", "safety_identifier", "service_tier"} {
		if value, exists := after[key]; exists {
			compact[key] = value
		}
	}
	return &nativeTurnPayload{
		compactBody: nativeTurnObject(compact, nil),
		generation:  after,
		leading:     originalHistory.items[:originalHistory.leading],
		suffix:      originalHistory.items[originalHistory.latest:],
		users:       history.users,
		reservedIDs: history.ids,
	}, true
}

func (p *nativeTurnPayload) generate(compactResponse []byte) ([]byte, bool) {
	if p == nil {
		return nil, false
	}
	response, ok := nativeTurnDecodeObject(compactResponse)
	if !ok || !nativeTurnKeys(response, "object", "id", "created_at", "output", "usage", "service_tier", "safety_identifier", "model", "instructions") || nativeTurnString(response["object"]) != "response.compaction" {
		return nil, false
	}
	for _, key := range []string{"model", "instructions"} {
		if value, exists := response[key]; exists && !nativeTurnJSONEqual(value, p.generation[key]) {
			return nil, false
		}
	}
	if raw, exists := response["id"]; exists && !nativeTurnNonemptyString(raw) {
		return nil, false
	}
	if raw, exists := response["created_at"]; exists && !nativeTurnInteger(raw, 0) {
		return nil, false
	}
	var output []json.RawMessage
	if json.Unmarshal(response["output"], &output) != nil || len(output) != len(p.users)+1 {
		return nil, false
	}
	ids := make(map[string]bool, len(output))
	for _, raw := range output {
		item := nativeTurnFields(raw)
		if value, exists := item["id"]; exists {
			id := nativeTurnString(value)
			_, reserved := p.reservedIDs[id]
			if !nativeTurnNonemptyString(value) || reserved || ids[id] {
				return nil, false
			}
			ids[id] = true
		}
	}
	for i, raw := range output[:len(output)-1] {
		item := nativeTurnFields(raw)
		texts, valid := nativeTurnMessage(item)
		if !valid || nativeTurnString(item["role"]) != "user" || !reflect.DeepEqual(texts, p.users[i]) {
			return nil, false
		}
	}
	if !nativeTurnCompaction(nativeTurnFields(output[len(output)-1])) {
		return nil, false
	}
	// Do not decode/reconstruct the opaque output. Keep every byte within the
	// returned output array, and append the untouched current task/tool suffix.
	input := []byte{'['}
	for _, item := range p.leading {
		input = append(input, item...)
		input = append(input, ',')
	}
	rawOutput := bytes.TrimSpace(response["output"])
	input = append(input, rawOutput[1:len(rawOutput)-1]...)
	for _, item := range p.suffix {
		input = append(input, ',')
		input = append(input, item...)
	}
	input = append(input, ']')
	return nativeTurnObject(p.generation, input), true
}

func nativeTurnRequest(body []byte) (map[string]json.RawMessage, bool) {
	fields, ok := nativeTurnDecodeObject(body)
	if !ok || !nativeTurnNonemptyString(fields["model"]) {
		return nil, false
	}
	for key, raw := range fields {
		null := bytes.Equal(raw, []byte("null"))
		switch key {
		case "model", "input", "tools":
		case "instructions", "user", "safety_identifier", "prompt_cache_key":
			if !null && !nativeTurnIsString(raw) {
				return nil, false
			}
		case "background":
			if !null && !bytes.Equal(raw, []byte("false")) {
				return nil, false
			}
		case "stream", "store", "parallel_tool_calls":
			if !null && !nativeTurnBool(raw) {
				return nil, false
			}
		case "max_output_tokens", "max_tool_calls":
			if !null && !nativeTurnInteger(raw, 1) {
				return nil, false
			}
		case "temperature", "top_p":
			max := 2.0
			if key == "top_p" {
				max = 1
			}
			value, err := strconv.ParseFloat(string(raw), 64)
			if !null && (err != nil || value < 0 || value > max) {
				return nil, false
			}
		case "truncation":
			if !null && nativeTurnString(raw) != "disabled" {
				return nil, false
			}
		case "service_tier":
			if !null && !nativeTurnOneOf(nativeTurnString(raw), "auto", "default", "fast", "flex", "priority") {
				return nil, false
			}
		case "prompt_cache_retention":
			if !null && !nativeTurnOneOf(nativeTurnString(raw), "in_memory", "24h") {
				return nil, false
			}
		case "metadata":
			if !null {
				metadata := nativeTurnFields(raw)
				if metadata == nil {
					return nil, false
				}
				for _, value := range metadata {
					if !nativeTurnIsString(value) {
						return nil, false
					}
				}
			}
		case "reasoning":
			if !null && !nativeTurnReasoningSettings(raw) {
				return nil, false
			}
		case "text":
			if !null && !nativeTurnTextSettings(raw) {
				return nil, false
			}
		case "stream_options":
			if !null {
				options := nativeTurnFields(raw)
				if !nativeTurnKeys(options, "include_obfuscation") {
					return nil, false
				}
				for _, value := range options {
					if !nativeTurnBool(value) {
						return nil, false
					}
				}
			}
		case "include":
			var include []string
			if !null && json.Unmarshal(raw, &include) != nil {
				return nil, false
			}
			for _, value := range include {
				if !nativeTurnOneOf(value, "reasoning.encrypted_content", "message.output_text.logprobs") {
					return nil, false
				}
			}
		case "tool_choice":
		default:
			// Includes server-side conversations, previous_response_id, reusable
			// prompts, automatic context management and unrecognized extensions.
			return nil, false
		}
	}
	tools := nativeTurnToolNames(fields["tools"])
	if tools == nil || !nativeTurnToolChoice(fields["tool_choice"], tools) {
		return nil, false
	}
	return fields, true
}

func nativeTurnReadHistory(raw json.RawMessage, tools map[string]bool) (*nativeTurnHistory, bool) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) < 2 {
		return nil, false
	}
	history := &nativeTurnHistory{items: items, latest: -1, ids: make(map[string]int)}
	pending := make(map[string]string)
	calls := make(map[string]bool)
	lastCompaction, material, prefixMaterial := -1, false, false
	lastType, lastRole := "", ""
	for i, rawItem := range items {
		item := nativeTurnFields(rawItem)
		if item == nil || !nativeTurnCompleted(item["status"]) {
			return nil, false
		}
		if rawID, exists := item["id"]; exists {
			id := nativeTurnString(rawID)
			_, duplicate := history.ids[id]
			if strings.TrimSpace(id) == "" || duplicate {
				return nil, false
			}
			history.ids[id] = i
		}
		kind, role := nativeTurnString(item["type"]), nativeTurnString(item["role"])
		if kind == "" {
			if _, exists := item["type"]; exists {
				return nil, false
			}
			kind = "message"
		}
		switch kind {
		case "message":
			texts, ok := nativeTurnMessage(item)
			if !ok || len(pending) != 0 {
				return nil, false
			}
			switch role {
			case "system", "developer":
				if i != history.leading {
					return nil, false
				}
				history.leading++
			case "user":
				history.latest = i
				prefixMaterial = material
				history.users = append(history.users, texts)
			case "assistant":
				if history.latest < 0 {
					return nil, false
				}
				material = true
			}
		case "function_call":
			if history.latest < 0 || !nativeTurnKeys(item, "type", "id", "call_id", "name", "arguments", "status", "caller") || !nativeTurnDirectCaller(item["caller"]) {
				return nil, false
			}
			id, name := nativeTurnString(item["call_id"]), nativeTurnString(item["name"])
			if strings.TrimSpace(id) == "" || calls[id] || !tools[name] || (lastType == "function_call_output" && len(pending) > 0) {
				return nil, false
			}
			if !nativeTurnIsString(item["arguments"]) {
				return nil, false
			}
			if _, ok := nativeTurnDecodeObject([]byte(nativeTurnString(item["arguments"]))); !ok {
				return nil, false
			}
			calls[id], pending[id] = true, name
		case "function_call_output":
			if !nativeTurnKeys(item, "type", "id", "call_id", "name", "output", "status", "caller") || !nativeTurnDirectCaller(item["caller"]) {
				return nil, false
			}
			id := nativeTurnString(item["call_id"])
			name, exists := pending[id]
			if !exists {
				return nil, false
			}
			if rawName, exists := item["name"]; exists && nativeTurnString(rawName) != name {
				return nil, false
			}
			if _, ok := nativeTurnText(item["output"], false, false); !ok {
				return nil, false
			}
			delete(pending, id)
			material = true
		case "reasoning":
			if history.latest < 0 || len(pending) != 0 || !nativeTurnReasoningItem(item) {
				return nil, false
			}
		case "compaction":
			if len(pending) != 0 || lastCompaction >= 0 || !nativeTurnCompaction(item) {
				return nil, false
			}
			lastCompaction, material = i, true
		default:
			return nil, false
		}
		lastType, lastRole = kind, role
	}
	if len(pending) != 0 || history.latest <= history.leading || !prefixMaterial || lastCompaction >= history.latest || !(lastType == "function_call_output" || (lastType == "message" && lastRole == "user")) {
		return nil, false
	}
	// The final user message starts the saved task, not the compacted history.
	history.users = history.users[:len(history.users)-1]
	for id, index := range history.ids {
		if index >= history.leading && index < history.latest {
			delete(history.ids, id)
		}
	}
	return history, true
}

// Only projections performed by the native Responses normalizers are allowed:
// omitted completed statuses, optional message type, and one text block versus
// a string. Item boundaries and every other field remain exact. Both histories
// have already passed validation, including completed statuses on either side.
func nativeTurnHistoriesEqual(original, dispatched *nativeTurnHistory) bool {
	if len(original.items) != len(dispatched.items) || original.leading != dispatched.leading || original.latest != dispatched.latest {
		return false
	}
	for i, raw := range original.items {
		other := dispatched.items[i]
		if bytes.Equal(raw, other) {
			continue
		}
		left, right := nativeTurnFields(raw), nativeTurnFields(other)
		delete(left, "status")
		delete(right, "status")
		leftKind, rightKind := nativeTurnString(left["type"]), nativeTurnString(right["type"])
		if (leftKind == "" || leftKind == "message") && (rightKind == "" || rightKind == "message") {
			if !nativeTurnMessageContentEqual(left["content"], right["content"]) {
				return false
			}
			delete(left, "type")
			delete(right, "type")
			delete(left, "content")
			delete(right, "content")
		}
		if len(left) != len(right) {
			return false
		}
		for key, value := range left {
			if !nativeTurnJSONEqual(value, right[key]) {
				return false
			}
		}
	}
	return true
}

func nativeTurnMessageContentEqual(left, right json.RawMessage) bool {
	if nativeTurnJSONEqual(left, right) {
		return true
	}
	// Do not join adjacent content blocks, even if their concatenated text
	// happens to match. Only a single already-validated text block is projected.
	text := func(raw json.RawMessage) (string, bool) {
		if nativeTurnIsString(raw) {
			return nativeTurnString(raw), true
		}
		var parts []json.RawMessage
		if json.Unmarshal(raw, &parts) != nil || len(parts) != 1 {
			return "", false
		}
		return nativeTurnString(nativeTurnFields(parts[0])["text"]), true
	}
	a, aOK := text(left)
	b, bOK := text(right)
	return aOK && bOK && a == b
}

func nativeTurnMessage(item map[string]json.RawMessage) ([]string, bool) {
	if !nativeTurnKeys(item, "type", "id", "role", "content", "status", "phase") || !nativeTurnCompleted(item["status"]) {
		return nil, false
	}
	if raw, exists := item["type"]; exists && nativeTurnString(raw) != "message" {
		return nil, false
	}
	if raw, exists := item["id"]; exists && !nativeTurnNonemptyString(raw) {
		return nil, false
	}
	role := nativeTurnString(item["role"])
	if !nativeTurnOneOf(role, "user", "assistant", "system", "developer") {
		return nil, false
	}
	if raw, exists := item["phase"]; exists && (role != "assistant" || !nativeTurnOneOf(nativeTurnString(raw), "commentary", "final_answer")) {
		return nil, false
	}
	return nativeTurnText(item["content"], role == "assistant", true)
}

func nativeTurnText(raw json.RawMessage, assistant, nonempty bool) ([]string, bool) {
	if nativeTurnIsString(raw) {
		text := nativeTurnString(raw)
		return []string{text}, !nonempty || strings.TrimSpace(text) != ""
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return nil, false
	}
	texts := make([]string, 0, len(parts))
	hasText := false
	for _, rawPart := range parts {
		part := nativeTurnFields(rawPart)
		kind := nativeTurnString(part["type"])
		if !nativeTurnKeys(part, "type", "text", "annotations", "logprobs") || (kind != "input_text" && !(assistant && kind == "output_text")) || !nativeTurnIsString(part["text"]) {
			return nil, false
		}
		for _, key := range []string{"annotations", "logprobs"} {
			if value, exists := part[key]; exists {
				var entries []json.RawMessage
				if kind != "output_text" || json.Unmarshal(value, &entries) != nil || entries == nil || len(entries) != 0 {
					return nil, false
				}
			}
		}
		text := nativeTurnString(part["text"])
		texts = append(texts, text)
		hasText = hasText || strings.TrimSpace(text) != ""
	}
	return texts, !nonempty || hasText
}

func nativeTurnToolNames(raw json.RawMessage) map[string]bool {
	names := make(map[string]bool)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return names
	}
	var tools []json.RawMessage
	if json.Unmarshal(raw, &tools) != nil {
		return nil
	}
	for _, rawTool := range tools {
		tool := nativeTurnFields(rawTool)
		name := nativeTurnString(tool["name"])
		if !nativeTurnKeys(tool, "type", "name", "description", "parameters", "strict") || nativeTurnString(tool["type"]) != "function" || strings.TrimSpace(name) == "" || names[name] {
			return nil
		}
		if value, exists := tool["description"]; exists && !bytes.Equal(value, []byte("null")) && !nativeTurnIsString(value) {
			return nil
		}
		if value, exists := tool["strict"]; exists && !bytes.Equal(value, []byte("null")) && !nativeTurnBool(value) {
			return nil
		}
		if value, exists := tool["parameters"]; exists && !bytes.Equal(value, []byte("null")) && nativeTurnFields(value) == nil {
			return nil
		}
		names[name] = true
	}
	return names
}

func nativeTurnToolChoice(raw json.RawMessage, tools map[string]bool) bool {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return true
	}
	if nativeTurnIsString(raw) {
		choice := nativeTurnString(raw)
		return choice == "none" || choice == "auto" || (choice == "required" && len(tools) > 0)
	}
	choice := nativeTurnFields(raw)
	return nativeTurnKeys(choice, "type", "name") && nativeTurnString(choice["type"]) == "function" && tools[nativeTurnString(choice["name"])]
}

func nativeTurnReasoningSettings(raw json.RawMessage) bool {
	settings := nativeTurnFields(raw)
	if !nativeTurnKeys(settings, "effort", "summary") {
		return false
	}
	for key, value := range settings {
		if bytes.Equal(value, []byte("null")) {
			continue
		}
		text := nativeTurnString(value)
		if key == "effort" && !nativeTurnOneOf(text, "none", "minimal", "low", "medium", "high", "xhigh") {
			return false
		}
		if key == "summary" && !nativeTurnOneOf(text, "auto", "concise", "detailed") {
			return false
		}
	}
	return true
}

func nativeTurnTextSettings(raw json.RawMessage) bool {
	settings := nativeTurnFields(raw)
	if !nativeTurnKeys(settings, "format", "verbosity") {
		return false
	}
	if value, exists := settings["verbosity"]; exists && !bytes.Equal(value, []byte("null")) && !nativeTurnOneOf(nativeTurnString(value), "low", "medium", "high") {
		return false
	}
	rawFormat, exists := settings["format"]
	if !exists {
		return true
	}
	format := nativeTurnFields(rawFormat)
	switch nativeTurnString(format["type"]) {
	case "text", "json_object":
		return nativeTurnKeys(format, "type")
	case "json_schema":
		if !nativeTurnKeys(format, "type", "name", "description", "schema", "strict") || !nativeTurnNonemptyString(format["name"]) || nativeTurnFields(format["schema"]) == nil {
			return false
		}
		if value, exists := format["description"]; exists && !nativeTurnIsString(value) {
			return false
		}
		if value, exists := format["strict"]; exists && !bytes.Equal(value, []byte("null")) && !nativeTurnBool(value) {
			return false
		}
		return true
	default:
		return false
	}
}

func nativeTurnReasoningItem(item map[string]json.RawMessage) bool {
	if !nativeTurnKeys(item, "type", "id", "summary", "content", "encrypted_content", "status") || !nativeTurnNonemptyString(item["id"]) || !nativeTurnNonemptyString(item["encrypted_content"]) {
		return false
	}
	for _, key := range []string{"summary", "content"} {
		raw, exists := item[key]
		if !exists && key == "content" {
			continue
		}
		var parts []json.RawMessage
		if json.Unmarshal(raw, &parts) != nil || parts == nil {
			return false
		}
		kind := "summary_text"
		if key == "content" {
			kind = "reasoning_text"
		}
		for _, rawPart := range parts {
			part := nativeTurnFields(rawPart)
			if !nativeTurnKeys(part, "type", "text") || nativeTurnString(part["type"]) != kind || !nativeTurnIsString(part["text"]) {
				return false
			}
		}
	}
	return true
}

func nativeTurnCompaction(item map[string]json.RawMessage) bool {
	if !nativeTurnKeys(item, "type", "id", "encrypted_content", "created_by") || nativeTurnString(item["type"]) != "compaction" || !nativeTurnNonemptyString(item["id"]) || !nativeTurnNonemptyString(item["encrypted_content"]) {
		return false
	}
	value, exists := item["created_by"]
	return !exists || bytes.Equal(value, []byte("null")) || nativeTurnIsString(value)
}

func nativeTurnDirectCaller(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	caller := nativeTurnFields(raw)
	return nativeTurnKeys(caller, "type") && nativeTurnString(caller["type"]) == "direct"
}

func nativeTurnCompleted(raw json.RawMessage) bool {
	return len(raw) == 0 || nativeTurnString(raw) == "completed"
}

// encoding/json otherwise accepts duplicate keys, including escaped spellings.
// Check the entire document, including schemas and metadata, before decoding any
// objects. Argument JSON strings are checked separately before replay.
func nativeTurnDecodeObject(raw []byte) (map[string]json.RawMessage, bool) {
	if !utf8.Valid(raw) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if !nativeTurnUniqueValue(decoder, 0) {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	fields := nativeTurnFields(raw)
	return fields, fields != nil
}

func nativeTurnUniqueValue(decoder *json.Decoder, depth int) bool {
	if depth > 128 {
		return false
	}
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delimiter, container := token.(json.Delim)
	if !container {
		return true
	}
	switch delimiter {
	case '{':
		keys := make(map[string]bool)
		for decoder.More() {
			token, err := decoder.Token()
			key, ok := token.(string)
			if err != nil || !ok || keys[key] {
				return false
			}
			keys[key] = true
			if !nativeTurnUniqueValue(decoder, depth+1) {
				return false
			}
		}
	case '[':
		for decoder.More() {
			if !nativeTurnUniqueValue(decoder, depth+1) {
				return false
			}
		}
	default:
		return false
	}
	end, err := decoder.Token()
	return err == nil && ((delimiter == '{' && end == json.Delim('}')) || (delimiter == '[' && end == json.Delim(']')))
}

func nativeTurnFields(raw json.RawMessage) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}

func nativeTurnKeys(fields map[string]json.RawMessage, allowed ...string) bool {
	if fields == nil {
		return false
	}
	for key := range fields {
		if !nativeTurnOneOf(key, allowed...) {
			return false
		}
	}
	return true
}

func nativeTurnOneOf(value string, choices ...string) bool {
	for _, choice := range choices {
		if value == choice {
			return true
		}
	}
	return false
}

func nativeTurnString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

func nativeTurnIsString(raw json.RawMessage) bool {
	return len(raw) > 0 && raw[0] == '"'
}

func nativeTurnNonemptyString(raw json.RawMessage) bool {
	return strings.TrimSpace(nativeTurnString(raw)) != ""
}

func nativeTurnBool(raw json.RawMessage) bool {
	return bytes.Equal(raw, []byte("true")) || bytes.Equal(raw, []byte("false"))
}

func nativeTurnInteger(raw json.RawMessage, min int64) bool {
	value, err := strconv.ParseInt(string(raw), 10, 64)
	return err == nil && value >= min
}

func nativeTurnJSONEqual(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	decode := func(raw json.RawMessage) (any, bool) {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		err := decoder.Decode(&value)
		return value, err == nil
	}
	left, leftOK := decode(a)
	right, rightOK := decode(b)
	return leftOK && rightOK && reflect.DeepEqual(left, right)
}

func nativeTurnArray(items []json.RawMessage) json.RawMessage {
	body := []byte{'['}
	for i, item := range items {
		if i != 0 {
			body = append(body, ',')
		}
		body = append(body, item...)
	}
	return append(body, ']')
}

// Raw values are appended rather than marshaled, which would rewrite whitespace,
// HTML escapes and opaque item spellings. Only the input value is replaced.
func nativeTurnObject(fields map[string]json.RawMessage, input json.RawMessage) []byte {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	body := []byte{'{'}
	for i, key := range keys {
		if i != 0 {
			body = append(body, ',')
		}
		encodedKey, _ := json.Marshal(key)
		body = append(body, encodedKey...)
		body = append(body, ':')
		value := fields[key]
		if key == "input" && input != nil {
			value = input
		}
		body = append(body, value...)
	}
	return append(body, '}')
}
