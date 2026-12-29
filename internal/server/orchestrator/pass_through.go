package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/gemini"
)

// codexResponsesPassThroughHeaders contains Codex identity metadata that can
// accompany a pass-through body. Keep this as an explicit allowlist: inbound
// credentials, transport headers, and protocol-selection headers are never copied.
var codexResponsesPassThroughHeaders = []string{
	"X-Codex-Turn-Metadata",
	"X-Codex-Window-Id",
	"X-Client-Request-Id",
	"X-Codex-Beta-Features",
	"Session-Id",
	"Originator",
	"Thread-Id",
}

// isPassThroughEnabled returns true when the effective pass-through flag for the current
// channel is enabled and both the inbound and outbound API formats are identical.
//
// The effective flag is the channel-level PassThroughBody when set, otherwise it falls back
// to the global system setting. systemService may be nil; in that case only the channel-level
// setting is consulted (used by tests that exercise per-channel behavior in isolation).
func (p *PersistentOutboundTransformer) isPassThroughEnabled(ctx context.Context, systemService *biz.SystemService) bool {
	channel := p.GetCurrentChannel()
	if channel == nil {
		return false
	}

	rawReq := p.state.RawProviderRequest
	if rawReq == nil || rawReq.APIFormat == "" || !p.duduToolPassThroughAllowed(rawReq) {
		return false
	}

	llmReq := p.state.LlmRequest
	if llmReq == nil || string(llmReq.APIFormat) != rawReq.APIFormat {
		return false
	}

	if !passThroughStreamAligned(p.state.OriginalRequestStream, llmReq.Stream) {
		return false
	}

	var enabled bool

	switch {
	case channel.Settings != nil && channel.Settings.PassThroughBody != nil:
		enabled = *channel.Settings.PassThroughBody
	case systemService != nil:
		global, err := systemService.PassThrough(ctx)
		if err != nil {
			log.Warn(ctx, "failed to get global pass-through setting", log.Cause(err))

			return false
		}

		enabled = global
	}

	return enabled
}

// Native Gemini repair must reach the client instead of being replaced with
// the original split tool fragments. Request body pass-through stays independent.
func (p *PersistentOutboundTransformer) isResponsePassThroughEnabled(ctx context.Context, systemService *biz.SystemService) bool {
	if !p.isPassThroughEnabled(ctx, systemService) {
		return false
	}
	channel := p.GetCurrentChannel()
	if p.state.RawProviderRequest.APIFormat != llm.APIFormatGeminiContents.String() || channel.Settings == nil ||
		channel.Settings.AxoEgress == nil || !channel.Settings.AxoEgress.Config.GeminiToolCallCompatibility {
		return true
	}
	if _, nativeGemini := p.wrapped.(*gemini.OutboundTransformer); nativeGemini {
		return false
	}
	// A custom contents endpoint always builds native Gemini, even when an
	// OpenCode session-header decorator hides its concrete transformer type.
	for _, endpoint := range channel.Endpoints {
		if endpoint.APIFormat == llm.APIFormatGeminiContents.String() {
			return false
		}
	}
	return true
}

func passThroughStreamAligned(originalStream, effectiveStream *bool) bool {
	originalEnabled := originalStream != nil && *originalStream
	effectiveEnabled := effectiveStream != nil && *effectiveStream

	return originalEnabled == effectiveEnabled
}

