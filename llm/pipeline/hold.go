package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// ExhaustedRecovery waits for capacity and refreshes the outbound candidates.
// It runs inside one Process call, after the ordinary attempt budget is exhausted
// and only before the pipeline has returned any successful output to its caller.
// Returning false preserves the last failure; an error terminates the request.
type ExhaustedRecovery func(context.Context, *llm.Request, error) (bool, error)

func WithExhaustedRecovery(recover ExhaustedRecovery) Option {
	return func(p *pipeline) {
		p.exhaustedRecovery = recover
		p.interceptErrors = true
	}
}

// WithOutputReady notifies the owner once a live stream passes the pre-read
// gate, before presentation wraps it. Internally streamed non-stream responses
// notify only after aggregation. Neither a rejected handoff nor a subsequent
// presentation failure may start another attempt.
func WithOutputReady(ready func(context.Context) error) Option {
	return func(p *pipeline) {
		p.outputReady = ready
		p.interceptErrors = true
	}
}

// WithErrorInterception keeps attempt metadata private until meaningful output
// or a genuine successful terminal event, even when ordinary retries are off.
func WithErrorInterception() Option {
	return func(p *pipeline) { p.interceptErrors = true }
}

func waitRetryDelay(ctx context.Context, delayDuration time.Duration) error {
	timer := time.NewTimer(delayDuration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return nil
	}
}

// Only an intercepted wait's termination inherits the previous attempt for
// audit. Reauthorization, validation, or a new provider failure stands alone.
func (p *pipeline) retainAttemptFailure(ctx context.Context, cause, lastErr error) error {
	if !p.interceptErrors || lastErr == nil || errors.Is(cause, lastErr) || IsUpstreamError(cause) || isLocalAdmissionError(cause) {
		return cause
	}
	if _, ok := errors.AsType[*llm.ResponseError](cause); ok {
		return cause
	}
	if _, ok := errors.AsType[*httpclient.Error](cause); ok {
		return cause
	}
	stopped := errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded)
	if ctxCause := context.Cause(ctx); ctxCause != nil {
		stopped = stopped || errors.Is(cause, ctxCause) || errors.Is(cause, ctx.Err())
	}
	if !stopped {
		return cause
	}
	return fmt.Errorf("%w: last attempt: %w", cause, lastErr)
}
