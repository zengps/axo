package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/errgroup"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xjson"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/pipeline/stream"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

const testChannelAPIKeysMaxConcurrency = 8

// channelTestMaxTokens bounds row, credential and monitor tests. Gemini and
// Responses upstreams count thinking toward this limit, so a channel that forces
// a high reasoning level needs room left for the visible answer.
const channelTestMaxTokens int64 = 2048

// TestChannelOrchestrator handles channel testing functionality.
// It is stateless and can be reused across multiple test requests.
type TestChannelOrchestrator struct {
	channelService              *biz.ChannelService
	requestService              *biz.RequestService
	systemService               *biz.SystemService
	usageLogService             *biz.UsageLogService
	promptProtectionRuleService *biz.PromptProtectionRuleService
	httpClient                  *httpclient.HttpClient
	modelCircuitBreaker         *biz.ModelCircuitBreaker
	modelMapper                 *ModelMapper
	loadBalancer                *LoadBalancer
	channelLimiterManager       *ChannelLimiterManager
}

// NewTestChannelOrchestrator creates a new TestChannelOrchestrator.
func NewTestChannelOrchestrator(
	channelService *biz.ChannelService,
	requestService *biz.RequestService,
	systemService *biz.SystemService,
	usageLogService *biz.UsageLogService,
	promptProtectionRuleService *biz.PromptProtectionRuleService,
	httpClient *httpclient.HttpClient,
) *TestChannelOrchestrator {
	return &TestChannelOrchestrator{
		channelService:              channelService,
		requestService:              requestService,
		systemService:               systemService,
		usageLogService:             usageLogService,
		promptProtectionRuleService: promptProtectionRuleService,
		httpClient:                  httpClient,
		modelCircuitBreaker:         biz.NewModelCircuitBreaker(),
		modelMapper:                 NewModelMapper(),
		loadBalancer:                NewLoadBalancer(systemService, channelService, NewWeightStrategy()),
		channelLimiterManager:       NewChannelLimiterManager(),
	}
}

// TestChannelRequest represents a channel test request.
type TestChannelRequest struct {
	ChannelID objects.GUID
	ModelID   *string
}

// buildChannelTestRequest creates the request used by channel tests.
func buildChannelTestRequest(model string, useStream bool, systemPrompt string, userPrompt string, responsesWebSocket bool) *llm.Request {
	req := &llm.Request{
		Model: model,
		Messages: []llm.Message{
			{
				Role:    "system",
				Content: llm.MessageContent{Content: lo.ToPtr(systemPrompt)},
			},
			{
				Role:    "user",
				Content: llm.MessageContent{Content: lo.ToPtr(userPrompt)},
			},
		},
		MaxCompletionTokens: lo.ToPtr(channelTestMaxTokens),
		Stream:              lo.ToPtr(useStream),
	}

	if responsesWebSocket {
		// Keep the configured user prompt in the single-message WebSocket payload.
		req.Messages = req.Messages[1:]
		req.MaxCompletionTokens = nil
		req.Stream = lo.ToPtr(true)
	}

	return req
}

// usesResponsesWebSocket reports whether a channel routes Responses requests over WebSocket.
func usesResponsesWebSocket(channel *biz.Channel) bool {
	if channel == nil {
		return false
	}

	for _, endpoint := range channel.ResolveEndpoints() {
		if endpoint.APIFormat != llm.APIFormatOpenAIResponse.String() && endpoint.APIFormat != llm.APIFormatOpenAIResponseCompact.String() {
			continue
		}

		transport := strings.ToLower(strings.TrimSpace(endpoint.Transport))
		if transport == objects.ChannelEndpointTransportWebSocket {
			return true
		}
		if transport != "" {
			continue
		}

		baseURL := endpoint.BaseURL
		if baseURL == "" {
			baseURL = channel.BaseURL
		}
		baseURL = strings.ToLower(strings.TrimSpace(baseURL))
		if strings.HasPrefix(baseURL, "ws://") || strings.HasPrefix(baseURL, "wss://") {
			return true
		}
	}

	return false
}

// TestChannelResult represents the result of a channel test.
type TestChannelResult struct {
	Latency float64
	Success bool
	Message *string
	Error   *string
	Check   biz.ChannelCheck `json:"-"`
}

