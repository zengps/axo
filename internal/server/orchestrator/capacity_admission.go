package orchestrator

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/providerquotastatus"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/biz/provider_quota"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type capacitySpillMode uint8

const (
	capacitySpillNone capacitySpillMode = iota
	capacitySpillPortable
	capacitySpillResponsesTools
	capacitySpillOMPHistory
)

// One request's existing authorized order. A reservation is not an upstream
// attempt: the raw middleware takes its slot only after transformation succeeds.
type failoverCapacity struct {
	manager    *ChannelLimiterManager
	tracker    *ChannelRequestTracker
	metrics    *ChannelLimiterMetrics
	quota      ProviderQuotaStatusProvider
	settings   *biz.QuotaEnforcementSettings
	mode       capacitySpillMode
	order      []*ChannelModelsCandidate
	balancer   *LoadBalancer
	choose     bool
	credit     bool
	reservedID int
	reserved   *ChannelLimiter
}

func automaticSelector(s CandidateSelector) *DefaultSelector {
	selector, _ := s.(*DefaultSelector)
	return selector
}

func (s *PersistenceState) admissionSpillMode(ctx context.Context, req *llm.Request) capacitySpillMode {
	if s.capacity.manager == nil || s.APIKey == nil || s.APIKey.ManagedRecipientID != nil || s.managedResponseChannelID != 0 || s.Proxy != nil || automaticSelector(s.CandidateSelector) == nil || IsSingleProbe(ctx) || contexts.GetSourceOrDefault(ctx, entrequest.SourceAPI) != entrequest.SourceAPI || req == nil || len(req.Messages) == 0 {
		return capacitySpillNone
	}
	mode := capacitySpillPortable
	for _, tool := range req.Tools {
		switch tool.Type {
		case llm.ToolTypeFunction:
		case llm.ToolTypeResponsesCustomTool:
			mode = capacitySpillResponsesTools
		default:
			return capacitySpillNone
		}
	}
	if mode == capacitySpillPortable && containsResponseCustomToolMessages(req.Messages) {
		mode = capacitySpillResponsesTools
	}
	if portableRoutingHistory(req) {
		return mode
	}
	// OMP Messages can carry inline reasoning from previous Responses turns.
	// Reuse the same journal conversion on equivalent HTTP Responses routes;
	// references, compaction, redactions and hosted tools still pin the turn.
	if mode == capacitySpillPortable && s.AXOOriginalRaw != nil && req.APIFormat == llm.APIFormatAnthropicMessage && portableHistory(req, true) {
		return capacitySpillOMPHistory
	}
	return capacitySpillNone
}

func (s *PersistenceState) sparePreservesTurn(ctx context.Context, req *llm.Request, first, spare *ChannelModelsCandidate) bool {
	switch s.capacity.mode {
	case capacitySpillResponsesTools:
		// A different outbound family can drop custom tool calls and results.
		if !s.httpResponsesRoute(ctx, req, spare) {
			return false
		}
	case capacitySpillOMPHistory:
		if duduCandidateSite(first) || duduCandidateSite(spare) ||
			first.Models[0].ActualModel != spare.Models[0].ActualModel ||
			axo.ChannelConfigFor(first.Channel.Channel).OMPHistoryCompatibility != axo.ChannelConfigFor(spare.Channel.Channel).OMPHistoryCompatibility ||
			!s.httpResponsesRoute(ctx, req, first) || !s.httpResponsesRoute(ctx, req, spare) {
			return false
		}
	}
	// A free slot is not a reason to force a compaction the selected route
	// would not require. Explicitly attempted routes keep their normal guard.
	return !s.ompAtTurnLimit || !s.candidateHitsOMPTurnGuard(ctx, req, spare) || s.candidateHitsOMPTurnGuard(ctx, req, first)
}

func (a *failoverCapacity) setOrder(lb *LoadBalancedSelector, settings *biz.QuotaEnforcementSettings) {
	a.order, a.balancer, a.settings, a.choose, a.credit = nil, nil, settings, false, false
	if lb != nil && len(lb.capacityOrder) > 1 {
		a.order, a.balancer, a.choose = lb.capacityOrder, lb.capacityBalancer, true
	}
}

