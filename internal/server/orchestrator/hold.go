package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

var (
	ErrNoAvailableCandidates = errors.New("known model has no available candidates")
	ErrHoldCanceled          = errors.New("waiting request canceled by owner")
	ErrHoldDisabled          = errors.New("hold on total failure was disabled")
	// ErrClientTransportOnly is a presentation decision, never an attempt
	// failure or a retry classification. No protocol error body may be written.
	ErrClientTransportOnly = errors.New("terminate generation transport without a response payload")
)

// isInterceptableChatRequest selects ordinary client traffic: an authenticated
// API request on a supported generation entrypoint, whatever the client.
// Monitor/manual probes and panel tests keep one attempt and their real error.
func isInterceptableChatRequest(ctx context.Context, path string) bool {
	if IsSingleProbe(ctx) || contexts.GetSourceOrDefault(ctx, entrequest.SourceAPI) != entrequest.SourceAPI {
		return false
	}
	if key, ok := contexts.GetAPIKey(ctx); !ok || key == nil {
		return false
	}
	switch path {
	case "/v1/chat/completions", "/v1/responses", "/v1/messages", "/anthropic/v1/messages":
		return true
	default:
		return isGeminiGenerationPath(path)
	}
}

// Both Native routes use /models/*action. Match only generation verbs; model
// listing and other actions are not part of this wait policy.
func isGeminiGenerationPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/v1beta/models/")
	if !ok {
		prefix, ok := strings.CutPrefix(path, "/gemini/")
		version, action, found := strings.Cut(prefix, "/models/")
		if !ok || !found || version == "" || strings.Contains(version, "/") {
			return false
		}
		rest = action
	}
	last := rest[strings.LastIndexByte(rest, '/')+1:]
	model, verb, _ := strings.Cut(last, ":")
	return model != "" && (verb == "generateContent" || verb == "streamGenerateContent")
}

// IsHoldRequest is safe before body parsing, after API-key authentication.
// It only bypasses the ordinary total timeout for B, never for A alone.
func IsHoldRequest(ctx context.Context, path string, systemService *biz.SystemService) bool {
	return systemService != nil && isInterceptableChatRequest(ctx, path) && systemService.RetryPolicyOrDefault(authz.WithSystemBypass(ctx, "hold-policy")).HoldOnTotalFailure
}

func IsErrorInterceptionRequest(ctx context.Context, path string, systemService *biz.SystemService) bool {
	if systemService == nil || !isInterceptableChatRequest(ctx, path) {
		return false
	}
	policy := systemService.RetryPolicyOrDefault(authz.WithSystemBypass(ctx, "interception-policy"))
	return policy.OMPErrorInterception || policy.HoldOnTotalFailure
}

type requestHoldKey struct{}

// BeginRequestHold starts B at admission of one logical request, not at the
// first failed attempt (and, for WS, not at the connection upgrade). The
// caller owns cleanup until it has finished consuming the response.
func BeginRequestHold(ctx context.Context, path string, service *biz.SystemService) (context.Context, func()) {
	if service == nil || !isInterceptableChatRequest(ctx, path) {
		return ctx, nil
	}
	started := time.Now()
	epoch := service.HoldEpoch()
	policy := service.RetryPolicyOrDefault(authz.WithSystemBypass(ctx, "hold-policy"))
	if !policy.HoldOnTotalFailure {
		return ctx, nil
	}
	ctx, h := beginRequestHold(ctx, started, policy.HoldMaxWaitSeconds)
	h.watchDisable(epoch)
	return ctx, func() {
		h.stopClock()
		h.cancel(nil)
	}
}

func requestHoldFromContext(ctx context.Context) *requestHold {
	h, _ := ctx.Value(requestHoldKey{}).(*requestHold)
	return h
}

// HasRequestHold reports the admission decision used to bypass the ordinary
// HTTP timeout. Do not re-read the setting half way through the request.
func HasRequestHold(ctx context.Context) bool { return requestHoldFromContext(ctx) != nil }

type holdHeartbeatKey struct{}

// WithHoldHeartbeat installs the HTTP handler's synchronous SSE-comment writer.
// Non-streaming handlers never install a writer and therefore emit zero bytes.
func WithHoldHeartbeat(ctx context.Context, heartbeat func() error) context.Context {
	return context.WithValue(ctx, holdHeartbeatKey{}, heartbeat)
}

type ActiveWait struct {
	ID               string    `json:"id"`
	Model            string    `json:"model"`
	StartedAt        time.Time `json:"startedAt"`
	NextRetryAt      time.Time `json:"nextRetryAt,omitzero"` // only set while sleeping before a retry
	Retrying         bool      `json:"retrying,omitempty"` // recovery has resumed selection/attempts
	LastErrorSummary string    `json:"lastErrorSummary"`
}

