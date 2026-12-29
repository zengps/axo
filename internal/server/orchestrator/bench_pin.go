package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer"
)

// The row tester also allows manually disabled channels. Never enable one,
// resurrect an archived row, or use GetChannelWithKey to bypass a key disable.
type benchSelector struct {
	row      *ent.Channel
	selector *SpecifiedChannelSelector
	model    string
	secret   string
}

// WithBenchChannel creates a private dispatch and session domain. No previous
// response, cooldown or circuit-breaker state is shared with regular traffic.
func (p *ChatCompletionOrchestrator) WithBenchChannel(ctx context.Context, channels *biz.ChannelService, id objects.GUID, model string) (*ChatCompletionOrchestrator, *ent.Channel, error) {
	ch, err := channels.GetChannel(ctx, id.ID)
	if err != nil || ch.DeletedAt != 0 || (ch.Status != channel.StatusEnabled && ch.Status != channel.StatusDisabled) {
		return nil, nil, errors.New("channel is unavailable for testing")
	}
	if _, ok := ch.GetDirectModelEntries()[model]; !ok || strings.TrimSpace(model) == "" {
		return nil, nil, errors.New("select a supported upstream model, not a routing alias")
	}
	secret := benchCredential(ch)
	if strings.TrimSpace(secret) == "" {
		return nil, nil, errors.New("channel test requires one unambiguous enabled credential")
	}
	clone := p.WithChannelSelector(&benchSelector{row: ch.Channel, selector: NewSpecifiedChannelSelector(channels, id), model: model, secret: secret})
	clone.PromptProvider = &stubPromptProvider{}
	clone.responsesSessions = newResponsesSessionStore()
	clone.channelLimiterManager = p.channelLimiterManager.isolatedAdmission()
	clone.channelLimiterMetrics = nil
	clone.rateLimitTracker = NewChannelRequestTracker()
	clone.modelCircuitBreaker = nil
	clone.proxy = nil
	return clone, ch.Channel, nil
}

func benchCredential(ch *biz.Channel) string {
	refs := ch.Credentials.GetEnabledCredentialRefs(ch.DisabledAPIKeys)
	if len(refs) != 1 || ch.Type == channel.TypeOpenaiFake || ch.Type == channel.TypeAnthropicFake || ch.Type == channel.TypeAntigravity {
		return ""
	}
	if ch.Credentials.IsOAuth() {
		// The fixed OAuth bookkeeping sentinel alone cannot identify an account.
		creds, err := ch.Credentials.ResolveOAuthCredentials()
		if err != nil || len(ch.Credentials.GetAllAPIKeys()) != 0 {
			return ""
		}
		return creds.AccessToken
	}
	return refs[0]
}

func (s *benchSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	if req.Model != s.model || (req.RequestType != "" && req.RequestType != llm.RequestTypeChat) {
		return nil, transformer.ErrInvalidRequest
	}
	// Use precisely the fresh channel whose credentials we check, never a
	// cached enabled-channel candidate or a second lookup after validation.
	candidates, err := s.selector.Select(ctx, req)
	if err != nil || len(candidates) != 1 {
		return nil, benchConflict()
	}
	ch := candidates[0].Channel
	// Switching ordinary routing on or off must not invalidate a pinned run.
	if ch.ID != s.row.ID || ch.DeletedAt != 0 || (ch.Status != channel.StatusEnabled && ch.Status != channel.StatusDisabled) ||
		ch.Type != s.row.Type || ch.BaseURL != s.row.BaseURL ||
		benchCredential(ch) != s.secret || !reflect.DeepEqual(ch.Credentials, s.row.Credentials) ||
		!reflect.DeepEqual(ch.Endpoints, s.row.Endpoints) || !reflect.DeepEqual(ch.Settings, s.row.Settings) {
		return nil, benchConflict()
	}
	// Do not let a 307/308 replay this generation at a different URL. Keep
	// the configured transport/proxy, and never mutate its shared client.
	if ch.HTTPClient != nil {
		ch.HTTPClient = ch.HTTPClient.WithRejectHTTPSDowngrade()
		ch.HTTPClient.GetNativeClient().CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("channel test refused redirect")
		}
	}
	return candidates, nil
}

