package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	geminioai "github.com/looplj/axonhub/llm/transformer/gemini/openai"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func (p *PersistentOutboundTransformer) duduAdmissionExecutor() pipeline.Executor {
	if p == nil || p.state == nil {
		return nil
	}
	ch := p.GetCurrentChannel()
	if ch == nil || !axo.DuduAdmissionApplies(ch.Channel, p.state.AXORequestURL) {
		return nil
	}
	if p.state.Proxy != nil {
		return &duduAdmissionRefusedExecutor{err: axo.NewDuduAdmissionError("dudu_proxy_override_refused", "Dudu test requests cannot replace the existing strict account exit", nil)}
	}
	executor, err := axo.AcquireDuduAdmissionExecutor(axo.EgressTarget{
		Channel: ch.Channel, CredentialRef: p.state.AXOCredentialRef,
		TargetURL: p.state.AXORequestURL, ChannelProxy: p.state.AXOChannelProxy,
	}, p.markDuduDispatched)
	if err != nil {
		return &duduAdmissionRefusedExecutor{err: err}
	}
	return executor
}

func (p *PersistentOutboundTransformer) markDuduDispatched() { p.state.duduDispatched = true }

// The transport knows whether the station was called, not whether a different
// authorized route can serve this turn. That decision belongs to this request.
func (p *PersistentOutboundTransformer) FinalizeAttemptError(req *llm.Request, err error) error {
	s := p.state
	if e := p.nativeTransport; e != nil && e.receivedUnproven {
		return nativeNoReplay{err} // never route around prior raw business output
	}
	if _, offline := errors.AsType[managedChannelOffline](err); offline || errors.Is(err, biz.ErrManagedRouteDenied) {
		return err // no provider dispatch or health/recovery decision for a managed admission failure
	}
	err = p.ompTurnFailure(err)
	if _, compact := errors.AsType[ompTurnLimit](err); compact {
		return err // client history, not a route failure or a reason to try a peer
	}
	if s != nil && s.preOutput != nil && err != nil {
		s.preOutput.failed(s, err)
	}
	if _, withdrawn := errors.AsType[groupRouteUnavailable](err); withdrawn {
		return err // group participation changed in the queue, before dispatch
	}
	// A successful HTTP exchange can still fail in response decoding or the
	// pre-output gate, after the executor has released its generation. That
	// is not permission to replay the selected API key or try another route.
	if ch := p.GetCurrentChannel(); err != nil && ch != nil && axo.UsesStandardResponsesHTTPS(ch.Channel) {
		return nativeNoReplay{err}
	}
	if s == nil || err == nil || (!s.duduDispatched && !LocalAdmissionError(err)) {
		return err
	}
	s.duduDispatched = false // do not inherit the one-shot rule on a backup attempt
	ch := p.GetCurrentChannel()
	if ch == nil || ch.Channel == nil || ch.ID <= 0 {
		return duduDispatchedFailure{error: err}
	}
	if s.duduExcludedID == 0 {
		s.duduExcludedID = ch.ID
	}
	status := ExtractStatusCodeFromError(err)
	canSwitch := pipeline.IsUpstreamError(err) || status == 0 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 && status <= 599
	if LocalAdmissionError(err) {
		// A local cooldown is capacity, a proxy/credential/config refusal is not.
		canSwitch = status == http.StatusTooManyRequests
	}
	if !canSwitch || s.AXOHistoryError != nil || errors.Is(err, transformer.ErrInvalidRequest) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return duduDispatchedFailure{error: err}
	}
	return duduDispatchedFailure{error: err, allowIndependent: portableDuduTurn(req)}
}

type duduDispatchedFailure struct {
	error
	allowIndependent bool
}

func (e duduDispatchedFailure) Unwrap() error               { return e.error }
func (e duduDispatchedFailure) AllowIndependentRoute() bool { return e.allowIndependent }
func (e duduDispatchedFailure) PreserveHTTPError() bool     { return true }

// nextCandidateIndex walks the existing, already authorized order. Skipped
// aliases spend no switch budget and never create an execution or consume RPM.
func (s *PersistenceState) nextCandidateIndex(i int) int {
	if s.duduExcludedID == 0 && s.preOutput == nil && !s.groupAdmission.changed() {
		return i
	}
	for i < len(s.ChannelModelsCandidates) {
		candidate := s.ChannelModelsCandidates[i]
		if s.routeAvailable(candidate) {
			break
		}
		i++
	}
	return i
}

func (s *PersistenceState) routeAvailable(c *ChannelModelsCandidate) bool {
	return c != nil && c.Channel != nil && c.Channel.Channel != nil &&
		(s.duduExcludedID == 0 || c.Channel.ID != s.duduExcludedID && !duduCandidateSite(c)) &&
		s.preOutput.availableNow(c) && s.groupAdmission.allows(c)
}

func duduCandidateSite(c *ChannelModelsCandidate) bool {
	if axo.IsDuduSite(c.Channel.BaseURL) {
		return true
	}
	format := c.APIFormat
	if len(c.modelAPIFormats) != 0 {
		format = c.modelAPIFormats[0]
	}
	for _, ep := range c.Channel.Endpoints {
		if (format == "" || ep.APIFormat == format) && (axo.IsDuduSite(ep.BaseURL) || axo.IsDuduSite(ep.Path)) {
			return true
		}
	}
	return false
}

var errOnlyExcludedSite = errors.New("only the excluded site remains")