// applyPassThroughRequestBody creates a middleware that reuses the original inbound request body when
// the channel enables pass-through and the inbound and outbound API formats are identical.
// For formats that encode the selected model in the request body, the mapped llmReq.Model is
// written back into the copied raw payload so pass-through does not bypass model mapping.
// Save the actual outbound provider request so pass-through checks use the emitted API format.
func applyPassThroughRequestBody(outbound *PersistentOutboundTransformer, systemService *biz.SystemService) pipeline.Middleware {
	return pipeline.OnRawRequest("pass-through-request-body", func(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
		outbound.state.reasoningEffortSource = reasoningEffortEvidence{}
		outbound.state.RawProviderRequest = request
		if applied, err := outbound.applyAXORawHistory(ctx, request); applied {
			return request, err
		}

		if !outbound.isPassThroughEnabled(ctx, systemService) {
			return request, nil
		}

		channel := outbound.GetCurrentChannel()
		llmReq := outbound.state.LlmRequest
		if !outbound.allowPassThroughBody(ctx, llmReq, request) {
			return request, nil
		}

		// Multipart bodies cannot be reused: the outbound transformer rebuilds the
		// multipart payload with a new boundary in Content-Type, so replaying the inbound
		// bytes would mismatch the header, and form fields cannot be patched via sjson.
		if !passThroughBodySupported(llmReq) {
			return request, nil
		}

		log.Debug(ctx, "applying pass-through body",
			log.String("channel", channel.Name),
			log.String("api_format", request.APIFormat),
		)

		body, err := mergePassThroughRequestBody(llmReq.RawRequest.Body, llmReq.APIFormat, llmReq.Model)
		if err != nil {
			log.Warn(ctx, "failed to merge pass-through body, keeping outbound body",
				log.String("channel", channel.Name),
				log.Int("channel_id", channel.ID),
				log.Cause(err),
			)

			return request, nil
		}

		request.Body = body

		// The replayed body keeps the inbound media type: sync Content-Type so a JSON
		// image edit is not sent with the multipart header the outbound transformer built.
		if contentType := llmReq.RawRequest.Headers.Get("Content-Type"); contentType != "" {
			if request.Headers == nil {
				request.Headers = make(http.Header)
			}

			request.Headers.Set("Content-Type", contentType)
			request.ContentType = contentType
		}

		outbound.state.PassThroughApplied = true
		outbound.state.reasoningEffortSource = clientReasoningEffortEvidence(llmReq.RawRequest.Body, request)
		if original := outbound.state.clientResponsesEffort; original != nil && *original != outbound.state.reasoningEffortSource {
			outbound.state.reasoningEffortSource = reasoningEffortEvidence{}
		}

		return request, nil
	})
}

func (p *PersistentOutboundTransformer) allowPassThroughBody(ctx context.Context, llmReq *llm.Request, providerReq *httpclient.Request) bool {
	policy, ok := p.wrapped.(transformer.PassThroughBodyPolicy)
	if !ok {
		return true
	}

	return policy.AllowPassThroughBody(ctx, llmReq, providerReq)
}

// applyPassThroughRequestHeaders forwards Codex identity metadata paired with
// a pass-through body. Protocol-selection headers such as Responses Lite are
// deliberately excluded: the Codex transformer decides whether they apply.
func applyPassThroughRequestHeaders(outbound *PersistentOutboundTransformer) pipeline.Middleware {
	return pipeline.OnRawRequest("pass-through-request-headers", func(_ context.Context, request *httpclient.Request) (*httpclient.Request, error) {
		if !outbound.state.PassThroughApplied || outbound.state.LlmRequest == nil ||
			outbound.state.LlmRequest.APIFormat != llm.APIFormatOpenAIResponse ||
			outbound.state.LlmRequest.RawRequest == nil {
			return request, nil
		}

		if request.Headers == nil {
			request.Headers = make(http.Header)
		}

		inboundHeaders := outbound.state.LlmRequest.RawRequest.Headers
		for _, header := range codexResponsesPassThroughHeaders {
			values := inboundHeaders.Values(header)
			if len(values) == 0 {
				continue
			}

			request.Headers.Del(header)
			for _, value := range values {
				request.Headers.Add(header, value)
			}
		}

		return request, nil
	})
}

func mergePassThroughRequestBody(rawBody []byte, apiFormat llm.APIFormat, model string) ([]byte, error) {
	body := append([]byte(nil), rawBody...)

	if !passThroughBodyNeedsModelPatch(apiFormat) {
		return body, nil
	}

	if model == "" {
		return body, nil
	}

	nextBody, err := sjson.SetBytes(body, "model", model)
	if err != nil {
		return nil, fmt.Errorf("set model in pass-through body: %w", err)
	}

	return nextBody, nil
}

// passThroughBodySupported reports whether the raw inbound body can safely replace the
// outbound request body. Multipart bodies cannot be reused: the outbound transformer
// rebuilds the multipart payload with a new boundary in Content-Type, so replaying the
// inbound bytes would mismatch the header, and form fields cannot be patched via sjson.
// JSON image edits are replayable because their model field can be patched in place.
func passThroughBodySupported(llmReq *llm.Request) bool {
	//nolint:exhaustive // only multipart formats are excluded or content-type checked.
	switch llmReq.APIFormat {
	case llm.APIFormatOpenAITranscription,
		llm.APIFormatOpenAITranslation,
		llm.APIFormatOpenAIImageVariation:
		return false
	case llm.APIFormatOpenAIImageEdit:
		// Only the image edit inbound accepts JSON today; for the other formats this
		// branch is unreachable because their inbounds still require multipart.
		if llmReq.RawRequest == nil {
			return false
		}

		mediaType, _, err := mime.ParseMediaType(llmReq.RawRequest.Headers.Get("Content-Type"))
		return err == nil && strings.EqualFold(mediaType, "application/json")
	case llm.APIFormatOpenAIVideo:
		if llmReq.RawRequest == nil {
			return false
		}

		return !strings.HasPrefix(strings.ToLower(llmReq.RawRequest.Headers.Get("Content-Type")), "multipart/")
	default:
		return true
	}
}

