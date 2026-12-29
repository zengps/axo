package geminioai

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	toolReferencePrefix = "call_axodudu_"
	toolReferenceTTL    = 30 * time.Minute
	maxToolReferences   = 512
	maxSignatureBytes   = 64 << 10
)

type toolCallerKey struct{}

type toolCaller struct {
	channelID, projectID, apiKeyID int
	session                      [sha256.Size]byte
}

// WithToolSignatureScope opts a selected GEMINI-OPENAI attempt into scoped tool replay.
// IDs must come from the authenticated caller and selected channel, not from request JSON.
func WithToolSignatureScope(ctx context.Context, channelID, projectID, apiKeyID int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	session, _ := shared.GetSessionID(ctx)
	return context.WithValue(ctx, toolCallerKey{}, toolCaller{
		channelID: channelID, projectID: projectID, apiKeyID: apiKeyID,
		session: sha256.Sum256([]byte(session)),
	})
}

// WithToolSignatureSession overrides only the continuity namespace, not the
// provider's prompt-cache/session metadata. The server supplies a stable trace.
func WithToolSignatureSession(ctx context.Context, session string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	caller := lookupToolCaller(ctx)
	caller.session = sha256.Sum256([]byte(session))
	return context.WithValue(ctx, toolCallerKey{}, caller)
}

func lookupToolCaller(ctx context.Context) toolCaller {
	if ctx == nil {
		return toolCaller{}
	}
	caller, _ := ctx.Value(toolCallerKey{}).(toolCaller)
	return caller
}

// IsToolSignatureReference recognizes IDs reserved by this adapter.
func IsToolSignatureReference(id string) bool {
	return strings.HasPrefix(id, toolReferencePrefix)
}

// Legacy handles are not decoded: they do not attest to the route or caller.
var legacyToolReference = regexp.MustCompile(`__ts[rk]?[0-9]*__`)

// HasToolSignatureReference checks only protocol ID fields, not arbitrary text.
func HasToolSignatureReference(req *llm.Request) bool {
	if req == nil {
		return false
	}
	for _, msg := range req.Messages {
		if msg.ToolCallID != nil && IsToolSignatureReference(*msg.ToolCallID) {
			return true
		}
		for _, call := range msg.ToolCalls {
			if IsToolSignatureReference(call.ID) {
				return true
			}
		}
	}
	return false
}

func isUntrustedToolReference(id string) bool {
	return IsToolSignatureReference(id) || legacyToolReference.MatchString(id)
}

type toolSignatureScope struct {
	caller       toolCaller
	endpoint     string
	model        string
	clientFormat llm.APIFormat
	credential   [sha256.Size]byte
}

type toolAttempt struct {
	scope   toolSignatureScope
	history [sha256.Size]byte
}

type toolReference struct {
	providerID string
	signature string
	function [sha256.Size]byte
}

type cachedToolReference struct {
	toolReference
	scope toolSignatureScope
	expires time.Time
}

// The selected channel's transformer owns this bounded, in-memory store. No client
// message text, tool results or API keys are stored. Rebuilds and restarts expire IDs.
type toolReferenceStore struct {
	mu   sync.Mutex
	refs map[string]cachedToolReference
	// FIFO bounds storage without a background cleanup goroutine.
	ring []string
	next int
}

func (s *toolReferenceStore) putLocked(id string, scope toolSignatureScope, ref toolReference) {
	if s.refs == nil {
		s.refs = make(map[string]cachedToolReference)
		s.ring = make([]string, maxToolReferences)
	}
	delete(s.refs, s.ring[s.next])
	s.ring[s.next] = id
	s.next = (s.next + 1) % len(s.ring)
	s.refs[id] = cachedToolReference{ref, scope, time.Now().Add(toolReferenceTTL)}
}

