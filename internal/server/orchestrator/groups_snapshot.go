package orchestrator

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	entmodel "github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/biz/provider_quota"
	"github.com/looplj/axonhub/llm"
)

// RoutingAPIPath identifies a registered inbound protocol path. The handler
// fills this list from its live route registry; the orchestrator does not
// manufacture protocol handlers.
type RoutingAPIPath struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Path  string `json:"path"`
}

type RoutingAPIKey struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type RoutingPolicySnapshot struct {
	Strategy       string `json:"strategy"`
	Sticky         string `json:"sticky"`
	StrategySource string `json:"strategy_source,omitempty"`
	StickySource   string `json:"sticky_source,omitempty"`
}

type RoutingGroupMember struct {
	ChannelID            int      `json:"channel_id"`
	ChannelName          string   `json:"channel_name"`
	Status               string   `json:"status"`
	Enabled              bool     `json:"enabled"`
	ParticipationEnabled bool     `json:"participation_enabled"`
	ActualModels         []string `json:"actual_models"`
	Sources              []string `json:"sources"`
	OrderingWeight       int      `json:"ordering_weight"`
	AssociationPriority  *int     `json:"association_priority"`
	ConfiguredOrder      int      `json:"configured_order"`
}

type RoutingGroup struct {
	Name         string               `json:"name"`
	Kinds        []string             `json:"kinds"`
	ChannelCount int                  `json:"channel_count"`
	EnabledCount int                  `json:"enabled_count"`
	Members      []RoutingGroupMember `json:"members"`
}

type RoutingGroupsIndex struct {
	CapturedAt   time.Time             `json:"captured_at"`
	SystemPolicy RoutingPolicySnapshot `json:"system_policy"`
	APIPaths     []RoutingAPIPath      `json:"api_paths"`
	APIKeys      []RoutingAPIKey       `json:"api_keys"`
	Groups       []RoutingGroup        `json:"groups"`
}

type RoutingPreviewRequest struct {
	APIPath      string  `json:"api_path"`
	InboundModel string  `json:"inbound_model"`
	Strategy     *string `json:"strategy,omitempty"`
	APIKeyID     *int    `json:"api_key_id,omitempty"`
	TraceID      *string `json:"trace_id,omitempty"`
	ThreadID     *string `json:"thread_id,omitempty"`
	Stream       *bool   `json:"stream,omitempty"`
	PromptTokens *int    `json:"prompt_tokens,omitempty"`
	// These fields are supplied by the API route registry and are not JSON input.
	APIFormat   llm.APIFormat   `json:"-"`
	RequestType llm.RequestType `json:"-"`
}

type RoutingPreviewHealth struct {
	Results         []string `json:"results"`
	CheckSuccesses  int      `json:"check_successes,omitempty"`
	WeightedRate    *float64 `json:"weighted_rate,omitempty"`
	AvgResponseMs   *float64 `json:"avg_response_ms"`
	AvgFirstTokenMs *float64 `json:"avg_first_token_ms"`
}

type RoutingPreviewMember struct {
	RoutingGroupMember
	Eligible            bool                  `json:"eligible"`
	EligibilityReason   string                `json:"eligibility_reason"`
	RankMin             *int                  `json:"rank_min"`
	RankMax             *int                  `json:"rank_max"`
	Score               *float64              `json:"score"`
	ScoreMax            *float64              `json:"score_max"`
	ScoreParts          []RoutingScorePart    `json:"score_parts"`
	RequestCount        *int64                `json:"request_count"`
	ConsecutiveFailures *int64                `json:"consecutive_failures"`
	LastFailureAt       *time.Time            `json:"last_failure_at"`
	StickySource        string                `json:"sticky_source,omitempty"`
	Health              string                `json:"health,omitempty"`
	RecentHealth        *RoutingPreviewHealth `json:"recent_health,omitempty"`
	Deferred            bool                  `json:"deferred"`
	TopKStatus          string                `json:"top_k_status"`
	Notes               []string              `json:"notes"`
}

type RoutingPreview struct {
	CapturedAt           time.Time              `json:"captured_at"`
	InboundModel         string                 `json:"inbound_model"`
	MappedModel          string                 `json:"mapped_model"`
	APIPath              string                 `json:"api_path"`
	EffectivePolicy      RoutingPolicySnapshot  `json:"effective_policy"`
	RankingKind          string                 `json:"ranking_kind"`
	UnresolvedConditions []string               `json:"unresolved_conditions"`
	TopK                 int                    `json:"top_k"`
	KnownModel           bool                   `json:"known_model"`
	Availability         string                 `json:"availability"`
	Assumptions          []string               `json:"assumptions"`
	CacheVersion         int64                  `json:"cache_version"`
	Members              []RoutingPreviewMember `json:"members"`

	// Only the optional history read failed. Members still describe this preview.
	RecentHealthUnavailable bool `json:"recent_health_unavailable,omitempty"`
}

