package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// preOutputRoutes is confined to the logical request, never shared with another
// key. Each authorized channel is rotated independently by weight and failover order.
type preOutputRoutes struct {
	untouched map[int]bool // frozen per sweep, refreshed only after backoff and authorization
	freshOnly bool
	cooldowns map[int]time.Time
}

var errNoUntouchedRoute = errors.New("no untouched authorized route")
var errRoutesCooling = errors.New("authorized routes still cooling down")

type routesCoolingError struct{ until time.Time }

func (e *routesCoolingError) Error() string { return errRoutesCooling.Error() }
func (e *routesCoolingError) Unwrap() error { return errRoutesCooling }

func (r *preOutputRoutes) availableNow(c *ChannelModelsCandidate) bool {
	if r == nil {
		return true
	}
	return c != nil && c.Channel != nil && c.Channel.Channel != nil &&
		!time.Now().Before(r.cooldowns[c.Channel.ID])
}

// Inspect only structured provider diagnostics. Some HTTP adapters replace
// the original type/code or use the complete wire body as a fallback message.
func providerDetail(err error) llm.ErrorDetail {
	if raw, ok := errors.AsType[*httpclient.Error](err); ok {
		var envelope struct {
			Error llm.ErrorDetail `json:"error"`
		}
		if json.Unmarshal(raw.Body, &envelope) == nil && (envelope.Error.Type != "" || envelope.Error.Code != "" || envelope.Error.Message != "") {
			return envelope.Error
		}
		// Gemini Native error envelopes use an integer code plus string status
		// (e.g. {"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}), and
		// streamGenerateContent may wrap the single error object in a JSON array.
		if detail, ok := geminiErrorDetail(raw.Body); ok {
			return detail
		}
		// Some gateways (e.g. Sub2API) return flat top-level error JSON such as
		// {"code":"INSUFFICIENT_BALANCE","message":"Insufficient account balance"}
		// without an outer "error" envelope. Require a non-empty structured code
		// so arbitrary/malformed payloads with only message/prompt fields are ignored.
		if len(raw.Body) <= 4096 {
			var top struct {
				Code    string `json:"code"`
				Type    string `json:"type"`
				Message string `json:"message"`
			}
			if json.Unmarshal(raw.Body, &top) == nil && strings.TrimSpace(top.Code) != "" {
				return llm.ErrorDetail{Code: top.Code, Type: top.Type, Message: top.Message}
			}
		}
		if raw.StatusCode >= 400 { // only a 2xx in-band error may need decoded detail
			return llm.ErrorDetail{}
		}
	}
	if resp, ok := errors.AsType[*llm.ResponseError](err); ok {
		return resp.Detail
	}
	return llm.ErrorDetail{}
}

