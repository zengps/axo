package pipeline

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/internal/pkg/xjson"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

type firstEventTimeoutGuard struct {
	timer    *time.Timer
	cancel   context.CancelFunc
	stopOnce sync.Once
	state    atomic.Uint32
}

const (
	firstEventPending uint32 = iota
	firstEventCompleted
	firstEventTimedOut
)

const (
	maxPreReadEvents           = 3
	maxPreCommitBufferedEvents = 1024
	maxPreCommitBufferedBytes  = 8 * 1024 * 1024
)

func newFirstEventTimeoutGuard(ctx context.Context, timeout time.Duration) (context.Context, *firstEventTimeoutGuard) {
	if timeout <= 0 {
		return ctx, nil
	}

	streamCtx, cancel := context.WithCancel(ctx)
	guard := &firstEventTimeoutGuard{
		cancel: cancel,
	}
	guard.timer = time.AfterFunc(timeout, func() {
		if guard.state.CompareAndSwap(firstEventPending, firstEventTimedOut) {
			cancel()
		}
	})

	return streamCtx, guard
}

func (g *firstEventTimeoutGuard) timedOut() bool {
	return g != nil && g.state.Load() == firstEventTimedOut
}

func (g *firstEventTimeoutGuard) stop() {
	if g == nil {
		return
	}

	g.stopOnce.Do(func() {
		g.timer.Stop()
	})
}

func (g *firstEventTimeoutGuard) cancelStream() {
	if g == nil {
		return
	}

	g.cancel()
}

func (g *firstEventTimeoutGuard) completeFirstEventPhase() {
	if g == nil {
		return
	}

	g.state.CompareAndSwap(firstEventPending, firstEventCompleted)
	g.stop()
}

func (g *firstEventTimeoutGuard) acceptFirstEvent() bool {
	if g == nil {
		return true
	}

	// If the timeout already canceled the stream, keep that state so callers
	// can retry instead of returning a partially usable stream.
	if g.state.CompareAndSwap(firstEventPending, firstEventCompleted) {
		g.stop()

		return true
	}

	return g.state.Load() == firstEventCompleted
}

func (g *firstEventTimeoutGuard) finishBeforeFirstEvent(err error) error {
	if g == nil {
		return err
	}

	g.completeFirstEventPhase()
	g.cancelStream()
	if g.timedOut() {
		return ErrStreamFirstEventTimeout
	}

	return err
}

type cancelOnCloseStream struct {
	stream streams.Stream[*httpclient.StreamEvent]
	cancel context.CancelFunc
	once   sync.Once
}

func (s *cancelOnCloseStream) Next() bool {
	return s.stream.Next()
}

func (s *cancelOnCloseStream) Current() *httpclient.StreamEvent {
	return s.stream.Current()
}

func (s *cancelOnCloseStream) Err() error {
	return s.stream.Err()
}

func (s *cancelOnCloseStream) Close() error {
	err := s.stream.Close()
	s.once.Do(s.cancel)

	return err
}

// hasFinishReason checks if an llm.Response event contains a finish reason.
func hasFinishReason(resp *llm.Response) bool {
	if resp == nil {
		return false
	}

	for _, choice := range resp.Choices {
		if choice.FinishReason != nil {
			return true
		}
	}

	return false
}

func isTerminalLlmStreamEvent(resp *llm.Response) bool {
	return resp == llm.DoneResponse || (resp != nil && resp.Object == "[DONE]") || hasFinishReason(resp)
}

func (p *pipeline) hasStreamRetryBudget() bool {
	return p.interceptErrors || p.maxSameChannelRetries > 0 || p.maxChannelRetries > 0
}

func shouldWrapPreReadStreamError(err error) bool {
	return !errors.Is(err, ErrStreamFirstEventTimeout) &&
		!errors.Is(err, ErrEmptyResponse) &&
		!errors.Is(err, context.Canceled) &&
		!httpclient.IsContextDeadline(err)
}

// Mark provider failures before local LLM/presentation middlewares run; their
// own lazy errors must not be mistaken for upstream failures to hide. Next has
// one consumer; Err reads only the published latch, including during a raw
// pass-through drain, and never peeks at an unconsumed or concurrently read source.
type upstreamLlmStream struct {
	streams.Stream[*llm.Response]
	failure         atomic.Pointer[observedStreamFailure]
	current         *llm.Response
	requireTerminal bool
	terminal        bool
	finished        bool
}

type observedStreamFailure struct {
	err error
}