func (s *toolReferenceStore) get(id string, scope toolSignatureScope) (toolReference, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.refs[id]
	if !ok {
		return toolReference{}, false
	}
	if !time.Now().Before(entry.expires) {
		delete(s.refs, id)
		return toolReference{}, false
	}
	if entry.scope != scope {
		return toolReference{}, false
	}
	return entry.toolReference, true
}

// A native echo remains untouched unless we know it came from another scope,
// or from a different tool call. Opaque values alone do not prove origin.
func (s *toolReferenceStore) allowsNativeSignature(call *openai.ToolCall, signature string, scope toolSignatureScope) bool {
	function := toolFunctionHash(call.Function.Name, call.Function.Arguments)
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	seen := false
	for _, entry := range s.refs {
		if entry.signature != signature || !now.Before(entry.expires) {
			continue
		}
		if entry.scope == scope && entry.providerID == call.ID &&
			entry.function == function {
			return true
		}
		seen = true
	}
	return !seen
}

// ToolSignatureHistoryError is a local history error. It is deliberately
// terminal so pipeline retries cannot send unverified tool history upstream.
type ToolSignatureHistoryError struct{}

func (*ToolSignatureHistoryError) Error() string {
	return "Gemini OpenAI tool history cannot be replayed on this route; start a fresh tool turn"
}

func (*ToolSignatureHistoryError) Unwrap() error { return transformer.ErrInvalidRequest }

func (*ToolSignatureHistoryError) NonRetryable() bool { return true }

// ErrToolSignatureHistory reports an unavailable or untrusted tool history reference.
var ErrToolSignatureHistory error = &ToolSignatureHistoryError{}

func selectedToolSignatureScope(ctx context.Context, model, credential string) (toolSignatureScope, bool) {
	caller := lookupToolCaller(ctx)
	if caller.channelID <= 0 || caller.projectID <= 0 || caller.apiKeyID <= 0 || model == "" || credential == "" {
		return toolSignatureScope{}, false
	}
	return toolSignatureScope{
		caller:     caller,
		model:      model,
		credential: sha256.Sum256([]byte(credential)),
	}, true
}

func (t *OutboundTransformer) restoreToolSignatures(req *openai.Request, scope toolSignatureScope) error {
	var restored map[string]string
	var outstanding map[string]bool
	for i := range req.Messages {
		msg := &req.Messages[i]
		for j := range msg.ToolCalls {
			call := &msg.ToolCalls[j]
			if !IsToolSignatureReference(call.ID) {
				if legacyToolReference.MatchString(call.ID) {
					return ErrToolSignatureHistory
				}
				if extra := call.ExtraContent; extra != nil && extra.Google != nil {
					sig := extra.Google.ThoughtSignature
					if sig != "" && (!usableThoughtSignature(sig) || !t.toolRefs.allowsNativeSignature(call, sig, scope)) {
						return ErrToolSignatureHistory
					}
				}
				continue
			}
			ref, ok := t.toolRefs.get(call.ID, scope)
			if !ok || msg.Role != "assistant" || call.Type != "function" ||
				ref.function != toolFunctionHash(call.Function.Name, call.Function.Arguments) {
				return ErrToolSignatureHistory
			}
			// An extension-preserving client may echo the raw field, but only a
			// response issued in this exact scope can vouch for the value.
			if call.ExtraContent != nil && call.ExtraContent.Google != nil &&
				call.ExtraContent.Google.ThoughtSignature != ref.signature {
				return ErrToolSignatureHistory
			}
			if restored == nil {
				restored = make(map[string]string)
				outstanding = make(map[string]bool)
			}
			if _, duplicate := restored[call.ID]; duplicate || outstanding[ref.providerID] {
				return ErrToolSignatureHistory
			}
			restored[call.ID] = ref.providerID
			outstanding[ref.providerID] = true
			call.ID = ref.providerID
			if ref.signature != "" {
				ensureGoogleThoughtSignatureExtraContent(call).ThoughtSignature = ref.signature
			}
		}
		if msg.ToolCallID != nil {
			id := *msg.ToolCallID
			if !isUntrustedToolReference(id) {
				if outstanding[id] {
					return ErrToolSignatureHistory
				}
				continue
			}
			original := restored[id]
			if msg.Role != "tool" || original == "" || !outstanding[original] {
				return ErrToolSignatureHistory
			}
			restored[id] = "" // A result consumes this reference within this request only.
			delete(outstanding, original)
			msg.ToolCallID = &original
		}
	}
	return nil
}