type waitEntry struct {
	metadata ActiveWait
	cancel   func(error) bool
}

var activeWaits = struct {
	sync.Mutex
	entries map[string]waitEntry
}{entries: make(map[string]waitEntry)}

func ListActiveWaits() []ActiveWait {
	activeWaits.Lock()
	result := make([]ActiveWait, 0, len(activeWaits.entries))
	for _, entry := range activeWaits.entries {
		result = append(result, entry.metadata)
	}
	activeWaits.Unlock()
	sort.Slice(result, func(i, j int) bool { return result[i].StartedAt.Before(result[j].StartedAt) })
	return result
}

func CancelActiveWait(id string) bool {
	activeWaits.Lock()
	entry, found := activeWaits.entries[id]
	activeWaits.Unlock() // never traverse a context's children under the registry lock
	if found {
		return entry.cancel(ErrHoldCanceled)
	}
	return false
}

type requestHold struct {
	id               string
	state            *PersistenceState
	outbound         *PersistentOutboundTransformer
	selectCandidates pipeline.Middleware
	policy           func(context.Context) *biz.RetryPolicy
	cancel           context.CancelCauseFunc

	// Do not attach the removable deadline to the live stream's transport:
	// transports can copy ctx.Deadline into a socket deadline at dispatch.
	// The parent context (including any independent deadline) stays attached.
	deadline    time.Time
	timer       *time.Timer
	clockMu     sync.Mutex
	clockOff    bool
	stopDisable func() bool
	hasEpoch    bool

	started     time.Time // first recovery registration, NOT the budget origin
	delay       time.Duration
	stopMonitor context.CancelFunc
	monitorDone chan struct{}
	// Tests may shorten timers; production always uses 5s -> 60s backoff.
	initialDelay time.Duration
	pollInterval time.Duration
}

func beginRequestHold(ctx context.Context, started time.Time, seconds int) (context.Context, *requestHold) {
	ctx, cancel := context.WithCancelCause(ctx)
	// The tracing request ID belongs to the HTTP exchange; concurrent WS
	// turns share it. Only this private ID addresses the owner cancel action.
	h := &requestHold{
		id: uuid.NewString(), cancel: cancel,
		initialDelay: 5 * time.Second, pollInterval: 250 * time.Millisecond,
	}
	if seconds > 0 {
		h.deadline = started.Add(time.Duration(seconds) * time.Second)
		if remaining := time.Until(h.deadline); remaining > 0 {
			h.timer = time.AfterFunc(remaining, func() { h.cancelPending(context.DeadlineExceeded) })
		} else {
			cancel(context.DeadlineExceeded)
		}
	}
	return context.WithValue(ctx, requestHoldKey{}, h), h
}

func (h *requestHold) watchDisable(epoch context.Context) {
	h.hasEpoch = true
	h.stopDisable = context.AfterFunc(epoch, func() { h.cancelPending(ErrHoldDisabled) })
	if epoch.Err() != nil {
		h.cancelPending(ErrHoldDisabled)
	}
}

// Clock expiry, owner cancellation and output handoff have one winner. A
// timer callback already queued when Stop runs cannot kill a committed stream.
func (h *requestHold) cancelPending(cause error) bool {
	h.clockMu.Lock()
	defer h.clockMu.Unlock()
	if h.clockOff {
		return false
	}
	h.cancel(cause)
	return true
}

func (h *requestHold) stopClock() {
	h.clockMu.Lock()
	defer h.clockMu.Unlock()
	if h.clockOff {
		return
	}
	h.clockOff = true
	if h.stopDisable != nil {
		h.stopDisable()
	}
	if h.timer != nil {
		h.timer.Stop()
	}
	// A runnable timer callback may not have been scheduled yet.
	if !h.deadline.IsZero() && !time.Now().Before(h.deadline) {
		h.cancel(context.DeadlineExceeded)
	}
}

func (h *requestHold) outputReady(ctx context.Context) error {
	h.stopClock()
	return context.Cause(ctx)
}

func (h *requestHold) unregister() {
	activeWaits.Lock()
	delete(activeWaits.entries, h.id)
	activeWaits.Unlock()
}

func (h *requestHold) finish() {
	h.stopClock()
	if !h.started.IsZero() {
		h.unregister()
	}
	if h.stopMonitor != nil {
		h.stopMonitor()
		<-h.monitorDone
	}
}

func (h *requestHold) monitor(ctx context.Context) {
	defer close(h.monitorDone)
	defer func() {
		if cause := recover(); cause != nil {
			log.Error(ctx, "Panic monitoring request hold", log.Any("panic", cause))
			h.cancelPending(ErrHoldDisabled)
		}
	}()
	ticker := time.NewTicker(h.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Poll only for a live disable while actually in recovery. The
			// admission clock also runs while a selection or Next is blocked.
			if !h.policy(ctx).HoldOnTotalFailure {
				h.cancelPending(ErrHoldDisabled)
				return
			}
		}
	}
}