// RoutingGroupsIndex reads persisted channel configuration and the existing
// runtime cache only. It never reloads that cache or constructs outbound
// transformers, so disabled channels remain visible as configured references.
func (o *ChatCompletionOrchestrator) RoutingGroupsIndex(ctx context.Context) (*RoutingGroupsIndex, error) {
	client := ent.FromContext(ctx)
	if client == nil || o.SystemService == nil {
		return nil, fmt.Errorf("routing database/system service is unavailable")
	}
	channels, err := readRoutingGroupConfigChannels(ctx, client)
	if err != nil {
		return nil, err
	}
	models, err := routingGroupModelConfig(client.Model.Query()).All(ctx)
	if err != nil {
		return nil, err
	}
	index := &RoutingGroupsIndex{CapturedAt: time.Now().UTC(), SystemPolicy: routingPolicySnapshot(o.SystemService.RetryPolicyOrDefault(ctx), nil, nil), Groups: []RoutingGroup{}, APIKeys: []RoutingAPIKey{}, APIPaths: []RoutingAPIPath{}}
	grouped := make(map[string][]RoutingGroupMember)
	for _, ch := range channels {
		for name, entry := range ch.GetModelEntries() {
			member := legacyRoutingMember(ch, name, entry)
			grouped[name] = append(grouped[name], member)
		}
	}
	modelNames := make(map[string]bool, len(models))
	settings := o.SystemService.ModelSettingsOrDefault(ctx)
	for _, model := range models {
		modelNames[model.ModelID] = true
		// Enabled Models shadow legacy names even when associations match nothing.
		grouped[model.ModelID] = configuredModelMembers(channels, model, settings)
	}
	names := lo.Keys(grouped)
	sort.Strings(names)
	for _, name := range names {
		index.Groups = append(index.Groups, summarizeRoutingGroup(name, grouped[name], modelNames[name]))
	}
	// No selected project means no key metadata, not all projects' keys.
	if projectID, ok := contexts.GetProjectID(ctx); ok {
		keys, err := client.APIKey.Query().Where(apikey.StatusEQ(apikey.StatusEnabled), apikey.ProjectIDEQ(projectID)).
			Order(ent.Asc(apikey.FieldID)).Select(apikey.FieldID, apikey.FieldName).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			index.APIKeys = append(index.APIKeys, RoutingAPIKey{ID: key.ID, Name: key.Name})
		}
	}
	return index, nil
}

// These configuration references include disabled/missing-cache channels. They
// are shared with the index, never used as the live candidate set.
func readRoutingGroupConfigChannels(ctx context.Context, client *ent.Client) ([]*biz.Channel, error) {
	rows, err := routingGroupChannelConfig(client.Channel.Query(), true).All(ctx)
	if err != nil {
		return nil, err
	}
	channels := make([]*biz.Channel, len(rows))
	for i, row := range rows {
		channels[i] = &biz.Channel{Channel: row}
	}
	return channels, nil
}

func legacyRoutingMember(ch *biz.Channel, name string, entry biz.ChannelModelEntry) RoutingGroupMember {
	return routingMember(&ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{entry}}, false, ch.Settings.RoutingParticipationEnabled(name))
}

func configuredModelMembers(channels []*biz.Channel, model *ent.Model, settings *biz.SystemModelSettings) []RoutingGroupMember {
	members := []RoutingGroupMember{}
	byKey := make(map[routingMemberKey]int)
	for _, match := range resolveAssociationMatches(biz.MatchAssociations(biz.EffectiveModelAssociations(settings, model), channels), channels) {
		member := routingMember(&ChannelModelsCandidate{Channel: match.channel, Priority: match.priority, Models: match.models}, true, match.channel.Settings.RoutingParticipationEnabled(model.ModelID))
		key := routingKey(member)
		if i, ok := byKey[key]; ok {
			members[i].ActualModels = lo.Uniq(append(members[i].ActualModels, member.ActualModels...))
			members[i].Sources = lo.Uniq(append(members[i].Sources, member.Sources...))
		} else {
			byKey[key] = len(members)
			members = append(members, member)
		}
	}
	return members
}

