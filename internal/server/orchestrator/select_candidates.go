package orchestrator

import (
	"context"
	"fmt"
	"slices"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/providerquotastatus"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/biz/provider_quota"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
)

// selectCandidates creates a middleware that selects available channel model candidates for the model.
// This is the second step in the inbound pipeline, moved from outbound transformer.
// If no valid candidates are found, it returns ErrInvalidModel to fail fast.
func selectCandidates(inbound *PersistentInboundTransformer, quotaProvider ProviderQuotaStatusProvider, systemService QuotaEnforcementSettingsProvider) pipeline.Middleware {
	return pipeline.OnLlmRequest("select-candidates", func(ctx context.Context, llmRequest *llm.Request) (*llm.Request, error) {
		key := inbound.state.APIKey
		selector := inbound.state.CandidateSelector
		var scope *biz.ManagedRoutingScope
		if key != nil && key.ManagedRecipientID != nil {
			var err error
			scope, err = inbound.state.managedTurn.selectionScope(ctx, llmRequest.Model)
			if err != nil {
				inbound.state.ChannelModelsCandidates = nil
				return nil, err
			}
			key = scope.Key
			selector = managedCandidateSelector{wrapped: selector, liveIDs: scope.LiveChannelIDs}
		}
		// A hold may already have selected the next round. Reuse its ranking
		// only if every cached candidate still belongs to this live intersection.
		if prior := inbound.state.ChannelModelsCandidates; len(prior) > 0 {
			if scope == nil {
				return llmRequest, nil
			}
			allLive := true
			for _, c := range prior {
				if c == nil || c.Channel == nil || c.Channel.Channel == nil || !slices.Contains(scope.ChannelIDs, c.Channel.ID) {
					inbound.state.ChannelModelsCandidates = nil
					return nil, biz.ErrManagedRouteDenied
				}
				allLive = allLive && managedLiveCandidate(scope.LiveChannelIDs, c)
			}
			if allLive {
				return llmRequest, nil
			}
			inbound.state.ChannelModelsCandidates = nil
			inbound.state.CurrentCandidateIndex, inbound.state.CurrentModelIndex = 0, 0
		}

		// Managed IDs already incorporate both current profiles and persisted
		// channel tags. Do not apply a second decision using cached tags.
		if scope == nil && key != nil {
			if project := key.Edges.Project; project != nil {
				if projectProfile := project.GetActiveProfile(); projectProfile != nil {
					if len(projectProfile.ChannelIDs) > 0 {
						selector = WithSelectedChannelsSelector(selector, projectProfile.ChannelIDs)
					}

					if len(projectProfile.ChannelTags) > 0 {
						selector = WithChannelTagsFilterSelector(selector, projectProfile.ChannelTags, projectProfile.ChannelTagsMatchMode)
					}
				}
			}
			if profile := key.GetActiveProfile(); profile != nil {
				if len(profile.ChannelIDs) > 0 {
					selector = WithSelectedChannelsSelector(selector, profile.ChannelIDs)
				}
				if len(profile.ChannelTags) > 0 {
					selector = WithChannelTagsFilterSelector(selector, profile.ChannelTags, profile.ChannelTagsMatchMode)
				}
			}
		}

		// Apply Google native tools filter (only for Gemini native API format)
		if llmRequest.APIFormat == llm.APIFormatGeminiContents {
			selector = WithGoogleNativeToolsSelector(selector)
		}

		// Apply Anthropic native tools filter (only for Anthropic message API format)
		if llmRequest.APIFormat == llm.APIFormatAnthropicMessage {
			selector = WithAnthropicNativeToolsSelector(selector)
		}

		selector = WithStreamPolicySelector(selector)

		quotaSelector := WithProviderQuotaSelector(selector, quotaProvider, systemService)
		selector = quotaSelector
		if inbound.state.preOutput != nil {
			selector = recoveryCandidateSelector{base: selector, routes: inbound.state.preOutput}
		}

		var balanced *LoadBalancedSelector
		if len(inbound.state.LoadBalancers) > 0 {
			balanced = WithRoutingPolicyLoadBalancedSelector(
				selector,
				inbound.state.LoadBalancers,
				inbound.state.RetryPolicyProvider,
				inbound.state.RequestService,
				key,
				&inbound.state.RoutingPolicy,
			)
			balanced.excludedDuduID = inbound.state.duduExcludedID
			balanced.preOutput = inbound.state.preOutput != nil
			inbound.state.capacity.mode = inbound.state.admissionSpillMode(ctx, llmRequest)
			balanced.captureCapacityOrder = inbound.state.capacity.mode != capacitySpillNone
			selector = balanced
		}

		if src := automaticSelector(inbound.state.CandidateSelector); src != nil {
			// Capture before selection: a concurrent refresh must trigger a recheck.
			inbound.state.groupAdmission = routingGroupAdmission{src.ChannelService, llmRequest.Model, src.ChannelService.GetCacheVersion()}
		}
		candidates, err := selector.Select(ctx, llmRequest)
		if err != nil {
			return nil, err
		}

		if log.DebugEnabled(ctx) {
			log.Debug(ctx, "selected candidates",
				log.Int("candidate_count", len(candidates)),
				log.String("model", llmRequest.Model),
				log.String("load_balance_strategy", inbound.state.RoutingPolicy.LoadBalancerStrategy),
				log.String("trace_sticky_mode", string(inbound.state.RoutingPolicy.TraceStickyMode)),
				log.Any("candidates", lo.Map(candidates, func(candidate *ChannelModelsCandidate, _ int) map[string]any {
					return map[string]any{
						"channel_name": candidate.Channel.Name,
						"channel_id":   candidate.Channel.ID,
						"priority":     candidate.Priority,
						"models": lo.Map(candidate.Models, func(entry biz.ChannelModelEntry, _ int) map[string]any {
							return map[string]any{
								"request_model": entry.RequestModel,
								"actual_model":  entry.ActualModel,
								"source":        entry.Source,
							}
						}),
					}
				})),
			)
		}

		settings := systemService.QuotaEnforcementSettingsOrDefault(ctx)

		if len(candidates) == 0 {
			if settings.Enabled && quotaSelector.FilteredCount > 0 {
				return nil, NewQuotaExhaustedError(llmRequest.Model)
			}
			if inbound.state.ModelEligibility != nil {
				eligible, eligibilityErr := inbound.state.ModelEligibility(ctx, llmRequest, scope)
				if eligibilityErr != nil {
					return nil, eligibilityErr
				}
				if eligible {
					if scope != nil && !HasRequestHold(ctx) {
						return nil, managedChannelOffline{}
					}
					// Persist once even if no execution can be created yet.
					if _, persistErr := persistRequest(inbound).OnInboundLlmRequest(ctx, llmRequest); persistErr != nil {
						return nil, persistErr
					}
					return nil, ErrNoAvailableCandidates
				}
			}
			if inbound.state.managedResponseChannelID != 0 {
				return nil, biz.ErrManagedRouteDenied
			}
			return nil, fmt.Errorf("%w: %s", biz.ErrInvalidModel, llmRequest.Model)
		}

		if settings.Enabled && settings.Mode == biz.QuotaEnforcementModeDePrioritize {
			// In DePrioritize mode the quota selector doesn't filter candidates,
			// so we must check quota status again here to determine if all
			// remaining channels are exhausted.
			if areAllChannelsExhausted(ctx, candidates, quotaProvider, llmRequest) {
				return nil, NewQuotaExhaustedError(llmRequest.Model)
			}
		}

		// Store candidates directly (no need to extract channels)
		inbound.state.ChannelModelsCandidates = candidates
		inbound.state.capacity.setOrder(balanced, settings)
		inbound.state.preferFullHistory(ctx, llmRequest)

		return llmRequest, nil
	})
}