type probeVerdictKey struct{}

// Observe provider notices before the model mapper restores the requested model
// name. This is a per-test verdict, not a pipeline error: don't retry a notice,
// fabricate an HTTP error, or change the saved provider response or usage.
type channelTestVerdict struct {
	pipeline.DummyMiddleware
	check      biz.ChannelCheck
	notice     atomic.Bool
	lastStatus int
	lastReason string // static, non-sensitive description from this attempt only
}

func (*channelTestVerdict) Name() string { return "channel-test-verdict" }

func (v *channelTestVerdict) middlewares() []pipeline.Middleware {
	return []pipeline.Middleware{stream.EnsureUsage(), v}
}

func (v *channelTestVerdict) OnOutboundLlmRequest(_ context.Context, r *llm.Request, _ llm.APIFormat) (*llm.Request, error) {
	// Called before serialization for every selected attempt (including retries).
	v.lastStatus, v.lastReason = 0, ""
	return r, nil
}

func (v *channelTestVerdict) OnOutboundRawError(_ context.Context, err error) {
	raw, ok := errors.AsType[*httpclient.Error](err)
	// The HTTP transport includes the method and URL of the request that got
	// a response. Local admission errors and synthetic protocol statuses don't
	// prove an HTTP response. Never retain that URL, the headers, or the body.
	if !ok || raw == nil || raw.Method == "" || raw.URL == "" || raw.StatusCode < 400 || raw.StatusCode > 599 || LocalAdmissionError(err) {
		return
	}
	v.lastStatus, v.lastReason = raw.StatusCode, http.StatusText(raw.StatusCode)
	if raw.StatusCode == http.StatusBadRequest && gjson.GetBytes(raw.Body, "error.message").Str == "Invalid request" {
		// Recognize this exact, non-sensitive provider reason. Arbitrary messages
		// may echo the user's prompt or credential; use the standard status instead.
		v.lastReason = "Invalid request"
	}
}

func (v *channelTestVerdict) processError(err error, fallback string) string {
	// The built-in probe is not Claude Code. An explicit client-only refusal
	// says nothing about the key's validity or model availability in that app.
	if v.lastStatus == http.StatusForbidden {
		if raw, ok := errors.AsType[*httpclient.Error](err); ok && raw.StatusCode == http.StatusForbidden {
			switch strings.TrimSuffix(strings.TrimSpace(providerDetail(err).Message), "。") {
			case "本站 Claude 模型仅支持 Claude Code 客户端使用":
				return "probe_not_applicable: HTTP 403 · 此站仅支持 Claude Code，请在 Claude Code 中测试。"
			case "本站 Claude 模型仅支持最新 Claude Code 客户端使用，请升级客户端至最新版本后重试":
				return "probe_not_applicable: HTTP 403 · 此站要求最新版 Claude Code。基础测试不会启动本机客户端。"
			}
		}
	}
	if v.lastStatus != 0 {
		var cause error
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			cause = context.DeadlineExceeded
		case errors.Is(err, context.Canceled):
			cause = context.Canceled
		}
		if cause != nil {
			return fmt.Sprintf("Upstream returned HTTP %d %s; local test finalization: %s", v.lastStatus, v.lastReason, cause)
		}
	}
	if fallback == "" {
		// Protocol errors can retain their 2xx wire envelope as the cause.
		// Its decoded reason need not live at the Chat error.message path.
		if wire, ok := errors.AsType[*httpclient.Error](err); ok && wire.StatusCode >= 200 && wire.StatusCode < 300 {
			if failure, ok := errors.AsType[*llm.ResponseError](err); ok {
				fallback = failure.Detail.Message
			}
		}
	}
	return duduAdmissionTestError(err, fallback)
}