func geminiErrorDetail(body []byte) (llm.ErrorDetail, bool) {
	type geminiObj struct {
		Error struct {
			Code    int    `json:"code"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
	}
	var obj geminiObj
	if json.Unmarshal(body, &obj) == nil && strings.TrimSpace(obj.Error.Status) != "" {
		status := strings.TrimSpace(obj.Error.Status)
		return llm.ErrorDetail{Code: status, Type: status, Message: obj.Error.Message}, true
	}
	var arr []geminiObj
	if json.Unmarshal(body, &arr) == nil && len(arr) == 1 && strings.TrimSpace(arr[0].Error.Status) != "" {
		status := strings.TrimSpace(arr[0].Error.Status)
		return llm.ErrorDetail{Code: status, Type: status, Message: arr[0].Error.Message}, true
	}
	return llm.ErrorDetail{}, false
}

var edgeRuleID = regexp.MustCompile(`(?i)\brule[ _-]?id\b`)

// edgeRejection identifies WAF/edge HTML challenge responses so rate-limit
// cooldown tracking does not treat an edge RuleID page as a capacity Retry-After.
func edgeRejection(err error, d llm.ErrorDetail) bool {
	if edgeRuleID.MatchString(d.Message) {
		return true
	}
	raw, ok := errors.AsType[*httpclient.Error](err)
	if !ok || raw.StatusCode < 400 {
		return false
	}
	body := bytes.TrimSpace(raw.Body)
	html := bytes.HasPrefix(body, []byte("<")) || strings.HasPrefix(strings.ToLower(raw.Headers.Get("Content-Type")), "text/html")
	return html && raw.StatusCode == http.StatusTooManyRequests || edgeRuleID.Match(body)
}

// Preserve a received upstream HTTP failure if a per-attempt timeout races
// with it, keeping the wire diagnostic intact for audit and cooldown handling.
func (p *PersistentOutboundTransformer) PreserveAttemptErrorOnTimeout(err error) bool {
	if p.state == nil || p.state.preOutput == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	raw, ok := errors.AsType[*httpclient.Error](err)
	return ok && raw != nil && raw.StatusCode >= http.StatusBadRequest
}

// StopBeforeRetry runs only under pipeline interception. Non-replayable/local
// guards are already terminal in the pipeline; any upstream failure before
// output stays eligible for independent per-channel failover.
func (p *PersistentOutboundTransformer) StopBeforeRetry(err error) bool {
	if isProviderCooldown(err) {
		return false
	}
	return errors.Is(err, context.Canceled) || httpclient.IsContextDeadline(err)
}

func (r *preOutputRoutes) failed(s *PersistenceState, err error) {
	c := s.CurrentCandidate
	if c == nil {
		return
	}
	if r.untouched == nil {
		r.untouched = make(map[int]bool, len(s.ChannelModelsCandidates))
		for _, c := range s.ChannelModelsCandidates {
			r.untouched[c.Channel.ID] = true
		}
	}
	delete(r.untouched, c.Channel.ID)
	now := time.Now()
	if d := holdRetryAfter(err, now); d > 0 {
		if r.cooldowns == nil {
			r.cooldowns = make(map[int]time.Time)
		}
		r.cooldowns[c.Channel.ID] = now.Add(d)
	}
}

// Filter after authorization/quotas and before native ranking and top-K. Never
// mutate the base selector's slice (it can be cached for other requests).
type recoveryCandidateSelector struct {
	base   CandidateSelector
	routes *preOutputRoutes
}

func (s recoveryCandidateSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	all, err := s.base.Select(ctx, req)
	if err != nil || len(all) == 0 {
		return all, err
	}
	r := s.routes
	if !r.freshOnly {
		// Initial selection or a new sweep after backoff. A switch-budget
		// boundary inside a sweep must never re-admit its tried prefix.
		if r.untouched == nil {
			r.untouched = make(map[int]bool, len(all))
		} else {
			clear(r.untouched)
		}
		for _, c := range all {
			r.untouched[c.Channel.ID] = true
		}
	}
	if !r.freshOnly && len(r.cooldowns) == 0 {
		return all, nil
	}
	var rest []*ChannelModelsCandidate
	var earliest time.Time
	ready := false
	now := time.Now()
	for _, c := range all {
		if until := r.cooldowns[c.Channel.ID]; now.Before(until) {
			if earliest.IsZero() || until.Before(earliest) {
				earliest = until
			}
			continue
		}
		if r.freshOnly && !r.untouched[c.Channel.ID] {
			ready = true
			continue
		}
		rest = append(rest, c)
	}
	if len(rest) > 0 {
		return rest, nil
	}
	if ready {
		return nil, errNoUntouchedRoute
	}
	if !earliest.IsZero() {
		return nil, &routesCoolingError{until: earliest}
	}
	return nil, errOnlyExcludedSite
}

func providerDelay(err error, now time.Time) (time.Duration, bool) {
	raw, ok := errors.AsType[*httpclient.Error](err)
	if !ok {
		return 0, false
	}
	value := strings.TrimSpace(raw.Headers.Get("Retry-After"))
	if n, e := strconv.ParseUint(value, 10, 64); e == nil || errors.Is(e, strconv.ErrRange) {
		if n > uint64(math.MaxInt64/int64(time.Second)) {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(n) * time.Second, true
	}
	date, e := http.ParseTime(value)
	if e != nil {
		return 0, false
	}
	return max(0, date.Sub(now)), true
}

// Keep the remaining wire cooldown visible to the caller on local refusal, but
// do not feed this synthetic 429 back into the upstream cooldown tracker.
type providerCooldown struct{ raw *httpclient.Error }

func (e *providerCooldown) Unwrap() error   { return e.raw }
func (e *providerCooldown) Error() string   { return "upstream Retry-After cooldown active" }
func (e *providerCooldown) LocalSkip() bool { return true }
func isProviderCooldown(err error) bool     { _, ok := errors.AsType[*providerCooldown](err); return ok }
func newProviderCooldown(until time.Time) error {
	remaining := time.Until(until)
	seconds := remaining / time.Second
	if remaining%time.Second > 0 {
		seconds++
	}
	return &providerCooldown{raw: &httpclient.Error{StatusCode: http.StatusTooManyRequests, Status: http.StatusText(http.StatusTooManyRequests), Headers: http.Header{"Retry-After": {strconv.FormatInt(int64(max(1, seconds)), 10)}}, Body: []byte(`{"error":{"type":"rate_limit_error","message":"upstream Retry-After cooldown active"}}`)}}
}