// Recheck conditions that can change between ranking and admission. Never add
// candidates from the channel service: the shortlist and its capacity tail have
// already passed the caller, project, model, protocol, group and quota filters.
func (s *PersistenceState) spareReady(ctx context.Context, req *llm.Request, c *ChannelModelsCandidate) bool {
	if c == nil || c.Channel == nil || c.Channel.Channel == nil || len(c.Models) == 0 || !s.preOutput.availableNow(c) || !s.groupAdmission.allows(c) {
		return false
	}
	ch := c.Channel
	if s.duduExcludedID != 0 && (ch.ID == s.duduExcludedID || duduCandidateSite(c)) {
		return false
	}
	if t := s.capacity.tracker; t != nil {
		if t.IsCoolingDown(ch.ID) {
			return false
		}
		if ch.Settings != nil && ch.Settings.RateLimit != nil {
			rl := ch.Settings.RateLimit
			if rl.RPM != nil && *rl.RPM > 0 && t.GetRequestCount(ch.ID) >= *rl.RPM || rl.TPM != nil && *rl.TPM > 0 && t.GetTokenCount(ch.ID) >= *rl.TPM {
				return false
			}
		}
	}
	if p := s.capacity.settings; p != nil && p.Enabled && s.capacity.quota != nil && !slices.Contains(p.AllowedChannelIDs, ch.ID) {
		if q := s.capacity.quota.GetQuotaStatus(ctx, ch.ID); q != nil {
			status, _ := q.EffectiveStatus(provider_quota.RequestModality(req.Image != nil))
			if status == providerquotastatus.StatusExhausted {
				return false
			}
		}
	}
	return true
}

func (s *PersistenceState) ompContinuity(ctx context.Context, model string) (biz.OMPContinuity, bool) {
	if s.AXOOriginalRaw == nil || s.APIKey == nil || s.APIKey.ManagedRecipientID != nil ||
		s.AXOOriginalRaw.APIFormat != llm.APIFormatAnthropicMessage.String() || s.RequestService == nil ||
		s.RoutingPolicy.TraceStickyMode != biz.TraceStickyPreferPreviousChannel || s.OriginalModel == "" || model == "" {
		return biz.OMPContinuity{}, false
	}
	trace, ok := contexts.GetTrace(ctx)
	if !ok || trace.ID <= 0 || trace.ProjectID != s.APIKey.ProjectID {
		return biz.OMPContinuity{}, false
	}
	return biz.OMPContinuity{ProjectID: trace.ProjectID, KeyID: s.APIKey.ID, TraceID: trace.ID, Group: s.OriginalModel, Model: model}, true
}

func (s *PersistenceState) candidateHitsOMPTurnGuard(ctx context.Context, req *llm.Request, c *ChannelModelsCandidate) bool {
	return c != nil && c.Channel != nil && c.Channel.Channel != nil && len(c.Models) > 0 &&
		ompTurnChannel(c.Channel.Channel) && !duduCandidateSite(c) && s.httpResponsesRoute(ctx, req, c)
}

func (s *PersistenceState) httpResponsesRoute(ctx context.Context, req *llm.Request, c *ChannelModelsCandidate) bool {
	resolved := *c
	(&PersistentOutboundTransformer{state: s}).refreshCandidateAPIFormat(ctx, &resolved, 0, req)
	out, ok := selectOutboundForCandidate(&resolved).(*responses.OutboundTransformer)
	return ok && out.IsHTTPResponsesTransport() && (resolved.APIFormat == "" || resolved.APIFormat == llm.APIFormatOpenAIResponse.String())
}