func summarizeRoutingGroup(name string, members []RoutingGroupMember, isModel bool) RoutingGroup {
	sort.SliceStable(members, func(i, j int) bool {
		left, right := routingKey(members[i]), routingKey(members[j])
		if left.priority != right.priority {
			return left.priority < right.priority
		}
		if members[i].OrderingWeight != members[j].OrderingWeight {
			return members[i].OrderingWeight > members[j].OrderingWeight
		}
		return left.channelID < right.channelID // configuration tie only
	})
	kinds, channelIDs, enabledIDs := []string{}, map[int]bool{}, map[int]bool{}
	if isModel {
		kinds = append(kinds, "model")
	}
	for i := range members {
		members[i].ConfiguredOrder = i + 1
		kinds = append(kinds, members[i].Sources...)
		channelIDs[members[i].ChannelID] = true
		if members[i].Enabled {
			enabledIDs[members[i].ChannelID] = true
		}
	}
	kinds = lo.Uniq(kinds)
	sort.Strings(kinds)
	return RoutingGroup{Name: name, Kinds: kinds, Members: members, ChannelCount: len(channelIDs), EnabledCount: len(enabledIDs)}
}

// A preview needs only its mapped group's configuration, not every association,
// every group's sort or the project's API-key picker from RoutingGroupsIndex.
func configuredPreviewGroup(ctx context.Context, client *ent.Client, mapped string, model *ent.Model, settings *biz.SystemModelSettings) (*RoutingGroup, error) {
	if model == nil && !settings.FallbackToChannelsOnModelNotFound {
		return nil, nil
	}
	channels, err := readRoutingGroupConfigChannels(ctx, client)
	if err != nil {
		return nil, err
	}
	// The index groups by exact Go keys, including on case-insensitive DBs.
	isModel := model != nil && model.ModelID == mapped
	var members []RoutingGroupMember
	if isModel {
		members = configuredModelMembers(channels, model, settings)
	} else {
		for _, ch := range channels {
			if entry, ok := ch.GetModelEntries()[mapped]; ok {
				members = append(members, legacyRoutingMember(ch, mapped, entry))
			}
		}
		if len(members) == 0 {
			return nil, nil
		}
	}
	group := summarizeRoutingGroup(mapped, members, isModel)
	return &group, nil
}