func passThroughBodyNeedsModelPatch(apiFormat llm.APIFormat) bool {
	//nolint:exhaustive // other formats do not need a model field.
	switch apiFormat {
	case llm.APIFormatOpenAIChatCompletion,
		llm.APIFormatOpenAICompletion,
		llm.APIFormatOpenAIResponse,
		llm.APIFormatOpenAIResponseCompact,
		llm.APIFormatOpenAIEmbedding,
		llm.APIFormatOpenAIModeration,
		llm.APIFormatOpenAIAlphaSearch,
		llm.APIFormatOpenAIImageGeneration,
		llm.APIFormatOpenAIVideo,
		llm.APIFormatJinaEmbedding,
		llm.APIFormatJinaRerank,
		llm.APIFormatAnthropicMessage,
		// Speech (TTS) has a JSON body with a model field; transcription/translation
		// use multipart bodies that cannot be patched via sjson, so they are excluded.
		llm.APIFormatOpenAISpeech,
		// Image edits submitted as application/json carry a top-level model field.
		// Multipart edit bodies never reach this point (passThroughBodySupported
		// rejects them), so sjson patching only ever runs on JSON payloads.
		llm.APIFormatOpenAIImageEdit:
		return true
	default:
		return false
	}
}

// applyUserAgentPassThrough creates a middleware that applies the User-Agent pass-through setting.
func applyUserAgentPassThrough(outbound *PersistentOutboundTransformer, systemService *biz.SystemService) pipeline.Middleware {
	return pipeline.OnRawRequest("user-agent-pass-through", func(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
		channel := outbound.GetCurrentChannel()
		if channel == nil || outbound.duduAdmissionPreserveUserAgent(request) {
			return request, nil
		}

		var passThroughEnabled bool
		if channel.Settings != nil && channel.Settings.PassThroughUserAgent != nil {
			passThroughEnabled = *channel.Settings.PassThroughUserAgent
		} else {
			globalPassThrough, err := systemService.UserAgentPassThrough(ctx)
			if err != nil {
				log.Warn(ctx, "failed to get global user agent pass through setting", log.Cause(err))

				passThroughEnabled = false
			} else {
				passThroughEnabled = globalPassThrough
			}
		}

		// Handle User-Agent header based on pass-through setting
		// This must be done here (before persistRequestExecution) to ensure
		// the correct User-Agent is logged in request execution records.
		if request.Headers == nil {
			request.Headers = make(http.Header)
		}

		if passThroughEnabled {
			// Pass-through enabled: use the original client's User-Agent
			if outbound.state.LlmRequest != nil && outbound.state.LlmRequest.RawRequest != nil {
				if clientUA := outbound.state.LlmRequest.RawRequest.Headers.Get("User-Agent"); clientUA != "" {
					request.Headers.Set("User-Agent", clientUA)
				}
			}
		} else {
			// Pass-through disabled: use AxonHub's default User-Agent
			request.Headers.Set("User-Agent", "axonhub/1.0")
		}

		return request, nil
	})
}

// captureRawProviderResponse stores the raw provider response on state for response pass-through.
func captureRawProviderResponse(outbound *PersistentOutboundTransformer, systemService *biz.SystemService) pipeline.Middleware {
	return pipeline.OnRawResponse("capture-raw-provider-response", func(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
		if outbound.isResponsePassThroughEnabled(ctx, systemService) {
			if response != nil && response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
				if failure := detectRawStreamFailure(&httpclient.StreamEvent{Data: response.Body}, llm.APIFormat(outbound.state.RawProviderRequest.APIFormat)); failure != nil {
					raw := failure.Cause.(*httpclient.Error)
					raw.StatusCode, raw.Headers = response.StatusCode, response.Headers
					if response.Request != nil {
						raw.Method, raw.URL = response.Request.Method, response.Request.URL
					}
					return nil, pipeline.WrapUpstreamError(failure)
				}
			}
			outbound.state.RawProviderResponse = response
		}

		return response, nil
	})
}

