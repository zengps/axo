package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

var _ pipeline.AttemptObserver = (*PersistentOutboundTransformer)(nil)

// ObserveAttempt snapshots the admitted route before a retry can replace its
// execution, model, or transformer. No selection, settings, or database reads.
func (p *PersistentOutboundTransformer) ObserveAttempt(ctx context.Context) func(*pipeline.Result, error) {
	if p == nil {
		return nil
	}
	p.groupFailoverAttempt = nil
	state := p.state
	if state == nil || state.ChannelService == nil || state.ChannelService.GroupFailover == nil ||
		state.RequestExec == nil || state.RequestExec.ChannelID <= 0 || state.RequestExec.ModelID == "" {
		return nil
	}
	if IsSingleProbe(ctx) {
		// Capture only the admitted dispatch. Grading and commit happen later.
		if v, ok := ctx.Value(probeVerdictKey{}).(*channelTestVerdict); ok {
			e := state.RequestExec
			if project, scoped := contexts.GetProjectID(ctx); scoped && project == e.ProjectID && e.ID > 0 {
				v.check = biz.ChannelCheck{Project: project, Channel: e.ChannelID, Model: e.ModelID, ID: "execution:" + strconv.Itoa(e.ID)}
			}
		}
		return nil
	}
	if state.RoutingPolicy.LoadBalancerStrategy != biz.LoadBalancerStrategyFailover ||
		contexts.GetSourceOrDefault(ctx, entrequest.SourceAPI) != entrequest.SourceAPI {
		return nil
	}
	group := state.OriginalModel
	if state.Request != nil {
		if state.Request.Source != "" && state.Request.Source != entrequest.SourceAPI {
			return nil
		}
		if state.Request.ModelID != "" {
			group = state.Request.ModelID
		}
	}
	if group == "" {
		return nil
	}

	attempt := &groupFailoverAttempt{
		ctx:       ctx,
		health:    state.ChannelService.GroupFailover,
		group:     group,
		channelID: state.RequestExec.ChannelID,
		actual:    state.RequestExec.ModelID,
		failures:  &state.failoverFailures,
		onSuccess: failoverAffinitySuccess(ctx, state),
	}
	attempt.started = time.Now()
	p.groupFailoverAttempt = attempt
	return func(result *pipeline.Result, err error) {
		p.groupFailoverAttempt = nil
		if err != nil {
			attempt.finish(err, false)
			return
		}
		if result == nil {
			return
		}
		if result.Stream {
			if result.EventStream != nil {
				result.EventStream = &groupFailoverResultStream{Stream: result.EventStream, attempt: attempt}
			}
			return
		}
		if result.Response == nil {
			return
		}
		if attempt.streaming {
			attempt.mu.Lock()
			attempt.consumerTerminal = result.Response.StatusCode >= http.StatusOK && result.Response.StatusCode < http.StatusMultipleChoices && len(result.Response.Body) > 0
			attempt.mu.Unlock()
			attempt.consumerFinished(nil)
		} else {
			if result.Response.StatusCode < http.StatusOK || result.Response.StatusCode >= http.StatusMultipleChoices || len(result.Response.Body) == 0 {
				attempt.mu.Lock()
				attempt.affinityVeto = true
				attempt.mu.Unlock()
			}
			attempt.finish(nil, true)
		}
	}
}

// ObserveDeliveredResponse can only veto success evidence established from the provider.
// The pipeline invokes it after response middlewares, before attempt completion.
func (p *PersistentOutboundTransformer) ObserveDeliveredResponse(resp *llm.Response) {
	if p == nil || p.groupFailoverAttempt == nil {
		return
	}
	a := p.groupFailoverAttempt
	veto := resp == nil || resp.Error != nil || groupFailoverResponseRejected(resp) || !pipeline.HasResponseContent(resp)
	a.mu.Lock()
	a.affinityVeto = a.affinityVeto || veto
	a.deliveredResponse = true
	a.mu.Unlock()
}

