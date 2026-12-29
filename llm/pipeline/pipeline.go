package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

// Retryable interface for transformers that support channel switching.
type Retryable interface {
	// HasMoreChannels returns true if there are more channels to switch to.
	// It will only be called if the attempt count is less than maxRetries.
	HasMoreChannels() bool

	// NextChannel switches to the next channel.
	// It will be called if HasMoreChannels returns true.
	NextChannel(ctx context.Context) error
}

// ChannelRetryable interface for transformers that support same-channel retry.
type ChannelRetryable interface {
	// CanRetry returns true if the transformer can retry for current channel given the error that occurred.
	// It will only be called if the attempt count is less than maxSameChannelRetries.
	CanRetry(err error) bool

	// PrepareForRetry prepares the transformer for retry.
	// It will be called if CanRetry returns true.
	PrepareForRetry(ctx context.Context) error
}

// ChannelCustomizedExecutor interface for channel need custom the process of request.
// The customized executor will be used to execute the request.
// e.g. the aws bedrock process need a custom executor to handle the request.
type ChannelCustomizedExecutor interface {
	CustomizeExecutor(Executor) Executor
}

// AttemptObserver optionally captures the selected route after local admission.
// Its callback runs once when dispatch/aggregation returns, before retry mutates
// the route. For streams, it may wrap Result.EventStream to observe consumption.
type AttemptObserver interface {
	ObserveAttempt(context.Context) func(*Result, error)
}

// Option defines a pipeline configuration option.
type Option func(*pipeline)

// WithRetry configures both cross-channel and same-channel retry behavior for the pipeline.
// maxChannelRetries: the maximum number of times to switch to the next channel.
// maxSameChannelRetries: the maximum number of times to retry the same channel.
// retryDelay: the delay between retries.
func WithRetry(maxChannelRetries, maxSameChannelRetries int, retryDelay time.Duration) Option {
	return func(p *pipeline) {
		p.maxChannelRetries = maxChannelRetries
		p.maxSameChannelRetries = maxSameChannelRetries
		p.retryDelay = retryDelay
	}
}

// WithMiddlewares configures decorators for the pipeline.
func WithMiddlewares(decorators ...Middleware) Option {
	return func(p *pipeline) {
		p.middlewares = append(p.middlewares, decorators...)
	}
}

// WithEmptyResponseDetection enables detection of empty streaming responses.
// When enabled, the pipeline pre-reads up to 3 events from the LLM stream to check
// if the response contains any meaningful content. If the stream ends without content,
// an ErrEmptyResponse error is returned so the existing retry flow can handle it as a failed attempt.
func WithEmptyResponseDetection() Option {
	return func(p *pipeline) {
		p.emptyResponseDetection = true
	}
}

func WithResponseTimeouts(streamFirstEventTimeout, nonStreamTimeout time.Duration) Option {
	return func(p *pipeline) {
		p.streamFirstEventTimeout = streamFirstEventTimeout
		p.nonStreamTimeout = nonStreamTimeout
	}
}

// Factory creates pipeline instances.
type Factory struct {
	Executor Executor
}

// NewFactory creates a new pipeline factory.
func NewFactory(executor Executor) *Factory {
	return &Factory{
		Executor: executor,
	}
}

// Pipeline creates a new pipeline with options.
func (f *Factory) Pipeline(
	inbound transformer.Inbound,
	outbound transformer.Outbound,
	opts ...Option,
) *pipeline {
	p := &pipeline{
		Executor: f.Executor,
		Inbound:  inbound,
		Outbound: outbound,
	}

	// Apply options
	for _, opt := range opts {
		opt(p)
	}

	return p
}

// pipeline implements the main pipeline logic with retry capabilities.
type pipeline struct {
	Executor                Executor
	Inbound                 transformer.Inbound
	Outbound                transformer.Outbound
	middlewares             []Middleware
	maxChannelRetries       int
	maxSameChannelRetries   int
	retryDelay              time.Duration
	emptyResponseDetection  bool
	streamFirstEventTimeout time.Duration
	nonStreamTimeout        time.Duration
	interceptErrors         bool
	exhaustedRecovery       ExhaustedRecovery
	outputReady             func(context.Context) error
}