// Only the exact unbilled refusal envelope is a rejection. In particular,
// neither a zero-usage prelude nor a legitimate unmetered answer is one.
func relayForShortRequest(resp gjson.Result) bool {
	if resp.Get("object").Str != "response" || resp.Get("status").Str != "completed" || resp.Get("error").Type != gjson.Null {
		return false
	}
	usage := resp.Get("usage")
	if usage.Get("input_tokens").Raw != "0" || usage.Get("output_tokens").Raw != "0" || usage.Get("total_tokens").Raw != "0" {
		return false
	}
	out := resp.Get("output")
	if out.Get("#").Int() != 1 || out.Get("0.type").Str != "message" || out.Get("0.role").Str != "assistant" {
		return false
	}
	parts := out.Get("0.content")
	if parts.Get("#").Int() != 1 || parts.Get("0.type").Str != "output_text" {
		return false
	}
	code, _, _ := strings.Cut(strings.TrimSpace(parts.Get("0.text").Str), "\n")
	return strings.TrimSpace(code) == "【RelayFor】err.too_short_request"
}

var errTestPromptTooShort = errors.New("RelayFor 拒绝了过短的测试请求，未返回模型回答（err.too_short_request）")

func (v *channelTestVerdict) OnOutboundRawResponse(_ context.Context, r *httpclient.Response) (*httpclient.Response, error) {
	v.notice.Store(false)
	if r != nil {
		resp := gjson.ParseBytes(r.Body)
		if relayForShortRequest(resp) {
			return nil, errTestPromptTooShort
		}
		v.notice.Store(resp.Get("model").Str == "notice" && resp.Get("object").Str == "response")
	}
	return r, nil
}

func (v *channelTestVerdict) OnOutboundRawStream(_ context.Context, events streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	v.notice.Store(false)
	return streams.MapErr(events, func(e *httpclient.StreamEvent) (*httpclient.StreamEvent, error) {
		if e != nil {
			kind := e.Type
			if kind == "" || kind == "message" {
				kind = gjson.GetBytes(e.Data, "type").Str
			}
			if kind == "response.created" || kind == "response.completed" {
				resp := gjson.GetBytes(e.Data, "response")
				// Leave explicit upstream errors to the protocol decoder.
				if kind == "response.completed" && relayForShortRequest(resp) {
					data := gjson.ParseBytes(e.Data)
					if typ := data.Get("type").Str; (typ == "" || typ == kind) && data.Get("error").Type == gjson.Null {
						return nil, errTestPromptTooShort
					}
				}
				if resp.Get("model").Str == "notice" {
					v.notice.Store(true)
				}
			}
		}
		return e, nil
	}), nil
}

// TestChannel tests a specific channel with a simple request.
func (processor *TestChannelOrchestrator) TestChannel(
	ctx context.Context,
	channelID objects.GUID,
	modelID *string,
	proxy *httpclient.ProxyConfig,
) (*TestChannelResult, error) {
	inbound := openai.NewInboundTransformer()
	verdict := &channelTestVerdict{}
	// Create ChatCompletionOrchestrator for this test request
	chatProcessor := &ChatCompletionOrchestrator{
		channelSelector:            NewSpecifiedChannelSelector(processor.channelService, channelID),
		RequestService:             processor.requestService,
		ChannelService:             processor.channelService,
		PromptProvider:             &stubPromptProvider{},
		PromptProtecter:            processor.promptProtectionRuleService,
		PipelineFactory:            pipeline.NewFactory(processor.httpClient),
		Middlewares:                verdict.middlewares(),
		Inbound:                    inbound,
		SystemService:              processor.systemService,
		UsageLogService:            processor.usageLogService,
		proxy:                      proxy,
		ModelMapper:                processor.modelMapper,
		adaptiveLoadBalancer:       processor.loadBalancer,
		failoverLoadBalancer:       processor.loadBalancer,
		circuitBreakerLoadBalancer: processor.loadBalancer,
		channelLimiterManager:      processor.channelLimiterManager,
		modelCircuitBreaker:        processor.modelCircuitBreaker,
	}

	channel, err := processor.channelService.GetChannel(ctx, channelID.ID)
	if err != nil {
		return nil, err
	}

	testModel := lo.FromPtr(modelID)
	if testModel == "" {
		testModel = channel.DefaultTestModel
	}
	systemPrompt, userPrompt, err := processor.systemService.ChannelTestPrompts(ctx)
	if err != nil {
		return nil, err
	}

	// Check if the channel requires streaming
	useStream := channel != nil && channel.Policies.Stream == objects.CapabilityPolicyRequire

	llmRequest := buildChannelTestRequest(testModel, useStream, systemPrompt, userPrompt, usesResponsesWebSocket(channel))

	body, err := json.Marshal(llmRequest)
	if err != nil {
		return nil, err
	}

	// Measure latency
	startTime := time.Now()
	rawResponse, err := chatProcessor.processChannelTest(ctx, body, verdict)

	if err != nil {
		rawErr := inbound.TransformError(ctx, err)
		message := verdict.processError(err, gjson.GetBytes(rawErr.Body, "error.message").String())
		return &TestChannelResult{
			Latency: time.Since(startTime).Seconds(),
			Success: false,
			Message: new(""),
			Error:   new(message),
		}, nil
	}

	result := verdict.result(ctx, rawResponse, startTime)
	processor.confirmPanel(ctx, result, startTime, proxy)
	return result, nil
}