// DeliveredStreamObserver binds the final decoded consumer to this exact attempt.
// It observes only events already consumed by the existing pipeline.
func (p *PersistentOutboundTransformer) DeliveredStreamObserver() func(*llm.Response) {
	if p == nil || p.groupFailoverAttempt == nil {
		return nil
	}
	a := p.groupFailoverAttempt
	chatStream := p.state != nil && p.state.Request != nil && p.state.Request.Format == string(llm.APIFormatOpenAIChatCompletion)
	return func(resp *llm.Response) {
		if resp == nil {
			return
		}
		rejected := resp.Error != nil || groupFailoverResponseRejected(resp)
		a.mu.Lock()
		content := a.deliveredStreamContent
		a.mu.Unlock()
		if !content && !rejected {
			// The Chat encoder drops a pure signature delta; it was decoded but
			// nothing in that frame is delivered. Mixed content is unaffected.
			content = pipeline.HasResponseContent(resp) && !(chatStream && openai.IsReasoningSignatureEvent(resp))
		}
		a.mu.Lock()
		a.deliveredStreamContent = a.deliveredStreamContent || content
		a.affinityVeto = a.affinityVeto || rejected
		a.mu.Unlock()
	}
}

// The retry budget controls executions, not the number of independent health
// samples. Remember only failures of this logical request, including retries
// interleaved with other channels. The normal success path allocates nothing.
type failoverRequestFailures struct {
	mu   sync.Mutex
	seen map[failoverRequestRoute]struct{}
}

type failoverRequestRoute struct {
	channelID     int
	group, actual string
}