func (s *upstreamLlmStream) Next() bool {
	if s.finished {
		return false
	}
	if !s.Stream.Next() {
		s.finished = true
		err := s.Stream.Err()
		if err == nil && s.requireTerminal && !s.terminal {
			err = llm.ErrStreamIncomplete
		}
		s.recordFailure(err)
		return false
	}
	s.current = s.Stream.Current()
	if s.current != nil && s.current.Error != nil {
		s.finished = true
		s.recordFailure(s.current.Error)
		return false
	}
	if isTerminalLlmStreamEvent(s.current) {
		s.terminal = true
	}
	return true
}

func (s *upstreamLlmStream) Current() *llm.Response { return s.current }

func (s *upstreamLlmStream) Err() error {
	if failure := s.failure.Load(); failure != nil {
		return failure.err
	}
	return nil
}

func (s *upstreamLlmStream) recordFailure(err error) {
	if err == nil {
		return
	}
	if shouldWrapPreReadStreamError(err) {
		err = WrapUpstreamError(err)
	}
	s.failure.Store(&observedStreamFailure{err: err})
}

// A formatter may consume the provider failure and then fail while serializing
// it. Keep the already-decoded upstream cause and suppress any synthetic frame.
type providerFailureStream[T any] struct {
	streams.Stream[T]
	provider *upstreamLlmStream
}

func (s *providerFailureStream[T]) Next() bool {
	next := s.Stream.Next()
	return next && !IsUpstreamError(s.provider.Err())
}

func (s *providerFailureStream[T]) Err() error {
	if err := s.provider.Err(); IsUpstreamError(err) {
		return err
	}
	return s.Stream.Err()
}

// HasGeminiStreamContent is the non-tool part of the Gemini stream encoder's
// emission rule. A standalone signature is retained for a later part, not sent.
func HasGeminiStreamContent(msg *llm.Message) bool {
	if msg == nil {
		return false
	}
	if msg.Refusal != "" || (msg.ReasoningContent != nil && *msg.ReasoningContent != "") ||
		(msg.Content.Content != nil && *msg.Content.Content != "") {
		return true
	}
	for _, part := range msg.Content.MultipleContent {
		switch part.Type {
		case "text":
			if part.Text != nil && *part.Text != "" {
				return true
			}
		case "image_url":
			if part.ImageURL != nil && part.ImageURL.URL != "" {
				return true
			}
		case "video_url":
			if part.VideoURL != nil && part.VideoURL.URL != "" {
				return true
			}
		case "document":
			if part.Document != nil && part.Document.URL != "" {
				return true
			}
		}
	}
	return false
}

type geminiToolCall struct {
	call    llm.ToolCall
	parts   []string
	depth   int
	quoted  bool
	escaped bool
	closed  bool
}

// Retain only references to the fragments. Even a stream of nested objects or
// quoted braces must not cause repeated joins of a growing argument prefix.
// This tracks framing only; the JSON validator below decides validity.
func (c *geminiToolCall) appendArgs(part string) {
	c.parts = append(c.parts, part)
	if c.depth < 0 || c.closed {
		return
	}
	for i := range len(part) {
		b := part[i]
		switch {
		case c.escaped:
			c.escaped = false
		case c.quoted && b == '\\':
			c.escaped = true
		case b == '"':
			c.quoted = !c.quoted
		case !c.quoted && b == '{':
			c.depth++
		case !c.quoted && b == '}':
			c.depth--
			if c.depth == 0 {
				c.closed = true
				return
			}
		}
	}
}

func (c *geminiToolCall) complete(flush bool) bool {
	if c.call.Function.Name == "" || (!flush && !c.closed) {
		return false
	}
	c.closed = false
	args := strings.Join(c.parts, "")
	if !strings.HasPrefix(strings.TrimSpace(args), "{") || !gjson.Valid(args) {
		if !flush {
			// A closed but invalid object cannot be completed by another
			// fragment. Leave only the explicit terminal repair path open.
			c.depth = -1
			return false
		}
		// Preserve the encoder's terminal no-arg and JSON repair behavior.
		if strings.TrimSpace(args) == "" {
			args = "{}"
		} else {
			args = string(xjson.SafeJSONRawMessage(args))
		}
	}
	c.call.Function.Arguments = args
	return true
}

// GeminiStreamTools is per attempt. Pre-read and Gemini's encoder consume the
// same choices in order, so the encoder can reuse the first assembled tool(s)
// and all still-pending calls without joining or validating their arguments twice.
type GeminiStreamTools struct {
	pending map[int]map[int]*geminiToolCall
	preRead int
	first   []llm.ToolCall
}