// Only automatic routing uses group participation. A changed cache can remove
// a channel from an already selected shortlist; it cannot add a new candidate.
type routingGroupAdmission struct {
	channels *biz.ChannelService
	group    string
	version  int64
}

func (a routingGroupAdmission) changed() bool {
	return a.channels != nil && a.channels.GetCacheVersion() != a.version
}

func (a routingGroupAdmission) allows(c *ChannelModelsCandidate) bool {
	if !a.changed() {
		return true
	}
	if c == nil || c.Channel == nil || c.Channel.Channel == nil {
		return false
	}
	live := a.channels.GetEnabledChannel(c.Channel.ID)
	return live != nil && live.Settings.RoutingParticipationEnabled(a.group)
}

type groupRouteUnavailable struct{}

func (groupRouteUnavailable) Error() string {
	return "selected channel is no longer available in this routing group"
}
func (groupRouteUnavailable) LocalAdmission() bool { return true }
func (groupRouteUnavailable) LocalSkip() bool      { return true }
func (groupRouteUnavailable) Unwrap() error        { return ErrNoAvailableCandidates }

func recheckGroupAfterQueue(s *PersistenceState) pipeline.Middleware {
	return pipeline.OnRawRequest("routing-group-admission", func(_ context.Context, req *httpclient.Request) (*httpclient.Request, error) {
		if !s.groupAdmission.allows(s.CurrentCandidate) {
			return nil, groupRouteUnavailable{}
		}
		return req, nil
	})
}

func areAllChannelsExhausted(ctx context.Context, candidates []*ChannelModelsCandidate, quotaProvider ProviderQuotaStatusProvider, llmRequest *llm.Request) bool {
	if len(candidates) == 0 || quotaProvider == nil {
		return false
	}

	limitType := provider_quota.RequestModality(llmRequest.Image != nil)

	for _, c := range candidates {
		quotaStatus := quotaProvider.GetQuotaStatus(ctx, c.Channel.ID)
		if quotaStatus == nil {
			return false
		}

		effectiveStatus, _ := quotaStatus.EffectiveStatus(limitType)
		if effectiveStatus != providerquotastatus.StatusExhausted {
			return false
		}
	}

	return true
}

// Intersect before load balancing, quotas and provider-specific fallback. A
// selector's result can share a backing array with caches or other callers.
type managedCandidateSelector struct {
	wrapped CandidateSelector
	liveIDs []int
}

func (s managedCandidateSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	if len(s.liveIDs) == 0 {
		return nil, nil // configured authorization was already checked; nothing live here
	}
	candidates, err := s.wrapped.Select(ctx, req)
	if err != nil {
		return nil, err
	}
	return filterManagedCandidates(s.liveIDs, candidates), nil
}

func filterManagedCandidates(ids []int, candidates []*ChannelModelsCandidate) []*ChannelModelsCandidate {
	if len(ids) == 0 || len(candidates) == 0 {
		return nil
	}
	filtered := make([]*ChannelModelsCandidate, 0, min(len(ids), len(candidates)))
	for _, candidate := range candidates {
		if managedLiveCandidate(ids, candidate) {
			filtered = append(filtered, candidate)
		}
	}
	return filtered
}

func managedLiveCandidate(ids []int, c *ChannelModelsCandidate) bool {
	return c != nil && c.Channel != nil && c.Channel.Channel != nil && c.Channel.DeletedAt == 0 &&
		c.Channel.Status == channel.StatusEnabled && slices.Contains(ids, c.Channel.ID)
}