func (f *failoverRequestFailures) first(route failoverRequestRoute) bool {
	if f == nil {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.seen[route]; ok {
		return false
	}
	if f.seen == nil {
		f.seen = make(map[failoverRequestRoute]struct{})
	}
	f.seen[route] = struct{}{}
	return true
}

//nolint:containedctx // One logical attempt owns the context, including its stream.
type groupFailoverAttempt struct {
	ctx              context.Context
	health           *biz.GroupFailoverHealth
	failures         *failoverRequestFailures
	group            string
	channelID        int
	actual           string
	started          time.Time
	streaming        bool
	independentDrain bool
	onSuccess        func()
	speed            *groupSpeedEvidence // this attempt only; fields guarded by mu

	once sync.Once
	mu   sync.Mutex
	// Raw/decoded provider state is written by the decoder. With pass-through,
	// the client consumes the original events independently of that decoder.
	providerTerminal       bool
	providerErr            error
	decoderDone            bool
	decoderErr             error
	aggregationDeferred    bool
	policyRejected         bool
	hasContent             bool
	responseTerminal       bool
	deliveredResponse      bool
	deliveredStreamContent bool
	affinityVeto           bool
	aggregatedComplete     bool
	consumerTerminal       bool // actual delivered terminal, or a successful non-stream aggregate
	consumerDone           bool
	consumerErr            error
}

func (a *groupFailoverAttempt) finish(err error, completed bool) {
	a.once.Do(func() {
		a.mu.Lock()
		rejected := a.policyRejected
		hasContent := a.hasContent && !a.affinityVeto
		confirmedOutput := a.responseTerminal && a.deliveredResponse
		if a.streaming {
			confirmedOutput = a.providerTerminal && a.deliveredStreamContent
		}
		var speed groupSpeedEvidence
		if a.speed != nil && (!a.streaming || (a.consumerDone && a.decoderDone && a.consumerErr == nil && a.decoderErr == nil && a.providerErr == nil)) {
			speed = *a.speed
		}
		// Prefer the provider's specific error if the pipeline reported a
		// more generic upstream error while opening or draining the stream.
		if err != nil && pipeline.IsUpstreamError(err) && !LocalAdmissionError(err) && !errors.Is(err, transformer.ErrInvalidRequest) {
			if a.providerErr != nil {
				err = a.providerErr
			} else if a.decoderErr != nil {
				err = a.decoderErr
			}
		}
		a.mu.Unlock()
		if rejected && (err == nil || errors.Is(err, llm.ErrStreamIncomplete)) {
			return
		}
		if err != nil {
			if groupFailoverProviderFailure(a.ctx, err) {
				if a.failures.first(failoverRequestRoute{a.channelID, a.group, a.actual}) {
					a.health.Observe(a.group, a.channelID, a.actual, false, time.Now())
				}
			}
		} else if completed && (a.streaming || a.ctx.Err() == nil) {
			now := time.Now()
			started := a.started
			if started.IsZero() {
				started = now
			}
			if hasContent && confirmedOutput && a.ctx.Err() == nil {
				a.health.RecoverAttempt(a.group, a.channelID, a.actual, started, now)
				if !speed.excluded && speed.elapsed > 0 && speed.input > 0 && speed.output > 0 {
					a.health.ObserveSpeed(a.group, a.channelID, a.actual, speed.elapsed, speed.input, speed.output, speed.at)
				}
				if a.onSuccess != nil {
					a.onSuccess()
				}
			} else {
				a.health.RecoverExchange(a.group, a.channelID, a.actual, started, now)
			}
		}
	})
}

// The pass-through consumer and the existing decoder drain may finish in either
// order. The last one to finish records the attempt; neither starts another read.
func (a *groupFailoverAttempt) finishStream() {
	a.mu.Lock()
	if !a.consumerDone || (a.independentDrain && !a.decoderDone) ||
		(a.aggregationDeferred && a.providerErr == nil && a.decoderErr == nil && a.consumerErr == nil) {
		a.mu.Unlock()
		return
	}
	if !a.decoderDone && !a.providerTerminal && a.providerErr == nil {
		// A downstream middleware stopped without consuming the provider.
		a.mu.Unlock()
		return
	}
	err := a.providerErr
	if err == nil {
		err = a.decoderErr
	}
	if err == nil {
		err = a.consumerErr
	}
	completed := a.providerTerminal || a.aggregatedComplete
	delivered := a.consumerTerminal
	a.mu.Unlock()

	if err != nil && !(completed && a.ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))) {
		a.finish(err, false)
	} else if completed {
		// A provider terminal (e.g. Chat [DONE]) need not produce a terminal
		// in the client protocol. EOF alone must not heal even the local route.
		a.finish(nil, delivered)
	} else {
		a.finish(pipeline.WrapUpstreamError(llm.ErrStreamIncomplete), false)
	}
}

func (a *groupFailoverAttempt) consumerFinished(err error) {
	a.mu.Lock()
	a.consumerDone = true
	a.consumerErr = err
	a.mu.Unlock()
	a.finishStream()
}

func (a *groupFailoverAttempt) providerFinished(ts *OutboundPersistentStream) {
	if a.ctx.Err() != nil {
		return
	}
	// No new request or buffering: use the existing persistence aggregation.
	// Bound the additional work if a large stream ended without a terminal.
	err := ts.stream.Err()
	a.mu.Lock()
	if err != nil && a.providerErr == nil {
		a.providerErr = pipeline.WrapUpstreamError(errors.Join(err, llm.ErrStreamIncomplete))
	}
	checkAggregate := a.providerErr == nil && !a.providerTerminal && len(ts.responseChunks) > 0
	if checkAggregate && (ts.attemptBytes > maxAttemptAggregateBytes || len(ts.responseChunks) > maxAttemptAggregateEvents) {
		// Leave large aggregations to persistence. It will deliver the same
		// acceptance decision once, without an extra parse or a false failure.
		a.aggregationDeferred = true
		checkAggregate = false
	}
	a.mu.Unlock()
	if checkAggregate {
		body, meta, err := ts.aggregateResponse(context.WithoutCancel(a.ctx))
		a.mu.Lock()
		a.aggregatedComplete = err == nil && groupFailoverAggregatedComplete(body, meta)
		a.mu.Unlock()
	}
}