func toolFunctionHash(name, arguments string) [sha256.Size]byte {
	// Clients may parse and reserialize arguments. Compare the decoded JSON
	// without changing the actual argument string that goes to the station.
	decoder := json.NewDecoder(strings.NewReader(arguments))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) == nil && decoder.Decode(new(any)) == io.EOF {
		if encoded, err := json.Marshal(value); err == nil {
			arguments = string(encoded)
		}
	}
	return sha256.Sum256([]byte(name + "\x00" + arguments))
}

// A stateless client has no independent session ID. Bind its opaque tool
// references to the opening user message without retaining that message.
func bindToolConversation(scope *toolSignatureScope, messages []llm.Message) error {
	if scope.caller.session != sha256.Sum256(nil) {
		return nil
	}
	for _, msg := range messages {
		if msg.Role == "user" {
			h := sha256.New()
			if err := json.NewEncoder(h).Encode(msg.Content); err != nil {
				return ErrToolSignatureHistory
			}
			scope.caller.session = [sha256.Size]byte(h.Sum(nil))
			break
		}
	}
	return nil
}

func hasToolTraffic(req *llm.Request) bool {
	if req == nil {
		return false
	}
	for _, tool := range req.Tools {
		if tool.Type == llm.ToolTypeFunction {
			return true
		}
	}
	for _, msg := range req.Messages {
		if len(msg.ToolCalls) != 0 || msg.Role == "tool" || msg.ToolCallID != nil {
			return true
		}
	}
	return false
}

const toolAttemptMetadata = "axo_dudu_gemini_openai_tool_attempt"

func attemptFor(req *httpclient.Request) *toolAttempt {
	if req == nil {
		return nil
	}
	attempt, _ := req.TransformerMetadata[toolAttemptMetadata].(*toolAttempt)
	return attempt
}

// AllowPassThroughBody prevents raw Chat history from overwriting verified tool calls.
func (t *OutboundTransformer) AllowPassThroughBody(_ context.Context, _ *llm.Request, req *httpclient.Request) bool {
	return attemptFor(req) == nil
}

// ValidateToolSignatureTransport checks the actual wire request after AXO's raw
// body/header overrides. Ordinary and text-only requests incur no JSON parsing.
func (t *OutboundTransformer) ValidateToolSignatureTransport(req *httpclient.Request) error {
	attempt := attemptFor(req)
	if attempt == nil {
		return nil
	}
	credential, ok := toolRequestCredential(req)
	if !ok || req.URL != attempt.scope.endpoint || len(req.Query) != 0 || credential != attempt.scope.credential {
		return ErrToolSignatureHistory
	}
	var outgoing openai.Request
	if json.Unmarshal(req.Body, &outgoing) != nil || outgoing.Model != attempt.scope.model ||
		toolHistoryHash(&outgoing) != attempt.history {
		return ErrToolSignatureHistory
	}
	return nil
}

func toolRequestCredential(req *httpclient.Request) ([sha256.Size]byte, bool) {
	if req.Headers.Get("X-Goog-Api-Key") != "" || req.Headers.Get("X-Api-Key") != "" {
		return [sha256.Size]byte{}, false
	}
	if req.Auth != nil {
		return sha256.Sum256([]byte(req.Auth.APIKey)), req.Auth.Type == httpclient.AuthTypeBearer && req.Auth.APIKey != ""
	}
	values := req.Headers.Values("Authorization")
	if len(values) != 1 {
		return [sha256.Size]byte{}, false
	}
	key, bearer := strings.CutPrefix(values[0], "Bearer ")
	return sha256.Sum256([]byte(key)), bearer && key != ""
}