func (processor *TestChannelOrchestrator) confirmPanel(ctx context.Context, result *TestChannelResult, started time.Time, proxy *httpclient.ProxyConfig) {
	// A proxy override exercises a different route than ordinary traffic.
	if result.Success && proxy == nil && contexts.GetSourceOrDefault(ctx, request.SourceAPI) == request.SourceTest {
		processor.channelService.GroupFailover.ConfirmCheck(ctx, result.Check, started, time.Now())
	}
}

// Evaluate the same visible answer for the row, credential and monitor tests.
func (v *channelTestVerdict) result(ctx context.Context, raw ChatCompletionResult, started time.Time) *TestChannelResult {
	fail := func(message string) *TestChannelResult {
		return &TestChannelResult{Latency: time.Since(started).Seconds(), Error: &message}
	}
	var reply string
	var refused, truncated bool
	visibleText := func(choice *llm.Choice, message *llm.Message) string {
		switch lo.FromPtr(choice.FinishReason) {
		case "content_filter":
			refused = true
		case "length":
			truncated = true
		}
		if message == nil {
			return ""
		}
		refused = refused || message.Refusal != ""
		if message.Content.Content != nil {
			return *message.Content.Content
		}
		var parts strings.Builder
		for _, part := range message.Content.MultipleContent {
			if part.Type == "text" && part.Text != nil {
				parts.WriteString(*part.Text)
			}
		}
		return parts.String()
	}
	if events := raw.ChatCompletionStream; events != nil {
		defer events.Close()
		var text strings.Builder
		terminal := false
		for events.Next() {
			if err := ctx.Err(); err != nil {
				return fail(err.Error())
			}
			e := events.Current()
			if e == nil {
				continue
			}
			if string(e.Data) == "[DONE]" {
				terminal = true
				continue
			}
			var chunk llm.Response
			if err := json.Unmarshal(e.Data, &chunk); err != nil {
				return fail("Invalid chat completion stream event")
			}
			if chunk.Error != nil {
				return fail(chunk.Error.Error())
			}
			if len(chunk.Choices) > 0 {
				terminal = terminal || lo.FromPtr(chunk.Choices[0].FinishReason) != ""
				text.WriteString(visibleText(&chunk.Choices[0], chunk.Choices[0].Delta))
			}
		}
		if err := events.Err(); err != nil {
			return fail(err.Error())
		}
		if err := ctx.Err(); err != nil {
			return fail(err.Error())
		}
		// Raw Chat pass-through can reach EOF independently of its decoder.
		// Partial text without a finish or [DONE] is not a successful test.
		if !terminal {
			return fail(llm.ErrStreamIncomplete.Error())
		}
		reply = text.String()
	} else {
		if raw.ChatCompletion == nil {
			return fail("No response from channel")
		}
		response, err := xjson.To[llm.Response](raw.ChatCompletion.Body)
		if err != nil {
			return fail(err.Error())
		}
		if response.Error != nil {
			return fail(response.Error.Error())
		}
		if len(response.Choices) == 0 {
			return fail("No message in response")
		}
		reply = visibleText(&response.Choices[0], response.Choices[0].Message)
	}
	if v.notice.Load() {
		// Never classify ordinary model prose by keyword, or copy arbitrary
		// provider text (which can contain credentials) into the diagnostic.
		if strings.Contains(reply, "仅限") && strings.Contains(reply, "客户端") && strings.Contains(reply, "不支持") {
			return fail("probe_not_applicable: upstream restricts this endpoint to supported clients; the channel test is not a supported client")
		}
		return fail("Upstream returned a service notice instead of a model answer")
	}
	if refused {
		return fail("Upstream refused the test prompt")
	}
	if strings.TrimSpace(reply) == "" {
		if truncated {
			return fail("No visible answer before the output token limit")
		}
		return fail("No visible answer in channel response")
	}
	return &TestChannelResult{Latency: time.Since(started).Seconds(), Success: true, Message: &reply, Check: v.check}
}