type geminiToolsKey struct{}

// GeminiStreamToolsFromContext also supports calling the encoder directly.
func GeminiStreamToolsFromContext(ctx context.Context) *GeminiStreamTools {
	if tools, ok := ctx.Value(geminiToolsKey{}).(*GeminiStreamTools); ok {
		return tools
	}
	return &GeminiStreamTools{}
}

func (s *GeminiStreamTools) ready(event *llm.Response) bool {
	if event == nil || event.Object == "[DONE]" {
		return false
	}
	for _, choice := range event.Choices {
		msg := choice.Delta
		if msg == nil {
			msg = choice.Message
		}
		if HasGeminiStreamContent(msg) || (choice.FinishReason != nil && *choice.FinishReason == "content_filter") {
			return true
		}
		s.preRead++
		s.first = s.merge(choice)
		if len(s.first) > 0 {
			return true
		}
	}
	return false
}

// Collect returns the tools delivered by this choice. On replay, every choice
// before the last pre-read one necessarily had no deliverable tools.
func (s *GeminiStreamTools) Collect(choice llm.Choice) []llm.ToolCall {
	if s.preRead == 0 {
		return s.merge(choice)
	}
	s.preRead--
	if s.preRead != 0 {
		return nil
	}
	first := s.first
	s.first = nil
	return first
}

func (s *GeminiStreamTools) merge(choice llm.Choice) []llm.ToolCall {
	msg := choice.Delta
	if msg == nil {
		msg = choice.Message
	}
	flush := choice.FinishReason != nil && *choice.FinishReason == "tool_calls"
	pending := s.pending[choice.Index]
	if msg != nil && len(msg.ToolCalls) > 0 {
		if pending == nil {
			if s.pending == nil {
				s.pending = make(map[int]map[int]*geminiToolCall)
			}
			pending = make(map[int]*geminiToolCall)
			s.pending[choice.Index] = pending
		}
		for _, tc := range msg.ToolCalls {
			c := pending[tc.Index]
			if c == nil {
				c = &geminiToolCall{call: llm.ToolCall{Index: tc.Index}}
				pending[tc.Index] = c
			}
			if tc.ID != "" {
				c.call.ID = tc.ID
			}
			if tc.Type != "" {
				c.call.Type = tc.Type
			}
			if tc.Function.Name != "" {
				c.call.Function.Name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				c.appendArgs(tc.Function.Arguments)
			}
			if tc.TransformerMetadata != nil {
				if c.call.TransformerMetadata == nil {
					c.call.TransformerMetadata = make(map[string]any)
				}
				maps.Copy(c.call.TransformerMetadata, tc.TransformerMetadata)
			}
		}
	} else if !flush {
		return nil
	}
	var completed []llm.ToolCall
	for idx, call := range pending {
		if call.complete(flush) {
			completed = append(completed, call.call)
			delete(pending, idx)
		}
	}
	slices.SortFunc(completed, func(a, b llm.ToolCall) int { return cmp.Compare(a.Index, b.Index) })
	return completed
}

// Match json.Marshal's string escaping without materializing a second copy of
// a potentially large tool argument just to charge the private buffer budget.
func quotedJSONBytes(s string) int {
	n := len(s)
	for _, r := range s {
		switch r {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			n++
		case '<', '>', '&':
			n += 5
		case '\u2028', '\u2029':
			n += 3
		default:
			if r < 0x20 {
				n += 5
			}
		}
	}
	return n
}

func preCommitEventSize(event *llm.Response) (int, error) {
	var payload int
	if event != nil {
		var frame *llm.Response
		for i, choice := range event.Choices {
			msg := choice.Delta
			if msg == nil {
				msg = choice.Message
			}
			if msg == nil || len(msg.ToolCalls) == 0 {
				continue
			}
			if frame == nil {
				frame = new(*event)
				frame.Choices = slices.Clone(event.Choices)
			}
			m := *msg
			m.ToolCalls = slices.Clone(msg.ToolCalls)
			for j := range m.ToolCalls {
				args := &m.ToolCalls[j].Function.Arguments
				payload += quotedJSONBytes(*args)
				*args = ""
			}
			if choice.Delta != nil {
				frame.Choices[i].Delta = &m
			} else {
				frame.Choices[i].Message = &m
			}
		}
		if frame != nil {
			event = frame
		}
	}
	metadata, err := json.Marshal(event)
	return len(metadata) + payload, err
}