type Result struct {
	// Stream indicates whether the response is a stream
	Stream bool

	// Response is the final HTTP response, if Stream is false
	Response *httpclient.Response

	// EventStream is the stream of events, if Stream is true
	EventStream streams.Stream[*httpclient.StreamEvent]
}

func (p *pipeline) applyBeforeRequestMiddlewaresFrom(ctx context.Context, request *llm.Request, start int) (*llm.Request, int, error) {
	for i := start; i < len(p.middlewares); i++ {
		transformed, err := p.middlewares[i].OnInboundLlmRequest(ctx, request)
		if err != nil {
			return request, i, err
		}
		request = transformed
	}
	return request, len(p.middlewares), nil
}

func (p *pipeline) applyInboundRawResponseMiddlewares(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	var err error

	for _, dec := range p.middlewares {
		response, err = dec.OnInboundRawResponse(ctx, response)
		if err != nil {
			return nil, err
		}
	}

	return response, nil
}

func (p *pipeline) applyInboundRawStreamMiddlewares(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	var err error

	for _, dec := range p.middlewares {
		stream, err = dec.OnInboundRawStream(ctx, stream)
		if err != nil {
			return nil, err
		}
	}

	return stream, nil
}

func (p *pipeline) applyRawRequestMiddlewares(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	var err error

	for _, dec := range p.middlewares {
		request, err = dec.OnOutboundRawRequest(ctx, request)
		if err != nil {
			return nil, err
		}
	}

	return request, nil
}

func (p *pipeline) applyRawResponseMiddlewares(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	var err error

	// Response middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		response, err = p.middlewares[i].OnOutboundRawResponse(ctx, response)
		if err != nil {
			return nil, err
		}
	}

	return response, nil
}

func (p *pipeline) applyRawStreamMiddlewares(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	var err error

	// Stream middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		stream, err = p.middlewares[i].OnOutboundRawStream(ctx, stream)
		if err != nil {
			return nil, err
		}
	}

	return stream, nil
}

func (p *pipeline) applyRawErrorResponseMiddlewares(ctx context.Context, err error) {
	// Error response middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		p.middlewares[i].OnOutboundRawError(ctx, err)
	}
}

func (p *pipeline) applyLlmResponseMiddlewares(ctx context.Context, response *llm.Response) (*llm.Response, error) {
	var err error

	// LLM response middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		response, err = p.middlewares[i].OnOutboundLlmResponse(ctx, response)
		if err != nil {
			return nil, err
		}
	}

	return response, nil
}

func (p *pipeline) applyLlmStreamMiddlewares(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	var err error

	// LLM stream middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		stream, err = p.middlewares[i].OnOutboundLlmStream(ctx, stream)
		if err != nil {
			return nil, err
		}
	}

	return stream, nil
}