func (o *ChatCompletionOrchestrator) PreviewRouting(ctx context.Context, input RoutingPreviewRequest) (*RoutingPreview, error) {
	if strings.TrimSpace(input.InboundModel) == "" {
		return nil, fmt.Errorf("inbound_model is required")
	}
	if input.PromptTokens != nil && *input.PromptTokens < 0 {
		return nil, fmt.Errorf("prompt_tokens must be nonnegative")
	}
	if o.ChannelService == nil {
		return nil, fmt.Errorf("live channel cache is unavailable")
	}
	key, _ := contexts.GetAPIKey(ctx)
	client := ent.FromContext(ctx)
	if client == nil || o.SystemService == nil {
		return nil, fmt.Errorf("routing database/system service is unavailable")
	}
	managedScope, err := biz.LoadManagedRoutingScope(ctx, client, key)
	if err != nil {
		return nil, err
	}
	if managedScope != nil {
		key = managedScope.Key
	}
	if key != nil {
		if profile := key.GetActiveProfile(); profile != nil && len(profile.ModelIDs) > 0 && !slices.Contains(profile.ModelIDs, input.InboundModel) {
			return nil, fmt.Errorf("client model is not allowed by the API-key profile")
		}
	}
	mapped := input.InboundModel
	if key != nil {
		mapped = (&ModelMapper{}).MapModel(ctx, key, input.InboundModel)
	}
	model, err := client.Model.Query().Where(entmodel.ModelID(mapped), entmodel.StatusEQ(entmodel.StatusEnabled), entmodel.DeletedAtEQ(0)).
		Select(entmodel.FieldModelID, entmodel.FieldDeveloper, entmodel.FieldSettings).First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, err
	}
	var modelPolicy *ModelRoutingPolicy
	if model != nil && model.Settings != nil {
		modelPolicy = &ModelRoutingPolicy{LoadBalancerStrategy: model.Settings.LoadBalancerStrategy, TraceStickyMode: model.Settings.TraceStickyMode}
	}
	system := o.SystemService.RetryPolicyOrDefault(ctx)
	policy := routingPolicySnapshot(system, key, modelPolicy)
	if input.Strategy != nil {
		strategy := objects.NormalizeRoutingPolicyValue(*input.Strategy)
		if !validRoutingScoreStrategy(strategy) {
			return nil, fmt.Errorf("unknown routing strategy %q", *input.Strategy)
		}
		policy.Strategy, policy.StrategySource = strategy, "preview"
	}
	settings := o.SystemService.ModelSettingsOrDefault(ctx)
	group, err := configuredPreviewGroup(ctx, client, mapped, model, settings)
	if err != nil {
		return nil, err
	}
	preview := &RoutingPreview{CapturedAt: time.Now().UTC(), InboundModel: input.InboundModel, MappedModel: mapped, APIPath: input.APIPath, EffectivePolicy: policy, RankingKind: "partial", UnresolvedConditions: []string{}, Members: []RoutingPreviewMember{}, Assumptions: []string{
		"no messages, content attachments, native tools or client headers are supplied; basic protocol/stream filters use an otherwise empty request",
		"unknown association conditions are retained as conditional alternatives, not treated as false",
		"no request/execution, selection counter, admission reservation, cooldown cleanup or circuit-breaker probe is created; this is not a guarantee of the next channel",
		"rank_min/rank_max and top_k_status estimate the current supplied context; they are not historical outcomes, and equal native score/weight ties remain unordered",
	}, TopK: 1, CacheVersion: o.ChannelService.GetCacheVersion()}
	if system.Enabled {
		preview.TopK = max(1, 1+system.MaxChannelRetries)
	}
	preview.KnownModel = model != nil || (group != nil && settings.FallbackToChannelsOnModelNotFound)
	if !preview.KnownModel {
		preview.Availability = "unknown-model"
		preview.RankingKind = "configured-only"
		return preview, nil
	}
	var project *ent.Project
	if key != nil {
		project = key.Edges.Project
	}
	if projectID, ok := contexts.GetProjectID(ctx); ok && project == nil {
		project, err = client.Project.Get(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("project scope is unavailable: %w", err)
		}
	}
	if key == nil {
		preview.UnresolvedConditions = append(preview.UnresolvedConditions, "API key omitted: key model mapping, access and profile restrictions are unknown")
	}
	if project == nil {
		preview.UnresolvedConditions = append(preview.UnresolvedConditions, "project omitted: project channel restrictions are unknown")
	}
	if input.Stream == nil {
		preview.UnresolvedConditions = append(preview.UnresolvedConditions, "stream omitted: non-stream is assumed for this preview")
	}
	preview.UnresolvedConditions = append(preview.UnresolvedConditions, "messages/tools/headers and historical protocol requirements are not supplied")
	req := &llm.Request{Model: mapped, APIFormat: input.APIFormat, RequestType: input.RequestType, Stream: input.Stream}
	if input.RequestType == llm.RequestTypeImage {
		req.Image = &llm.ImageRequest{}
	}
	promptTokens := 0
	if input.PromptTokens != nil {
		promptTokens = *input.PromptTokens
	} else {
		preview.UnresolvedConditions = append(preview.UnresolvedConditions, "prompt_tokens omitted: token-dependent associations remain conditional")
	}
	// Preserve cache order and copy wrappers before lazy per-channel entry/endpoint
	// computation. Neither disabled DB rows nor missing-cache rows enter runtime.
	live := []*biz.Channel{}
	liveIDs := make(map[int]bool)
	for _, ch := range o.ChannelService.GetEnabledChannels() {
		if ch == nil || ch.Channel == nil || ch.DeletedAt != 0 || ch.Status != channel.StatusEnabled {
			continue
		}
		liveIDs[ch.ID] = true
		if managedScope != nil && !slices.Contains(managedScope.LiveChannelIDs, ch.ID) {
			continue
		}
		copy := *ch
		live = append(live, &copy)
	}
	resolved := routingStructure(live, mapped, model, settings)
	resolved, unresolved := routingPreviewConditions(resolved, input, preview.CapturedAt)
	preview.UnresolvedConditions = append(preview.UnresolvedConditions, unresolved...)
	candidates := filterResolvedCandidatesForRequestAt(ctx, req, resolved, int64(promptTokens), preview.CapturedAt)
	reasons := make(map[routingMemberKey]string)
	filterKey, filterProject := key, project
	if managedScope != nil {
		// The scope already intersects the fresh key/project profiles with
		// persisted channel tags. Do not recheck those tags against stale cache.
		filterKey, filterProject = nil, nil
	}
	candidates, err = applyRoutingRequestFilters(ctx, req, candidates, filterKey, filterProject, o.quotaProvider, o.SystemService, reasons)
	if err != nil {
		return nil, err
	}
	var loadBalancer *LoadBalancer
	switch policy.Strategy {
	case biz.LoadBalancerStrategyAdaptive:
		loadBalancer = o.adaptiveLoadBalancer
	case biz.LoadBalancerStrategyFailover:
		loadBalancer = o.failoverLoadBalancer
	case biz.LoadBalancerStrategyCircuitBreaker:
		loadBalancer = o.circuitBreakerLoadBalancer
	case biz.LoadBalancerStrategyRoundRobin:
		loadBalancer = o.roundRobinLoadBalancer
	}
	ctx = contextWithQuotaLimitType(ctx, string(provider_quota.RequestModality(req.Image != nil)))
	var affinity PreviousChannelProvider
	if o.RequestService != nil {
		affinity = o.RequestService
	}
	sticky, remaining, stickySource, stickyError := sessionStickyCandidate(ctx, affinity, biz.TraceStickyMode(policy.Sticky), policy.Strategy, candidates)
	if stickyError != nil {
		preview.UnresolvedConditions = append(preview.UnresolvedConditions, stickyError.Error())
	}
	if sticky != nil && loadBalancer != nil {
		stickyCtx := contextWithRoutingNow(ctx, preview.CapturedAt)
		if !loadBalancer.StickyCandidateHealthy(stickyCtx, sticky, mapped, reqStream(req)) {
			sticky = nil
			remaining = candidates
			stickySource = ""
		}
	}
	if policy.Sticky == string(biz.TraceStickyPreferPreviousChannel) && input.TraceID == nil && input.ThreadID == nil {
		preview.UnresolvedConditions = append(preview.UnresolvedConditions, "trace/thread omitted: no affinity scope is assumed")
	}
	// A healthy affinity selection has its own slot. The dispatcher ranks
	// only the remaining routes; do not spend a movement on the sticky row.
	scoringCandidates := candidates
	if sticky != nil && policy.Strategy == biz.LoadBalancerStrategyFailover {
		scoringCandidates = make([]*ChannelModelsCandidate, 0, len(remaining)+1)
		scoringCandidates = append(scoringCandidates, remaining...)
		scoringCandidates = append(scoringCandidates, sticky)
	}
	scores, err := o.explainRoutingScores(ctx, policy.Strategy, mapped, reqStream(req), promptTokens, scoringCandidates, preview.CapturedAt, sticky)
	if err != nil {
		return nil, err
	}
	scores = orderRoutingStickyScores(scores, sticky, remaining)
	ranks := routingRankRanges(scores, candidates, sticky, loadBalancer, preview.TopK)
	preview.Availability = "eligible"
	if len(scores) == 0 {
		preview.Availability = "known-unavailable"
		if group != nil && len(group.Members) > 0 && group.EnabledCount == 0 {
			preview.Availability = "all-disabled"
		}
		preview.RankingKind = "configured-only"
	}
	configured := make(map[routingMemberKey]RoutingGroupMember)
	if group != nil {
		for _, member := range group.Members {
			configured[routingKey(member)] = member
		}
	}
	seen := make(map[routingMemberKey][]string)
	for i, score := range scores {
		participationEnabled := score.Candidate.Channel.Settings.RoutingParticipationEnabled(mapped)
		member := routingMember(score.Candidate, model != nil, participationEnabled)
		memberKey := routingKey(member)
		if reference, ok := configured[memberKey]; ok {
			member.ConfiguredOrder = reference.ConfiguredOrder
		}
		seen[memberKey] = member.ActualModels
		row := RoutingPreviewMember{RoutingGroupMember: member, Eligible: true, EligibilityReason: "eligible under the supplied context and stated assumptions", RankMin: lo.ToPtr(ranks[i].Min), RankMax: lo.ToPtr(ranks[i].Max), Score: lo.ToPtr(score.Score), ScoreMax: lo.ToPtr(score.ScoreMax), ScoreParts: score.Parts, Health: score.Health, Deferred: score.Deferred, TopKStatus: ranks[i].TopKStatus, Notes: append([]string{}, score.Notes...)}
		if score.Metrics != nil {
			row.RequestCount = lo.ToPtr(score.Metrics.RequestCount)
			row.ConsecutiveFailures = lo.ToPtr(score.Metrics.ConsecutiveFailures)
			row.LastFailureAt = score.Metrics.LastFailureAt
		}
		if sticky != nil && member.ChannelID == sticky.Channel.ID {
			row.StickySource = stickySource
		}
		if ranks[i].Min != ranks[i].Max {
			row.Notes = append(row.Notes, "native score bounds or unresolved score/weight ties permit multiple ranks in this snapshot")
		}
		preview.Members = append(preview.Members, row)
	}
	if group != nil {
		for _, member := range group.Members {
			if displayed, ok := seen[routingKey(member)]; ok {
				remainingModels := make([]string, 0, len(member.ActualModels))
				for _, name := range member.ActualModels {
					if !slices.Contains(displayed, name) {
						remainingModels = append(remainingModels, name)
					}
				}
				if len(remainingModels) == 0 {
					continue
				}
				member.ActualModels = remainingModels
			}
			reason, health := "excluded by association conditions, protocol compatibility or runtime deduplication", "excluded"
			if value := reasons[routingKey(member)]; value != "" {
				reason = value
			}
			if sticky != nil && member.ChannelID == sticky.Channel.ID {
				reason = "other associations of the sticky channel are removed from fallback"
			}
			if !liveIDs[member.ChannelID] {
				reason, health = "channel is absent from the existing enabled-channel cache", "missing-cache"
			}
			if managedScope != nil {
				if !slices.Contains(managedScope.ChannelIDs, member.ChannelID) {
					reason, health = "excluded by managed recipient grant or current API-key/project channel restrictions", "excluded"
				} else if !slices.Contains(managedScope.LiveChannelIDs, member.ChannelID) {
					reason, health = "channel is not currently enabled in the managed routing scope; configuration reference only", "disabled"
				}
			}
			if !member.ParticipationEnabled {
				reason, health = "channel participation is disabled for this routing group", "participation-disabled"
			}
			if !member.Enabled {
				reason, health = "channel is disabled; configuration reference only", "disabled"
			}
			preview.Members = append(preview.Members, RoutingPreviewMember{RoutingGroupMember: member, EligibilityReason: reason, Health: health, TopKStatus: "excluded", ScoreParts: []RoutingScorePart{}, Notes: []string{}})
		}
	}
	preview.UnresolvedConditions = lo.Uniq(preview.UnresolvedConditions)
	return preview, nil
}