// Prefer keeping the complete journal on the first dispatch only. A real
// refusal still stops the pipeline. Never add a channel or a retry here.
func (s *PersistenceState) preferFullHistory(ctx context.Context, req *llm.Request) {
	if !s.ompAtTurnLimit || s.AXOOriginalRaw == nil || req == nil || len(req.Messages) == 0 ||
		s.CurrentCandidateIndex != 0 || s.CurrentModelIndex != 0 ||
		s.Request != nil || s.CurrentCandidate != nil || len(s.ChannelModelsCandidates) < 2 || s.capacity.manager == nil ||
		s.RoutingPolicy.LoadBalancerStrategy != biz.LoadBalancerStrategyFailover || automaticSelector(s.CandidateSelector) == nil ||
		s.APIKey == nil || s.APIKey.ManagedRecipientID != nil || s.managedResponseChannelID != 0 || s.Proxy != nil ||
		IsSingleProbe(ctx) || contexts.GetSourceOrDefault(ctx, entrequest.SourceAPI) != entrequest.SourceAPI ||
		!isInterceptableChatRequest(ctx, s.AXOOriginalRaw.Path) || shared.IsResponsesWebSocket(ctx) || s.groupAdmission.changed() {
		return
	}
	firstCapped := -1
	for i, c := range s.ChannelModelsCandidates {
		if s.candidateHitsOMPTurnGuard(ctx, req, c) {
			firstCapped = i
			break
		}
	}
	if firstCapped < 0 || firstCapped == len(s.ChannelModelsCandidates)-1 {
		return
	}
	capped := s.ChannelModelsCandidates[firstCapped]
	model := capped.Models[0].ActualModel
	previous := 0
	onlyPrevious := false
	if !s.capacity.choose || s.capacity.mode == capacitySpillOMPHistory {
		// Keep provider-bound state (references, hosted tools, redacted/compact
		// blocks) pinned. Signed reasoning alone can avoid an unpinned capped
		// route: a non-sticky capped first choice is already an arbitrary peer.
		if s.duduExcludedID != 0 || !portableHistory(req, true) {
			return
		}
		for _, tool := range req.Tools {
			if tool.Type != "function" && tool.Type != "custom" {
				return
			}
		}
		if key, valid := s.ompContinuity(ctx, model); valid {
			previous = s.RequestService.PreviousOMPChannel(ctx, key)
		}
		if previous == capped.Channel.ID {
			return
		}
		if capped.TraceSticky {
			if previous == 0 {
				return
			}
			onlyPrevious = true
		}
	}
	lb := s.LoadBalancers[biz.LoadBalancerStrategyFailover]
	stream := req.Stream != nil && *req.Stream
	tail := s.ChannelModelsCandidates[firstCapped:]
	var prevCand *ChannelModelsCandidate
	var promoted []*ChannelModelsCandidate
	var promotedMask []bool
	for i := 1; i < len(tail); i++ {
		c := tail[i]
		if !s.spareReady(ctx, req, c) || (onlyPrevious && c.Channel.ID != previous) ||
			s.capacity.choose && !s.sparePreservesTurn(ctx, req, capped, c) ||
			c.Models[0].ActualModel != model || ompTurnChannel(c.Channel.Channel) || duduCandidateSite(c) ||
			!lb.StickyCandidateHealthy(ctx, c, s.OriginalModel, stream) {
			continue
		}
		if capacity := extractLimiterConfig(c.Channel).capacity; capacity > 0 {
			if used, waiting, _ := s.capacity.manager.Stats(c.Channel.ID); used >= capacity || waiting > 0 {
				continue
			}
		}
		if promotedMask == nil {
			promotedMask = make([]bool, len(tail))
		}
		promotedMask[i] = true
		if prevCand == nil && previous != 0 && c.Channel.ID == previous {
			prevCand = c
		} else {
			promoted = append(promoted, c)
		}
	}
	if prevCand == nil && len(promoted) == 0 {
		return
	}
	order := make([]*ChannelModelsCandidate, 0, len(s.ChannelModelsCandidates))
	order = append(order, s.ChannelModelsCandidates[:firstCapped]...)
	if prevCand != nil {
		order = append(order, prevCand)
	}
	order = append(order, promoted...)
	for i, c := range tail {
		if !promotedMask[i] {
			order = append(order, c)
		}
	}
	s.ChannelModelsCandidates = order
}