func (p *pipeline) Process(ctx context.Context, request *httpclient.Request) (*Result, error) {
	// Step 1: Transform httpclient.Request to llm.Request using inbound transformer
	llmRequest, err := p.Inbound.TransformRequest(ctx, request)
	if err != nil {
		return nil, err
	}

	// Make the original raw request available before request middlewares run.
	llmRequest.RawRequest = request

	// Once-only inbound middleware must not be replayed when a hold recovers. The
	// failing middleware index is retried in place after recovery refreshes state.
	recoveryRound := false
	beforeIndex := 0
	for beforeIndex < len(p.middlewares) {
		var beforeErr error
		llmRequest, beforeIndex, beforeErr = p.applyBeforeRequestMiddlewaresFrom(ctx, llmRequest, beforeIndex)
		if beforeErr == nil {
			break
		}
		if p.exhaustedRecovery == nil {
			return nil, beforeErr
		}
		recovered, recoveryErr := p.exhaustedRecovery(ctx, llmRequest, beforeErr)
		if recoveryErr != nil {
			return nil, p.retainAttemptFailure(ctx, recoveryErr, beforeErr)
		}
		if !recovered {
			return nil, beforeErr
		}
		recoveryRound = true
	}

	originalStream := llmRequest.Stream

	const maxLocalChannelSkips = 128

	var lastErr error
	var pinned PinnedAttempt
	channelSwitches := 0
	localSkips := 0
	sameChannelRetries := 0
	streamCommitted := false
	commitStream := func(ctx context.Context) error {
		// Commitment is irreversible even when only interception (A), without
		// the recovery clock callback (B), owns the pre-output gate.
		streamCommitted = true
		if p.outputReady != nil {
			return p.outputReady(ctx)
		}
		return nil
	}

	// Step 3: Process the request
	for {
		if err := context.Cause(ctx); err != nil {
			return nil, p.retainAttemptFailure(ctx, err, lastErr)
		}
		llmRequest.Stream = originalStream

		var afterOutputGate func(*Result, error)
		result, err := p.processRequest(ctx, llmRequest, pinned, commitStream, &afterOutputGate)
		if err == nil {
			if !result.Stream && p.outputReady != nil {
				if err = p.outputReady(ctx); err != nil {
					if cause := context.Cause(ctx); cause != nil && (errors.Is(err, cause) || errors.Is(err, ctx.Err())) {
						err = p.retainAttemptFailure(ctx, err, lastErr)
					}
					if afterOutputGate != nil {
						afterOutputGate(nil, err)
					}
					return nil, err
				}
				if afterOutputGate != nil {
					afterOutputGate(result, nil)
				}
			}
			return result, nil
		}
		if cause := context.Cause(ctx); cause != nil && (errors.Is(err, cause) || errors.Is(err, ctx.Err())) {
			err = p.retainAttemptFailure(ctx, err, lastErr)
		}
		// A native continuation owns the rest of this logical request, including
		// all failure paths. Neither a failed compact nor a failed generation is
		// permission to re-enter channel selection or replenish the budget in B.
		if pinned != nil {
			return nil, err
		}
		if recovery, ok := errors.AsType[PinnedRecovery](err); ok {
			if streamCommitted || ctx.Err() != nil || recoveryRound || isNonRetryable(err) ||
				isUpstreamPolicyRejection(err) || p.maxSameChannelRetries-sameChannelRetries < 2 {
				return nil, err
			}
			if p.retryDelay > 0 {
				if waitErr := waitRetryDelay(ctx, p.retryDelay); waitErr != nil {
					return nil, p.retainAttemptFailure(ctx, waitErr, err)
				}
			}
			compactCtx, cancel := p.withNonStreamTimeout(ctx)
			next, compactErr := recovery.RecoverPinned(compactCtx)
			cancel()
			if compactErr != nil {
				return nil, compactErr
			}
			if next == nil { // not safe on this admitted route; preserve the real refusal
				return nil, err
			}
			sameChannelRetries += 2 // one compact and at most one continuation
			pinned, lastErr = next, err
			if p.retryDelay > 0 {
				if waitErr := waitRetryDelay(ctx, p.retryDelay); waitErr != nil {
					return nil, waitErr
				}
			}
			continue
		}
		skipped := lastErr != nil && errors.Is(err, ErrExcludedRoute)
		if !skipped {
			if finalizer, ok := p.Outbound.(AttemptErrorFinalizer); ok {
				err = finalizer.FinalizeAttemptError(llmRequest, err)
			}
			lastErr = err
		}
		if streamCommitted {
			return nil, lastErr
		}
		if isNonRetryable(lastErr) {
			return nil, lastErr
		}
		if errors.Is(lastErr, ErrPreCommitBufferExceeded) || errors.Is(lastErr, httpclient.ErrStreamEventTooLarge) {
			return nil, lastErr
		}
		// Keep routing-specific failures out of the client stream, but never
		// re-dispatch a request the router identifies as terminal.
		if p.interceptErrors && !skipped {
			if guard, ok := p.Outbound.(interface{ StopBeforeRetry(error) bool }); ok && guard.StopBeforeRetry(lastErr) {
				return nil, lastErr
			}
		}
		// Site-scoped failures may switch to an independent authorized route, but
		// never retry this candidate or start a fresh recovery round for the site.
		scope, independentOnly := errors.AsType[interface {
			error
			AllowIndependentRoute() bool
		}](lastErr)
		if independentOnly && !scope.AllowIndependentRoute() {
			return nil, lastErr
		}
		independentOnly = independentOnly || skipped

		// Stop retrying if the context is canceled or the deadline is exceeded.
		if ctx.Err() != nil {
			return nil, p.retainAttemptFailure(ctx, context.Cause(ctx), lastErr)
		}

		// Determine retry strategy
		canRetry := false
		sameChannelRetry := false
		timeoutRetry := isResponseTimeoutError(lastErr)
		localSkip := skipped || isLocalSkipError(lastErr)

		// A full round can still hand off to an untried tail via recovery.
		// Do not burn same-channel retries on the last slot of each round.
		switchAvailable := channelSwitches < p.maxChannelRetries

		// Consume same-channel retries before switching. Local skips and
		// per-attempt timeouts do not consume this budget.
		if !timeoutRetry && !independentOnly && !localSkip {
			if channelRetryable, ok := p.Outbound.(ChannelRetryable); ok {
				if sameChannelRetries < p.getMaxSameChannelRetries() && channelRetryable.CanRetry(lastErr) {
					if err := channelRetryable.PrepareForRetry(ctx); err == nil {
						sameChannelRetries++
						canRetry = true
						sameChannelRetry = true

						slog.DebugContext(ctx, "retrying same channel",
							slog.Int("same_channel_attempt", sameChannelRetries),
							slog.Int("max_same_channel_retries", p.getMaxSameChannelRetries()),
						)
					} else {
						slog.WarnContext(ctx, "failed to prepare same channel retry, will try channel switch", slog.Any("error", err))
					}
				}
			}
		}

		// 2. If same-channel retry not possible/exhausted, try channel switching
		if !canRetry {
			if retryable, ok := p.Outbound.(Retryable); ok {
				canSwitch := switchAvailable || (localSkip && p.maxChannelRetries > 0 && localSkips < maxLocalChannelSkips)
				if canSwitch && retryable.HasMoreChannels() {
					if err := retryable.NextChannel(ctx); err == nil {
						if localSkip {
							localSkips++
						} else {
							channelSwitches++
						}
						sameChannelRetries = 0 // Reset same-channel attempts for new channel
						canRetry = true

						slog.DebugContext(ctx, "switched to next channel",
							slog.Int("channel_switch_attempt", channelSwitches),
							slog.Int("max_channel_retries", p.maxChannelRetries),
						)
					} else {
						slog.WarnContext(ctx, "failed to switch to next channel", slog.Any("error", err))
					}
				}
			}
		}

		// Recovery stays inside this logical request; request middlewares and
		// persistence are not replayed when a new candidate round becomes ready.
		if !canRetry {
			if independentOnly || p.exhaustedRecovery == nil {
				break
			}
			recovered, recoveryErr := p.exhaustedRecovery(ctx, llmRequest, lastErr)
			if recoveryErr != nil {
				return nil, p.retainAttemptFailure(ctx, recoveryErr, lastErr)
			}
			if !recovered {
				break
			}
			channelSwitches, localSkips, sameChannelRetries = 0, 0, 0
			recoveryRound = true
			continue
		}

		// Only wait retryDelay when retrying the same channel. Switching to a
		// different channel or skipping a locally rejected channel proceeds immediately.
		if sameChannelRetry && p.retryDelay > 0 {
			if err := waitRetryDelay(ctx, p.retryDelay); err != nil {
				return nil, p.retainAttemptFailure(ctx, err, lastErr)
			}
		}
		slog.WarnContext(ctx, "request process failed, retrying...",
			slog.Any("error", lastErr),
			slog.Int("channel_switches", channelSwitches),
			slog.Int("same_channel_retries", sameChannelRetries),
		)
	}

	return nil, lastErr
}