func toolHistoryHash(req *openai.Request) [sha256.Size]byte {
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, msg := range req.Messages {
		if len(msg.ToolCalls) == 0 && msg.Role != "tool" && msg.ToolCallID == nil {
			continue
		}
		// No text/arguments/results are retained beyond this request.
		_ = encoder.Encode(msg.Role)
		for _, call := range msg.ToolCalls {
			_ = encoder.Encode(call)
		}
		_ = encoder.Encode(msg.ToolCallID)
		if msg.Role == "tool" {
			_ = encoder.Encode(msg.Content)
		}
	}
	return [sha256.Size]byte(hash.Sum(nil))
}

func (t *OutboundTransformer) TransformResponse(ctx context.Context, raw *httpclient.Response) (*llm.Response, error) {
	if t == nil || t.Outbound == nil {
		return nil, invalidUpstreamToolCall()
	}
	resp, err := t.Outbound.TransformResponse(ctx, raw)
	if err != nil || resp == nil || raw == nil {
		return resp, err
	}
	attempt := attemptFor(raw.Request)
	if attempt == nil {
		return resp, nil
	}
	if attempt.scope.clientFormat != llm.APIFormatOpenAIChatCompletion {
		if err := prepareToolResponseForClient(resp, attempt.scope.clientFormat); err != nil {
			return nil, err
		}
	}
	var complete []*pendingToolCall
	for i := range resp.Choices {
		msg := resp.Choices[i].Message
		if msg == nil {
			continue
		}
		for j := range msg.ToolCalls {
			call := &msg.ToolCalls[j]
			if len(complete) >= maxToolReferences {
				return nil, invalidUpstreamToolCall()
			}
			ref := &pendingToolCall{}
			if err := ref.add(call); err != nil {
				return nil, err
			}
			if finish := resp.Choices[i].FinishReason; finish != nil && !successfulToolFinish(*finish) {
				return nil, invalidUpstreamToolCall()
			}
			complete = append(complete, ref)
		}
	}
	if err := t.toolRefs.publish(ctx, attempt.scope, complete); err != nil {
		return nil, err
	}
	return resp, nil
}