const (
	maxAttemptAggregateEvents = 1024
	maxAttemptAggregateBytes  = 1 << 20
)

func (a *groupFailoverAttempt) finishDeferredAggregation(body []byte, meta llm.ResponseMeta, err error) {
	a.mu.Lock()
	if !a.aggregationDeferred {
		a.mu.Unlock()
		return
	}
	a.aggregationDeferred = false
	a.aggregatedComplete = err == nil && groupFailoverAggregatedComplete(body, meta)
	a.mu.Unlock()
	a.finishStream()
}

// Only real provider events can prove completion; some transformers synthesize
// [DONE] or a finish reason even when a stream ends without a terminal event.
func (a *groupFailoverAttempt) providerEvent(event *httpclient.StreamEvent, format llm.APIFormat, terminal bool) {
	// The persistent stream and provider decoder already recognize structured
	// errors. Record completion only from this real source, never an inbound
	// transformer's synthetic terminal (including a bare [DONE] in Responses).
	var failure error
	switch format {
	case llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseWebSocket:
		kind := event.Type
		if kind == "" || kind == "message" {
			kind = gjson.GetBytes(event.Data, "type").String()
		}
		terminal = kind == "response.completed"
		status := gjson.GetBytes(event.Data, "response.status").String()
		incomplete := kind == "response.incomplete" || kind == "response.cancelled" || kind == "response.canceled"
		if terminal {
			switch status {
			case "incomplete", "in_progress", "cancelled", "canceled":
				incomplete = true
			}
		}
		if incomplete {
			reason := gjson.GetBytes(event.Data, "response.incomplete_details.reason").String()
			if reason == "content_filter" {
				a.markPolicyRejected()
			}
			// A real token-limit terminal is the Responses equivalent of Chat's
			// finish_reason=length, not a provider availability failure.
			if reason == "max_output_tokens" && (kind == "response.incomplete" || kind == "response.completed" && status == "incomplete") {
				terminal = true
			} else {
				failure = llm.ErrStreamIncomplete
				terminal = false
			}
		}
		if a.speed != nil {
			switch {
			case terminal:
				if (status != "" && status != "completed" && status != "incomplete") || groupSpeedHostedOutput(event.Data, "response.output.#.type") {
					a.excludeSpeed()
				}
			case kind == "response.output_item.added" || kind == "response.output_item.done":
				if !groupSpeedOrdinaryItem(gjson.GetBytes(event.Data, "item.type").Str) {
					a.excludeSpeed()
				}
			}
		}
	case llm.APIFormatOllamaChat:
		terminal = gjson.GetBytes(event.Data, "done").Bool()
	case llm.APIFormatAnthropicMessage:
		// message_start can carry a provisional output_tokens=1, repeated by
		// the decoder on message_stop even when no final count arrived.
		if a.speed != nil && event.Type == "message_delta" {
			n := gjson.GetBytes(event.Data, "usage.output_tokens")
			a.mu.Lock()
			a.speed.anthropicFinalOutput = n.Int()
			a.mu.Unlock()
		}
	case llm.APIFormatGeminiContents:
		a.observeGeminiBlock(event.Data)
	}
	if failure != nil || terminal {
		a.mu.Lock()
		if failure != nil {
			a.providerErr = pipeline.WrapUpstreamError(failure)
		}
		a.providerTerminal = a.providerTerminal || terminal
		a.mu.Unlock()
	}
}

func groupFailoverAggregatedComplete(body []byte, meta llm.ResponseMeta) bool {
	if len(body) == 0 {
		return false
	}
	status := gjson.GetBytes(body, "status").String()
	if status == "failed" || status == "error" || status == "incomplete" || status == "in_progress" || status == "canceled" || status == "cancelled" {
		return false
	}
	// Use the persistence contract for protocols whose final usage (rather
	// than an explicit terminal marker) establishes a complete aggregation.
	return isCompletedAggregated(meta) || status == "completed"
}

