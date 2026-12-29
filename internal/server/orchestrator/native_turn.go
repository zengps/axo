package orchestrator

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	entmodel "github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

// Nothing here survives Process. In particular a session ID, cache key, model
// alias or stored response ID is never proof of ownership of a provider turn.
type nativeTurn struct {
	original  []byte // before session expansion, model mapping or provider projection
	quota     *biz.QuotaService
	admission []pipeline.Middleware
	settledID int
	settleErr error
	final     *nativeTurnTransport
}

func (n *nativeTurn) settled(id int) bool { return n != nil && id != 0 && n.settledID == id }

// nativeTurnTransport observes only wire failures of this admitted generation.
// A nil pin means that even an affirmative limit can only stop the request.
type nativeTurnTransport struct {
	inner            pipeline.Executor
	out              *PersistentOutboundTransformer
	initial          *ent.RequestExecution
	channel          *biz.Channel
	compactURL       string
	singleSend       bool
	wire             httpclient.Request
	continuing       bool
	firstEvent       func()
	finalBody        []byte // actual response, only until successful HTTP settlement
	receivedUnproven bool // raw output/hosted work may not survive the chat projection
}

type nativeRefusal struct {
	error
	route   *nativeTurnTransport
	allowed bool
}

func (e *nativeRefusal) Unwrap() error      { return e.error }
func (e *nativeRefusal) NonRetryable() bool { return !e.allowed }
func (e *nativeRefusal) RecoverPinned(ctx context.Context) (pipeline.PinnedAttempt, error) {
	if !e.allowed || e.route.compactURL == "" || e.route.continuing {
		return nil, nil
	}
	return e.route.recover(ctx)
}

func (p *PersistentOutboundTransformer) nativeAttemptExecutor(defaultExecutor pipeline.Executor) pipeline.Executor {
	s := p.state
	if s == nil || s.nativeTurn == nil || s.CurrentCandidate == nil || s.RequestExec == nil || s.LlmRequest == nil ||
		s.RawRequest == nil || s.LlmRequest.APIFormat != llm.APIFormatOpenAIResponse || s.RequestExec.Format != llm.APIFormatOpenAIResponse.String() {
		return nil
	}
	ch := p.GetCurrentChannel()
	if ch == nil || ch.Channel == nil || !axo.ChannelConfigFor(ch.Channel).NativeTurnRecovery ||
		s.APIKey == nil || s.APIKey.Type == apikey.TypeNoauth || s.duduExcludedID != 0 || axo.DuduAdmissionApplies(ch.Channel, s.AXORequestURL) {
		return nil
	}
	// A client-only opt-in must not replace ordinary routing with the pinned
	// executor, whose refusal owns the entire retry budget.
	if axo.Protected(ch.Channel) || !axo.NativeTurnRecoveryAvailable(ch.Channel) {
		return nil
	}
	if gjson.GetBytes(s.nativeTurn.original, "background").Bool() || s.RawProviderRequest != nil && gjson.GetBytes(s.RawProviderRequest.Body, "background").Bool() {
		return nil // never disturb asynchronous background response dispatch
	}
	native, ok := p.wrapped.(*responses.OutboundTransformer)
	if !ok { // other transports (in particular Codex/OAuth/WS) retain their own semantics
		return nil
	}
	if !native.IsHTTPResponsesTransport() {
		return nil // upstream WS may also have an HTTPS-looking URL
	}
	compact, canonical := native.NativeCompactURL(s.AXORequestURL)
	e := &nativeTurnTransport{out: p, initial: s.RequestExec, channel: ch}
	// No fallback transport for protected routes: those executors own a single
	// registry generation/lease and some personas transform bodies at dispatch.
	if canonical && s.Proxy == nil && !s.CurrentCandidate.TraceSticky &&
		nativeCompactEndpoint(ch, s.AXORequestURL, compact) && passThroughStreamAligned(s.OriginalRequestStream, s.LlmRequest.Stream) {
		client := ch.HTTPClient
		if client == nil {
			client, _ = defaultExecutor.(*httpclient.HttpClient)
		}
		if oneSend := nativeSingleSendClient(client, s.AXORequestURL, compact); oneSend != nil {
			e.compactURL = compact
			e.singleSend = true
			e.inner = p.admittedExecutor(p.observeSpeedExecutor(native.CustomizeExecutor(oneSend)))
		}
	}
	if e.inner == nil {
		// The first request still uses the real selected transport. No compact
		// or continuation is ever sent through a different transport as a repair.
		if s.APIKey.ManagedRecipientID != nil {
			e.inner = &managedAdmissionExecutor{executor: defaultExecutor, customize: p.customizeExecutor, turn: s.managedTurn, channelID: ch.ID}
		} else {
			e.inner = p.customizeExecutor(defaultExecutor)
		}
	}
	p.nativeTransport = e
	return e
}