// An earlier dispatch can take minutes. Reuse the live failover planner on
// switch, not on same-channel retries. Only reorder this request's untried
// peers: never refill its shortlist, replay affinity or count a selection.
func (s *PersistenceState) refreshFailoverTail(ctx context.Context) {
	lb := s.LoadBalancers[biz.LoadBalancerStrategyFailover]
	if s.RoutingPolicy.LoadBalancerStrategy != biz.LoadBalancerStrategyFailover || s.groupAdmission.group == "" ||
		lb == nil || !lb.groupFailoverOrdering || s.managedResponseChannelID != 0 || IsSingleProbe(ctx) || ctx.Err() != nil {
		return
	}
	tail := s.ChannelModelsCandidates[s.CurrentCandidateIndex:]
	if len(tail) < 2 {
		return
	}
	// Admission can promote a lower priority into the tried prefix. Never
	// move a fallback across priority or full-history preference boundaries.
	first := tail[0]
	for i, c := range tail[1:] {
		if c.Priority != first.Priority || s.ompAtTurnLimit && ompTurnChannel(c.Channel.Channel) != ompTurnChannel(first.Channel.Channel) {
			tail = tail[:i+1]
			break
		}
	}
	if len(tail) < 2 {
		return
	}
	// Keep unavailable entries in their original slots: the regular guards
	// still own exclusion and cooldown, but these entries cannot consume a
	// healthy seat when computing how far a failed candidate should yield.
	peers := tail
	var slots []int
	if slices.ContainsFunc(tail, func(c *ChannelModelsCandidate) bool { return !s.routeAvailable(c) }) {
		peers = make([]*ChannelModelsCandidate, 0, len(tail))
		slots = make([]int, 0, len(tail))
		for i, c := range tail {
			if s.routeAvailable(c) {
				slots = append(slots, i)
				peers = append(peers, c)
			}
		}
		if len(peers) < 2 {
			return
		}
	}
	ctx = contextWithQuotaLimitType(ctx, string(provider_quota.RequestModality(s.LlmRequest != nil && s.LlmRequest.Image != nil)))
	stream := s.OriginalRequestStream != nil && *s.OriginalRequestStream
	ordered := lb.sort(ctx, peers, s.groupAdmission.group, stream, false, true)
	if slots == nil {
		copy(tail, ordered)
		return
	}
	for i, pos := range slots {
		tail[pos] = ordered[i]
	}
}

func (s *PersistenceState) reserveFailoverCapacity(ctx context.Context, req *llm.Request) error {
	a := &s.capacity
	if !a.choose || s.CurrentModelIndex != 0 {
		return nil
	}
	a.choose = false
	if err := ctx.Err(); err != nil {
		return err
	}
	i := s.CurrentCandidateIndex
	short := s.ChannelModelsCandidates
	first := short[i]
	a.credit = true
	// A refreshed cache is not a license to dispatch an old model/credential
	// definition at a new destination. Let the regular path recheck its choice.
	if s.groupAdmission.changed() {
		return nil
	}
	// An ineligible first choice must not own the queue while a lower
	// authorized route is ready (e.g. a cooldown began after ranking).
	var routes []*ChannelModelsCandidate
	var limits []*ChannelLimiter
	if s.spareReady(ctx, req, first) {
		home := a.manager.GetOrCreate(first.Channel)
		if home.tryAcquire() {
			a.reservedID, a.reserved = first.Channel.ID, home
			return nil
		}
		routes = append(routes, first)
		limits = append(limits, home)
	}
	pool := a.order
	// After a real failure the switch & recovery budget, not spare capacity,
	// determines which routes may still be tried. Do not reintroduce tried IDs.
	if i > 0 {
		pool = short[i+1:]
	}
	seen := make(map[int]bool, len(pool)+1)
	for _, c := range short[:i+1] {
		seen[c.Channel.ID] = true
	}
	for _, c := range pool {
		if seen[c.Channel.ID] || !s.spareReady(ctx, req, c) || !s.sparePreservesTurn(ctx, req, first, c) {
			continue
		}
		seen[c.Channel.ID] = true
		lim := a.manager.GetOrCreate(c.Channel)
		routes = append(routes, c)
		limits = append(limits, lim)
		if lim == nil {
			break
		}
	}
	if len(routes) == 0 {
		if a.tracker != nil {
			if until, cooling := a.tracker.GetCooldownUntil(first.Channel.ID); cooling {
				return newProviderCooldown(until)
			}
		}
		return nil // retain normal admission and its specific error when no spare exists
	}
	started := time.Now()
	lim, err := acquireInOrder(ctx, limits)
	if err != nil {
		if q := asChannelQueueError(routes[0].Channel, err); q != nil {
			if q.Reason == channelQueueReasonFull {
				a.metrics.IncQueueFull(ctx, routes[0].Channel)
			} else {
				a.metrics.IncQueueTimeout(ctx, routes[0].Channel)
			}
			return q
		}
		return err
	}
	chosen := routes[slices.Index(limits, lim)]
	a.reservedID, a.reserved = chosen.Channel.ID, lim
	a.metrics.ObserveQueueWait(ctx, chosen.Channel, time.Since(started))
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.groupAdmission.changed() || !s.spareReady(ctx, req, chosen) {
		return groupRouteUnavailable{}
	}
	if chosen != first {
		// Preserve retry order and length, including Top-K=1. If spill picked
		// from the tail, it replaces one dispatch; it never buys another retry.
		selected := slices.Clone(short)
		end := slices.Index(selected[i:], chosen)
		if end < 0 {
			end = len(selected) - 1 - i
		}
		copy(selected[i+1:i+end+1], selected[i:i+end])
		selected[i] = chosen
		s.ChannelModelsCandidates = selected
	}
	return nil
}