func (a *groupFailoverAttempt) markPolicyRejected() {
	a.mu.Lock()
	a.policyRejected = true
	a.mu.Unlock()
}

// Gemini can reject a prompt with no candidates; that evidence does not
// survive conversion to normalized choices.
func (a *groupFailoverAttempt) observeGeminiBlock(body []byte) {
	if reason := gjson.GetBytes(body, "promptFeedback.blockReason").String(); reason != "" && reason != "BLOCK_REASON_UNSPECIFIED" {
		a.markPolicyRejected()
	}
	if a.speed != nil {
		// The generic Gemini decoder maps unknown reasons to stop. A safety
		// finish or malformed tool call is not a measured text success.
		gjson.GetBytes(body, "candidates.#.finishReason").ForEach(func(_, reason gjson.Result) bool {
			if reason.Str != "" && reason.Str != "STOP" && reason.Str != "MAX_TOKENS" {
				a.excludeSpeed()
				return false
			}
			return true
		})
	}
}

// Policy/refusal results are not provider-capacity failures, including providers
// that return an empty generation instead of a structured error for a block.
func (a *groupFailoverAttempt) decodedResponse(resp *llm.Response) {
	if resp == nil {
		return
	}
	if resp.Error != nil {
		a.mu.Lock()
		a.providerErr = pipeline.WrapUpstreamError(resp.Error)
		a.mu.Unlock()
	}
	if groupFailoverResponseRejected(resp) {
		a.markPolicyRejected()
		return
	}
	// A real answer can heal another group even without trace affinity or
	// attributable speed metrics. Keep observing the existing decoder.
	a.mu.Lock()
	hasContent := a.hasContent
	a.mu.Unlock()
	if !hasContent {
		hasContent = pipeline.HasResponseContent(resp)
	}
	terminal := false
	if !a.streaming {
		for _, choice := range resp.Choices {
			terminal = terminal || groupFailoverSuccessfulFinish(choice.FinishReason)
		}
		if resp.Completion != nil {
			for _, choice := range resp.Completion.Choices {
				terminal = terminal || groupFailoverSuccessfulFinish(choice.FinishReason)
			}
		}
	}
	a.mu.Lock()
	a.hasContent = a.hasContent || hasContent
	a.responseTerminal = a.responseTerminal || terminal
	if a.speed != nil {
		a.speed.observeDecoded(resp, !a.streaming || a.providerTerminal)
	}
	a.mu.Unlock()
}

func groupFailoverSuccessfulFinish(reason *string) bool {
	if reason == nil {
		return false
	}
	switch *reason {
	case "stop", "length", "tool_calls", "function_call":
		return true
	default:
		return false
	}
}

func groupFailoverResponseRejected(resp *llm.Response) bool {
	if resp == nil {
		return false
	}
	for _, choice := range resp.Choices {
		if (choice.FinishReason != nil && *choice.FinishReason == "content_filter") ||
			(choice.Message != nil && choice.Message.Refusal != "") || (choice.Delta != nil && choice.Delta.Refusal != "") {
			return true
		}
	}
	if resp.Completion != nil {
		for _, choice := range resp.Completion.Choices {
			if choice.FinishReason != nil && *choice.FinishReason == "content_filter" {
				return true
			}
		}
	}
	return false
}

func (a *groupFailoverAttempt) observeResponsesBody(body []byte) {
	status := gjson.GetBytes(body, "status").String()
	reason := gjson.GetBytes(body, "incomplete_details.reason").String()
	a.mu.Lock()
	a.responseTerminal = status == "completed" || status == "incomplete" && reason == "max_output_tokens"
	a.mu.Unlock()
	if a.speed != nil && groupSpeedHostedOutput(body, "output.#.type") {
		a.excludeSpeed()
	}
	if reason == "content_filter" {
		a.markPolicyRejected()
	}
}

type groupFailoverDecoderStream struct {
	streams.Stream[*llm.Response]
	attempt *groupFailoverAttempt
}