// A capability on another host, Azure deployment path, URL with credentials,
// nonstandard transport or different tenant root grants no authority here.
func nativeCompactEndpoint(ch *biz.Channel, generation, compact string) bool {
	u, err := url.Parse(generation)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) ||
		!strings.HasSuffix(u.Path, "/v1/responses") || path.Clean(u.Path) != u.Path || compact != generation+"/compact" {
		return false
	}
	found := false
	for _, ep := range ch.Endpoints {
		if ep.APIFormat != llm.APIFormatOpenAIResponseCompact.String() {
			continue
		}
		if found || (ep.Transport != "" && ep.Transport != "http") || ep.Path != "" {
			return false
		}
		found = true
	}
	out, err := biz.BuildOutboundByAPIFormat(ch, llm.APIFormatOpenAIResponseCompact.String())
	t, ok := out.(*responses.OutboundTransformer)
	if !found || err != nil || !ok {
		return false
	}
	sibling, ok := t.NativeCompactURL(generation)
	return ok && sibling == compact
}

// An unrecognized header can be another credential, an idempotency key or a
// server-side conversation handle. Don't silently strip or replay it.
func nativeHeadersSafe(h http.Header, key, caller string) bool {
	if key == "" || caller == "" || caller == key || len(h.Values("Authorization")) != 1 || h.Get("Authorization") != "Bearer "+key {
		return false
	}
	for name, values := range h {
		if name != http.CanonicalHeaderKey(name) || len(values) != 1 || strings.Contains(values[0], caller) {
			return false
		}
		switch strings.ToLower(name) {
		case "authorization", "accept", "content-type", "user-agent", "openai-project", "openai-organization", "cache-control", "connection", "traceparent", "tracestate":
		default:
			if !strings.HasPrefix(strings.ToLower(name), "x-stainless-") {
				return false
			}
		}
	}
	return true
}

func (e *nativeTurnTransport) before(ctx context.Context, r *httpclient.Request) error {
	s := e.out.state
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if e.continuing {
		return nil // authorize after queue/RPM admission, in the physical-send guard
	}
	if s.APIKey.ManagedRecipientID != nil {
		// Never treat an unproven provider header as a client credential, or
		// forward a managed wire/storage key in any header on this path.
		for _, values := range r.Headers {
			for _, v := range values {
				if strings.Contains(v, biz.ManagedAPIKeyWirePrefix) || strings.Contains(v, biz.ManagedAPIKeyStoragePrefix) {
					return biz.ErrManagedRouteDenied
				}
			}
		}
	}
	if e.compactURL == "" {
		return nil
	}
	if r.Method != http.MethodPost || r.URL != s.AXORequestURL || len(r.Query) != 0 || r.Auth != nil || len(r.JSONBody) != 0 ||
		!nativeHeadersSafe(r.Headers, s.AXOCredentialRef, s.APIKey.Key) || !slices.Contains(e.channel.GetEnabledAPIKeys(), s.AXOCredentialRef) ||
		nativeHasCallerCredential(s.RawRequest, s.AXOCredentialRef) || gjson.GetBytes(r.Body, "model").String() != e.initial.ModelID {
		e.compactURL = "" // original send is unchanged; never repeat an unproven identity
	} else {
		e.wire = *r
		e.wire.Headers = r.Headers.Clone() // HttpClient adds Accept/Connection in place
	}
	return nil
}

func nativeHasCallerCredential(in *httpclient.Request, providerKey string) bool {
	for k, vs := range in.Headers {
		if httpclient.IsSensitiveHeader(k) && slices.ContainsFunc(vs, func(v string) bool { return strings.Contains(v, providerKey) }) {
			return true
		}
	}
	return false
}

type nativeNoReplay struct{ error }

func (e nativeNoReplay) Unwrap() error      { return e.error }
func (e nativeNoReplay) NonRetryable() bool { return true }