func (p *PersistentOutboundTransformer) ReleaseUnconsumedAdmission() {
	if p.state != nil {
		a := &p.state.capacity
		if a.reserved != nil {
			a.reserved.Release()
		}
		a.reservedID, a.reserved, a.credit = 0, nil, false
	}
}

// Count a real hand-off to the selected transport, not the earlier capacity
// reservation, provider transformation or local RPM/authorization rejection.
func (p *PersistentOutboundTransformer) admittedExecutor(next pipeline.Executor) pipeline.Executor {
	a := &p.state.capacity
	// The executor and actual test override belong to this attempt. Protected
	// transports instead bind their meter when they resolve the account exit.
	if ch := p.GetCurrentChannel(); ch != nil && ch.Channel != nil && !axo.Protected(ch.Channel) {
		next = axo.MeterChannelProxy(next, ch.ID, p.state.AXOChannelProxy, p.state.AXORequestURL)
	}
	if a.manager == nil || next == nil {
		return next
	}
	return countedChannelExecutor{Executor: next, manager: a.manager, candidate: p.state.CurrentCandidate, balancer: a.balancer, credit: a.credit}
}

type countedChannelExecutor struct {
	pipeline.Executor
	manager   *ChannelLimiterManager
	candidate *ChannelModelsCandidate
	balancer  *LoadBalancer
	credit    bool
}

func (e countedChannelExecutor) begin(ctx context.Context) func() {
	id := e.candidate.Channel.ID
	if e.credit && e.balancer != nil {
		e.balancer.TrackSelection(e.candidate)
	}
	e.manager.BeginAttempt(id)
	leave := trackRequestStage(ctx, activityAdmitted)
	return func() { leave(); e.manager.EndAttempt(id) }
}
func (e countedChannelExecutor) Do(ctx context.Context, r *httpclient.Request) (*httpclient.Response, error) {
	end := e.begin(ctx)
	defer end()
	return e.Executor.Do(ctx, r)
}
func (e countedChannelExecutor) DoStream(ctx context.Context, r *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	end := e.begin(ctx)
	s, err := e.Executor.DoStream(ctx, r)
	if err != nil || s == nil {
		end()
		return s, err
	}
	return &countedChannelStream{Stream: s, end: sync.OnceFunc(end)}, nil
}

type countedChannelStream struct {
	streams.Stream[*httpclient.StreamEvent]
	end func()
}

func (s *countedChannelStream) Next() bool {
	if s.Stream.Next() {
		return true
	}
	s.end()
	return false
}
func (s *countedChannelStream) Close() error { defer s.end(); return s.Stream.Close() }
