package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

type singleProbeContextKey struct{}

// IsSingleProbe lets Process disable retries for an intentionally single probe.
func IsSingleProbe(ctx context.Context) bool {
	value, _ := ctx.Value(singleProbeContextKey{}).(bool)
	return value
}

// Row, credential and monitor tests share this dispatch boundary. The source
// still identifies the caller in the request log; it is not a retry budget.
func (processor *ChatCompletionOrchestrator) processChannelTest(ctx context.Context, body []byte, verdict *channelTestVerdict) (ChatCompletionResult, error) {
	ctx = context.WithValue(ctx, probeVerdictKey{}, verdict)
	return processor.Process(context.WithValue(ctx, singleProbeContextKey{}, true), &httpclient.Request{
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    body,
	})
}

// ProbeRequest is a single, explicitly selected monitor target. APIKey never
// leaves the server; an empty key is valid only for non-key credentials.
type ProbeRequest struct {
	ChannelID    objects.GUID
	Model        string
	APIKey       string
	SystemPrompt string
	UserPrompt   string
	MaxTokens    int64
}

// Probe reuses the channel tester's orchestrator and normal executor. It keeps
// the specified credential, channel proxy/persona, persistence and usage hooks;
// it never changes channel or credential enablement and never tests a batch.
func (processor *TestChannelOrchestrator) Probe(ctx context.Context, input ProbeRequest) (*TestChannelResult, error) {
	ctx = contexts.WithSource(ctx, request.SourceMonitor)
	ch, err := processor.channelService.GetChannel(ctx, input.ChannelID.ID)
	if err != nil {
		return nil, err
	}
	validate := func(ch *biz.Channel) error { return validateMonitorChannel(ch, input.APIKey) }
	if err := validate(ch); err != nil {
		return nil, err
	}
	if strings.TrimSpace(input.Model) == "" {
		return nil, fmt.Errorf("probe model is required")
	}
	// An IQ task supplies its own user question, not its own system prompt.
	// Resolve missing parts independently from the normal test settings.
	if input.SystemPrompt == "" || input.UserPrompt == "" {
		systemPrompt, userPrompt, err := processor.systemService.ChannelTestPrompts(ctx)
		if err != nil {
			return nil, err
		}
		if input.SystemPrompt == "" {
			input.SystemPrompt = systemPrompt
		}
		if input.UserPrompt == "" {
			input.UserPrompt = userPrompt
		}
	}
	if input.MaxTokens <= 0 {
		input.MaxTokens = channelTestMaxTokens
	}
	inbound := openai.NewInboundTransformer()
	verdict := &channelTestVerdict{}
	chatProcessor := &ChatCompletionOrchestrator{
		channelSelector: &SpecifiedChannelSelector{
			ChannelService:  processor.channelService,
			ChannelID:       input.ChannelID,
			SelectedAPIKey:  input.APIKey,
			validateChannel: validate,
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
		ModelMapper:                processor.modelMapper,
		adaptiveLoadBalancer:       processor.loadBalancer,
		failoverLoadBalancer:       processor.loadBalancer,
		circuitBreakerLoadBalancer: processor.loadBalancer,
		channelLimiterManager:      processor.channelLimiterManager,
		modelCircuitBreaker:        processor.modelCircuitBreaker,
	}
	// A monitor keeps its own instructions, question and budget even on WebSocket.
	useStream := ch.Policies.Stream == objects.CapabilityPolicyRequire || usesResponsesWebSocket(ch)
	request := buildChannelTestRequest(input.Model, useStream, input.SystemPrompt, input.UserPrompt, false)
	request.MaxCompletionTokens = lo.ToPtr(input.MaxTokens)
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	rawResponse, err := chatProcessor.processChannelTest(ctx, body, verdict)
	if err != nil {
		var detail string
		if rawErr := inbound.TransformError(ctx, err); rawErr != nil {
			detail = gjson.GetBytes(rawErr.Body, "error.message").String()
		}
		if detail == "" {
			detail = err.Error()
		}
		message := verdict.processError(err, detail)
		return &TestChannelResult{Latency: time.Since(started).Seconds(), Success: false, Error: &message}, nil
	}
	return verdict.result(ctx, rawResponse, started), nil
}

func validateMonitorChannel(ch *biz.Channel, key string) error {
	if ch.DeletedAt != 0 || ch.Status == channel.StatusArchived {
		return fmt.Errorf("channel is unavailable for monitoring")
	}
	keys := ch.Credentials.GetAllAPIKeys()
	ref := key
	if key != "" {
		if !lo.Contains(keys, key) {
			return fmt.Errorf("probe credential is no longer configured on channel")
		}
	} else if len(keys) != 0 {
		return fmt.Errorf("key-based probes require an explicit credential")
	} else {
		ref = objects.OAuthCredentialRef
	}
	for _, disabled := range ch.DisabledAPIKeys {
		if disabled.Key == ref && !disabled.IsExpired() {
			return fmt.Errorf("monitor credential is disabled")
		}
	}
	return nil
}