type routingMemberKey struct{ channelID, priority int }

func routingKey(member RoutingGroupMember) routingMemberKey {
	key := routingMemberKey{channelID: member.ChannelID}
	if member.AssociationPriority != nil {
		key.priority = *member.AssociationPriority
	}
	return key
}

func routingMember(candidate *ChannelModelsCandidate, association bool, participationEnabled bool) RoutingGroupMember {
	ch := candidate.Channel
	member := RoutingGroupMember{ChannelID: ch.ID, ChannelName: ch.Name, Status: string(ch.Status), Enabled: ch.Status == channel.StatusEnabled, ParticipationEnabled: participationEnabled, OrderingWeight: ch.OrderingWeight, ActualModels: []string{}, Sources: []string{}}
	if association {
		member.AssociationPriority = lo.ToPtr(candidate.Priority)
		member.Sources = append(member.Sources, "model")
	}
	for _, entry := range candidate.Models {
		member.ActualModels = append(member.ActualModels, entry.ActualModel)
		member.Sources = append(member.Sources, entry.Source)
	}
	member.ActualModels, member.Sources = lo.Uniq(member.ActualModels), lo.Uniq(member.Sources)
	return member
}

func configuredRoutingChannels(ctx context.Context, scope *biz.ManagedRoutingScope) ([]*biz.Channel, error) {
	client := ent.FromContext(ctx)
	if client == nil {
		return nil, fmt.Errorf("routing database client is unavailable")
	}
	query := client.Channel.Query()
	if scope != nil {
		if len(scope.ChannelIDs) == 0 {
			return nil, nil
		}
		query = query.Where(channel.IDIn(scope.ChannelIDs...))
	}
	rows, err := query.All(ctx)
	if err != nil {
		return nil, err
	}
	channels := make([]*biz.Channel, 0, len(rows))
	for _, raw := range rows {
		if raw != nil && raw.DeletedAt == 0 {
			channels = append(channels, &biz.Channel{Channel: raw})
		}
	}
	return channels, nil
}

