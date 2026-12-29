package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// Process executes the non-streaming LLM pipeline
// Steps: outbound transform -> HTTP request -> outbound response transform -> inbound response transform.
func (p *pipeline) notStream(
	ctx context.Context,
	executor Executor,
	request *httpclient.Request,
) (*httpclient.Response, error) {
	httpResp, err := executor.Do(ctx, request)
	if err != nil {
		// Apply error response middlewares
		p.applyRawErrorResponseMiddlewares(ctx, err)
		if preserved := p.preservedExecutorError(err); preserved != nil {
			return nil, preserved
		}

		if classified, ok := errors.AsType[*llm.ResponseError](err); ok && classified.StatusCode >= 400 {
			if raw, ok := errors.AsType[*httpclient.Error](err); ok && raw.StatusCode == http.StatusOK {
				return nil, WrapUpstreamError(err) // keep the semantic failure's status
			}
		}
		if httpErr, ok := errors.AsType[*httpclient.Error](err); ok {
			return nil, p.transformExecutorHTTPError(ctx, err, httpErr)
		}

		return nil, WrapUpstreamError(fmt.Errorf("failed to do request: %w", err))
	}

	// Apply raw response middlewares
	httpResp, err = p.applyRawResponseMiddlewares(ctx, httpResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to apply raw response middlewares: %w", err)
	}

	llmResp, err := p.Outbound.TransformResponse(ctx, httpResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, WrapUpstreamError(fmt.Errorf("failed to transform response: %w", err))
	}
	if llmResp != nil && llmResp.Error != nil {
		p.applyRawErrorResponseMiddlewares(ctx, llmResp.Error)
		return nil, WrapUpstreamError(llmResp.Error)
	}
	hasOutput := hasMessageContent
	chat := ctx.Value(inboundFormatKey{}) == llm.APIFormatOpenAIChatCompletion
	if chat {
		hasOutput = hasChatMessageContent
	}
	if p.emptyResponseDetection && !hasResponseOutput(llmResp, hasOutput) {
		p.applyRawErrorResponseMiddlewares(ctx, ErrEmptyResponse)
		return nil, ErrEmptyResponse
	}

	// Apply LLM response middlewares
	llmResp, err = p.applyLlmResponseMiddlewares(ctx, llmResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to apply llm response middlewares: %w", err)
	}

	// Keep the upstream empty-response check at its original boundary. The
	// earlier guard prevents processing a bad upstream reply; it cannot tell
	// whether a response middleware removes the last meaningful content.
	if p.emptyResponseDetection && !hasResponseOutput(llmResp, hasOutput) {
		p.applyRawErrorResponseMiddlewares(ctx, ErrEmptyResponse)
		return nil, ErrEmptyResponse
	}

	slog.DebugContext(ctx, "LLM response", slog.Any("response", llmResp))

	finalResp, err := p.Inbound.TransformResponse(ctx, llmResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to transform final response: %w", err)
	}

	// Apply inbound raw response middlewares after final response transformation
	finalResp, err = p.applyInboundRawResponseMiddlewares(ctx, finalResp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to apply inbound raw response middlewares: %w", err)
	}

	// Selection affinity must not treat content removed by response middleware as
	// a successful answer, even when the caller has disabled empty-response retries.
	if observer, ok := p.Outbound.(interface{ ObserveDeliveredResponse(*llm.Response) }); ok {
		if finalResp == nil || len(finalResp.Body) == 0 || (chat && !p.emptyResponseDetection && !hasResponseOutput(llmResp, hasOutput)) {
			observer.ObserveDeliveredResponse(nil)
		} else {
			observer.ObserveDeliveredResponse(llmResp)
		}
	}

	return finalResp, nil
}

// Transform the wire diagnostic for presentation, not in place of the executor's
// error chain: the latter may carry a local NonRetryable decision outside raw.
func (p *pipeline) transformExecutorHTTPError(ctx context.Context, err error, raw *httpclient.Error) error {
	failure := p.Outbound.TransformError(ctx, raw)
	if failure == nil {
		return WrapUpstreamError(err)
	}
	if failure.Cause == nil || failure.Cause == raw {
		failure.Cause = err
	} else {
		failure.Cause = errors.Join(err, failure.Cause)
	}
	return WrapUpstreamError(failure)
}

func (p *pipeline) autoAggregateStream(
	ctx context.Context,
	executor Executor,
	request *httpclient.Request,
) (*httpclient.Response, error) {
	inboundStream, err := p.stream(ctx, executor, request, 0, nil)
	if err != nil {
		return nil, err
	}
	defer inboundStream.Close()

	chunks := make([]*httpclient.StreamEvent, 0, 8)
	for inboundStream.Next() {
		event := inboundStream.Current()
		if event != nil {
			chunks = append(chunks, event)
		}
	}

	if err := inboundStream.Err(); err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)
		// A transport may return ctx.Err() for an interrupted body read. Keep
		// the logical deadline/caller cause; never substitute a provider error.
		if err == ctx.Err() {
			err = context.Cause(ctx)
		}
		return nil, err
	}

	reject := func(cause error) (*httpclient.Response, error) {
		if rejector, ok := p.Outbound.(EmptyResponseRejector); ok {
			rejector.RejectEmptyResponse()
		}
		p.applyRawErrorResponseMiddlewares(ctx, cause)
		return nil, cause
	}
	if len(chunks) == 0 {
		return reject(ErrEmptyStreamChunks)
	}

	body, meta, err := p.Inbound.AggregateStreamChunks(ctx, chunks)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)
		return nil, WrapUpstreamError(err)
	}

	if len(body) == 0 {
		return reject(ErrEmptyAggregatedBody)
	}
	if p.emptyResponseDetection && (meta.Empty || emptyJSONContainer(body)) {
		return reject(ErrEmptyResponse)
	}

	resp := &httpclient.Response{
		StatusCode: http.StatusOK,
		Headers: http.Header{
			"Content-Type":  []string{"application/json"},
			"Cache-Control": []string{"no-cache"},
		},
		Body: body,
	}

	resp, err = p.applyInboundRawResponseMiddlewares(ctx, resp)
	if err != nil {
		p.applyRawErrorResponseMiddlewares(ctx, err)
		return nil, fmt.Errorf("failed to apply inbound raw response middlewares: %w", err)
	}

	return resp, nil
}

// Custom aggregators may have no protocol metadata. Only reject empty JSON
// containers and null here. Protocol-specific checks belong to the encoder.
func emptyJSONContainer(body []byte) bool {
	b := bytes.TrimSpace(body)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return true
	}
	if len(b) < 2 || len(bytes.TrimSpace(b[1:len(b)-1])) != 0 {
		return false
	}
	return b[0] == '{' && b[len(b)-1] == '}' || b[0] == '[' && b[len(b)-1] == ']'
}