func (t *OutboundTransformer) TransformStream(ctx context.Context, req *httpclient.Request, input streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
	if t == nil || t.Outbound == nil || input == nil {
		return nil, invalidUpstreamToolCall()
	}
	attempt := attemptFor(req)
	if attempt != nil {
		input = streams.NoNil(input)
	}
	stream, err := t.Outbound.TransformStream(ctx, req, input)
	if err != nil || stream == nil || attempt == nil {
		return stream, err
	}
	// Preserve Chat deltas. Native encoders close tool blocks in order, so
	// buffer their tool fragments while passing text/usage through normally.
	native := attempt.scope.clientFormat != llm.APIFormatOpenAIChatCompletion
	var pending map[[2]int]*pendingToolCall
	var last *llm.Response
	var complete []*pendingToolCall
	terminated := false
	remainingArgs := 4 << 20
	converted := streams.NoNil(streams.MapErr(streams.AppendStream(stream, (*llm.Response)(nil)), func(chunk *llm.Response) (*llm.Response, error) {
		if chunk == nil || chunk.Object == "[DONE]" {
			if terminated {
				return nil, nil
			}
			terminated = true
			if len(pending) != 0 {
				if chunk == nil {
					return nil, invalidUpstreamToolCall()
				}
				complete = make([]*pendingToolCall, 0, len(pending))
				for _, ref := range pending {
					if !successfulToolFinish(ref.finishReason) {
						return nil, invalidUpstreamToolCall()
					}
					complete = append(complete, ref)
				}
				if err := validateCompleteToolCalls(complete); err != nil {
					return nil, err
				}
			}
			if native && len(pending) != 0 {
				return completedToolChunk(last, pending), nil
			}
			return chunk, nil
		}
		if terminated {
			return nil, nil
		}
		last = chunk
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if native {
			if err := prepareToolResponseForClient(chunk, attempt.scope.clientFormat); err != nil {
				return nil, err
			}
		}
		for i := range chunk.Choices {
			choice := &chunk.Choices[i]
			if choice.Delta != nil {
				for j := range choice.Delta.ToolCalls {
					call := &choice.Delta.ToolCalls[j]
					if len(call.Function.Arguments) > remainingArgs {
						return nil, invalidUpstreamToolCall()
					}
					remainingArgs -= len(call.Function.Arguments)
					slot := [2]int{choice.Index, call.Index}
					if pending == nil {
						pending = make(map[[2]int]*pendingToolCall)
					}
					ref := pending[slot]
					if ref == nil {
						if len(pending) >= maxToolReferences {
							return nil, invalidUpstreamToolCall()
						}
						ref = &pendingToolCall{}
						pending[slot] = ref
					}
					if err := ref.add(call); err != nil {
						return nil, err
					}
				}
				if native {
					choice.Delta.ToolCalls = nil
				}
			}
			if choice.FinishReason != nil {
				for slot, ref := range pending {
					if slot[0] == choice.Index {
						ref.finishReason = *choice.FinishReason
					}
				}
				if native && len(pending) != 0 {
					choice.FinishReason = nil
				}
			}
		}
		return chunk, nil
	}))
	return &toolCommitStream{Stream: converted, commit: func() error {
		return t.toolRefs.publish(ctx, attempt.scope, complete)
	}, discard: func() {
		if ctx != nil && ctx.Err() != nil {
			t.toolRefs.mu.Lock()
			defer t.toolRefs.mu.Unlock()
			for _, call := range complete {
				delete(t.toolRefs.refs, call.id)
			}
		}
	}}, nil
}

type pendingToolCall struct {
	id, providerID, signature, name string
	args strings.Builder
	finishReason string
}

func (p *pendingToolCall) add(call *llm.ToolCall) error {
	if call.Type != "" && call.Type != "function" {
		return invalidUpstreamToolCall()
	}
	if call.ID != "" {
		if p.providerID == "" {
			if len(call.ID) > 512 || isUntrustedToolReference(call.ID) {
				return invalidUpstreamToolCall()
			}
			p.providerID = call.ID
			p.id = toolReferencePrefix + rand.Text()
		} else if p.providerID != call.ID {
			return invalidUpstreamToolCall()
		}
		call.ID = p.id
	}
	if call.Function.Name != "" {
		if p.name != "" && p.name != call.Function.Name {
			return invalidUpstreamToolCall()
		}
		p.name = call.Function.Name
	}
	p.args.WriteString(call.Function.Arguments)
	if sig, _ := call.TransformerMetadata[openai.TransformerMetadataKeyGoogleThoughtSignature].(string); sig != "" {
		if !usableThoughtSignature(sig) || (p.signature != "" && sig != p.signature) {
			return invalidUpstreamToolCall()
		}
		p.signature = sig
	}
	return nil
}

func successfulToolFinish(reason string) bool {
	return reason == "tool_calls" || reason == "stop"
}

func validateCompleteToolCalls(calls []*pendingToolCall) error {
	for _, call := range calls {
		if call.id == "" || call.name == "" || !json.Valid([]byte(call.args.String())) {
			return invalidUpstreamToolCall()
		}
	}
	return nil
}

func (s *toolReferenceStore) publish(ctx context.Context, scope toolSignatureScope, calls []*pendingToolCall) error {
	if len(calls) == 0 {
		return nil
	}
	if err := validateCompleteToolCalls(calls); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	for _, call := range calls {
		s.putLocked(call.id, scope, toolReference{call.providerID, call.signature, toolFunctionHash(call.name, call.args.String())})
	}
	return nil
}

// A consumer that closes early never commits the staged stream references.
type toolCommitStream struct {
	streams.Stream[*llm.Response]
	mu        sync.Mutex
	commit    func() error
	discard   func()
	published bool
	err       error
}

