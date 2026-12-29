package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
)

func isRetryableError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || httpclient.IsContextDeadline(err) || pipeline.IsUpstreamPolicyRejection(err) {
		return false
	}

	return isRetryableTransportError(err) ||
		httpclient.IsHTTPStatusCodeRetryable(ExtractStatusCodeFromError(err))
}

func isRetryableErrorForChannel(err error, ch *biz.Channel) bool {
	if err == nil || errors.Is(err, context.Canceled) || httpclient.IsContextDeadline(err) || pipeline.IsUpstreamPolicyRejection(err) {
		return false
	}
	if isRetryableTransportError(err) {
		return true
	}

	statusCode := ExtractStatusCodeFromError(err)
	if httpclient.IsHTTPStatusCodeRetryable(statusCode) {
		return true
	}

	if ch == nil || ch.Channel == nil || ch.Settings == nil {
		return false
	}

	return slices.Contains(ch.Settings.RetryableStatusCodes, statusCode) ||
		matchesRetryableErrorPattern(err, ch.Settings.RetryableErrorPatterns)
}

// isRetryableTransportError identifies failures where the upstream connection
// ended before a usable response was received. The streaming pipeline only
// invokes retry selection before response content is committed, so retrying
// these transport failures cannot duplicate already-delivered output.
func isRetryableTransportError(err error) bool {
	return IsUpstreamTransportError(err)
}

func matchesRetryableErrorPattern(err error, patterns []objects.RetryableErrorPattern) bool {
	if err == nil || len(patterns) == 0 {
		return false
	}

	message := err.Error()
	if message == "" {
		return false
	}
	// Raw HTTP errors expose status/URL, not the provider reason. Read only the
	// structured error.message of an HTTP failure; never search a response body
	// (which could contain successful output, echoed input or unrelated fields).
	var providerMessage string
	_, transformed := errors.AsType[*llm.ResponseError](err)
	if raw, ok := errors.AsType[*httpclient.Error](err); !transformed && ok && raw.StatusCode >= 400 && raw.StatusCode <= 599 {
		var envelope struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw.Body, &envelope) == nil {
			providerMessage = envelope.Error.Message
		}
	}

	for _, pattern := range patterns {
		if pattern.Pattern == "" {
			continue
		}

		if pattern.Regex {
			expression, regexErr := regexp.Compile(pattern.Pattern)
			if regexErr == nil && (expression.MatchString(message) || providerMessage != "" && expression.MatchString(providerMessage)) {
				return true
			}

			continue
		}

		if strings.Contains(message, pattern.Pattern) || providerMessage != "" && strings.Contains(providerMessage, pattern.Pattern) {
			return true
		}
	}

	return false
}

// ExtractStatusCodeFromError attempts to extract HTTP status code from various error types.
func ExtractStatusCodeFromError(err error) int {
	if err == nil {
		return 0
	}

	// A protocol failure can carry its original HTTP-200 wire body as a
	// cause. It must not be classified (or sent downstream) as status 200.
	raw, hasRaw := errors.AsType[*httpclient.Error](err)
	if hasRaw && raw.StatusCode >= 400 && raw.StatusCode <= 599 {
		return raw.StatusCode
	}
	if failure, ok := errors.AsType[*llm.ResponseError](err); ok {
		return failure.StatusCode
	}
	if hasRaw {
		return raw.StatusCode
	}
	return 0
}

type EffectiveRoutingPolicy struct {
	LoadBalancerStrategy string
	TraceStickyMode      biz.TraceStickyMode
}

func deriveRoutingPolicy(
	retryPolicy *biz.RetryPolicy,
	apiKey *ent.APIKey,
	modelPolicy *ModelRoutingPolicy,
) EffectiveRoutingPolicy {
	policy := EffectiveRoutingPolicy{
		LoadBalancerStrategy: retryPolicy.LoadBalancerStrategy,
		TraceStickyMode:      retryPolicy.TraceStickyMode,
	}

	if modelPolicy != nil {
		if strategy := objects.NormalizeRoutingPolicyValue(modelPolicy.LoadBalancerStrategy); strategy != objects.RoutingPolicyDefault && objects.IsValidLoadBalancerStrategy(strategy) {
			policy.LoadBalancerStrategy = strategy
		}
		if mode := objects.NormalizeRoutingPolicyValue(modelPolicy.TraceStickyMode); mode != objects.RoutingPolicyDefault && objects.IsValidTraceStickyMode(mode) {
			policy.TraceStickyMode = biz.TraceStickyMode(mode)
		}
	}

	if apiKey == nil {
		return policy
	}

	activeProfile := apiKey.GetActiveProfile()
	if activeProfile == nil {
		return policy
	}

	if activeProfile.LoadBalanceStrategy != nil {
		if strategy := objects.NormalizeRoutingPolicyValue(*activeProfile.LoadBalanceStrategy); strategy != objects.RoutingPolicyDefault && objects.IsValidLoadBalancerStrategy(strategy) {
			policy.LoadBalancerStrategy = strategy
		}
	}
	if activeProfile.TraceStickyMode != nil {
		if mode := objects.NormalizeRoutingPolicyValue(*activeProfile.TraceStickyMode); mode != objects.RoutingPolicyDefault && objects.IsValidTraceStickyMode(mode) {
			policy.TraceStickyMode = biz.TraceStickyMode(mode)
		}
	}

	return policy
}

func deriveLoadBalancerStrategy(retryPolicy *biz.RetryPolicy, apiKey *ent.APIKey) string {
	return deriveRoutingPolicy(retryPolicy, apiKey, nil).LoadBalancerStrategy
}