func (e *nativeTurnTransport) dispatchContext(ctx context.Context) context.Context {
	if e.continuing {
		return httpclient.WithDispatchGuard(ctx, e.authorize)
	}
	s := e.out.state
	if e.singleSend && s.APIKey.ManagedRecipientID != nil {
		return httpclient.WithDispatchGuard(ctx, func(ctx context.Context) error { return s.managedTurn.authorize(ctx, e.channel.ID) })
	}
	return ctx
}

func (e *nativeTurnTransport) httpFailure(err error) error {
	if decision := nativeHTTPDecision(err); decision != nativeNoSignal {
		return &nativeRefusal{error: err, route: e, allowed: !e.continuing && e.compactURL != "" && decision == nativeMayCompact}
	}
	return err
}

func (e *nativeTurnTransport) Do(ctx context.Context, r *httpclient.Request) (*httpclient.Response, error) {
	if err := e.before(ctx, r); err != nil {
		return nil, err
	}
	res, err := e.inner.Do(e.dispatchContext(ctx), r)
	if err == nil && e.continuing && res != nil && responses.DetectResponseError(res.Body) == nil &&
		!nativeTerminalEnvelope(gjson.ParseBytes(res.Body), "") {
		return nil, nativeBadFinal(res.Body)
	}
	return res, e.httpFailure(err)
}

func (e *nativeTurnTransport) OnFirstProviderEvent(f func()) { e.firstEvent = f }

func (e *nativeTurnTransport) DoStream(ctx context.Context, r *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	if err := e.before(ctx, r); err != nil {
		return nil, err
	}
	var eventStream bool
	ctx = context.WithValue(e.dispatchContext(ctx), nativeEventMediaKey{}, &eventStream)
	stream, err := e.inner.DoStream(ctx, r)
	if err != nil || stream == nil {
		return stream, e.httpFailure(err)
	}
	if e.continuing {
		stream = &nativeContinuationStream{Stream: stream}
	}
	// Peek before fan-out, SSE conversion or delivery. As soon as ANY event
	// other than known empty lifecycle metadata arrives, hand back the stream
	// permanently. Never scan later errors in search of a replay opportunity.
	var prefix []*httpclient.StreamEvent
	size := 0
	for stream.Next() {
		ev := stream.Current()
		if e.firstEvent != nil && ev != nil {
			e.firstEvent()
			e.firstEvent = nil
		}
		decision := nativeSSEDecision(ev)
		if e.continuing || decision != nativeNoSignal {
			cause := responses.DetectStreamError(ev)
			if cause != nil {
				_ = stream.Close()
				if decision == nativeNoSignal {
					return nil, cause
				}
				return nil, &nativeRefusal{error: cause, route: e, allowed: !e.continuing && e.compactURL != "" && eventStream && decision == nativeMayCompact}
			}
		}
		prefix = append(prefix, ev)
		if !nativeTurnPrelude(ev) {
			e.receivedUnproven = true
			break
		}
		size += len(ev.Data)
		if len(prefix) > 1024 || size > 8<<20 {
			_ = stream.Close()
			return nil, pipeline.ErrPreCommitBufferExceeded
		}
	}
	return streams.PrependStream(stream, prefix...), nil
}