func (s *groupFailoverDecoderStream) Next() bool {
	if s.Stream.Next() {
		return true
	}
	a := s.attempt
	a.mu.Lock()
	a.decoderDone = true
	if a.ctx.Err() == nil {
		err := s.Stream.Err()
		if err != nil {
			a.decoderErr = pipeline.WrapUpstreamError(errors.Join(err, llm.ErrStreamIncomplete))
		}
	}
	a.mu.Unlock()
	a.finishStream()
	return false
}

func (s *groupFailoverDecoderStream) Current() *llm.Response {
	resp := s.Stream.Current()
	s.attempt.decodedResponse(resp)
	return resp
}

type groupFailoverResultStream struct {
	streams.Stream[*httpclient.StreamEvent]
	attempt *groupFailoverAttempt
}

func (s *groupFailoverResultStream) Next() bool {
	if s.Stream.Next() {
		return true
	}
	var err error
	if s.attempt.ctx.Err() == nil {
		err = s.Stream.Err()
	}
	s.attempt.consumerFinished(err)
	return false
}

func (s *groupFailoverResultStream) Current() *httpclient.StreamEvent {
	event := s.Stream.Current()
	if event != nil && IsTerminalStreamEvent(event) {
		s.attempt.mu.Lock()
		s.attempt.consumerTerminal = true
		s.attempt.mu.Unlock()
	}
	return event
}

func (s *groupFailoverResultStream) Close() error {
	a := s.attempt
	a.mu.Lock()
	drained := a.consumerDone
	terminalDelivered := a.consumerTerminal && a.providerTerminal
	completed := terminalDelivered && a.providerErr == nil && a.decoderErr == nil
	waitForDrain := terminalDelivered && a.independentDrain
	a.mu.Unlock()
	if !drained && !waitForDrain {
		// Without a delivered terminal, closing is consumer abandonment.
		// Keep it neutral even if stopping the drain reveals another error.
		a.finish(nil, completed)
	}
	err := s.Stream.Close()
	if !drained && waitForDrain {
		// Pass-through Close already joins the decoder. Observe its final
		// provider error before accepting the terminal as a success.
		a.consumerFinished(err)
	}
	return err
}

// Speed is narrower than availability: only completed ordinary text/tool output
// with attributable time and positive provider usage counts. Copy scalars at the
// decoder, before later middleware can mutate or reuse the usage object.
type groupSpeedEvidence struct {
	elapsed              time.Duration
	at                   time.Time
	input, output        int64
	anthropicFinalOutput int64
	anthropicStream      bool
	excluded             bool
}

func groupSpeedTextRequest(r *llm.Request) bool {
	if r == nil || (r.RequestType != "" && r.RequestType != llm.RequestTypeChat && r.RequestType != llm.RequestTypeCompletion) {
		return false
	}
	for _, modality := range r.Modalities {
		if !strings.EqualFold(modality, "text") {
			return false
		}
	}
	for _, tool := range r.Tools {
		if tool.Type != llm.ToolTypeFunction && tool.Type != llm.ToolTypeResponsesCustomTool {
			return false // includes hosted search/code execution and image generation
		}
	}
	if ext := r.ProviderExtensions; ext != nil && ext.OpenAIResponses != nil && ext.OpenAIResponses.Request != nil && len(ext.OpenAIResponses.Request.RawTools) != 0 {
		return false // opaque hosted tools don't necessarily survive normalization
	}
	for i := range r.Messages {
		if groupSpeedNonTextMessage(&r.Messages[i]) {
			return false
		}
	}
	return true
}

func groupSpeedNonTextMessage(m *llm.Message) bool {
	if m == nil {
		return false
	}
	if m.Audio != nil || len(m.InlineToolResults) > 0 {
		return true
	}
	for _, part := range m.Content.MultipleContent {
		if part.Type != "text" {
			return true
		}
	}
	for _, call := range m.ToolCalls {
		if _, hosted := call.TransformerMetadata[anthropic.TransformerMetadataKeyAnthropicType]; hosted {
			return true
		}
	}
	return false
}