func routingPolicySnapshot(system *biz.RetryPolicy, key *ent.APIKey, modelPolicy *ModelRoutingPolicy) RoutingPolicySnapshot {
	effective := deriveRoutingPolicy(system, key, modelPolicy)
	policy := RoutingPolicySnapshot{Strategy: effective.LoadBalancerStrategy, Sticky: string(effective.TraceStickyMode), StrategySource: "system", StickySource: "system"}
	if modelPolicy != nil {
		if value := objects.NormalizeRoutingPolicyValue(modelPolicy.LoadBalancerStrategy); value != objects.RoutingPolicyDefault && objects.IsValidLoadBalancerStrategy(value) {
			policy.StrategySource = "model"
		}
		if value := objects.NormalizeRoutingPolicyValue(modelPolicy.TraceStickyMode); value != objects.RoutingPolicyDefault && objects.IsValidTraceStickyMode(value) {
			policy.StickySource = "model"
		}
	}
	if key != nil {
		if profile := key.GetActiveProfile(); profile != nil {
			if profile.LoadBalanceStrategy != nil {
				if value := objects.NormalizeRoutingPolicyValue(*profile.LoadBalanceStrategy); value != objects.RoutingPolicyDefault && objects.IsValidLoadBalancerStrategy(value) {
					policy.StrategySource = "api_key"
				}
			}
			if profile.TraceStickyMode != nil {
				if value := objects.NormalizeRoutingPolicyValue(*profile.TraceStickyMode); value != objects.RoutingPolicyDefault && objects.IsValidTraceStickyMode(value) {
					policy.StickySource = "api_key"
				}
			}
		}
	}
	return policy
}