func (h *requestHold) checkDeadline(ctx context.Context) error {
	if !h.deadline.IsZero() && !time.Now().Before(h.deadline) {
		h.cancelPending(context.DeadlineExceeded)
	}
	return context.Cause(ctx)
}

func (h *requestHold) check(ctx context.Context) error {
	if cause := h.checkDeadline(ctx); cause != nil {
		return cause
	}
	policy := h.policy(ctx)
	if !policy.HoldOnTotalFailure {
		h.cancelPending(ErrHoldDisabled)
		return ErrHoldDisabled
	}
	return nil
}

func (h *requestHold) start(ctx context.Context) {
	if h.started.IsZero() {
		h.started = time.Now()
		// Production holds subscribe directly to SystemService.HoldEpoch(),
		// so no 250ms polling goroutine is needed unless a test omitted watchDisable.
		if !h.hasEpoch {
			h.monitorDone = make(chan struct{})
			var monitorCtx context.Context
			monitorCtx, h.stopMonitor = context.WithCancel(ctx)
			go h.monitor(monitorCtx)
		}
	}
}

func holdableFailure(err error) bool {
	if err == nil || errors.Is(err, biz.ErrManagedRouteDenied) || errors.Is(err, context.Canceled) || httpclient.IsContextDeadline(err) ||
		LocalAdmissionError(err) || errors.Is(err, transformer.ErrInvalidRequest) ||
		errors.Is(err, pipeline.ErrPreCommitBufferExceeded) || errors.Is(err, httpclient.ErrStreamEventTooLarge) {
		return false
	}
	var nonRetryable interface{ NonRetryable() bool }
	if errors.As(err, &nonRetryable) && nonRetryable.NonRetryable() {
		return false
	}
	if errors.Is(err, ErrNoAvailableCandidates) || errors.Is(err, errSkipCandidateByCircuitBreaker) || isChannelQueueError(err) || isLocalRPMExhaustedError(err) || isProviderCooldown(err) {
		return true
	}
	var quotaErr *QuotaExhaustedError
	if errors.As(err, &quotaErr) {
		return true
	}
	if errors.Is(err, pipeline.ErrEmptyResponse) || errors.Is(err, pipeline.ErrEmptyStreamChunks) || errors.Is(err, pipeline.ErrEmptyAggregatedBody) || errors.Is(err, pipeline.ErrStreamFirstEventTimeout) || errors.Is(err, pipeline.ErrNonStreamResponseTimeout) {
		return true
	}
	return pipeline.IsUpstreamError(err)
}

// A failure can require silence even when retrying it is forbidden. Do not
// use this predicate to grant another attempt or expand a candidate set.
func quietGenerationFailure(ctx context.Context, err error) bool {
	if err == nil || errors.Is(err, biz.ErrManagedRouteDenied) || errors.Is(err, biz.ErrInvalidModel) || LocalAdmissionError(err) {
		return false
	}
	// A canceled wait may retain a prior provider failure for audit. That
	// diagnostic is not a new response to deliver after the client stopped.
	if ctx.Err() != nil && (errors.Is(err, ctx.Err()) || errors.Is(err, context.Cause(ctx))) {
		return true
	}
	if pipeline.IsUpstreamPolicyRejection(err) {
		return false
	}
	return pipeline.IsUpstreamError(err) || holdableFailure(err) ||
		errors.Is(err, pipeline.ErrPreCommitBufferExceeded) || errors.Is(err, httpclient.ErrStreamEventTooLarge)
}

func holdRetryAfter(err error, now time.Time) time.Duration {
	if cooling, ok := errors.AsType[*routesCoolingError](err); ok && !cooling.until.IsZero() {
		return max(0, cooling.until.Sub(now))
	}
	delay, _ := providerDelay(err, now)
	return delay
}

func holdErrorSummary(err error) string {
	// Never store prompt, provider body, credentials or arbitrary provider text.
	if errors.Is(err, ErrNoAvailableCandidates) {
		return ErrNoAvailableCandidates.Error()
	}
	if status := ExtractStatusCodeFromError(err); status != 0 {
		return fmt.Sprintf("upstream HTTP %d", status)
	}
	return "temporary upstream failure"
}

func (h *requestHold) register(next time.Time, err error) {
	activeWaits.Lock()
	defer activeWaits.Unlock()
	activeWaits.entries[h.id] = waitEntry{
		metadata: ActiveWait{
			ID: h.id, Model: h.state.OriginalModel, StartedAt: h.started,
			NextRetryAt: next, Retrying: next.IsZero(), LastErrorSummary: holdErrorSummary(err),
		},
		cancel: h.cancelPending,
	}
}