func (a *groupFailoverAttempt) excludeSpeed() {
	a.mu.Lock()
	a.speed.excluded = true
	a.mu.Unlock()
}

// Hosted work can disappear in the normalized chat response, but its wall
// time is not ordinary generation. Inspect only the provider's item types.
func groupSpeedOrdinaryItem(kind string) bool {
	switch kind {
	case "message", "reasoning", "function_call", "custom_tool_call":
		return true
	default:
		return false
	}
}

func groupSpeedHostedOutput(body []byte, typesPath string) bool {
	hosted := false
	gjson.GetBytes(body, typesPath).ForEach(func(_, kind gjson.Result) bool {
		hosted = !groupSpeedOrdinaryItem(kind.Str)
		return !hosted
	})
	return hosted
}

func (s *groupSpeedEvidence) observeDecoded(r *llm.Response, terminal bool) {
	if s.excluded {
		return
	}
	if (r.RequestType != "" && r.RequestType != llm.RequestTypeChat && r.RequestType != llm.RequestTypeCompletion) || r.Image != nil || r.Embedding != nil ||
		(len(r.Choices) == 0 && r.Completion == nil && pipeline.HasResponseContent(r)) {
		s.excluded = true
		return
	}
	for i := range r.Choices {
		c := &r.Choices[i]
		if (c.FinishReason != nil && *c.FinishReason != "" && !groupFailoverSuccessfulFinish(c.FinishReason)) ||
			groupSpeedNonTextMessage(c.Delta) || groupSpeedNonTextMessage(c.Message) {
			s.excluded = true
			return
		}
	}
	u := r.Usage
	if !terminal || u == nil {
		return
	}
	// CompletionTokens already includes reasoning (including normalized Gemini
	// candidate + thoughts tokens). Never add details, sum stream snapshots,
	// infer from total_tokens, or estimate from the received content.
	s.input, s.output = u.PromptTokens, u.CompletionTokens
	if s.anthropicStream && s.output != s.anthropicFinalOutput ||
		u.TotalTokens < 0 || u.TotalTokens > 0 && s.input > 0 && u.TotalTokens-s.input < s.output {
		s.output = 0
	}
	if d := u.CompletionTokensDetails; d != nil && (d.ReasoningTokens > s.output || d.ReasoningTokens < 0 || d.AudioTokens != 0) {
		s.output = 0
	}
}

// CustomizeExecutor precedes ObserveAttempt. Bind the admitted attempt at Do,
// not at customization, and never look at the mutable transformer from a reader.
type groupSpeedExecutor struct {
	pipeline.Executor
	outbound *PersistentOutboundTransformer
}

func (e groupSpeedExecutor) Do(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
	a := e.outbound.groupFailoverAttempt
	if a == nil || !groupSpeedTextRequest(e.outbound.state.LlmRequest) {
		return e.Executor.Do(ctx, req)
	}
	ctx, dispatch := traceGroupSpeedDispatch(ctx)
	r, err := e.Executor.Do(ctx, req)
	at := time.Now()
	if err == nil && r != nil && r.StatusCode >= http.StatusOK && r.StatusCode < http.StatusMultipleChoices {
		if sent := dispatch.singleWrite(); !sent.IsZero() {
			a.speed = &groupSpeedEvidence{elapsed: at.Sub(sent), at: at}
		}
	}
	return r, err
}

func (e groupSpeedExecutor) DoStream(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	a := e.outbound.groupFailoverAttempt
	if a == nil || !groupSpeedTextRequest(e.outbound.state.LlmRequest) {
		return e.Executor.DoStream(ctx, req)
	}
	ctx, dispatch := traceGroupSpeedDispatch(ctx)
	s, err := e.Executor.DoStream(ctx, req)
	opened := time.Now()
	if err != nil || s == nil {
		return s, err
	}
	sent := dispatch.singleWrite()
	if sent.IsZero() {
		return s, nil
	}
	a.speed = &groupSpeedEvidence{anthropicStream: e.outbound.wrapped != nil && e.outbound.wrapped.APIFormat() == llm.APIFormatAnthropicMessage}
	return &groupSpeedWireStream{Stream: s, attempt: a, sent: sent, last: opened}, nil
}