// applyPassThroughResponse replaces the transformed response with the raw provider response
// when PassThroughBody is enabled and the inbound/outbound API formats match.
func applyPassThroughResponse(outbound *PersistentOutboundTransformer, systemService *biz.SystemService) pipeline.Middleware {
	return pipeline.OnInboundRawResponse("pass-through-response", func(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
		if !outbound.isResponsePassThroughEnabled(ctx, systemService) {
			return response, nil
		}

		rawResp := outbound.state.RawProviderResponse
		if rawResp == nil {
			return response, nil
		}

		log.Debug(ctx, "applying pass-through response",
			log.String("channel", outbound.GetCurrentChannel().Name),
			log.String("api_format", outbound.state.RawProviderRequest.APIFormat),
		)

		return rawResp, nil
	})
}

// captureRawProviderStream fans out raw provider stream events to both the pipeline
// (for transforms and LLM middlewares like connection tracking, performance recording)
// and a pass-through channel. The pipeline receives events via pipelineCh, while
// raw events are stored on state.RawStreamCh for pass-through delivery.
const (
	passThroughPipelineBuffer       = 64
	passThroughRawChannelBuffer     = 64
	passThroughRawMaxBufferedEvents = 4096
	passThroughRawMaxBufferedBytes  = 8 * 1024 * 1024
)

func streamEventApproxBytes(ev *httpclient.StreamEvent) int {
	if ev == nil {
		return 64
	}
	return len(ev.Type) + len(ev.Data) + len(ev.LastEventID) + 64
}