func (s *toolCommitStream) Next() bool {
	if s.Stream.Next() {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commit != nil {
		if s.Stream.Err() == nil {
			s.err = s.commit()
			s.published = s.err == nil
		}
		s.commit = nil
	}
	return false
}

func (s *toolCommitStream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	return s.Stream.Err()
}

func (s *toolCommitStream) Close() error {
	s.mu.Lock()
	s.commit = nil
	if s.published && s.discard != nil {
		s.discard()
		s.discard = nil
	}
	s.mu.Unlock()
	return s.Stream.Close()
}

func invalidUpstreamToolCall() error {
	return &llm.ResponseError{
		StatusCode: http.StatusBadGateway,
		Detail:     llm.ErrorDetail{Type: "api_error", Message: "Gemini OpenAI returned incomplete or invalid tool call data"},
		Cause:      ErrToolSignatureHistory,
	}
}

func usableThoughtSignature(signature string) bool {
	// A trusted upstream field is provenance; protobuf heuristics alone cannot
	// identify all Google signatures. Exclude known foreign/bypass shapes even
	// if a misconfigured upstream places them in the Google field.
	if len(signature) > maxSignatureBytes || strings.ContainsAny(signature, "\r\n") || strings.HasPrefix(signature, "gAAA") {
		return false
	}
	encoding := base64.RawStdEncoding.Strict()
	if strings.HasSuffix(signature, "=") {
		encoding = base64.StdEncoding.Strict()
	}
	decoded, err := encoding.DecodeString(signature)
	return err == nil && len(decoded) != 0 &&
		!bytes.Equal(decoded, []byte("skip_thought_signature_validator")) &&
		!bytes.Equal(decoded, []byte("context_engineering_is_the_way_to_go")) &&
		!bytes.Contains(bytes.ToLower(decoded), []byte("claude")) &&
		!bytes.Contains(bytes.ToLower(decoded), []byte("anthropic"))
}

func completedToolChunk(last *llm.Response, pending map[[2]int]*pendingToolCall) *llm.Response {
	indexes := make([]int, 0, len(pending))
	for slot := range pending {
		indexes = append(indexes, slot[1])
	}
	sort.Ints(indexes)
	msg := &llm.Message{Role: "assistant", ToolCalls: make([]llm.ToolCall, 0, len(indexes))}
	finish := "tool_calls"
	for _, index := range indexes {
		ref := pending[[2]int{0, index}]
		if ref.finishReason != "" {
			finish = ref.finishReason
		}
		msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
			ID:       ref.id,
			Type:     "function",
			Index:    index,
			Function: llm.FunctionCall{Name: ref.name, Arguments: ref.args.String()},
		})
	}
	return &llm.Response{
		ID: last.ID, Model: last.Model, Object: "chat.completion.chunk", Created: last.Created,
		Choices: []llm.Choice{{Delta: msg, FinishReason: &finish}},
	}
}

func prepareToolResponseForClient(resp *llm.Response, format llm.APIFormat) error {
	for _, choice := range resp.Choices {
		if choice.Index != 0 {
			return fmt.Errorf("%w: this native client format cannot replay multiple Chat choices", ErrToolSignatureHistory)
		}
		for _, msg := range []*llm.Message{choice.Message, choice.Delta} {
			if msg == nil {
				continue
			}
			// A Google tool signature is not an Anthropic signature or OpenAI
			// encrypted reasoning item. The Chat decoder duplicates it here.
			msg.ReasoningSignature = nil
			if format == llm.APIFormatAnthropicMessage &&
				(msg.ReasoningContent != nil && *msg.ReasoningContent != "" || msg.Reasoning != nil && *msg.Reasoning != "") {
				return fmt.Errorf("%w: a Google reasoning summary cannot be emitted as an Anthropic signed thinking block", ErrToolSignatureHistory)
			}
		}
	}
	return nil
}