// The balancer normally retains only 1 + max switches. If that shortlist
// contains aliases after a guarded Dudu candidate, keep one independent
// reserve for each unusable slot. Rank only authorized candidates, without
// tracking a second selection; the pipeline's actual switch budget is unchanged.
func (s *LoadBalancedSelector) withDuduReserve(ctx context.Context, lb *LoadBalancer, req *llm.Request, all, selected []*ChannelModelsCandidate) []*ChannelModelsCandidate {
	if len(selected) < 2 || len(selected) >= len(all) {
		return selected
	}
	guarded, slots := false, 0
	for _, c := range selected {
		if guarded {
			if duduCandidateSite(c) {
				slots++
			}
		} else if c.Channel.Type == channel.TypeGeminiOpenai && slices.Contains(c.Channel.Tags, duduToolContinuityTag) {
			guarded = duduCandidateSite(c)
		}
	}
	if slots == 0 {
		return selected
	}
	pool := make([]*ChannelModelsCandidate, 0, len(all)-len(selected))
	for _, c := range all {
		if !duduCandidateSite(c) && !slices.ContainsFunc(selected, func(prior *ChannelModelsCandidate) bool { return prior.Channel.ID == c.Channel.ID }) {
			pool = append(pool, c)
		}
	}
	return append(selected, s.sortCandidates(ctx, lb, pool, req, slots, false, nil)...)
}

// Inspect the original buffered turn, never a filtered or provider-restored
// request. Do not move server references, signed history or hosted tool work.
func portableDuduTurn(req *llm.Request) bool {
	if req == nil || !duduToolClientFormat(req.APIFormat) || req.RawRequest == nil || len(req.RawRequest.Body) == 0 {
		return false
	}
	for _, tool := range req.Tools {
		if tool.Type != "function" && tool.Type != "custom" {
			return false
		}
	}
	return portableRoutingHistory(req)
}

// Provider-owned references or signed history must not be moved to a new
// provider just because its concurrency slot is free.
func portableRoutingHistory(req *llm.Request) bool {
	return portableHistory(req, false)
}

func portableHistory(req *llm.Request, allowReasoningSignature bool) bool {
	if req == nil || req.PreviousResponseID != nil || geminioai.HasToolSignatureReference(req) {
		return false
	}
	for _, msg := range req.Messages {
		if msg.ID != "" && msg.Role == "" && msg.Content.Content == nil && len(msg.Content.MultipleContent) == 0 {
			return false // an id-only Responses item refers to provider-side state
		}
		if (!allowReasoningSignature && msg.ReasoningSignature != nil) || msg.RedactedReasoningContent != nil || len(msg.InlineToolResults) != 0 {
			return false
		}
		if !allowReasoningSignature {
			for _, item := range msg.ReasoningItems {
				if item.Signature != "" {
					return false
				}
			}
		}
		for _, call := range msg.ToolCalls {
			if _, signed := call.TransformerMetadata[shared.TransformerMetadataKeyGoogleThoughtSignature]; signed {
				return false
			}
			if _, hosted := call.TransformerMetadata[anthropic.TransformerMetadataKeyAnthropicType]; hosted {
				return false
			}
		}
		for _, part := range msg.Content.MultipleContent {
			if part.Compact != nil || part.Type == "item_reference" {
				return false
			}
		}
	}
	if ext := req.ProviderExtensions; ext != nil && ext.OpenAIResponses != nil && ext.OpenAIResponses.Request != nil {
		// Some Responses controls exist only in the lossless inbound sidecar.
		r := ext.OpenAIResponses.Request
		if r.RawFields["conversation"] != nil || r.RawFields["context_management"] != nil || r.RawFields["prompt"] != nil ||
			len(r.RawInputItems) != 0 || len(r.RawTools) != 0 || r.ReasoningContext != "" {
			return false
		}
	}
	return true
}

type duduAdmissionRefusedExecutor struct{ err error }

func (e *duduAdmissionRefusedExecutor) Do(context.Context, *httpclient.Request) (*httpclient.Response, error) {
	return nil, e.err
}

func (e *duduAdmissionRefusedExecutor) DoStream(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return nil, e.err
}

// LocalAdmissionError lets observer/rule middleware ignore a refusal that never
// reached the provider. It does not alter ordinary queue/RPM error semantics.
func LocalAdmissionError(err error) bool {
	marker, ok := errors.AsType[interface {
		error
		LocalAdmission() bool
	}](err)
	return ok && marker.LocalAdmission()
}

func duduAdmissionTestError(err error, fallback string) string {
	if raw := pipeline.PreservedHTTPError(err); raw != nil {
		if !LocalAdmissionError(err) && len(raw.Body) != 0 {
			return string(raw.Body)
		}
		return ExtractErrorMessage(err)
	}
	return fallback
}

func (p *PersistentOutboundTransformer) duduAdmissionPreserveUserAgent(request *httpclient.Request) bool {
	ch := p.GetCurrentChannel()
	if ch == nil || !axo.DuduAdmissionApplies(ch.Channel, request.URL) {
		return false
	}
	if request.Headers == nil {
		request.Headers = make(http.Header)
	}
	// An explicit empty value suppresses net/http's default UA; real inbound
	// values and configured header overrides remain untouched.
	if _, exists := request.Headers["User-Agent"]; !exists {
		request.Headers["User-Agent"] = []string{""}
	}
	return true
}