// preReadLlmStream reads the initial LLM stream events so the pipeline can
// enforce first-event timeout, detect empty responses, and keep retryable stream
// failures inside the pipeline until the first meaningful response content.
// If the stream contains content, it returns a new stream with the pre-read events prepended.
// If the stream is empty (finish reason reached without content), it returns ErrEmptyResponse.
func (p *pipeline) preReadLlmStream(
	ctx context.Context,
	llmStream streams.Stream[*llm.Response],
	firstEventGuard *firstEventTimeoutGuard,
) (streams.Stream[*llm.Response], error) {
	preReadUntilContent := p.hasStreamRetryBudget()
	filter, _ := p.Inbound.(transformer.StreamEventFilter)
	hasContent := HasResponseContent
	if tools, ok := ctx.Value(geminiToolsKey{}).(*GeminiStreamTools); ok {
		hasContent = tools.ready
	}
	probeLimit := maxPreReadEvents

	var buffered []*llm.Response
	bufferedBytes := 0

	for i := 0; ; i++ {
		hasNext, err := p.nextLlmStreamEvent(ctx, llmStream, i == 0, firstEventGuard)
		if err != nil {
			llmStream.Close()

			return nil, err
		}
		if !hasNext {
			break
		}

		event := llmStream.Current()
		// A normalized provider failure can be a stream item rather than the
		// iterator's Err(). Never commit its accompanying metadata or delta.
		if event != nil && event.Error != nil {
			llmStream.Close()
			return nil, event.Error
		}
		if hasContent(event) && (filter == nil || !filter.SuppressStreamEvent(event)) {
			// Meaningful output commits the attempt immediately. Do not apply the
			// private metadata budget to legitimate large media/audio payloads.
			buffered = append(buffered, event)

			return streams.PrependStream(llmStream, buffered...), nil
		}
		if preReadUntilContent {
			eventBytes, err := preCommitEventSize(event)
			if err != nil || eventBytes > maxPreCommitBufferedBytes-bufferedBytes {
				llmStream.Close()

				return nil, ErrPreCommitBufferExceeded
			}
			bufferedBytes += eventBytes
		}
		buffered = append(buffered, event)
		if preReadUntilContent && len(buffered) > maxPreCommitBufferedEvents {
			llmStream.Close()

			return nil, ErrPreCommitBufferExceeded
		}

		if !preReadUntilContent && !p.emptyResponseDetection {
			return streams.PrependStream(llmStream, buffered...), nil
		}

		// Recognize both the shared sentinel pointer (llm.DoneResponse) and a
		// freshly-constructed "[DONE]" terminator: outbound transformers that emit
		// terminal events as new *llm.Response (e.g. OpenAI TTS binary streams) must
		// still trigger empty-response handling when no audio chunks were produced.
		if isTerminalLlmStreamEvent(event) {
			if !p.emptyResponseDetection {
				return streams.PrependStream(llmStream, buffered...), nil
			}

			// Reached end without content — empty response
			slog.WarnContext(ctx, "empty response detected",
				slog.Int("events_read", len(buffered)),
			)

			if rejector, ok := p.Outbound.(EmptyResponseRejector); ok {
				rejector.RejectEmptyResponse()
			}
			llmStream.Close()

			return nil, ErrEmptyResponse
		}

		// Once retry is enabled, metadata must remain private to this attempt
		// until meaningful content commits it, a terminal event completes it, or
		// the stream fails. Flushing merely because an event-count probe limit was
		// reached leaks a failed attempt and makes a still-safe retry impossible.
		if !preReadUntilContent && len(buffered) >= probeLimit {
			break
		}
	}

	if err := llmStream.Err(); err != nil {
		llmStream.Close()

		return nil, err
	}

	if preReadUntilContent {
		llmStream.Close()

		return nil, WrapUpstreamError(llm.ErrStreamIncomplete)
	}

	// Didn't find content or finish in the bounded empty-response probe - treat
	// as non-empty and let the handler consume the stream.
	if len(buffered) > 0 {
		return streams.PrependStream(llmStream, buffered...), nil
	}

	return llmStream, nil
}