// routingStructure uses only already supplied channel objects. No selector
// cache, outbound transformer, request, execution or admission state is created.
func routingStructure(channels []*biz.Channel, name string, model *ent.Model, settings *biz.SystemModelSettings) []*resolvedAssociationCandidate {
	if model != nil {
		return resolveAssociationMatches(biz.MatchAssociations(biz.EffectiveModelAssociations(settings, model), channels), channels)
	}
	resolved := []*resolvedAssociationCandidate{}
	if !settings.FallbackToChannelsOnModelNotFound {
		return resolved
	}
	for _, ch := range channels {
		if entry, ok := ch.GetModelEntries()[name]; ok {
			resolved = append(resolved, &resolvedAssociationCandidate{channel: ch, models: []biz.ChannelModelEntry{entry}})
		}
	}
	return resolved
}

type routingSnapshotSelector struct{ candidates []*ChannelModelsCandidate }

func (s routingSnapshotSelector) Select(context.Context, *llm.Request) ([]*ChannelModelsCandidate, error) {
	return s.candidates, nil
}

// applyRoutingRequestFilters reuses the production filter decorators on newly
// allocated candidates, not DefaultSelector or LoadBalancedSelector.Select.
func applyRoutingRequestFilters(ctx context.Context, req *llm.Request, candidates []*ChannelModelsCandidate, key *ent.APIKey, project *ent.Project, quota ProviderQuotaStatusProvider, system *biz.SystemService, reasons map[routingMemberKey]string) ([]*ChannelModelsCandidate, error) {
	apply := func(selector CandidateSelector, reason string) error {
		next, err := selector.Select(ctx, req)
		if err != nil {
			return err
		}
		if reasons != nil {
			kept := make(map[*ChannelModelsCandidate]bool, len(next))
			for _, candidate := range next {
				kept[candidate] = true
			}
			for _, candidate := range candidates {
				if !kept[candidate] {
					reasons[routingMemberKey{candidate.Channel.ID, candidate.Priority}] = reason
				}
			}
		}
		candidates = next
		return nil
	}
	if key != nil && key.Edges.Project != nil {
		project = key.Edges.Project
	}
	if project != nil {
		if profile := project.GetActiveProfile(); profile != nil {
			if err := apply(WithSelectedChannelsSelector(routingSnapshotSelector{candidates}, profile.ChannelIDs), "excluded by project channel IDs"); err != nil {
				return nil, err
			}
			if err := apply(WithChannelTagsFilterSelector(routingSnapshotSelector{candidates}, profile.ChannelTags, profile.ChannelTagsMatchMode), "excluded by project channel tags"); err != nil {
				return nil, err
			}
		}
	}
	if key != nil {
		if profile := key.GetActiveProfile(); profile != nil {
			if err := apply(WithSelectedChannelsSelector(routingSnapshotSelector{candidates}, profile.ChannelIDs), "excluded by API-key channel IDs"); err != nil {
				return nil, err
			}
			if err := apply(WithChannelTagsFilterSelector(routingSnapshotSelector{candidates}, profile.ChannelTags, profile.ChannelTagsMatchMode), "excluded by API-key channel tags"); err != nil {
				return nil, err
			}
		}
	}
	if req.APIFormat == llm.APIFormatGeminiContents {
		if err := apply(WithGoogleNativeToolsSelector(routingSnapshotSelector{candidates}), "excluded by native Google tools compatibility"); err != nil {
			return nil, err
		}
	}
	if req.APIFormat == llm.APIFormatAnthropicMessage {
		if err := apply(WithAnthropicNativeToolsSelector(routingSnapshotSelector{candidates}), "excluded by native Anthropic tools compatibility"); err != nil {
			return nil, err
		}
	}
	if err := apply(WithStreamPolicySelector(routingSnapshotSelector{candidates}), "excluded by stream policy"); err != nil {
		return nil, err
	}
	if quota != nil {
		if err := apply(WithProviderQuotaSelector(routingSnapshotSelector{candidates}, quota, system), "excluded by exhausted provider quota"); err != nil {
			return nil, err
		}
	}
	return candidates, nil
}

