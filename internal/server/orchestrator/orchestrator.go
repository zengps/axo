package orchestrator

import (
	"context"
	"errors"
	"time"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ingress/omp"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/metrics"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/pipeline/cc"
	"github.com/looplj/axonhub/llm/pipeline/stream"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func NewChatCompletionOrchestrator(
	channelService *biz.ChannelService,
	defaultSelector *DefaultSelector,
	requestService *biz.RequestService,
	httpClient *httpclient.HttpClient,
	inbound transformer.Inbound,
	systemService *biz.SystemService,
	usageLogService *biz.UsageLogService,
	promptService *biz.PromptService,
	quotaService *biz.QuotaService,
	promptProtectionRuleService *biz.PromptProtectionRuleService,
	liveStreamRegistry *biz.LiveStreamRegistry,
	channelLimiterManager *ChannelLimiterManager,
	quotaProvider ProviderQuotaStatusProvider,
) *ChatCompletionOrchestrator {
	rateLimitTracker := NewChannelRequestTracker()

	channelService.SetChannelLimiterForgetter(channelLimiterManager)

	channelLimiterMetrics, err := NewChannelLimiterMetrics(metrics.Meter, channelLimiterManager)
	if err != nil {
		log.Warn(context.Background(), "failed to register channel limiter metrics, continuing without them", log.Cause(err))
		channelLimiterMetrics = nil
	}

	// Initialize model circuit breaker
	modelCircuitBreaker := biz.NewModelCircuitBreaker()

	rateLimitStrategy := NewRateLimitAwareStrategy(rateLimitTracker, channelLimiterManager)
	quotaStrategy := NewQuotaAwareStrategy(quotaProvider, systemService)

	adaptiveLoadBalancer := NewLoadBalancer(systemService, channelService,
		NewErrorAwareStrategy(channelService),
		NewWeightRoundRobinStrategy(channelService),
		NewLatencyAwareStrategy(channelService),
		rateLimitStrategy,
		quotaStrategy,
	)

	failoverLoadBalancer := NewLoadBalancer(systemService, channelService,
		NewWeightStrategy(), NewRandomStrategy(), newFailoverBurstStrategy(rateLimitTracker, channelLimiterManager), quotaStrategy).WithGroupFailover(channelService.GroupFailover)

	circuitBreakerLoadBalancer := NewLoadBalancer(systemService, channelService,
		NewWeightStrategy(), NewModelAwareCircuitBreakerStrategy(modelCircuitBreaker), rateLimitStrategy, quotaStrategy)

	roundRobinHealthFilter := NewRoundRobinHealthStrategy(channelService)
	roundRobinLoadBalancer := NewLoadBalancer(systemService, channelService,
		NewRoundRobinStrategy(channelService),
		rateLimitStrategy,
		quotaStrategy,
	).WithoutWeightTieBreaker().WithRoundRobinHealthFilter(roundRobinHealthFilter)

	return &ChatCompletionOrchestrator{
		Inbound:            inbound,
		RequestService:     requestService,
		ChannelService:     channelService,
		SystemService:      systemService,
		UsageLogService:    usageLogService,
		QuotaService:       quotaService,
		LiveStreamRegistry: liveStreamRegistry,
		PromptProvider:     promptService,
		PromptProtecter:    promptProtectionRuleService,
		Middlewares: []pipeline.Middleware{
			cc.SystemCacheCompatibility(),
			stream.EnsureUsage(),
		},
		PipelineFactory:            pipeline.NewFactory(httpClient),
		ModelMapper:                NewModelMapper(),
		channelSelector:            defaultSelector,
		channelLimiterManager:      channelLimiterManager,
		channelLimiterMetrics:      channelLimiterMetrics,
		rateLimitTracker:           rateLimitTracker,
		adaptiveLoadBalancer:       adaptiveLoadBalancer,
		failoverLoadBalancer:       failoverLoadBalancer,
		circuitBreakerLoadBalancer: circuitBreakerLoadBalancer,
		roundRobinLoadBalancer:     roundRobinLoadBalancer,
		modelCircuitBreaker:        modelCircuitBreaker,
		quotaProvider:              quotaProvider,
		proxy:                      nil,
		responsesSessions:          newResponsesSessionStore(requestService.LoadCompletedResponsesSession),
	}
}

type ChatCompletionOrchestrator struct {
	Inbound            transformer.Inbound
	RequestService     *biz.RequestService
	ChannelService     *biz.ChannelService
	SystemService      *biz.SystemService
	UsageLogService    *biz.UsageLogService
	QuotaService       *biz.QuotaService
	LiveStreamRegistry *biz.LiveStreamRegistry
	PromptProvider     PromptProvider
	PromptProtecter    PromptProtecter
	Middlewares        []pipeline.Middleware
	PipelineFactory    *pipeline.Factory
	ModelMapper        *ModelMapper

	// The runtime fields.

	// The default selector is retained for hold recovery classification and refresh.
	channelSelector            CandidateSelector
	adaptiveLoadBalancer       *LoadBalancer
	failoverLoadBalancer       *LoadBalancer
	circuitBreakerLoadBalancer *LoadBalancer
	roundRobinLoadBalancer     *LoadBalancer
	// channelLimiterManager owns per-channel concurrency admission control and
	// supplies in-flight / queue stats to the rate-limit-aware load-balancer strategy.
	channelLimiterManager *ChannelLimiterManager
	// channelLimiterMetrics emits OTel metrics for the limiter (gauges + counters
	// + histogram). May be nil in test setups that skip metric registration.
	channelLimiterMetrics *ChannelLimiterMetrics
	// The rate limit tracker for rate limit aware load balancing.
	rateLimitTracker *ChannelRequestTracker
	// The model circuit breaker for circuit-breaker load balancing.
	modelCircuitBreaker *biz.ModelCircuitBreaker
	// The provider quota status provider for quota-aware load balancing and selection.
	quotaProvider ProviderQuotaStatusProvider

	// proxy is the proxy configuration for testing
	// If set, it will override the channel's default proxy configuration
	proxy *httpclient.ProxyConfig

	responsesSessions *responsesSessionStore
}

func (processor *ChatCompletionOrchestrator) WithChannelSelector(selector CandidateSelector) *ChatCompletionOrchestrator {
	c := *processor
	c.channelSelector = selector

	return &c
}

func (processor *ChatCompletionOrchestrator) WithAllowedChannels(allowedChannelIDs []int) *ChatCompletionOrchestrator {
	c := *processor
	c.channelSelector = WithSelectedChannelsSelector(processor.channelSelector, allowedChannelIDs)

	return &c
}

func (processor *ChatCompletionOrchestrator) WithProxy(proxy *httpclient.ProxyConfig) *ChatCompletionOrchestrator {
	c := *processor
	c.proxy = proxy

	return &c
}

type ChatCompletionResult struct {
	// Intercepted is the request's admission decision, including for errors.
	// Presenters must not consult a possibly changed policy to infer provenance.
	Intercepted          bool
	ChatCompletion       *httpclient.Response
	ChatCompletionStream streams.Stream[*httpclient.StreamEvent]
}

func (processor *ChatCompletionOrchestrator) Process(ctx context.Context, request *httpclient.Request) (ChatCompletionResult, error) {
	started := time.Now() // direct Process callers have no admission middleware
	bench, _ := processor.channelSelector.(*benchSelector)
	var finishActivity func()
	if bench != nil {
		ctx = context.WithValue(ctx, singleProbeContextKey{}, true)
		if err := bench.prepare(ctx, request, processor.responsesSessions); err != nil {
			return ChatCompletionResult{}, err
		}
		// BenchPin authenticates each turn separately, including tool continuations.
		projectID, _ := contexts.GetProjectID(ctx)
		ctx, finishActivity = startRequestActivity(ctx, projectID, true)
	} else {
		ctx, finishActivity = beginRequestActivity(ctx)
	}
	// HTTP and WS callers already own presence through response delivery. Only
	// direct Process callers transfer their new ownership to the returned stream.
	defer func() {
		if finishActivity != nil {
			finishActivity()
		}
	}()
	apiKey, _ := contexts.GetAPIKey(ctx)
	ompClient := apiKey != nil && axo.ClientProfile(apiKey.ID) == "omp"
	var originalRaw *httpclient.Request
	if ompClient && request != nil {
		ctx = omp.WithToolNameState(ctx)
		copy := *request
		copy.Body = append([]byte(nil), request.Body...)
		copy.Headers = request.Headers.Clone()
		originalRaw = &copy
	}
	// Session preparation can resolve private references or normalize items.
	// Keep the client's immutable input for the optional replay safety check.
	var native *nativeTurn
	if source, set := contexts.GetSource(ctx); set && source == entrequest.SourceAPI &&
		request != nil && request.Method == "POST" && request.Path == "/v1/responses" && len(request.Query) == 0 &&
		shared.IsResponsesAPI(ctx) && !shared.IsResponsesWebSocket(ctx) && isInterceptableChatRequest(ctx, request.Path) {
		native = &nativeTurn{original: request.Body, quota: processor.QuotaService}
	}
	var preparedResponsesBody []byte
	var clientResponsesEffort *reasoningEffortEvidence
	if !ompClient && (apiKey == nil || apiKey.ManagedRecipientID == nil) && shared.IsResponsesAPI(ctx) && request != nil && processor.responsesSessions != nil {
		// Session preparation can re-encode JSON. Capture effort provenance
		// first so a duplicate key collapsed by that step is never credited.
		// Responses and Compact share the same effort path.
		evidence := clientReasoningEffortEvidence(request.Body, &httpclient.Request{APIFormat: llm.APIFormatOpenAIResponse.String()})
		clientResponsesEffort = &evidence
		var sessionID string
		preparedResponsesBody, sessionID = processor.responsesSessions.prepare(ctx, request.Body)
		request.Body = preparedResponsesBody
		ctx = shared.WithSessionID(ctx, sessionID)
	}

	// API key providers cannot return a derived context, so install the shared
	// request container before provider selection mutates it.
	ctx = contexts.EnsureContainer(ctx)

	// The context is system bypassed to allow the orchestrator to access the system settings.
	ctx = authz.WithSystemBypass(ctx, "process-chat-completion")

	// Get retry policy from system settings.
	eligible := request != nil && isInterceptableChatRequest(ctx, request.Path)
	var epoch context.Context
	if eligible && !HasRequestHold(ctx) {
		epoch = processor.SystemService.HoldEpoch()
	}
	retryPolicy := processor.SystemService.RetryPolicyOrDefault(ctx)

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "chat request received",
			inboundRequestDebugFields(request, retryPolicy)...,
		)
	}

	state := &PersistenceState{
		AXOOriginalRaw:      originalRaw,
		APIKey:              apiKey,
		RequestService:      processor.RequestService,
		UsageLogService:     processor.UsageLogService,
		SystemService:       processor.SystemService,
		ChannelService:      processor.ChannelService,
		PromptProvider:      processor.PromptProvider,
		PromptProtecter:     processor.PromptProtecter,
		RetryPolicyProvider: processor.SystemService,
		CandidateSelector:   processor.channelSelector,
		capacity: failoverCapacity{manager: processor.channelLimiterManager, tracker: processor.rateLimitTracker,
			metrics: processor.channelLimiterMetrics, quota: processor.quotaProvider},
		LoadBalancers: map[string]*LoadBalancer{
			biz.LoadBalancerStrategyAdaptive:       processor.adaptiveLoadBalancer,
			biz.LoadBalancerStrategyFailover:       processor.failoverLoadBalancer,
			biz.LoadBalancerStrategyCircuitBreaker: processor.circuitBreakerLoadBalancer,
			biz.LoadBalancerStrategyRoundRobin:     processor.roundRobinLoadBalancer,
		},
		RoutingPolicy:         deriveRoutingPolicy(retryPolicy, apiKey, nil),
		ModelMapper:           processor.ModelMapper,
		Proxy:                 processor.proxy,
		CurrentCandidateIndex: 0,
	}
	state.clientResponsesEffort = clientResponsesEffort
	state.nativeTurn = native
	if bench != nil {
		// Retain per-execution timings but no selection counts, health
		// publication, group feedback or automatic credential mutations.
		state.LoadBalancers = nil
		state.ChannelService = nil
	}

	var pipelineOpts []pipeline.Option
	// B (hold) implies A (pre-output isolation), while A alone keeps the route timeout.
	var hold *requestHold
	var cancelDispatch context.CancelFunc
	if eligible {
		hold = requestHoldFromContext(ctx)
		if hold != nil {
			// The handler owns the admission context through response delivery;
			// releasing pipeline resources must not cancel its HTTP/WS writer.
			ctx, cancelDispatch = context.WithCancel(ctx)
		} else if retryPolicy.HoldOnTotalFailure {
			ctx, hold = beginRequestHold(ctx, started, retryPolicy.HoldMaxWaitSeconds)
			hold.watchDisable(epoch)
			cancelDispatch = func() { hold.cancel(nil) }
		}
	}
	interceptRequest := eligible && (hold != nil || retryPolicy.OMPErrorInterception)
	if interceptRequest || apiKey != nil && apiKey.ManagedRecipientID != nil {
		if selector, ok := processor.channelSelector.(*DefaultSelector); ok {
			state.ModelEligibility = selector.IsModelEligibleForRequest
		}
	}
	if interceptRequest {
		state.preOutput = &preOutputRoutes{}
		pipelineOpts = append(pipelineOpts, pipeline.WithErrorInterception())
	}

	if retryPolicy.Enabled {
		if !IsSingleProbe(ctx) {
			pipelineOpts = append(pipelineOpts, pipeline.WithRetry(
				retryPolicy.MaxChannelRetries,
				retryPolicy.MaxSingleChannelRetries,
				time.Duration(retryPolicy.RetryDelayMs)*time.Millisecond,
			))
		} else if retryPolicy.EmptyResponseDetection {
			// Preserve pre-reading through metadata-only preludes, without
			// granting another dispatch, a recovery wait or quiet errors.
			pipelineOpts = append(pipelineOpts, pipeline.WithErrorInterception())
		}

		if retryPolicy.EmptyResponseDetection {
			pipelineOpts = append(pipelineOpts, pipeline.WithEmptyResponseDetection())
		}

		pipelineOpts = append(pipelineOpts, pipeline.WithResponseTimeouts(
			time.Duration(retryPolicy.StreamFirstEventTimeoutSeconds)*time.Second,
			time.Duration(retryPolicy.NonStreamResponseTimeoutSeconds)*time.Second,
		))
	}

	var middlewares []pipeline.Middleware

	// Add global middlewares
	middlewares = append(middlewares, processor.Middlewares...)
	middlewares = append(middlewares, newBillingSystemMessageMiddleware(state))

	inbound, outbound := NewPersistentTransformers(state, processor.Inbound, middlewares...)
	candidateSelection := selectCandidates(inbound, processor.quotaProvider, processor.SystemService)

	// Add inbound middlewares (executed after inbound.TransformRequest)
	middlewares = append(middlewares,
		enforceQuota(inbound, processor.QuotaService),
		applyAutoReasoningEffort(processor.SystemService),
		checkApiKeyModelAccess(inbound),
		applyModelMapping(inbound),
		candidateSelection,
		injectPrompts(inbound),
		protectPrompts(inbound),
		// Response pass-through middlewares run before persistRequest so the raw provider
		// response is saved when pass-through is enabled.
		applyPassThroughResponse(outbound, processor.SystemService),
		applyPassThroughStream(outbound, processor.SystemService),
		persistRequest(inbound),
	)

	// Add outbound middlewares (executed after outbound.TransformRequest)
	middlewares = append(middlewares,
		// applyPassThroughBody runs first so that override operations can still modify the pass-through body.
		applyPassThroughRequestBody(outbound, processor.SystemService),
		// Codex Responses metadata must travel with a pass-through body so compatible
		// upstreams preserve the client's protocol behavior.
		applyPassThroughRequestHeaders(outbound),
		applyOverrideRequestBody(outbound),
		// applyUserAgentPassThrough runs before header overrides to set the initial
		// User-Agent value (either from client pass-through or default "axonhub/1.0").
		// This allows override headers to modify the User-Agent if configured.
		applyUserAgentPassThrough(outbound, processor.SystemService),
		applyOverrideRequestHeaders(outbound),
		// Remove transport-incompatible fields after pass-through and overrides,
		// so persistence and execution observe the same provider request.
		finalizeTransportRequest(outbound),
	)
	if bench != nil {
		middlewares = append(middlewares, bench.verifyWire())
	}
	// Only these per-attempt hooks may be repeated for a pinned generation.
	// In particular, no raw-body substitution or auth/header override is replayed.
	admissionStart := len(middlewares)
	middlewares = append(middlewares,

		// Unified performance tracking middleware.
		withPerformanceRecording(outbound),

		withModelCircuitBreaker(outbound, processor.modelCircuitBreaker),

		// The request execution middleware must be the final middleware
		// to ensure that the request execution is created with the correct request bodys.
		persistRequestExecution(outbound),

		// Forward the events to the live streaming.
		withLivePreview(state, processor.SystemService, processor.LiveStreamRegistry),

		// Per-channel concurrency admission runs before RPM admission so a locally
		// rejected queue attempt does not consume RPM for a request that never
		// reached upstream.
		withChannelLimiter(outbound, processor.channelLimiterManager, processor.channelLimiterMetrics),
		recheckGroupAfterQueue(state),
		// Strict single-instance RPM admission for every outbound attempt.
		withRateLimitAdmission(outbound, processor.rateLimitTracker),
		// Rate limit tracking middleware for TPM and provider cooldown signals.
		withRateLimitTracking(outbound, processor.rateLimitTracker),

		// Response pass-through capture middlewares must be last in the outbound list
		// so they run first in reverse order (before any other OnOutboundRawResponse/OnOutboundRawStream handlers).
		captureRawProviderResponse(outbound, processor.SystemService),
		captureRawProviderStream(outbound, processor.SystemService),
	)
	if native != nil {
		native.admission = middlewares[admissionStart:]
	}

	if hold != nil {
		hold.state = state
		hold.policy = processor.SystemService.RetryPolicyOrDefault
		hold.outbound = outbound
		hold.selectCandidates = candidateSelection
		pipelineOpts = append(pipelineOpts, pipeline.WithExhaustedRecovery(hold.recover), pipeline.WithOutputReady(hold.outputReady))
		defer hold.finish()
		if err := hold.checkDeadline(ctx); err != nil {
			cancelDispatch()
			return ChatCompletionResult{Intercepted: true}, errors.Join(ErrClientTransportOnly, err)
		}
	}

	pipelineOpts = append(pipelineOpts, pipeline.WithMiddlewares(middlewares...))
	pipe := processor.PipelineFactory.Pipeline(
		inbound,
		outbound,
		pipelineOpts...,
	)

	result, err := pipe.Process(ctx, request)
	if err != nil {
		if native != nil && native.settleErr != nil {
			err = errors.Join(native.settleErr, err)
		}
		if hold != nil {
			// Transports may report ctx.Err() instead of the logical request's
			// cancellation cause. Keep independently classified wire failures.
			if ctx.Err() == context.Canceled && errors.Is(err, context.Canceled) && !errors.Is(err, context.Cause(ctx)) {
				err = errors.Join(err, context.Cause(ctx))
			}
			defer cancelDispatch()
		}
		// Decide on the original failure, before wire preservation, hiding or
		// protocol-specific conversion can strip its upstream provenance.
		// Pinned refusals have already passed the HTTP or SSE gate and bypass
		// the ordinary finalizer. Don't re-parse an SSE event as an HTTP 400.
		// A Codex-only cap permits local OMP recovery, never a paid compact.
		if refusal, ok := errors.AsType[*nativeRefusal](err); ok && !refusal.allowed && !refusal.route.continuing &&
			state.AXOOriginalRaw != nil && native.settleErr == nil && ompBilingualCap(providerDetail(err).Message) &&
			outbound.ompTurnWireError(pipeline.WrapUpstreamError(refusal.error)) != nil {
			err = ompTurnLimit{err}
		}
		_, compactLocally := errors.AsType[ompTurnLimit](err)
		compactLocally = compactLocally && eligible && ompClient && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
		quiet := !compactLocally && interceptRequest && state.AXOHistoryError == nil && quietGenerationFailure(ctx, err)
		persistCtx, cancel := xcontext.DetachWithTimeout(ctx, time.Second*10)

		// Update the last request execution status based on error if it exists
		// This ensures that when retry fails completely, the last execution is properly marked
		if requestExec := outbound.GetRequestExecution(); requestExec != nil {
			if !native.settled(requestExec.ID) {
				if updateErr := persistRequestExecutionFailure(
					persistCtx,
					processor.RequestService,
					requestExec.ID,
					err,
					nil,
					outbound.emptyAttemptUsageFor(requestExec.ID),
				); updateErr != nil {
					log.Warn(persistCtx, "Failed to update request execution status from error", log.Cause(updateErr))
				}
			}
			maybeEvaluateChannelAPIKeyRulesOnFailure(persistCtx, outbound, err)
		}
		cancel()

		// Recovery is over. Interception affects the response, not how long the
		// request stays open or which failure is recorded.
		if quiet {
			err = errors.Join(ErrClientTransportOnly, err)
		}

		if request := outbound.GetRequest(); request != nil {
			statusCtx, statusCancel := xcontext.DetachWithTimeout(ctx, time.Second*10)
			statusErr := err
			if errors.Is(err, ErrHoldCanceled) {
				statusErr = errors.Join(context.Canceled, err)
			}
			if updateErr := processor.RequestService.UpdateRequestStatusFromError(
				statusCtx,
				request.ID,
				statusErr,
			); updateErr != nil {
				log.Warn(statusCtx, "Failed to update request status from error", log.Cause(updateErr))
			}
			statusCancel()
		}
		if compactLocally {
			// Only the client owns this history. Persist the provider failure above,
			// then send a protocol error OMP handles as local overflow, without
			// forwarding the diagnostic or attempting another generation here.
			err = &llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{
				Type: "invalid_request_error", Code: "context_length_exceeded",
				Message: "Prompt is too long: conversation turn limit reached. Compact the context to continue.",
			}}
		}
		return ChatCompletionResult{Intercepted: interceptRequest}, err
	}

	// Return result based on stream type
	if result.Stream {
		if hold != nil {
			result.EventStream = &holdContextStream{Stream: result.EventStream, cancel: cancelDispatch}
		}
		if preparedResponsesBody != nil {
			result.EventStream = processor.responsesSessions.wrapStream(ctx, preparedResponsesBody, result.EventStream)
		}
		if finishActivity != nil {
			result.EventStream = &requestActivityStream{Stream: result.EventStream, finish: finishActivity}
			finishActivity = nil // transferred to the stream until EOF/Close
		}
		return ChatCompletionResult{
			Intercepted:          interceptRequest,
			ChatCompletion:       nil,
			ChatCompletionStream: result.EventStream,
		}, nil
	}
	if hold != nil {
		cancelDispatch()
	}
	if preparedResponsesBody != nil && result.Response != nil {
		processor.responsesSessions.record(ctx, preparedResponsesBody, result.Response.Body)
	}

	return ChatCompletionResult{
		Intercepted:          interceptRequest,
		ChatCompletion:       result.Response,
		ChatCompletionStream: nil,
	}, nil
}

func maybeEvaluateChannelAPIKeyRulesOnFailure(
	ctx context.Context,
	outbound *PersistentOutboundTransformer,
	rawErr error,
) {
	if outbound == nil || outbound.state == nil || outbound.state.ChannelService == nil || LocalAdmissionError(rawErr) || isProviderCooldown(rawErr) {
		return
	}
	if outbound.state.Perf != nil && outbound.state.Perf.RequestCompleted {
		return
	}

	channel := outbound.GetCurrentChannel()
	if channel == nil {
		return
	}

	apiKey, ok := contexts.GetChannelAPIKey(ctx)
	if !ok && outbound.state.Perf != nil {
		apiKey = outbound.state.Perf.APIKey
	}
	if apiKey == "" {
		return
	}

	outbound.state.ChannelService.EvaluateAPIKeyRulesForFailure(
		ctx,
		channel.ID,
		apiKey,
		ExtractErrorCode(rawErr),
		extractErrorMessageForMatching(rawErr),
	)
}