func (p *pipeline) nextLlmStreamEvent(
	ctx context.Context,
	llmStream streams.Stream[*llm.Response],
	firstEvent bool,
	firstEventGuard *firstEventTimeoutGuard,
) (bool, error) {
	if err := context.Cause(ctx); err != nil {
		return false, err
	}
	hasNext := llmStream.Next() // the dispatch/reader shares request cancellation
	if err := context.Cause(ctx); err != nil {
		return false, p.retainAttemptFailure(ctx, err, llmStream.Err())
	}
	if !firstEvent || firstEventGuard == nil {
		return hasNext, nil
	}
	if hasNext {
		if !firstEventGuard.acceptFirstEvent() {
			return false, ErrStreamFirstEventTimeout
		}

		return true, nil
	}

	firstEventGuard.completeFirstEventPhase()
	if firstEventGuard.timedOut() {
		return false, ErrStreamFirstEventTimeout
	}

	return hasNext, nil
}

// Process executes the streaming LLM pipeline
// Steps: outbound transform -> HTTP stream -> outbound stream transform -> inbound stream transform.
func (p *pipeline) stream(
	ctx context.Context,
	executor Executor,
	request *httpclient.Request,
	firstEventTimeout time.Duration,
	commitStream func(context.Context) error,
) (streams.Stream[*httpclient.StreamEvent], error) {
	streamCtx, firstEventGuard := newFirstEventTimeoutGuard(ctx, firstEventTimeout)
	if firstEventGuard != nil {
		if peek, ok := executor.(interface{ OnFirstProviderEvent(func()) }); ok {
			// Observed raw lifecycle metadata ends the transport timer, not
			// the Hold clock or the output-commit gate.
			peek.OnFirstProviderEvent(firstEventGuard.completeFirstEventPhase)
		}
	}

	outboundStream, err := executor.DoStream(streamCtx, request)
	if preserved := p.preservedExecutorError(err); preserved != nil {
		firstEventGuard.finishBeforeFirstEvent(err)
		p.applyRawErrorResponseMiddlewares(ctx, err)
		return nil, preserved
	}
	if err == nil && firstEventGuard.timedOut() {
		if outboundStream != nil {
			outboundStream.Close()
		}

		timeoutErr := firstEventGuard.finishBeforeFirstEvent(ErrStreamFirstEventTimeout)
		p.applyRawErrorResponseMiddlewares(ctx, timeoutErr)

		return nil, timeoutErr
	}
	if err != nil {
		if phaseErr := firstEventGuard.finishBeforeFirstEvent(err); errors.Is(phaseErr, ErrStreamFirstEventTimeout) {
			if outboundStream != nil {
				outboundStream.Close()
			}
			// A concurrent timeout is not permission to replay a known refusal.
			if failure := p.streamExecutorError(ctx, err); p.keepAttemptErrorOnTimeout(failure) {
				p.applyRawErrorResponseMiddlewares(ctx, err)
				return nil, failure
			}
			p.applyRawErrorResponseMiddlewares(ctx, phaseErr)
			return nil, phaseErr
		}

		// Apply error response middlewares
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, p.streamExecutorError(ctx, err)
	}

	// Apply raw stream middlewares
	rawStream := outboundStream

	// Fan-out sends can block even when the transport has already stopped
	// reading. Give both halves the same attempt and request cancellation.
	outboundStream, err = p.applyRawStreamMiddlewares(streamCtx, outboundStream)
	if err != nil {
		rawStream.Close()
		err = firstEventGuard.finishBeforeFirstEvent(err)
		p.applyRawErrorResponseMiddlewares(ctx, err)

		if errors.Is(err, ErrStreamFirstEventTimeout) {
			return nil, err
		}

		return nil, fmt.Errorf("failed to apply raw stream middlewares: %w", err)
	}

	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		outboundStream = streams.Map(outboundStream,
			func(event *httpclient.StreamEvent) *httpclient.StreamEvent {
				slog.DebugContext(ctx, "Outbound stream event", slog.Any("event", event))
				return event
			},
		)
	}

	llmStream, err := p.Outbound.TransformStream(ctx, request, outboundStream)
	if err != nil {
		outboundStream.Close()
		err = firstEventGuard.finishBeforeFirstEvent(err)
		p.applyRawErrorResponseMiddlewares(ctx, err)

		slog.ErrorContext(ctx, "Failed to transform streaming request", slog.Any("error", err))

		if errors.Is(err, ErrStreamFirstEventTimeout) {
			return nil, err
		}

		return nil, WrapUpstreamError(err)
	}
	providerStream := &upstreamLlmStream{Stream: llmStream, requireTerminal: p.interceptErrors}
	llmStream = providerStream

	rawLlmStream := llmStream

	// Apply LLM stream middlewares
	llmStream, err = p.applyLlmStreamMiddlewares(ctx, llmStream)
	if err != nil {
		rawLlmStream.Close()
		err = firstEventGuard.finishBeforeFirstEvent(err)
		if providerErr := providerStream.Err(); IsUpstreamError(providerErr) {
			err = providerErr
		}
		p.applyRawErrorResponseMiddlewares(ctx, err)

		if errors.Is(err, ErrStreamFirstEventTimeout) {
			return nil, err
		}

		return nil, fmt.Errorf("failed to apply llm stream middlewares: %w", err)
	}
	llmStream = &providerFailureStream[*llm.Response]{Stream: llmStream, provider: providerStream}

	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		llmStream = streams.Map(llmStream, func(event *llm.Response) *llm.Response {
			slog.DebugContext(ctx, "LLM stream event", slog.Any("event", event))
			return event
		})
	}

	// Check stream start before the handler commits the response. This enforces
	// first-event timeout, empty-response detection, and pre-content retry.
	if p.emptyResponseDetection || firstEventTimeout > 0 || p.hasStreamRetryBudget() {
		llmStream, err = p.preReadLlmStream(ctx, llmStream, firstEventGuard)
		if err != nil {
			failure := err
			err = firstEventGuard.finishBeforeFirstEvent(err)
			if p.keepAttemptErrorOnTimeout(failure) {
				err = failure
			}
			p.applyRawErrorResponseMiddlewares(ctx, err)

			return nil, err
		}
		if commitStream != nil {
			if err := commitStream(ctx); err != nil {
				llmStream.Close()
				firstEventGuard.cancelStream()
				p.applyRawErrorResponseMiddlewares(ctx, err)
				return nil, err
			}
		}
	} else if firstEventGuard != nil {
		firstEventGuard.stop()
	}

	// Observe only the already-consumed, post-middleware stream. The callback
	// captures this attempt; it never drives a second read or retains chunks.
	if observer, ok := p.Outbound.(interface{ DeliveredStreamObserver() func(*llm.Response) }); ok {
		if observe := observer.DeliveredStreamObserver(); observe != nil {
			llmStream = streams.Map(llmStream, func(event *llm.Response) *llm.Response {
				observe(event)
				return event
			})
		}
	}

	inboundStream, err := p.Inbound.TransformStream(ctx, llmStream)
	if err != nil {
		if providerErr := providerStream.Err(); IsUpstreamError(providerErr) {
			err = providerErr
		}
		llmStream.Close()
		firstEventGuard.cancelStream()
		p.applyRawErrorResponseMiddlewares(ctx, err)

		slog.ErrorContext(ctx, "Failed to transform streaming request", slog.Any("error", err))

		return nil, err
	}

	// Veto formatter-generated frames on the same reader that decoded the
	// failure. A raw pass-through middleware can replace that reader with an
	// independently drained FIFO: its earlier frames must not be vetoed by a
	// later error observed ahead of the client.
	inboundStream = &providerFailureStream[*httpclient.StreamEvent]{Stream: inboundStream, provider: providerStream}
	rawInboundStream := inboundStream

	inboundStream, err = p.applyInboundRawStreamMiddlewares(ctx, inboundStream)
	if err != nil {
		if providerErr := providerStream.Err(); IsUpstreamError(providerErr) {
			err = providerErr
		}
		rawInboundStream.Close()
		firstEventGuard.cancelStream()
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to apply inbound raw stream middlewares: %w", err)
	}

	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		inboundStream = streams.Map(
			inboundStream,
			func(event *httpclient.StreamEvent) *httpclient.StreamEvent {
				slog.DebugContext(ctx, "Inbound stream event", slog.Any("event", event))
				return event
			},
		)
	}

	if firstEventGuard != nil {
		inboundStream = &cancelOnCloseStream{
			stream: inboundStream,
			cancel: firstEventGuard.cancelStream,
		}
	}

	return inboundStream, nil
}

func (p *pipeline) streamExecutorError(ctx context.Context, err error) error {
	// A raw SSE refusal discovered before fan-out already has its decoded
	// protocol status. Its wire cause is HTTP 200, not an HTTP rejection.
	if classified, ok := errors.AsType[*llm.ResponseError](err); ok && classified.StatusCode >= 400 {
		if raw, ok := errors.AsType[*httpclient.Error](err); ok && raw.StatusCode == http.StatusOK {
			return WrapUpstreamError(err)
		}
	}
	if raw, ok := errors.AsType[*httpclient.Error](err); ok {
		return p.transformExecutorHTTPError(ctx, err, raw)
	}
	return WrapUpstreamError(err)
}