func benchConflict() error {
	return &llm.ResponseError{StatusCode: http.StatusConflict, Detail: llm.ErrorDetail{
		Type: "invalid_request_error", Message: "channel test target unavailable or changed; start a new test",
	}}
}

// Validate before Responses session expansion and before pass-through. In
// particular encoding/json alone accepts duplicate and case-folded model keys.
func (s *benchSelector) prepare(ctx context.Context, r *httpclient.Request, sessions *responsesSessionStore) error {
	fields, ok := nativeTurnDecodeObject(r.Body)
	if !ok {
		return transformer.ErrInvalidRequest
	}
	switch r.Path {
	case "/v1/messages":
		ok = nativeTurnKeys(fields, "model", "messages", "max_tokens", "system", "thinking", "output_config", "output_format", "stream",
			"tools", "tool_choice", "metadata", "temperature", "top_k", "top_p", "stop_sequences", "service_tier", "cache_control", "context_management", "speed",
			"safeguards", "container", "inference_geo")
	case "/v1/responses":
		ok = nativeTurnKeys(fields, "model", "input", "instructions", "reasoning", "text", "stream", "stream_options", "tools", "tool_choice", "parallel_tool_calls",
			"max_output_tokens", "max_tool_calls", "include", "metadata", "client_metadata", "temperature", "top_p", "top_logprobs", "store", "service_tier",
			"user", "safety_identifier", "prompt_cache_key", "prompt_cache_retention", "previous_response_id", "truncation", "context_management", "background")
		input := gjson.ParseBytes(fields["input"])
		ok = ok && (input.IsArray() || input.Type == gjson.String) && (fields["background"] == nil || string(fields["background"]) == "false")
		if id := nativeTurnString(fields["previous_response_id"]); id != "" && sessions.lookup(ctx, id) == nil {
			return transformer.ErrInvalidRequest
		}
	default:
		return transformer.ErrInvalidRequest
	}
	if !ok {
		return transformer.ErrInvalidRequest
	}
	for _, tool := range gjson.ParseBytes(fields["tools"]).Array() {
		if strings.EqualFold(tool.Get("type").Str, "mcp") || tool.Get("server_url").Exists() || tool.Get("authorization").Exists() || tool.Get("headers").Exists() {
			return transformer.ErrInvalidRequest
		}
	}
	model := nativeTurnString(fields["model"])
	if model == s.model {
		return nil
	}
	if model != s.model+"[1m]" || strings.HasSuffix(s.model, "[1m]") {
		return transformer.ErrInvalidModel
	}
	// [1m] belongs to the local CLI. Replace it in raw JSON too, so that
	// neither pass-through nor execution persistence sees the alias.
	fields["model"], _ = json.Marshal(s.model)
	body, err := json.Marshal(fields)
	r.Body = body
	return err
}

// Run after provider conversion, native passthrough, channel overrides and
// transport finalization. The execution ledger must not claim an unsent model.
func (s *benchSelector) verifyWire() pipeline.Middleware {
	return pipeline.OnRawRequest("verify-bench-target", func(_ context.Context, r *httpclient.Request) (*httpclient.Request, error) {
		// A transformed request can be large; scan its top level without
		// decoding another copy of the entire tool history.
		if r.Method != http.MethodPost || r.Auth != nil || !gjson.ValidBytes(r.Body) {
			return nil, benchConflict()
		}
		modelOK := false
		gjson.ParseBytes(r.Body).ForEach(func(key, value gjson.Result) bool {
			if !strings.EqualFold(key.Str, "model") {
				return true
			}
			modelOK = !modelOK && key.Str == "model" && value.Type == gjson.String && value.Str == s.model
			return modelOK
		})
		if !modelOK {
			return nil, benchConflict()
		}
		found := false
		for name, values := range r.Headers {
			if !httpclient.IsSensitiveHeader(name) {
				continue
			}
			expected := s.secret
			switch strings.ToLower(name) {
			case "authorization":
				expected = "Bearer " + s.secret
			case "x-api-key", "api-key":
			default:
				return nil, benchConflict()
			}
			if found || len(values) != 1 || values[0] != expected {
				return nil, benchConflict()
			}
			found = true
		}
		if !found {
			return nil, benchConflict()
		}
		return r, nil
	})
}