func captureRawProviderStream(outbound *PersistentOutboundTransformer, systemService *biz.SystemService) pipeline.Middleware {
	return pipeline.OnRawStream("capture-raw-provider-stream", func(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
		if !outbound.isResponsePassThroughEnabled(ctx, systemService) {
			return stream, nil
		}

		channel := outbound.GetCurrentChannel()
		format := llm.APIFormat(outbound.state.RawProviderRequest.APIFormat)

		pipelineCh := make(chan *httpclient.StreamEvent, passThroughPipelineBuffer)
		rawIn := make(chan *httpclient.StreamEvent, passThroughPipelineBuffer)
		rawStreamCh := make(chan *httpclient.StreamEvent, passThroughRawChannelBuffer)
		outbound.state.RawStreamCh = rawStreamCh

		// Per-attempt local error storage: each attempt writes to its own variable so
		// concurrent defers from an abandoned goroutine and the new attempt's goroutine
		// never touch the same memory location, eliminating the data race on retries.
		var rawStreamErr error

		outbound.state.RawStreamErrRef = &rawStreamErr

		var rawClaimed atomic.Bool
		var wireFailed atomic.Bool
		outbound.state.RawStreamClaimed = &rawClaimed

		// Separate upstream cancellation from relay abandonment so draining
		// pipelineCh naturally after applyPassThroughStream claims rawStreamCh
		// cannot discard buffered raw events still waiting for the HTTP client.
		upstreamCtx, cancelUpstream := context.WithCancel(ctx)
		relayCtx, cancelRelay := context.WithCancel(ctx)
		var closeStreamOnce sync.Once
		closeStream := func() {
			closeStreamOnce.Do(func() {
				cancelUpstream()
				_ = stream.Close()
			})
		}
		producerDone := make(chan struct{})
		relayDone := make(chan struct{})
		stopProducer := func() {
			closeStream()
			cancelRelay()
			<-producerDone
			<-relayDone
		}
		outbound.state.RawStreamCancel = stopProducer

		go func() {
			defer close(relayDone)
			defer close(rawStreamCh)

			var pending []*httpclient.StreamEvent
			pendingBytes := 0
			in := rawIn

			for in != nil || len(pending) > 0 {
				var out chan<- *httpclient.StreamEvent
				var next *httpclient.StreamEvent
				if len(pending) > 0 {
					out = rawStreamCh
					next = pending[0]
				}

				var activeIn <-chan *httpclient.StreamEvent
				if in != nil && len(pending) < passThroughRawMaxBufferedEvents && pendingBytes < passThroughRawMaxBufferedBytes {
					activeIn = in
				}

				select {
				case ev, ok := <-activeIn:
					if !ok {
						in = nil
						continue
					}
					if len(pending) == 0 {
						select {
						case rawStreamCh <- ev:
							continue
						default:
						}
					}
					pending = append(pending, ev)
					pendingBytes += streamEventApproxBytes(ev)
				case out <- next:
					pendingBytes -= streamEventApproxBytes(next)
					pending[0] = nil
					pending = pending[1:]
					if len(pending) == 0 {
						pending = nil
						pendingBytes = 0
					}
				case <-relayCtx.Done():
					// Cancellation can bypass the closed rawIn receive. Publish
					// rawStreamErr before closing the client channel on this path too.
					closeStream()
					<-producerDone
					return
				}
			}
		}()

		go func() {
			defer close(producerDone)
			defer func() {
				if r := recover(); r != nil {
					log.Warn(ctx, "captureRawProviderStream goroutine panicked, recovering",
						log.Any("panic", r),
						log.String("channel", channel.Name),
					)
					rawStreamErr = fmt.Errorf("passthrough stream panic: %v", r)
				} else if rawStreamErr == nil {
					rawStreamErr = stream.Err()
				}

				close(pipelineCh)
				close(rawIn)
			}()
			// Ensure the context is cleaned up when the goroutine exits, regardless of
			// whether it finished naturally or was canceled by a retry.
			defer closeStream()

			for {
				select {
				case <-upstreamCtx.Done():
					log.Debug(ctx, "context canceled before reading pass-through stream",
						log.String("channel", channel.Name))

					return
				default:
				}

				if !stream.Next() {
					return
				}

				event := stream.Current()
				failure := detectRawStreamFailure(event, format)
				if failure != nil {
					rawStreamErr = pipeline.WrapUpstreamError(failure)
					wireFailed.Store(true)
				}
				// Use blocking sends so events are not silently dropped when a
				// consumer is slower than the upstream provider. Send to the
				// decoder first so it can enforce the pre-commit budget even
				// when the relay cannot accept another frame.
				select {
				case pipelineCh <- event:
				case <-upstreamCtx.Done():
					log.Debug(ctx, "context canceled while sending pipeline event",
						log.String("channel", channel.Name))

					return
				}
				// The decoder retains the wire event for classification and audit.
				// The client FIFO ends after its preceding good frames, before this
				// error or any following synthetic terminal can enter the queue.
				if failure != nil {
					return
				}

				select {
				case rawIn <- event:
				case <-upstreamCtx.Done():
					log.Debug(ctx, "context canceled while sending pass-through event",
						log.String("channel", channel.Name))

					return
				}
			}
		}()

		pipelineStream := &passThroughChannelStream{ctx: ctx, ch: pipelineCh, errRef: &rawStreamErr, rawClaimed: &rawClaimed}
		pipelineStream.cancel = func() {
			// The producer has already queued the safe prefix if the decoder
			// sees the wire failure. Let its claimed client FIFO drain on EOF.
			if rawClaimed.Load() && (pipelineStream.drained.Load() || wireFailed.Load()) {
				closeStream()
				return
			}
			stopProducer()
		}
		return pipelineStream, nil
	})
}

// applyPassThroughStream returns a stream of raw provider events when PassThroughBody is enabled.
// A goroutine drains the transformed pipeline stream so that LLM middlewares (connection tracking,
// performance recording, rate limit tracking) still process events.
func applyPassThroughStream(outbound *PersistentOutboundTransformer, systemService *biz.SystemService) pipeline.Middleware {
	return pipeline.OnInboundRawStream("pass-through-response-stream", func(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
		if !outbound.isResponsePassThroughEnabled(ctx, systemService) {
			return stream, nil
		}

		rawCh := outbound.state.RawStreamCh
		if rawCh == nil {
			return stream, nil
		}
		if outbound.state.RawStreamClaimed != nil {
			outbound.state.RawStreamClaimed.Store(true)
		}

		// Snapshot the current attempt's error reference. If a future retry replaces
		// state.RawStreamErrRef, this stream still reads from the correct variable.
		errRef := outbound.state.RawStreamErrRef
		cancel := outbound.state.RawStreamCancel

		channel := outbound.GetCurrentChannel()

		log.Debug(ctx, "applying pass-through stream",
			log.String("channel", channel.Name),
		)

		drainDone := make(chan struct{})
		var drainErr error // published by closing drainDone
		go func() {
			defer close(drainDone)
			defer func() {
				if r := recover(); r != nil {
					log.Warn(ctx, "pass-through drain panicked", log.Any("panic", r), log.String("channel", channel.Name))
					drainErr = fmt.Errorf("pass-through decoder panic: %v", r)
				}
			}()
			defer stream.Close()
			for stream.Next() {
				_ = stream.Current()
			}
			drainErr = stream.Err()
		}()

		return &passThroughChannelStream{ctx: ctx, ch: rawCh, errRef: errRef, drainDone: drainDone, drainErr: &drainErr, cancel: func() {
			if cancel != nil {
				cancel()
			}
			<-drainDone // includes the transformed stream's Close and slot release
		}}, nil
	})
}

