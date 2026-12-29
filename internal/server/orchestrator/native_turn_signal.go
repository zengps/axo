package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// No arbitrary substring match. The English diagnostic must grant /compact
// without a client restriction, in a real error field, for this conversation.
var nativeTurnAffirm = regexp.MustCompile(`(?i)^this conversation has reached ([1-9][0-9]{0,8}) model turns\. run /compact to continue(?: with a summarized context)?(?:, or /(?:clear|new) to start a new session)?\.?$`)

// A typed conversation-limit error can omit the count. Keep the instruction
// anchored and unconditional: a bare error code or advice for another client
// is not permission to send the extra compact request.
var nativeTurnAdvice = regexp.MustCompile(`(?i)^(?:(?:this conversation has reached its (?:model )?turn limit|(?:conversation|session) turn limit (?:reached|exceeded))\. )?run /compact to continue(?: with a summarized context)?(?:, or /(?:clear|new) to start a new session)?\.?$`)
var nativeTurnNewSession = regexp.MustCompile(`(?i)^this conversation has reached ([1-9][0-9]{0,8}) model turns\. (?:please )?(?:start|open) a new (?:conversation|session)\.?$`)
var nativeTurnBilingual = regexp.MustCompile(`^当前会话模型已回复\s*([1-9][0-9]{0,8})\s*轮，达到上限。`)

// A client-specific diagnostic does not grant AXO permission to submit a
// paid compact request. OMP can instead compact its own local conversation.
// Carry the decision with this attempt, since hold recovery can clear the
// candidate or replace it with a different channel before Process returns.
type ompTurnLimit struct{ error }

func (e ompTurnLimit) Unwrap() error    { return e.error }
func (ompTurnLimit) NonRetryable() bool { return true }

const ompTurnThreshold = 100

// A generation can span several assistant messages/items. Only the next user
// input or tool result closes it; trailing assistant prefills aren't replies.
type ompTurns struct {
	completed int
	pending   bool
}

func (t *ompTurns) nextInput() {
	if t.pending {
		t.completed++
		t.pending = false
	}
}

// Snapshot the client's history at ingress, before prompts, history filters or
// provider transforms. No counter survives a request or a compacted journal.
func ompHistoryAtLimit(raw *httpclient.Request, req *llm.Request) bool {
	if len(req.Messages) < ompTurnThreshold {
		return false
	}
	switch raw.Path {
	case "/v1/messages", "/anthropic/v1/messages", "/v1/chat/completions":
		var turns ompTurns
		for i := range req.Messages {
			m := &req.Messages[i]
			switch m.Role {
			case "assistant":
				turns.pending = turns.pending || ompAssistantReply(m)
			case "user", "tool":
				turns.nextInput()
				if turns.completed >= ompTurnThreshold {
					return true
				}
			}
		}
	case "/v1/responses":
		return ompResponsesAtLimit(raw.Body)
	}
	return false
}

func ompAssistantReply(m *llm.Message) bool {
	if len(m.ToolCalls) != 0 || strings.TrimSpace(m.Refusal) != "" ||
		m.Content.Content != nil && strings.TrimSpace(*m.Content.Content) != "" {
		return true
	}
	for i := range m.Content.MultipleContent {
		part := &m.Content.MultipleContent[i]
		if part.Text != nil && strings.TrimSpace(*part.Text) != "" ||
			part.ImageURL != nil || part.VideoURL != nil || part.Document != nil || part.InputAudio != nil {
			return true
		}
	}
	return false
}

func ompResponseMessageReply(item gjson.Result) bool {
	content := item.Get("content")
	if !content.Exists() {
		content = item.Get("text")
	}
	if !content.IsArray() {
		return strings.TrimSpace(content.Str) != ""
	}
	found := false
	content.ForEach(func(_, part gjson.Result) bool {
		switch part.Get("type").Str {
		case "output_text", "input_text", "text":
			found = strings.TrimSpace(part.Get("text").Str) != ""
		case "refusal":
			found = strings.TrimSpace(part.Get("refusal").Str) != ""
		}
		return !found
	})
	return found
}