// A retry that cannot start inside the remaining window is not a reason to
// keep the request open. Return false, nil to preserve the last real failure.
func (h *requestHold) pause(ctx context.Context, err error) (bool, error) {
	if err := h.check(ctx); err != nil {
		return false, err
	}
	if h.delay == 0 {
		h.delay = h.initialDelay
	} else {
		h.delay = min(h.delay*2, 60*time.Second)
	}
	now := time.Now()
	delay := max(h.delay, holdRetryAfter(err, now))
	next := now.Add(delay)
	if !h.deadline.IsZero() && !next.Before(h.deadline) {
		return false, nil
	}
	if deadline, ok := ctx.Deadline(); ok && !next.Before(deadline) {
		return false, nil
	}
	h.start(ctx)
	h.register(next, err)
	leave := trackRequestStage(ctx, activityRecovering)
	defer leave()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, context.Cause(ctx)
		case <-timer.C:
			err := h.check(ctx)
			return err == nil, err
		case <-heartbeat.C:
			if write, ok := ctx.Value(holdHeartbeatKey{}).(func() error); ok {
				if err := write(); err != nil {
					h.cancel(err)
					return false, err
				}
			}
		}
	}
}

func (h *requestHold) recover(ctx context.Context, req *llm.Request, lastErr error) (bool, error) {
	if req == nil || h.state.AXOHistoryError != nil {
		return false, nil
	}
	if !holdableFailure(lastErr) {
		return false, nil
	}
	// Attempt hooks retain the real failure; hold cancellation must not replace it.
	h.state.RequestExec = nil
	r := h.state.preOutput
	// Finish the untried tail on every sweep, including after a backoff.
	// The selector still rechecks live authorization and ranking.
	// Even when every route was tried, check availability before applying
	// an individual channel's Retry-After to the entire recovery round.
	fresh := r != nil && (len(r.untouched) > 0 || len(r.cooldowns) > 0) && h.state.CurrentCandidate != nil
	pauseErr := lastErr
	for {
		if fresh {
			if err := h.check(ctx); err != nil {
				return false, err
			}
			h.start(ctx)
		} else if retry, err := h.pause(ctx, pauseErr); !retry {
			// Never discard the underlying wire status/cooldown on timeout.
			if errors.Is(err, context.DeadlineExceeded) && holdRetryAfter(lastErr, time.Now()) > 0 {
				return false, errors.Join(err, lastErr)
			}
			return false, err
		}
		// Keep the owner's cancellation/release guard across a recovery round,
		// without presenting the previous pause's retry timestamp as current.
		h.register(time.Time{}, pauseErr)
		h.outbound.resetPassThroughStreamState()
		h.state.ChannelModelsCandidates = nil
		h.state.CurrentCandidateIndex, h.state.CurrentModelIndex = 0, 0
		h.state.CurrentCandidate = nil
		h.state.PassThroughApplied = false
		h.state.RawProviderResponse = nil
		h.state.RawProviderRequest = nil
		h.state.StreamCompleted = false
		req.Model = h.state.OriginalModel
		req.Stream = h.state.OriginalRequestStream
		if r != nil {
			r.freshOnly = fresh
		}
		_, err := h.selectCandidates.OnInboundLlmRequest(ctx, req)
		if r != nil {
			r.freshOnly = false
		}
		if checkErr := h.check(ctx); checkErr != nil {
			return false, checkErr
		}
		if err == nil {
			// Selection starts a new round, not a new logical request. Keep a
			// previously exhausted one-shot site excluded, even after a backup failed.
			if h.state.duduExcludedID != 0 || r != nil {
				h.state.CurrentCandidateIndex = h.state.nextCandidateIndex(0)
				if h.state.CurrentCandidateIndex == len(h.state.ChannelModelsCandidates) {
					return false, nil
				}
			}
			return true, nil
		}
		if errors.Is(err, errOnlyExcludedSite) {
			return false, nil // return the last real failure, not a selector error
		}
		if errors.Is(err, errNoUntouchedRoute) || errors.Is(err, errRoutesCooling) {
			if errors.Is(err, errRoutesCooling) {
				// All remaining routes are cooling: wait until the earliest one
				// expires, not the last attempted route's Retry-After.
				pauseErr = err
			} else {
				// A tried route is ready. Apply only the ordinary round backoff.
				pauseErr = nil
			}
			fresh = false
			continue
		}
		fresh = false
		if !holdableFailure(err) {
			return false, err
		}
		pauseErr = err
	}
}

type holdContextStream struct {
	streams.Stream[*httpclient.StreamEvent]
	cancel context.CancelFunc
}

func (s *holdContextStream) Close() error {
	defer s.cancel()
	return s.Stream.Close()
}