func (e *nativeTurnTransport) authorize(ctx context.Context) error {
	s := e.out.state
	key := s.APIKey
	ctxKey, _ := contexts.GetAPIKey(ctx)
	projectID, _ := contexts.GetProjectID(ctx)
	db := ent.FromContext(ctx)
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if db == nil || ctxKey == nil || ctxKey.ID != key.ID || ctxKey.Key != key.Key || key.Edges.Project == nil || projectID != key.ProjectID ||
		s.Request.APIKeyID != key.ID || s.Request.ProjectID != projectID {
		return biz.ErrManagedRouteDenied
	}
	if s.ChannelService == nil || s.ChannelService.GetEnabledChannel(e.channel.ID) == nil {
		return groupRouteUnavailable{}
	}
	// Re-read the admitted resources, never ask the selector to authorize a
	// different choice. Even a concurrent rebind preserving the ID must stop.
	settings := s.SystemService.ModelSettingsOrDefault(ctx)
	tx, err := db.Tx(ctx) // authorization reads must use the writer, not a lagging read replica
	if err != nil {
		return groupRouteUnavailable{}
	}
	defer tx.Rollback()
	db = tx.Client()
	live, err := db.APIKey.Query().Where(apikey.IDEQ(key.ID), apikey.ProjectIDEQ(projectID), apikey.StatusEQ(apikey.StatusEnabled), apikey.DeletedAtEQ(0)).WithProject().Only(ctx)
	if err != nil || !live.UpdatedAt.Equal(key.UpdatedAt) || live.Key != key.Key || live.Type == apikey.TypeNoauth || live.Edges.Project == nil ||
		live.Edges.Project.Status != project.StatusActive || live.Edges.Project.DeletedAt != 0 || !live.Edges.Project.UpdatedAt.Equal(key.Edges.Project.UpdatedAt) {
		return biz.ErrManagedRouteDenied
	}
	if live.UserID > 0 {
		ok, err := db.User.Query().Where(user.IDEQ(live.UserID), user.StatusEQ(user.StatusActivated), user.DeletedAtEQ(0)).Exist(ctx)
		if err != nil || !ok {
			return biz.ErrManagedRouteDenied
		}
	}
	row, err := db.Channel.Query().Where(channel.IDEQ(e.channel.ID), channel.StatusEQ(channel.StatusEnabled), channel.DeletedAtEQ(0)).Select(channel.FieldUpdatedAt).Only(ctx)
	if err != nil || !row.UpdatedAt.Equal(e.channel.UpdatedAt) || !s.groupAdmission.allows(s.CurrentCandidate) {
		return groupRouteUnavailable{}
	}
	// Revalidate the exact mapped resource against current model associations.
	// This predicate has a singleton input: it can veto the admitted pair, but
	// cannot select a different channel, transform a request or obtain a key.
	model, modelErr := db.Model.Query().Where(entmodel.ModelIDEQ(s.OriginalModel), entmodel.DeletedAtEQ(0)).Only(ctx)
	if modelErr != nil && !ent.IsNotFound(modelErr) || model != nil && model.Status != entmodel.StatusEnabled {
		return groupRouteUnavailable{}
	}
	resolved := routingStructure([]*biz.Channel{e.channel}, s.OriginalModel, model, settings)
	logical := *s.LlmRequest
	logical.Model = s.OriginalModel
	admitted := false
	for _, candidate := range filterResolvedCandidatesForRequest(ctx, &logical, resolved) {
		for i, entry := range candidate.Models {
			if entry.ActualModel == e.initial.ModelID && i < len(candidate.modelAPIFormats) && candidate.modelAPIFormats[i] == llm.APIFormatOpenAIResponse.String() {
				admitted = true
			}
		}
	}
	if !admitted {
		return groupRouteUnavailable{}
	}
	if err := tx.Commit(); err != nil {
		return groupRouteUnavailable{}
	}
	if key.ManagedRecipientID != nil {
		if err := s.managedTurn.authorize(ctx, e.channel.ID); err != nil {
			return err
		}
	}
	if profile := live.GetActiveProfile(); profile != nil && profile.Quota != nil {
		// The logical request already passed request-count admission. An actual
		// compact can exhaust tokens/cost before the continuation is sent.
		q := *profile.Quota
		q.Requests = nil
		if s.nativeTurn.quota == nil {
			return groupRouteUnavailable{}
		}
		checked, err := s.nativeTurn.quota.CheckAPIKeyQuota(ctx, key.ID, &q)
		if err != nil {
			return groupRouteUnavailable{}
		}
		if !checked.Allowed {
			return &llm.ResponseError{StatusCode: http.StatusForbidden, Detail: llm.ErrorDetail{Type: "quota_exceeded_error", Code: "quota_exceeded", Message: checked.Message}}
		}
	}
	return context.Cause(ctx)
}

func (p *PersistentOutboundTransformer) settleNativeError(ctx context.Context, err error) bool {
	e := p.nativeTransport
	if e == nil || p.state.RequestExec == nil {
		return false
	}
	n := p.state.nativeTurn
	id := p.state.RequestExec.ID
	if n.settled(id) {
		return true
	}
	if isChannelQueueError(err) || isLocalRPMExhaustedError(err) || isProviderCooldown(err) || LocalAdmissionError(err) {
		return false // a local admission rejection is not a charged provider dispatch
	}
	refusal, marked := errors.AsType[*nativeRefusal](err)
	_, wire := errors.AsType[*httpclient.Error](err)
	if !(marked && refusal.route == e || e.continuing && wire) {
		return false
	}
	n.settleErr = p.settleNativeRejected(ctx, p.state.RequestExec, err)
	n.settledID = id
	return true
}