// passThroughChannelStream wraps a channel as a Stream.
//
//nolint:containedctx // Required so Next() can observe request cancellation.
type passThroughChannelStream struct {
	ctx       context.Context
	ch        <-chan *httpclient.StreamEvent
	current   *httpclient.StreamEvent
	errRef    *error
	cancel    context.CancelFunc
	once      sync.Once
	ctxDone   bool
	drained   atomic.Bool     // closed channel observed: producer has published errRef
	drainDone <-chan struct{} // client FIFO only: decoding may also have failed
	drainErr  *error

	// Decoder side only. The raw FIFO has no consumer until handoff.
	rawClaimed      *atomic.Bool
	preReadEvents   int
	preReadBytes    int
	preReadExceeded atomic.Bool
}

func (s *passThroughChannelStream) Next() bool {
	if s.ctx == nil {
		ev, ok := <-s.ch
		if !ok {
			s.drained.Store(true)
			return false
		}

		s.current = ev

		return true
	}

	if s.ctxDone || s.ctx.Err() != nil {
		s.ctxDone = true

		return s.nextBuffered()
	}

	// A decoder can filter arbitrarily many frames in one LLM Next. Charge
	// actual pulls, not producer read-ahead or a slow client's backlog. Only
	// another pull before handoff proves the last frame did not commit output.
	preRead := s.rawClaimed != nil && !s.rawClaimed.Load()
	if preRead && (s.preReadEvents > passThroughRawMaxBufferedEvents || s.preReadBytes > passThroughRawMaxBufferedBytes) {
		s.preReadExceeded.Store(true)
		_ = s.Close()
		return false
	}

	select {
	case ev, ok := <-s.ch:
		if !ok {
			s.drained.Store(true)
			return false
		}

		if preRead {
			s.preReadEvents++
			s.preReadBytes += streamEventApproxBytes(ev)
		}
		s.current = ev

		return true
	case <-s.ctx.Done():
		// Client disconnect often races with the terminal event still sitting in
		// the channel (especially the pipeline drain path under pass-through).
		// Prefer draining already-buffered events over aborting, matching the
		// inbound/outbound Close() rule: cancel after a complete stream is still
		// completed.
		s.ctxDone = true

		return s.nextBuffered()
	}
}

// nextBuffered consumes buffered events after cancellation has been observed.
// It never blocks on the producer: the stream ends (and cancels upstream via
// Close) at the first moment the buffer is empty or the channel is closed.
func (s *passThroughChannelStream) nextBuffered() bool {
	select {
	case ev, ok := <-s.ch:
		if !ok {
			s.drained.Store(true)
			_ = s.Close()

			return false
		}

		s.current = ev

		return true
	default:
		_ = s.Close()

		return false
	}
}

func (s *passThroughChannelStream) Current() *httpclient.StreamEvent { return s.current }

func (s *passThroughChannelStream) Err() error {
	if s.preReadExceeded.Load() {
		return pipeline.ErrPreCommitBufferExceeded
	}
	if s.drained.Load() {
		var rawErr error
		if s.errRef != nil {
			rawErr = *s.errRef
		}
		// Keep the exact classified wire diagnostic. An iterator error can
		// instead acquire its upstream marker in the decoder; only prefer
		// that wrapper when it preserves the same cause.
		if s.drainDone != nil && !pipeline.IsUpstreamError(rawErr) {
			select {
			case <-s.drainDone:
				if err := *s.drainErr; rawErr == nil || (pipeline.IsUpstreamError(err) && errors.Is(err, rawErr)) {
					return err
				}
			case <-s.ctx.Done():
			}
		}
		if rawErr != nil {
			return rawErr
		}
	}
	// Cancellation/early Close can outrun the producer's final write. Do
	// not read its error until synchronized by a closed-channel receive.
	if s.ctx != nil {
		return context.Cause(s.ctx)
	}

	return nil
}

func (s *passThroughChannelStream) Close() error {
	s.once.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
	})

	return nil
}