// TestAPIKeyResult represents the result of testing a single API key.
type TestAPIKeyResult struct {
	KeyPrefix string
	Success   bool
	Latency   float64
	Error     *string
	Disabled  bool
}

// TestChannelAPIKeysResult represents the aggregated result of testing all API keys.
type TestChannelAPIKeysResult struct {
	ChannelID    objects.GUID
	Total        int
	SuccessCount int
	FailedCount  int
	Results      []*TestAPIKeyResult
}

// TestChannelAPIKeys tests all API keys for a specific channel individually.
func (processor *TestChannelOrchestrator) TestChannelAPIKeys(
	ctx context.Context,
	channelID objects.GUID,
	modelID *string,
	proxy *httpclient.ProxyConfig,
) (*TestChannelAPIKeysResult, error) {
	ch, err := processor.channelService.GetChannel(ctx, channelID.ID)
	if err != nil {
		return nil, err
	}

	allKeys := ch.Credentials.GetAllAPIKeys()
	if len(allKeys) == 0 {
		return nil, fmt.Errorf("no API keys configured for channel")
	}
	if len(allKeys) > 1 {
		// A legacy APIKey may also be present in APIKeys. Test each distinct
		// credential once, in its original order, without editing the channel.
		allKeys = lo.Uniq(allKeys)
	}

	// Build disabled set
	disabledSet := make(map[string]struct{}, len(ch.DisabledAPIKeys))
	for _, dk := range ch.DisabledAPIKeys {
		disabledSet[dk.Key] = struct{}{}
	}

	testModel := lo.FromPtr(modelID)
	if testModel == "" {
		testModel = ch.DefaultTestModel
	}

	useStream := ch.Policies.Stream == objects.CapabilityPolicyRequire
	responsesWebSocket := usesResponsesWebSocket(ch)
	systemPrompt, userPrompt, err := processor.systemService.ChannelTestPrompts(ctx)
	if err != nil {
		return nil, err
	}

	results := make([]*TestAPIKeyResult, len(allKeys))

	var (
		successCount int32
		failedCount  int32
	)

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(min(testChannelAPIKeysMaxConcurrency, len(allKeys)))

	for i, key := range allKeys {
		index := i
		apiKey := key

		group.Go(func() error {
			select {
			case <-groupCtx.Done():
				errMsg := groupCtx.Err().Error()
				results[index] = &TestAPIKeyResult{
					KeyPrefix: maskAPIKey(apiKey),
					Success:   false,
					Error:     &errMsg,
				}

				atomic.AddInt32(&failedCount, 1)

				return nil
			default:
			}

			_, isDisabled := disabledSet[apiKey]
			result := processor.testSingleKey(groupCtx, channelID, apiKey, testModel, useStream, responsesWebSocket, proxy, systemPrompt, userPrompt, isDisabled)
			result.Disabled = isDisabled
			results[index] = result

			if result.Success {
				atomic.AddInt32(&successCount, 1)
				return nil
			}

			atomic.AddInt32(&failedCount, 1)

			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return nil, err
	}

	return &TestChannelAPIKeysResult{
		ChannelID:    channelID,
		Total:        len(allKeys),
		SuccessCount: int(successCount),
		FailedCount:  int(failedCount),
		Results:      results,
	}, nil
}

// TestSingleAPIKey tests a single API key for a channel.
// It verifies that the provided key belongs to the channel before testing.
func (processor *TestChannelOrchestrator) TestSingleAPIKey(
	ctx context.Context,
	channelID objects.GUID,
	key string,
	modelID *string,
	proxy *httpclient.ProxyConfig,
) (*TestAPIKeyResult, error) {
	ch, err := processor.channelService.GetChannel(ctx, channelID.ID)
	if err != nil {
		return nil, err
	}

	// Verify the provided key is actually configured for this channel.
	channelKeys := ch.Credentials.GetAllAPIKeys()
	if len(channelKeys) == 0 {
		return nil, fmt.Errorf("no API keys configured for channel")
	}

	keyBelongsToChannel := lo.Contains(channelKeys, key)
	if !keyBelongsToChannel {
		return nil, fmt.Errorf("the provided API key is not configured for this channel")
	}

	testModel := lo.FromPtr(modelID)
	if testModel == "" {
		testModel = ch.DefaultTestModel
	}

	useStream := ch.Policies.Stream == objects.CapabilityPolicyRequire
	responsesWebSocket := usesResponsesWebSocket(ch)
	systemPrompt, userPrompt, err := processor.systemService.ChannelTestPrompts(ctx)
	if err != nil {
		return nil, err
	}

	disabledSet := make(map[string]struct{}, len(ch.DisabledAPIKeys))
	for _, dk := range ch.DisabledAPIKeys {
		disabledSet[dk.Key] = struct{}{}
	}

	_, isDisabled := disabledSet[key]
	result := processor.testSingleKey(ctx, channelID, key, testModel, useStream, responsesWebSocket, proxy, systemPrompt, userPrompt, isDisabled)
	result.Disabled = isDisabled

	return result, nil
}

// testSingleKey tests a single API key by forcing the use of a specific key via SetAPIKey.
func (processor *TestChannelOrchestrator) testSingleKey(
	ctx context.Context,
	channelID objects.GUID,
	key string,
	testModel string,
	useStream bool,
	responsesWebSocket bool,
	proxy *httpclient.ProxyConfig,
	systemPrompt string,
	userPrompt string,
	disabled bool,
) *TestAPIKeyResult {
	keyPrefix := maskAPIKey(key)

	inbound := openai.NewInboundTransformer()
	verdict := &channelTestVerdict{}

	chatProcessor := &ChatCompletionOrchestrator{
		channelSelector: &SpecifiedChannelSelector{
			ChannelService: processor.channelService,
			ChannelID:      channelID,
			SelectedAPIKey: key,
		},
		RequestService:             processor.requestService,
		ChannelService:             processor.channelService,
		PromptProvider:             &stubPromptProvider{},
		PromptProtecter:            processor.promptProtectionRuleService,
		PipelineFactory:            pipeline.NewFactory(processor.httpClient),
		Middlewares:                verdict.middlewares(),
		Inbound:                    inbound,
		SystemService:              processor.systemService,
		UsageLogService:            processor.usageLogService,
		proxy:                      proxy,
		ModelMapper:                processor.modelMapper,
		adaptiveLoadBalancer:       processor.loadBalancer,
		failoverLoadBalancer:       processor.loadBalancer,
		circuitBreakerLoadBalancer: processor.loadBalancer,
		channelLimiterManager:      processor.channelLimiterManager,
		modelCircuitBreaker:        processor.modelCircuitBreaker,
	}

	llmRequest := buildChannelTestRequest(testModel, useStream, systemPrompt, userPrompt, responsesWebSocket)

	body, err := json.Marshal(llmRequest)
	if err != nil {
		errMsg := err.Error()

		return &TestAPIKeyResult{
			KeyPrefix: keyPrefix,
			Success:   false,
			Error:     &errMsg,
		}
	}

	startTime := time.Now()

	rawResponse, err := chatProcessor.processChannelTest(ctx, body, verdict)
	if err != nil {
		rawErr := inbound.TransformError(ctx, err)
		message := verdict.processError(err, gjson.GetBytes(rawErr.Body, "error.message").String())

		return &TestAPIKeyResult{
			KeyPrefix: keyPrefix,
			Success:   false,
			Latency:   time.Since(startTime).Seconds(),
			Error:     new(message),
		}
	}

	result := verdict.result(ctx, rawResponse, startTime)
	if !disabled {
		processor.confirmPanel(ctx, result, startTime, proxy)
	}
	return &TestAPIKeyResult{
		KeyPrefix: keyPrefix,
		Success:   result.Success,
		Latency:   result.Latency,
		Error:     result.Error,
	}
}

// maskAPIKey returns a masked version of the API key for display.
func maskAPIKey(key string) string {
	if len(key) <= 8 {
		return "****"
	}

	return key[:4] + "****" + key[len(key)-4:]
}