// Responses may split a generation into reasoning, commentary and parallel
// calls. Count only completed groups bounded by user input or tool results.
// References and opaque history leave the provider's refusal as the fallback.
func ompResponsesAtLimit(body []byte) bool {
	doc := gjson.ParseBytes(body)
	if doc.Get("background").Bool() || doc.Get("previous_response_id").Type != gjson.Null || doc.Get("conversation").Type != gjson.Null {
		return false
	}
	items := doc.Get("input")
	if !items.IsArray() {
		return false
	}
	var turns ompTurns
	known := true
	items.ForEach(func(_, item gjson.Result) bool {
		if status := item.Get("status"); status.Exists() && status.Str != "completed" {
			known = false
			return false
		}
		switch item.Get("type").Str {
		case "", "message":
			switch item.Get("role").Str {
			case "assistant":
				turns.pending = turns.pending || ompResponseMessageReply(item)
				return true
			case "user":
			case "system", "developer":
				return true
			default:
				known = false
			}
		case "function_call", "custom_tool_call":
			turns.pending = turns.pending || strings.TrimSpace(item.Get("name").Str) != ""
			return true
		case "reasoning":
			return true
		case "compaction", "compaction_summary":
			// A real compact item starts a fresh visible suffix. Never infer
			// a turn count from the encrypted prefix or count the item itself.
			known = strings.TrimSpace(item.Get("encrypted_content").Str) != ""
			turns = ompTurns{}
			return known
		case "function_call_output", "custom_tool_call_output":
		default:
			known = false
		}
		turns.nextInput()
		return known
	})
	return known && turns.completed >= ompTurnThreshold
}

func ompTurnChannel(ch *ent.Channel) bool {
	return ch != nil && ch.Type == channel.TypeOpenaiResponses && axo.ChannelConfigFor(ch).NativeTurnRecovery
}

func (p *PersistentOutboundTransformer) ompTurnWireError(err error) *httpclient.Error {
	s := p.state
	if s == nil || s.AXOOriginalRaw == nil || s.RequestExec == nil || s.RequestExec.Format != llm.APIFormatOpenAIResponse.String() ||
		s.APIKey == nil || s.APIKey.ManagedRecipientID != nil || s.AXOHistoryError != nil || s.duduDispatched || !pipeline.IsUpstreamError(err) {
		return nil
	}
	ch := p.GetCurrentChannel()
	if ch == nil || !ompTurnChannel(ch.Channel) || ch.ID != s.RequestExec.ChannelID ||
		pipeline.IsUpstreamPolicyRejection(err) || pipeline.PreservedHTTPError(err) != nil {
		return nil
	}
	switch s.AXOOriginalRaw.Path {
	case "/v1/messages", "/anthropic/v1/messages", "/v1/chat/completions", "/v1/responses":
	default:
		return nil
	}
	raw, ok := errors.AsType[*httpclient.Error](err)
	if !ok || raw == nil || raw.Headers.Get("Retry-After") != "" {
		return nil
	}
	return raw
}

func (p *PersistentOutboundTransformer) ompTurnFailure(err error) error {
	raw := p.ompTurnWireError(err)
	if raw == nil {
		return err
	}
	decision := nativeHTTPDecision(err)
	if raw.StatusCode == http.StatusOK && !nativeTurnBlocked(err) {
		decision = p.ompStreamTurnDecision(raw)
	}
	if decision == nativeMayCompact || decision == nativeStopOnly && ompBilingualCap(providerDetail(err).Message) {
		return ompTurnLimit{err}
	}
	return err
}

// The Responses decoder preserves an SSE failure as an HTTP-200 cause. Use
// the original event name and data from this execution only. A later error
// after any possible output is not permission to restart the client's turn.
func (p *PersistentOutboundTransformer) ompStreamTurnDecision(raw *httpclient.Error) nativeTurnSignal {
	stream := p.emptyResponseStream
	if stream == nil || stream.requestExec != p.state.RequestExec || stream.nativeFinal != nil ||
		stream.terminalError == nil || len(stream.responseChunks) == 0 || shared.IsResponsesWebSocket(stream.ctx) {
		return nativeNoSignal
	}
	last := len(stream.responseChunks) - 1
	event := stream.responseChunks[last]
	if event == nil || !bytes.Equal(event.Data, raw.Body) {
		return nativeNoSignal
	}
	decision := nativeSSEDecision(event)
	if decision != nativeNoSignal {
		for _, previous := range stream.responseChunks[:last] {
			if !nativeTurnPrelude(previous) {
				return nativeNoSignal
			}
		}
	}
	return decision
}

func ompBilingualCap(message string) bool {
	message = strings.TrimSpace(message)
	prefix := nativeTurnBilingual.FindStringSubmatch(message)
	if len(prefix) != 2 {
		return false
	}
	const advice = "Codex 请输入 /compact 压缩上下文后继续，或输入 /new 新开会话；其他客户端请新建对话。"
	en, ok := strings.CutPrefix(strings.TrimSpace(message[len(prefix[0]):]), advice)
	if !ok {
		return false
	}
	match := nativeTurnAffirm.FindStringSubmatch(strings.TrimSpace(en))
	return len(match) == 2 && match[1] == prefix[1]
}