// WroteRequest is after admission, connection-pool waits and request upload.
// Cached/local responses and uninstrumented transports have no usable clock;
// internal re-sends have more than one. Never substitute total Do duration.
type groupSpeedDispatch struct {
	mu     sync.Mutex
	writes int
	sent   time.Time
}

func traceGroupSpeedDispatch(ctx context.Context) (context.Context, *groupSpeedDispatch) {
	d := &groupSpeedDispatch{}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		d.mu.Lock()
		d.writes++
		if info.Err == nil {
			d.sent = time.Now()
		}
		d.mu.Unlock()
	}}), d
}

func (d *groupSpeedDispatch) singleWrite() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.writes != 1 {
		return time.Time{}
	}
	return d.sent
}

func (a *groupFailoverAttempt) setSpeedTime(elapsed time.Duration, at time.Time) {
	a.mu.Lock()
	a.speed.elapsed, a.speed.at = elapsed, at
	a.mu.Unlock()
}

// Sample the transport iterator BEFORE middleware, replay and pass-through
// fan-out. Between pulls the provider could be generating OR waiting on the
// consumer; neither wall time nor active read time alone resolves that. If the
// bounds differ by over a second in total, abstain in BOTH directions. Otherwise
// use the lower bound through the first real terminal (or last frame at EOF),
// never a trailing heartbeat, flush, persistence, or the time spent in Close.
type groupSpeedWireStream struct {
	streams.Stream[*httpclient.StreamEvent]
	attempt    *groupFailoverAttempt
	sent, last time.Time
	idle       time.Duration
	finished   bool
}

func (s *groupSpeedWireStream) Next() bool {
	if s.finished {
		return s.Stream.Next()
	}
	started := time.Now()
	if !s.Stream.Next() {
		s.finished = true
		s.attempt.setSpeedTime(s.last.Sub(s.sent)-s.idle, s.last)
		return false
	}
	s.idle += started.Sub(s.last)
	s.last = time.Now()
	s.finished = s.idle > time.Second
	return true
}

func (s *groupSpeedWireStream) Current() *httpclient.StreamEvent {
	event := s.Stream.Current()
	if !s.finished && IsTerminalStreamEvent(event) {
		s.attempt.setSpeedTime(s.last.Sub(s.sent)-s.idle, s.last)
		s.finished = true
	}
	return event
}

func groupFailoverProviderFailure(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) || LocalAdmissionError(err) ||
		isChannelQueueError(err) || isLocalRPMExhaustedError(err) || isProviderCooldown(err) ||
		errors.Is(err, errSkipCandidateByCircuitBreaker) || errors.Is(err, biz.ErrManagedRouteDenied) ||
		errors.Is(err, transformer.ErrInvalidRequest) || errors.Is(err, pipeline.ErrPreCommitBufferExceeded) ||
		errors.Is(err, httpclient.ErrStreamEventTooLarge) {
		return false
	}
	if _, compact := errors.AsType[ompTurnLimit](err); compact {
		return false
	}
	if errors.Is(err, pipeline.ErrStreamFirstEventTimeout) || errors.Is(err, pipeline.ErrNonStreamResponseTimeout) ||
		errors.Is(err, pipeline.ErrEmptyResponse) || errors.Is(err, pipeline.ErrEmptyStreamChunks) || errors.Is(err, pipeline.ErrEmptyAggregatedBody) {
		return true
	}
	if !pipeline.IsUpstreamError(err) {
		return false
	}
	if httpclient.IsContextDeadline(err) {
		return false
	}
	return true
}
