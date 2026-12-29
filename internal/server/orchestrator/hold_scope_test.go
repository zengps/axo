package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
)

// Interception belongs to the entrypoint, not the client: a key without the
// OMP profile (Claude Code, Codex, a recipient key) gets the same pre-output
// recovery, while monitor probes and panel tests keep one attempt.
func TestInterceptionScopeIsClientIndependent(t *testing.T) {
	api := contexts.WithSource(contexts.WithAPIKey(context.Background(), &ent.APIKey{ID: 987654}), entrequest.SourceAPI)
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages", "/anthropic/v1/messages", "/v1beta/models/fixture:generateContent", "/gemini/v1alpha/models/fixture:streamGenerateContent"} {
		require.True(t, isInterceptableChatRequest(api, path), path)
	}
	for _, path := range []string{"/v1/embeddings", "/v1beta/models", "/v1beta/models/fixture:countTokens", "/gemini/v1beta/models/:generateContent", "/other/models/fixture:generateContent"} {
		require.False(t, isInterceptableChatRequest(api, path), path)
	}
	require.False(t, isInterceptableChatRequest(contexts.WithSource(api, entrequest.SourceTest), "/v1/messages"))
	require.False(t, isInterceptableChatRequest(context.WithValue(api, singleProbeContextKey{}, true), "/v1/messages"))
	require.False(t, isInterceptableChatRequest(contexts.WithSource(context.Background(), entrequest.SourceAPI), "/v1/messages"))
}

func TestQuietFailureClassificationIsNotRetryPermission(t *testing.T) {
	// On cancellation the prior failure is audit context, not another
	// client-visible response. A live, final refusal keeps its own semantics.
	ctx, stop := context.WithCancelCause(t.Context())
	stop(context.DeadlineExceeded)
	previous := pipeline.WrapUpstreamError(&llm.ResponseError{StatusCode: 400, Detail: llm.ErrorDetail{Code: "content_filter"}})
	require.True(t, quietGenerationFailure(ctx, errors.Join(context.Cause(ctx), previous)))
	require.False(t, quietGenerationFailure(ctx, errors.Join(context.Cause(ctx), biz.ErrManagedRouteDenied)))
	local := &llm.ResponseError{StatusCode: 403, Detail: llm.ErrorDetail{Type: "quota_exceeded_error"}}
	for _, err := range []error{local, biz.ErrManagedRouteDenied, biz.ErrInvalidModel,
		pipeline.WrapUpstreamError(&llm.ResponseError{StatusCode: 503, Detail: llm.ErrorDetail{Code: "moderation_blocked"}})} {
		require.False(t, quietGenerationFailure(t.Context(), err))
	}
	for _, err := range []error{NewQuotaExhaustedError("fixture"), pipeline.ErrPreCommitBufferExceeded, httpclient.ErrStreamEventTooLarge,
		pipeline.WrapUpstreamError(&httpclient.Error{StatusCode: http.StatusForbidden}), pipeline.WrapUpstreamError(errors.New("unexpected provider protocol"))} {
		require.True(t, quietGenerationFailure(t.Context(), err))
	}
}