func (p *pipeline) processRequest(ctx context.Context, request *llm.Request, pinned PinnedAttempt, commitStream func(context.Context) error, afterOutputGate *func(*Result, error)) (result *Result, err error) {
	ctx = withInboundFormat(ctx, request.APIFormat)
	originalWantStream := request.Stream != nil && *request.Stream
	// A router can reserve a slot before transforming the provider request.
	// Raw admission takes ownership; transform/auth errors never reach it.
	if admission, ok := p.Outbound.(interface{ ReleaseUnconsumedAdmission() }); ok {
		defer admission.ReleaseUnconsumedAdmission()
	}

	var httpReq *httpclient.Request
	var executor Executor
	if pinned != nil {
		// Already finalized body and identity. The router runs only per-send
		// admission/persistence; it never transforms, selects, or merges again.
		httpReq, executor, err = pinned(ctx)
	} else {
		httpReq, err = p.Outbound.TransformRequest(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("failed to transform request: %w", err)
		}
		httpReq = httpclient.MergeInboundRequest(httpReq, request.RawRequest)
		httpReq, err = httpclient.FinalizeAuthHeaders(httpReq)
		if err != nil {
			return nil, fmt.Errorf("invalid authentication config: %w", err)
		}
		httpReq, err = p.applyRawRequestMiddlewares(ctx, httpReq)
	}
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)
		return nil, fmt.Errorf("failed to apply raw request middlewares: %w", err)
	}
	if err := context.Cause(ctx); err != nil {
		// Admission may have granted a slot concurrently with cancellation.
		p.applyRawErrorResponseMiddlewares(ctx, err)
		return nil, err
	}

	if pinned == nil {
		executor = p.Executor
		if c, ok := p.Outbound.(ChannelCustomizedExecutor); ok {
			executor = c.CustomizeExecutor(executor)
		}
	}

	effectiveWantStream := request.Stream != nil && *request.Stream

	if observer, ok := p.Outbound.(AttemptObserver); ok {
		if complete := observer.ObserveAttempt(ctx); complete != nil {
			defer func() {
				if err == nil && result != nil && !result.Stream && p.outputReady != nil && afterOutputGate != nil {
					// A late local veto must not establish a successful route for the next turn.
					*afterOutputGate = complete
					return
				}
				complete(result, err)
			}()
		}
	}

	switch {
	case originalWantStream:
		result = &Result{
			Stream: true,
		}

		stream, err := p.stream(ctx, executor, httpReq, p.streamFirstEventTimeout, commitStream)
		if err != nil {
			return nil, fmt.Errorf("failed to stream request: %w", err)
		}

		result.EventStream = stream
	case effectiveWantStream:
		result = &Result{
			Stream: false,
		}

		timeoutCtx, cancel := p.withNonStreamTimeout(ctx)
		response, err := p.autoAggregateStream(timeoutCtx, executor, httpReq)
		cancel()
		if err != nil {
			if p.isNonStreamTimeout(timeoutCtx) && !p.keepAttemptErrorOnTimeout(err) {
				return nil, ErrNonStreamResponseTimeout
			}

			return nil, fmt.Errorf("failed to auto-aggregate streaming response: %w", err)
		}

		result.Response = response
	default:
		result = &Result{
			Stream: false,
		}

		timeoutCtx, cancel := p.withNonStreamTimeout(ctx)
		response, err := p.notStream(timeoutCtx, executor, httpReq)
		cancel()
		if err != nil {
			if p.isNonStreamTimeout(timeoutCtx) && !p.keepAttemptErrorOnTimeout(err) {
				return nil, ErrNonStreamResponseTimeout
			}

			return nil, err
		}

		result.Response = response
	}

	return result, nil
}