func (e *nativeTurnTransport) recover(ctx context.Context) (pipeline.PinnedAttempt, error) {
	s, n := e.out.state, e.out.state.nativeTurn
	if n.settleErr != nil {
		return nil, n.settleErr
	}
	if s.Request == nil || s.RequestExec != e.initial || !n.settled(e.initial.ID) || !passThroughStreamAligned(s.OriginalRequestStream, s.LlmRequest.Stream) {
		return nil, nil
	}
	plan, ok := nativeCompactPlan(n.original, e.wire.Body)
	if !ok {
		return nil, nil
	}
	r := e.wire
	r.URL, r.Path, r.Body = e.compactURL, "", plan.compactBody
	r.APIFormat, r.RequestType = llm.APIFormatOpenAIResponseCompact.String(), llm.RequestTypeCompact.String()
	r.Headers = r.Headers.Clone()
	r.Headers.Set("Accept", "application/json")
	if !s.spareReady(ctx, s.LlmRequest, s.CurrentCandidate) {
		return nil, groupRouteUnavailable{}
	}
	if err := e.authorize(ctx); err != nil {
		return nil, err
	}
	// Compact is an internal HTTP operation, not a model answer. It owns a
	// distinct execution, RPM admission, concurrency slot and priced receipt.
	ch := e.channel
	lim := s.capacity.manager.GetOrCreate(ch)
	if lim != nil {
		if err := lim.Acquire(ctx); err != nil {
			return nil, err
		}
		defer lim.Release()
	}
	if err := e.authorize(ctx); err != nil {
		return nil, err
	}
	if _, err := withRateLimitAdmission(e.out, s.capacity.tracker).OnOutboundRawRequest(ctx, &r); err != nil {
		return nil, err
	}
	// The create helper takes stream intent from the logical request. Compact
	// is JSON even for a streaming client; change only its execution snapshot.
	record := *s.Request
	record.Stream = false
	exec, err := s.RequestService.CreateRequestExecution(ctx, ch, e.initial.ModelID, &record, r, llm.APIFormatOpenAIResponseCompact, false, "")
	if err != nil {
		return nil, err
	}
	s.RequestExec = exec
	res, sendErr := e.inner.Do(httpclient.WithDispatchGuard(ctx, e.authorize), &r)
	n.settledID = exec.ID // this execution is finalized here, not by outer generation handling
	if sendErr != nil {
		withRateLimitTracking(e.out, s.capacity.tracker).OnOutboundRawError(ctx, sendErr)
		if err := e.out.settleNativeRejected(ctx, exec, sendErr); err != nil {
			return nil, errors.Join(sendErr, err)
		}
		return nil, pipeline.WrapUpstreamError(sendErr)
	}
	var generated []byte
	usable := res != nil && res.StatusCode == http.StatusOK && isJSONMediaType(strings.Split(res.Headers.Get("Content-Type"), ";")[0])
	if usable {
		generated, usable = plan.generate(res.Body)
	}
	if err := e.out.settleNativeCompact(ctx, exec, res, usable); err != nil {
		return nil, err
	}
	if !usable {
		return nil, pipeline.WrapUpstreamError(errors.New("upstream did not return a usable native Responses compaction"))
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return func(ctx context.Context) (*httpclient.Request, pipeline.Executor, error) {
		if !s.spareReady(ctx, s.LlmRequest, s.CurrentCandidate) {
			return nil, nil, groupRouteUnavailable{}
		}
		if err := e.authorize(ctx); err != nil {
			return nil, nil, err
		}
		e.continuing = true
		n.final = e
		e.out.resetPassThroughStreamState()
		s.StreamCompleted, s.RawProviderResponse, s.RequestExec = false, nil, nil
		r := e.wire
		r.Body, r.Headers = generated, r.Headers.Clone()
		s.RawProviderRequest = &r
		s.PassThroughApplied = false // generated from official output; not the original client body
		admitted := &r
		var err error
		for _, m := range n.admission {
			admitted, err = m.OnOutboundRawRequest(ctx, admitted)
			if err != nil {
				return nil, nil, err
			}
		}
		return admitted, e, nil
	}, nil
}