// Unknown leaves use three-valued AND/OR evaluation. In particular, an absent
// header in an OR branch must not discard the other possible routing branch.
func routingPreviewCondition(condition objects.Condition, input RoutingPreviewRequest, now time.Time, root bool) (bool, bool, []string) {
	isGroup := condition.Type == objects.ConditionTypeGroup || (root && condition.Type == "")
	if isGroup {
		if len(condition.Conditions) == 0 {
			return true, true, nil
		}
		isOr := strings.EqualFold(strings.TrimSpace(condition.Logic), "OR")
		unknown := false
		fields := []string{}
		decisive := false
		for _, child := range condition.Conditions {
			value, known, missing := routingPreviewCondition(child, input, now, false)
			fields = append(fields, missing...)
			unknown = unknown || !known
			if known && value == isOr {
				decisive = true
			}
		}
		if decisive {
			return isOr, true, fields
		}
		if unknown {
			return true, false, fields
		}
		return !isOr, true, fields
	}
	field := strings.TrimSpace(condition.Field)
	known := field == objects.ModelAssociationConditionFieldRequestFormat || field == objects.ModelAssociationConditionFieldDailyTime
	if field == objects.ModelAssociationConditionFieldStream {
		known = input.Stream != nil
	}
	if field == objects.ModelAssociationConditionFieldPromptTokens {
		known = input.PromptTokens != nil
	}
	if !known {
		return true, false, []string{"association input not supplied: " + field}
	}
	stream, tokens := false, int64(0)
	if input.Stream != nil {
		stream = *input.Stream
	}
	if input.PromptTokens != nil {
		tokens = int64(*input.PromptTokens)
	}
	condition.Type = objects.ConditionTypeCondition
	value := matchesAssociationWhen(tokens, stream, string(input.APIFormat), requestContentFeatures{}, nil, now.In(time.Local), &objects.ModelAssociationWhen{Enabled: true, Condition: &condition})
	return value, true, nil
}

func routingPreviewConditions(resolved []*resolvedAssociationCandidate, input RoutingPreviewRequest, now time.Time) ([]*resolvedAssociationCandidate, []string) {
	filtered, unresolved := make([]*resolvedAssociationCandidate, 0, len(resolved)), []string{}
	for _, candidate := range resolved {
		if candidate.when != nil && candidate.when.Enabled && candidate.when.Condition != nil {
			value, known, missing := routingPreviewCondition(*candidate.when.Condition, input, now, true)
			unresolved = append(unresolved, missing...)
			if known && !value {
				continue
			}
		}
		copy := *candidate
		// The shared pure request filter still handles aggregation/endpoints. When
		// has already been evaluated above, retaining unknown alternatives.
		copy.when = nil
		filtered = append(filtered, &copy)
	}
	return filtered, lo.Uniq(unresolved)
}

func orderRoutingStickyScores(scores []RoutingScore, sticky *ChannelModelsCandidate, remaining []*ChannelModelsCandidate) []RoutingScore {
	if sticky == nil {
		return scores
	}
	ordered := make([]RoutingScore, 0, 1+len(remaining))
	for _, score := range scores {
		if score.Candidate.Channel.ID == sticky.Channel.ID && score.Candidate.Priority == sticky.Priority {
			score.Candidate = sticky
			ordered = append(ordered, score)
			break
		}
	}
	for _, score := range scores {
		if score.Candidate.Channel.ID != sticky.Channel.ID {
			ordered = append(ordered, score)
		}
	}
	return ordered
}