func nativeTurnLimitCount(message string) (int, bool) {
	for _, re := range []*regexp.Regexp{nativeTurnAffirm, nativeTurnNewSession, nativeTurnBilingual} {
		if groups := re.FindStringSubmatch(strings.TrimSpace(message)); len(groups) == 2 {
			count, err := strconv.Atoi(groups[1])
			if re == nativeTurnBilingual {
				if _, en, ok := strings.Cut(message, "其他客户端请新建对话。"); ok && strings.TrimSpace(en) != "" {
					other := nativeTurnAffirm.FindStringSubmatch(strings.TrimSpace(en))
					if len(other) != 2 || groups[1] != other[1] {
						return 0, false
					}
				}
			}
			return count, err == nil
		}
	}
	return 0, false
}

type nativeTurnSignal byte

const (
	nativeNoSignal nativeTurnSignal = iota
	nativeStopOnly
	nativeMayCompact
)

func nativeTurnHTTPStop(err error) bool                { return nativeHTTPDecision(err) != nativeNoSignal }
func nativeTurnHTTPError(err error) bool               { return nativeHTTPDecision(err) == nativeMayCompact }
func nativeTurnSSEStop(e *httpclient.StreamEvent) bool { return nativeSSEDecision(e) != nativeNoSignal }
func nativeTurnSSEError(e *httpclient.StreamEvent) bool {
	return nativeSSEDecision(e) == nativeMayCompact
}

func nativeTurnBlocked(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || LocalAdmissionError(err) {
		return true
	}
	blocker, found := errors.AsType[interface {
		error
		NonRetryable() bool
	}](err)
	return found && blocker.NonRetryable()
}

func nativeHTTPDecision(err error) nativeTurnSignal {
	raw, ok := errors.AsType[*httpclient.Error](err)
	if !ok || raw == nil || (raw.StatusCode != http.StatusBadRequest && raw.StatusCode != http.StatusConflict) ||
		len(raw.Body) >= httpclient.MaxErrorBodySize || nativeTurnBlocked(err) {
		return nativeNoSignal
	}
	media, _, mediaErr := mime.ParseMediaType(raw.Headers.Get("Content-Type"))
	if mediaErr != nil || !isJSONMediaType(media) {
		return nativeNoSignal
	}
	fields, ok := nativeTurnDecodeObject(raw.Body)
	if !ok || !nativeTurnKeys(fields, "error", "type", "status", "status_code", "request_id", "usage") ||
		!nativeSignalStatus(fields, raw.StatusCode, "") || !nativeSignalType(fields, false) {
		return nativeNoSignal
	}
	d := nativeDetailDecision(nativeTurnFields(fields["error"]), raw.StatusCode, false)
	if d == nativeMayCompact && raw.Headers.Get("Retry-After") != "" {
		return nativeStopOnly
	}
	return d
}

func nativeSignalType(fields map[string]json.RawMessage, flat bool) bool {
	v, exists := fields["type"]
	if !exists {
		return true
	}
	switch nativeTurnString(v) {
	case "invalid_request_error", "api_error":
		return true
	case "error":
		return flat
	default:
		return nativeLimitCode(nativeTurnString(v))
	}
}

func nativeLimitCode(code string) bool {
	switch code {
	case "session_turn_limit_exceeded", "conversation_turn_limit_exceeded", "turn_limit_exceeded", "max_turns_exceeded", "maximum_turns_exceeded":
		return true
	default:
		return false
	}
}

func nativeSignalStatus(fields map[string]json.RawMessage, wireStatus int, semantic string) bool {
	for _, key := range []string{"status_code", "status"} {
		if raw, present := fields[key]; present {
			if key == "status" && semantic != "" && nativeTurnString(raw) == semantic {
				continue
			}
			v, err := strconv.Atoi(string(raw))
			if err != nil || v != 400 && v != 409 || wireStatus != 0 && v != wireStatus {
				return false
			}
		}
	}
	return true
}

func nativeDetailDecision(fields map[string]json.RawMessage, wireStatus int, flat bool) nativeTurnSignal {
	if fields == nil || !nativeTurnKeys(fields, "type", "code", "message", "param", "status", "status_code", "request_id", "sequence_number", "event_id", "usage") ||
		!nativeSignalStatus(fields, wireStatus, "") || !nativeSignalType(fields, flat) {
		return nativeNoSignal
	}
	if !flat && fields["usage"] != nil {
		return nativeNoSignal // no documented usage location inside an error detail
	}
	if raw := fields["param"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) && nativeTurnString(raw) != "input" {
		return nativeNoSignal
	}
	hasLimitCode := false
	if raw := fields["code"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		if !nativeLimitCode(nativeTurnString(raw)) {
			return nativeNoSignal
		}
		hasLimitCode = true
	}
	message := strings.TrimSpace(nativeTurnString(fields["message"]))
	if nativeTurnAffirm.MatchString(message) || (hasLimitCode && nativeTurnAdvice.MatchString(message)) {
		return nativeMayCompact
	}
	// A confirmed limit without an unconditional invitation to compact is
	// terminal, not a generic 409 that may be sent straight back unchanged.
	if hasLimitCode || nativeLimitCode(nativeTurnString(fields["type"])) || nativeTurnNewSession.MatchString(message) || nativeTurnBilingual.MatchString(message) && strings.Contains(message, "其他客户端请新建对话。") {
		return nativeStopOnly
	}
	return nativeNoSignal
}