// getMaxSameChannelRetries returns the maximum number of same-channel retries.
func (p *pipeline) getMaxSameChannelRetries() int {
	return p.maxSameChannelRetries
}

func isNonRetryable(err error) bool {
	var marker interface{ NonRetryable() bool }
	return errors.As(err, &marker) && marker.NonRetryable()
}

func isLocalSkipError(err error) bool {
	var marker interface{ LocalSkip() bool }
	return errors.As(err, &marker) && marker.LocalSkip()
}
func (p *pipeline) keepAttemptErrorOnTimeout(err error) bool {
	if isNonRetryable(err) || isLocalAdmissionError(err) || PreservedHTTPError(err) != nil {
		return true
	}
	if _, ok := errors.AsType[*llm.ResponseError](err); ok {
		return true
	}
	policy, ok := p.Outbound.(interface{ PreserveAttemptErrorOnTimeout(error) bool })
	return ok && policy.PreserveAttemptErrorOnTimeout(err)
}

func isResponseTimeoutError(err error) bool {
	return errors.Is(err, ErrStreamFirstEventTimeout) || errors.Is(err, ErrNonStreamResponseTimeout)
}

func (p *pipeline) withNonStreamTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.nonStreamTimeout <= 0 {
		return ctx, func() {}
	}

	return context.WithTimeoutCause(ctx, p.nonStreamTimeout, ErrNonStreamResponseTimeout)
}

func (p *pipeline) isNonStreamTimeout(ctx context.Context) bool {
	return p.nonStreamTimeout > 0 && errors.Is(context.Cause(ctx), ErrNonStreamResponseTimeout)
}