func nativeEventType(ev *httpclient.StreamEvent, fields map[string]json.RawMessage) string {
	name := nativeTurnString(fields["type"])
	if ev.Type != "" {
		if _, present := fields["type"]; present && name != ev.Type {
			return ""
		}
		name = ev.Type
	}
	return name
}

func nativeSSEDecision(ev *httpclient.StreamEvent) nativeTurnSignal {
	if ev == nil || len(ev.Data) >= httpclient.MaxErrorBodySize || (ev.Type != "" && ev.Type != "response.failed" && ev.Type != "error") {
		return nativeNoSignal
	}
	fields, ok := nativeTurnDecodeObject(ev.Data)
	if !ok || !nativeSignalStatus(fields, 0, "") {
		return nativeNoSignal
	}
	switch nativeEventType(ev, fields) {
	case "error":
		if detail, nested := fields["error"]; nested {
			if !nativeTurnKeys(fields, "type", "error", "sequence_number", "event_id", "status", "status_code", "request_id", "usage") {
				return nativeNoSignal
			}
			return nativeDetailDecision(nativeTurnFields(detail), 0, false)
		}
		return nativeDetailDecision(fields, 0, true)
	case "response.failed":
		if !nativeTurnKeys(fields, "type", "response", "sequence_number", "event_id", "request_id", "status_code") {
			return nativeNoSignal
		}
		r := nativeTurnFields(fields["response"])
		if !nativeSignalSnapshot(r, "failed") || !nativeSignalStatus(r, 0, "failed") {
			return nativeNoSignal
		}
		return nativeDetailDecision(nativeTurnFields(r["error"]), 0, false)
	}
	return nativeNoSignal
}

// Only known empty lifecycle metadata may precede a replay. In particular an
// empty tool-arguments delta/hosted-tool marker is NOT lifecycle metadata.
func nativeTurnPrelude(ev *httpclient.StreamEvent) bool {
	if ev == nil || len(ev.Data) >= httpclient.MaxErrorBodySize {
		return false
	}
	fields, ok := nativeTurnDecodeObject(ev.Data)
	if !ok || !nativeTurnKeys(fields, "type", "sequence_number", "response", "event_id") {
		return false
	}
	var status string
	switch nativeEventType(ev, fields) {
	case "response.created", "response.in_progress":
		status = "in_progress"
	case "response.queued":
		status = "queued"
	default:
		return false
	}
	r := nativeTurnFields(fields["response"])
	return nativeSignalSnapshot(r, status) && len(r["status_code"]) == 0 && nativeAbsentOrNull(r["error"]) && nativeAbsentOrNull(r["usage"])
}

func nativeAbsentOrNull(v json.RawMessage) bool { return len(v) == 0 || bytes.Equal(v, []byte("null")) }

func nativeSignalSnapshot(r map[string]json.RawMessage, status string) bool {
	// A Responses lifecycle snapshot echoes request settings. These fields
	// are not business output; do not inspect their prose for a turn signal.
	if !nativeTurnKeys(r, "id", "object", "created_at", "completed_at", "model", "status", "status_code", "output", "error", "incomplete_details", "usage",
		"background", "content_filters", "instructions", "max_output_tokens", "max_tool_calls", "parallel_tool_calls", "previous_response_id", "prompt_cache_key", "prompt_cache_retention", "reasoning", "safety_identifier", "service_tier", "store", "temperature", "text", "tool_choice", "tools", "top_p", "truncation", "user", "metadata") ||
		nativeTurnString(r["status"]) != status || !nativeAbsentOrNull(r["incomplete_details"]) || !nativeAbsentOrNull(r["content_filters"]) ||
		!nativeAbsentOrNull(r["previous_response_id"]) || !nativeAbsentOrNull(r["background"]) && !bytes.Equal(r["background"], []byte("false")) {
		return false
	}
	if !nativeAbsentOrNull(r["tools"]) {
		var declarations []map[string]json.RawMessage
		if json.Unmarshal(r["tools"], &declarations) != nil {
			return false
		}
		for _, tool := range declarations {
			if nativeTurnString(tool["type"]) != "function" {
				return false
			}
		}
	}
	if choice := nativeTurnFields(r["tool_choice"]); choice != nil && nativeTurnString(choice["type"]) != "function" {
		return false
	}
	if obj, set := r["object"]; set && nativeTurnString(obj) != "response" {
		return false
	}
	var output []json.RawMessage
	v, set := r["output"]
	return !set || json.Unmarshal(v, &output) == nil && output != nil && len(output) == 0
}
