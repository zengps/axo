package biz

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aptible/supercronic/cronexpr"
	"go.uber.org/fx"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/watcher"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/pkg/xcache/live"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz/provider_quota"
	"github.com/looplj/axonhub/internal/server/scheduler"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	xaisubscription "github.com/looplj/axonhub/llm/transformer/xai/subscription"
)

// ChannelModelEntry represents a model that the channel can handle.
type ChannelModelEntry struct {
	// RequestModel is the model name that can be used in requests
	RequestModel string

	// ActualModel is the model that will be sent to the provider
	ActualModel string

	// Source indicates how this model is supported
	Source string // "direct", "prefix", "auto_trim", "mapping"
}

type Channel struct {
	*ent.Channel

	// Outbound is the primary outbound transformer for the channel.
	// The primary outbound corresponds to the channel's primary default endpoint.
	// DEPRECATED: Use Outbounds[key] for multi-endpoint channels.
	// For backward compatibility, this holds the first resolved default endpoint's outbound.
	Outbound transformer.Outbound

	// Outbounds maps default endpoint API formats to their corresponding outbound transformers.
	// Populated from the channel's resolved default endpoints. Keyed by api_format string value.
	Outbounds map[string]transformer.Outbound

	// HTTPClient is the custom HTTP client for this channel with proxy support
	HTTPClient *httpclient.HttpClient

	startTokenProvider func()
	stopTokenProvider  func()

	// cachedOverrideOps stores the parsed override operations to avoid repeated JSON parsing
	cachedOverrideOps []objects.OverrideOperation

	// cachedOverrideHeaders stores the parsed override headers to avoid repeated JSON parsing
	cachedOverrideHeaders []objects.OverrideOperation

	// cachedModelEntries caches GetModelEntries results
	// RequestModel -> Entry
	cachedModelEntries map[string]ChannelModelEntry

	// cachedModelPrices caches model prices per request model id
	// RequestModel -> ChannelModelPrice entity (contains Price and ReferenceID)
	cachedModelPrices map[string]*ent.ChannelModelPrice

	// cachedEnabledAPIKeys caches enabled API keys (computed once when channel is loaded)
	cachedEnabledAPIKeys []string

	// cachedDisabledKeySet caches disabled key lookup set for O(1) check
	cachedDisabledKeySet map[string]struct{}

	// apiKeyOverride, if non-empty, forces all outbound transformers to use this key
	// instead of the channel's normal key selection. Used by the channel key test flow.
	apiKeyOverride string
}

type ChannelServiceParams struct {
	fx.In

	CacheConfig     xcache.Config
	Ent             *ent.Client
	SystemService   *SystemService
	WebhookNotifier *WebhookNotifier
	HttpClient      *httpclient.HttpClient
}

func NewChannelService(params ChannelServiceParams) *ChannelService {
	svc := &ChannelService{
		AbstractService: &AbstractService{
			db: params.Ent,
		},
		SystemService:             params.SystemService,
		WebhookNotifier:           params.WebhookNotifier,
		httpClient:                params.HttpClient,
		GroupFailover:             &GroupFailoverHealth{},
		channelPerfMetrics:        make(map[int]*channelMetrics),
		channelErrorCounts:        make(map[int]map[int]int),
		apiKeyErrorCounts:         make(map[int]map[string]map[int]int),
		apiKeyRuleActionsInFlight: make(map[int]map[string]bool),
		perfCh:                    make(chan *PerformanceRecord, 1024),
	}
	watcherMode := params.CacheConfig.Mode
	if watcherMode == "" {
		watcherMode = xcache.ModeMemory
	}

	if watcherMode == xcache.ModeTwoLevel {
		watcherMode = watcher.ModeRedis
	}

	notifier, err := watcher.NewWatcherFromConfig[live.CacheEvent[struct{}]](watcher.Config{
		Mode:  watcherMode,
		Redis: params.CacheConfig.Redis,
	}, watcher.WatcherFromConfigOptions{
		RedisChannel: "axonhub:cache:channels",
		Buffer:       32,
	})
	if err != nil {
		panic(fmt.Errorf("channel watcher init failed: %w", err))
	}

	svc.channelNotifier = notifier
	svc.distributedChannelWatcher = watcherMode == watcher.ModeRedis

	svc.enabledChannelsCache = live.NewCache(live.Options[[]*Channel]{
		Name:            "axonhub:enabled_channels",
		InitialValue:    []*Channel{},
		RefreshInterval: time.Minute,
		RefreshFunc:     svc.onCacheRefreshed,
		OnSwap:          svc.onEnabledChannelsSwap,
		Watcher:         svc.channelNotifier,
	})
	xerrors.NoErr(svc.enabledChannelsCache.Load(context.Background(), true))

	// Start performance metrics background flush
	go svc.startPerformanceProcess()

	return svc
}

func (svc *ChannelService) Stop() {
	svc.enabledChannelsCache.Stop()
}

type ChannelService struct {
	*AbstractService

	SystemService   *SystemService
	WebhookNotifier *WebhookNotifier
	GroupFailover   *GroupFailoverHealth

	httpClient *httpclient.HttpClient

	enabledChannelsCache      *live.Cache[[]*Channel]
	channelNotifier           watcher.Notifier[live.CacheEvent[struct{}]]
	distributedChannelWatcher bool

	// limiterForgetter is invoked after channel mutations so the orchestrator's
	// ChannelLimiterManager can drop the limiter entry for the affected channel.
	// Optional: when nil, mutations skip the call (used in tests / before wiring).
	limiterForgetter ChannelLimiterForgetter

	// providerQuotaInvalidator discards stale quota state after a channel changes
	// its provider identity. Optional for direct service construction in tests.
	providerQuotaInvalidator ChannelProviderQuotaInvalidator

	// perfWindowSeconds is the configurable sliding window size for performance metrics (in seconds)
	// If not set (0), uses defaultPerformanceWindowSize (600 seconds = 10 minutes)
	perfWindowSeconds int64

	// channelPerfMetrics stores the performance metrics for each channel
	// protected by channelPerfMetricsLock
	channelPerfMetrics     map[int]*channelMetrics
	channelPerfMetricsLock sync.RWMutex

	// channelErrorCounts stores the error counts for each channel and status code
	// channelID -> statusCode -> count
	channelErrorCounts     map[int]map[int]int
	channelErrorCountsLock sync.Mutex

	// apiKeyErrorCounts stores the error counts for each API key and status code
	// channelID -> apiKey -> statusCode -> count
	apiKeyErrorCounts         map[int]map[string]map[int]int
	apiKeyRuleActionsInFlight map[int]map[string]bool
	apiKeyErrorCountsLock     sync.Mutex
	apiKeyOpsLock             sync.Mutex

	modelSyncMu sync.Mutex

	lastModelSyncExecutionTime time.Time

	// cacheVersion is incremented each time the enabled channels cache data is swapped.
	// Used by external caches (e.g., association cache) to detect cache refreshes.
	cacheVersion atomic.Int64

	// perfCh is the channel for performance records for async processing.
	perfCh chan *PerformanceRecord
}

func (svc *ChannelService) RegisterScheduledTasks(ctx context.Context, s *scheduler.Scheduler) error {
	if err := s.Register(ctx, scheduler.TaskSpec{
		Name:        "channel-model-sync",
		Description: "Sync channel models every hour",
		CronExpr:    "11 * * * *",
		Timezone:    "UTC",
	}, svc.runSyncChannelModelsPeriodically); err != nil {
		return err
	}

	// Ticks every minute rather than every five so that a disable_until_cron rule
	// recovers within a minute of the instant it scheduled, matching the finest
	// granularity a crontab expression can express.
	return s.Register(ctx, scheduler.TaskSpec{
		Name:        "channel-disabled-api-key-cleanup",
		Description: "Recover temporarily disabled channel credentials and the channels they gated",
		CronExpr:    "* * * * *",
		Timezone:    "UTC",
	}, svc.cleanupExpiredDisabledAPIKeys)
}

func (svc *ChannelService) reloadEnabledChannels(ctx context.Context, current []*Channel, lastUpdate time.Time) ([]*Channel, time.Time, bool, error) {
	// This snapshot is installed process-wide, including after a participation
	// withdrawal. Never repopulate it from a lagging replica or a caller's
	// uncommitted transaction. Release the primary before constructing outbounds.
	tx, err := svc.db.Tx(ctx)
	if err != nil {
		return current, lastUpdate, false, err
	}
	defer tx.Rollback()
	latestUpdatedChannel, err := tx.Channel.Query().Select(channel.FieldUpdatedAt).
		Order(ent.Desc(channel.FieldUpdatedAt)).
		First(schematype.SkipSoftDelete(ctx))
	if err != nil && !ent.IsNotFound(err) {
		return current, lastUpdate, false, err
	}

	if latestUpdatedChannel == nil {
		if lastUpdate.IsZero() && len(current) == 0 {
			return current, time.Time{}, false, nil
		}
	} else if !latestUpdatedChannel.UpdatedAt.After(lastUpdate) {
		log.Debug(ctx, "no new channels updated")
		return current, lastUpdate, false, nil
	}

	entities, err := tx.Channel.Query().
		Where(channel.StatusEQ(channel.StatusEnabled)).
		Order(ent.Desc(channel.FieldOrderingWeight)).
		All(ctx)
	if err != nil {
		return current, lastUpdate, false, err
	}
	if err := tx.Commit(); err != nil {
		return current, lastUpdate, false, err
	}

	var channels []*Channel

	for _, c := range entities {
		c.Unwrap()
		channel, err := svc.buildChannelWithOutbounds(c)
		if err != nil {
			log.Warn(ctx, "failed to build channel",
				log.String("channel", c.Name),
				log.String("type", c.Type.String()),
				log.Cause(err),
			)

			continue
		}

		// Preload override parameters
		overrideParams := channel.GetBodyOverrideOperations()
		if log.DebugEnabled(ctx) {
			log.Debug(ctx, "created outbound transformer",
				log.String("channel", c.Name),
				log.String("type", c.Type.String()),
				log.Any("override_params", overrideParams),
			)
		}

		// Preload model prices
		svc.preloadModelPrices(ctx, channel)

		channels = append(channels, channel)
	}

	log.Info(ctx, "loaded channels", log.Int("count", len(channels)))

	updateTime := time.Time{}
	if latestUpdatedChannel != nil {
		updateTime = latestUpdatedChannel.UpdatedAt
	}

	return channels, updateTime, true, nil
}

func (svc *ChannelService) onEnabledChannelsSwap(old, new []*Channel) {
	svc.cacheVersion.Add(1)

	for _, ch := range new {
		if ch != nil && ch.startTokenProvider != nil {
			ch.startTokenProvider()
		}
	}

	if len(old) == 0 {
		return
	}

	oldChannels := append([]*Channel(nil), old...)
	go svc.cleanupSwappedChannels(oldChannels)
}

func (svc *ChannelService) cleanupSwappedChannels(channels []*Channel) {
	defer func() {
		if r := recover(); r != nil {
			log.Error(context.Background(), "channel cache cleanup panicked", log.Any("panic", r))
		}
	}()

	for _, ch := range channels {
		if ch != nil && ch.stopTokenProvider != nil {
			ch.stopTokenProvider()
		}
		stopChannelOutbounds(ch)
		if ch != nil && ch.HTTPClient != nil && ch.HTTPClient != svc.httpClient {
			ch.HTTPClient.CloseIdleConnections()
		}
	}
}

type stoppableOutbound interface {
	Stop()
}

func stopChannelOutbounds(ch *Channel) {
	if ch == nil {
		return
	}

	seen := map[stoppableOutbound]struct{}{}
	stopOutbound := func(out transformer.Outbound) {
		stoppable, ok := out.(stoppableOutbound)
		if !ok || stoppable == nil {
			return
		}
		if _, ok := seen[stoppable]; ok {
			return
		}
		seen[stoppable] = struct{}{}
		stoppable.Stop()
	}

	stopOutbound(ch.Outbound)
	for _, out := range ch.Outbounds {
		stopOutbound(out)
	}
}

// GetCacheVersion returns the current cache version counter.
// This is incremented on every enabled channels cache swap and can be used
// by external caches to detect when the underlying channel data has changed.
func (svc *ChannelService) GetCacheVersion() int64 {
	return svc.cacheVersion.Load()
}

// GetEnabledChannels returns all enabled channels.
// This method hides the internal field and provides a stable interface.
//
// WARNING: The returned slice and its elements are internal cached state.
// DO NOT modify the returned slice or any of its Channel elements.
// Modifications will not persist and may cause data inconsistency.
func (svc *ChannelService) GetEnabledChannels() []*Channel {
	return svc.enabledChannelsCache.GetData()
}

// GetEnabledChannel returns the enabled channel by id, or nil if not found.
func (svc *ChannelService) GetEnabledChannel(id int) *Channel {
	for _, ch := range svc.GetEnabledChannels() {
		if ch.ID == id {
			return ch
		}
	}

	return nil
}

func (svc *ChannelService) SetEnabledChannelsForTest(channels []*Channel) {
	svc.enabledChannelsCache.Stop()

	svc.enabledChannelsCache = live.NewCache(live.Options[[]*Channel]{
		Name:            "enabled_channels_test",
		InitialValue:    channels,
		RefreshInterval: 24 * time.Hour,
		RefreshFunc: func(ctx context.Context, current []*Channel, lastUpdate time.Time) ([]*Channel, time.Time, bool, error) {
			return current, lastUpdate, false, nil
		},
	})
}

// GetChannel retrieves a specific channel by ID for testing purposes,
// including disabled channels. This bypasses the normal enabled-only filtering.
func (svc *ChannelService) GetChannel(ctx context.Context, channelID int) (*Channel, error) {
	// Get the channel entity from database (including disabled ones)
	entity, err := svc.entFromContext(ctx).Channel.Get(ctx, channelID)
	if err != nil {
		return nil, fmt.Errorf("channel not found: %w", err)
	}

	return svc.buildChannelWithOutbounds(entity)
}

// GetChannelWithKey returns a channel with the outbound transformer's API key
// forced to the given key. This is used by the channel key test flow to test
// a specific key. Each call creates a fresh channel instance, so the override
// does not affect other requests.
func (svc *ChannelService) GetChannelWithKey(ctx context.Context, channelID int, apiKey string) (*Channel, error) {
	entity, err := svc.entFromContext(ctx).Channel.Get(ctx, channelID)
	if err != nil {
		return nil, fmt.Errorf("channel not found: %w", err)
	}

	return svc.buildChannelWithOutbounds(entity, apiKey)
}

// ListModelsInput represents the input for listing models with filters.
type ListModelsInput struct {
	StatusIn                []channel.Status
	IncludeAllChannelModels bool
	IncludeMapping          bool
	IncludePrefix           bool
}

// ModelIdentityWithStatus represents a model with its status.
type ModelIdentityWithStatus struct {
	ID     string
	Status channel.Status
}

// SaveChannelEndpointsInput represents input for saving channel endpoints.
type SaveChannelEndpointsInput struct {
	ChannelID objects.GUID `json:"channelID"`
	// Endpoints are user-configured endpoint overrides.
	// Default endpoints are resolved dynamically from the channel type and are read-only.
	Endpoints []objects.ChannelEndpoint `json:"endpoints"`
}

var statusPriority = map[channel.Status]int{
	channel.StatusEnabled:  3,
	channel.StatusDisabled: 2,
	channel.StatusArchived: 1,
}

// setModelStatus updates the model status in the map with priority logic
// Priority: enabled > disabled > archived.
func setModelStatus(models map[string]channel.Status, modelID string, newStatus channel.Status) {
	if existingStatus, exists := models[modelID]; !exists || statusPriority[newStatus] > statusPriority[existingStatus] {
		models[modelID] = newStatus
	}
}

// ListModels returns all unique models across channels matching the filter criteria.
// It supports filtering by status and optionally including model mappings and prefixes.
func (svc *ChannelService) ListModels(ctx context.Context, input ListModelsInput) ([]*ModelIdentityWithStatus, error) {
	// Build query for channels
	query := svc.entFromContext(ctx).Channel.Query()

	// Apply status filter if provided, otherwise default to enabled
	if len(input.StatusIn) > 0 {
		query = query.Where(channel.StatusIn(input.StatusIn...))
	} else {
		query = query.Where(channel.StatusEQ(channel.StatusEnabled))
	}

	// Get all channels matching the filter
	channels, err := query.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query channels: %w", err)
	}

	// Collect all unique models from channels with their status
	modelMap := make(map[string]channel.Status)

	for _, ch := range channels {
		if input.IncludeAllChannelModels {
			// Use GetModelEntries to get all model entries (including mapping, prefix, auto_trim)
			bizCh := &Channel{Channel: ch}

			entries := bizCh.GetModelEntries()
			for requestModel := range entries {
				setModelStatus(modelMap, requestModel, ch.Status)
			}
		} else {
			// Add all supported models
			for _, modelID := range ch.SupportedModels {
				setModelStatus(modelMap, modelID, ch.Status)
			}

			// Add model mappings if requested
			if input.IncludeMapping && ch.Settings != nil {
				for _, mapping := range ch.Settings.ModelMappings {
					// Only add the mapping if the target model is supported
					if slices.Contains(ch.SupportedModels, mapping.To) {
						setModelStatus(modelMap, mapping.From, ch.Status)
					}
				}
			}

			// Add models with extra prefix if requested
			if input.IncludePrefix && ch.Settings != nil && ch.Settings.ExtraModelPrefix != "" {
				for _, modelID := range ch.SupportedModels {
					prefixedModel := ch.Settings.ExtraModelPrefix + "/" + modelID
					setModelStatus(modelMap, prefixedModel, ch.Status)
				}
			}
		}
	}

	// Convert map to slice
	models := make([]*ModelIdentityWithStatus, 0, len(modelMap))
	for modelID, status := range modelMap {
		models = append(models, &ModelIdentityWithStatus{
			ID:     modelID,
			Status: status,
		})
	}

	return models, nil
}

// createChannel creates a new channel without triggering a reload.
// This is useful for batch operations where reload should happen once at the end.
func (svc *ChannelService) createChannel(ctx context.Context, input ent.CreateChannelInput) (*ent.Channel, error) {
	if input.Settings != nil && input.Settings.AxoEgress != nil {
		settings := *input.Settings
		inputEgress := *settings.AxoEgress
		// A full-settings form may send the all-default ordinary block. It has
		// no account or behavioral effect and needs neither the owner nor AXO.
		if sameChannelEgress(nil, &inputEgress) {
			objects.NormalizeChannelEgressConfig(&inputEgress.Config)
			inputEgress.Bindings = []objects.ChannelEgressBinding{}
			settings.AxoEgress = &inputEgress
			input.Settings = &settings
		} else {
			if err := requireChannelEgressOwner(ctx); err != nil {
				return nil, err
			}
			baseURL := ""
			if input.BaseURL != nil {
				baseURL = *input.BaseURL
			}
			egress, err := axo.PrepareChannelAccount(ctx, 0, input.Name, baseURL, input.Credentials, nil, inputEgress, input.Credentials.GetAllCredentialRefs(), settings.Proxy)
			if err != nil {
				return nil, fmt.Errorf("invalid channel egress: %w", err)
			}
			settings.AxoEgress = &egress
			input.Settings = &settings
		}
	}

	sanitizedSettings, err := normalizeCommandCodeQuotaCookieSettings(input.Settings, input.Type)
	if err != nil {
		return nil, err
	}
	if sanitizedSettings != nil {
		input.Settings = sanitizedSettings
	}
	if input.Type == channel.TypeXaiSubscription {
		officialBaseURL := xaisubscription.DefaultBaseURL
		input.BaseURL = &officialBaseURL
		input.Endpoints = nil
	}
	if isCommandCodeChannelType(input.Type) {
		baseURL := ""
		if input.BaseURL != nil {
			baseURL = *input.BaseURL
		}
		if err := validateCommandCodeBaseURL(baseURL); err != nil {
			return nil, err
		}
	}

	if err := NormalizeAPIKeyAutoDisableRules(input.Policies); err != nil {
		return nil, err
	}

	if input.Settings != nil {
		// A new channel may intentionally be created before its model list is
		// populated (for example by a bulk configuration flow). An empty list is
		// therefore not evidence that every submitted override is stale. Keep the
		// overrides until the channel has an actual model list; updates retain the
		// existing cleanup behavior below.
		if len(input.SupportedModels) > 0 {
			RemoveRemovedModelProtocolOverrides(input.Settings, input.SupportedModels)
		}

		if input.Settings.BodyOverrideOperations != nil {
			if err := ValidateBodyOverrideOperations(input.Settings.BodyOverrideOperations); err != nil {
				return nil, fmt.Errorf("invalid body override operations: %w", err)
			}
		}

		if input.Settings.HeaderOverrideOperations != nil {
			if err := ValidateOverrideHeaders(input.Settings.HeaderOverrideOperations); err != nil {
				return nil, fmt.Errorf("invalid header override operations: %w", err)
			}
		}

		if err := ValidateRateLimit(input.Settings.RateLimit); err != nil {
			return nil, fmt.Errorf("invalid rate limit: %w", err)
		}

		if err := NormalizeRetryableStatusCodes(input.Settings); err != nil {
			return nil, err
		}

		if err := NormalizeRetryableErrorPatterns(input.Settings); err != nil {
			return nil, err
		}

		if err := ValidateModelProtocols(input.Settings, input.Type, input.Endpoints); err != nil {
			return nil, fmt.Errorf("invalid model protocols: %w", err)
		}
	}

	if input.Endpoints != nil {
		if err := validateEndpointsForChannelType(input.Type, input.Endpoints); err != nil {
			return nil, fmt.Errorf("invalid endpoints: %w", err)
		}
	}

	createBuilder := svc.entFromContext(ctx).Channel.Create().
		SetType(input.Type).
		SetNillableBaseURL(input.BaseURL).
		SetNillableRemark(input.Remark).
		SetNillableOrderingWeight(input.OrderingWeight).
		SetName(input.Name).
		SetCredentials(input.Credentials).
		SetSupportedModels(input.SupportedModels).
		SetManualModels(input.ManualModels).
		SetDefaultTestModel(input.DefaultTestModel).
		SetNillableAutoSyncSupportedModels(input.AutoSyncSupportedModels).
		SetNillableAutoSyncModelPattern(input.AutoSyncModelPattern).
		SetSettings(input.Settings)

	if input.Endpoints != nil {
		createBuilder.SetEndpoints(input.Endpoints)
	}

	if input.Tags != nil {
		createBuilder.SetTags(input.Tags)
	}

	if input.Policies != nil {
		createBuilder.SetPolicies(*input.Policies)
	}

	channel, err := createBuilder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create channel: %w", err)
	}

	return channel, nil
}

// CreateChannel creates a new channel with the provided input.
func (svc *ChannelService) CreateChannel(ctx context.Context, input ent.CreateChannelInput) (*ent.Channel, error) {
	// Check if a channel with the same name already exists
	existing, err := svc.entFromContext(ctx).Channel.Query().
		Where(channel.Name(input.Name)).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("failed to check channel name: %w", err)
	}

	if existing != nil {
		return nil, xerrors.DuplicateNameError("channel", input.Name)
	}

	var created *ent.Channel
	err = svc.RunInTransaction(ctx, func(ctx context.Context) error {
		channel, err := svc.createChannel(ctx, input)
		if err != nil {
			return err
		}

		if _, err := svc.ensureChannelModelPrices(ctx, channel.ID, input.SupportedModels); err != nil {
			return err
		}

		created = channel

		return nil
	})
	if err != nil {
		return nil, err
	}
	if ent.TxFromContext(ctx) == nil {
		created.Unwrap()
	}

	svc.reloadChannelsAfterCommit(ctx)

	return created, nil
}

// NormalizeRetryableStatusCodes validates, deduplicates, and sorts additional
// retryable HTTP status codes configured on a channel.
func NormalizeRetryableStatusCodes(settings *objects.ChannelSettings) error {
	if settings == nil || len(settings.RetryableStatusCodes) == 0 {
		return nil
	}

	codes := slices.Clone(settings.RetryableStatusCodes)
	for _, code := range codes {
		if code < 400 || code > 599 {
			return fmt.Errorf("invalid retryable status code %d: must be between 400 and 599", code)
		}
	}

	slices.Sort(codes)
	settings.RetryableStatusCodes = slices.Compact(codes)

	return nil
}

// NormalizeRetryableErrorPatterns validates, deduplicates, and trims additional
// retryable error text matchers configured on a channel.
func NormalizeRetryableErrorPatterns(settings *objects.ChannelSettings) error {
	if settings == nil || len(settings.RetryableErrorPatterns) == 0 {
		return nil
	}

	patterns := make([]objects.RetryableErrorPattern, 0, len(settings.RetryableErrorPatterns))
	seen := make(map[string]struct{}, len(settings.RetryableErrorPatterns))

	for _, pattern := range settings.RetryableErrorPatterns {
		pattern.Pattern = strings.TrimSpace(pattern.Pattern)
		if pattern.Pattern == "" {
			continue
		}

		if pattern.Regex {
			if _, err := regexp.Compile(pattern.Pattern); err != nil {
				return fmt.Errorf("invalid retryable error regex %q: %w", pattern.Pattern, err)
			}
		}

		key := fmt.Sprintf("%t\x00%s", pattern.Regex, pattern.Pattern)
		if _, ok := seen[key]; ok {
			continue
		}

		seen[key] = struct{}{}
		patterns = append(patterns, pattern)
	}

	settings.RetryableErrorPatterns = patterns

	return nil
}

// NormalizeAPIKeyAutoDisableRules validates and canonicalizes channel-scoped
// API key rules before they are persisted.
func NormalizeAPIKeyAutoDisableRules(policies *objects.ChannelPolicies) error {
	if policies == nil || len(policies.APIKeyAutoDisableRules) == 0 {
		return nil
	}

	rules := slices.Clone(policies.APIKeyAutoDisableRules)
	for i := range rules {
		rule := &rules[i]
		if rule.Times < 1 {
			return fmt.Errorf("API key rule %d consecutive error count must be at least 1", i+1)
		}

		// Each action owns one schedule field; the others are cleared so a rule
		// edited from one action to another cannot leave stale settings behind.
		switch rule.Action {
		case objects.APIKeyAutoDisableActionTemporary:
			if rule.DisableDurationMinutes == nil {
				return fmt.Errorf("API key rule %d requires a disable duration for temporary disable", i+1)
			}
			if *rule.DisableDurationMinutes < 1 {
				return fmt.Errorf("API key rule %d disable duration must be at least 1 minute", i+1)
			}

			rule.DisableUntilCron = ""
			rule.DisableUntilTimezone = ""
		case objects.APIKeyAutoDisableActionUntilCron:
			rule.DisableUntilCron = strings.TrimSpace(rule.DisableUntilCron)
			rule.DisableUntilTimezone = strings.TrimSpace(rule.DisableUntilTimezone)

			if rule.DisableUntilCron == "" {
				return fmt.Errorf("API key rule %d requires a cron expression for scheduled recovery", i+1)
			}

			if _, err := cronexpr.Parse(rule.DisableUntilCron); err != nil {
				return fmt.Errorf("API key rule %d has invalid cron expression %q: %w", i+1, rule.DisableUntilCron, err)
			}

			if rule.DisableUntilTimezone != "" {
				if _, err := time.LoadLocation(rule.DisableUntilTimezone); err != nil {
					return fmt.Errorf("API key rule %d has invalid timezone %q: %w", i+1, rule.DisableUntilTimezone, err)
				}
			}

			rule.DisableDurationMinutes = nil
		case objects.APIKeyAutoDisableActionPermanent, objects.APIKeyAutoDisableActionPermanentDelete:
			rule.DisableDurationMinutes = nil
			rule.DisableUntilCron = ""
			rule.DisableUntilTimezone = ""
		default:
			return fmt.Errorf("API key rule %d has unsupported action %q", i+1, rule.Action)
		}

		codes := slices.Clone(rule.StatusCodes)
		for _, code := range codes {
			if code < 100 || code > 599 {
				return fmt.Errorf("API key rule %d has invalid HTTP status code %d", i+1, code)
			}
		}
		slices.Sort(codes)
		rule.StatusCodes = slices.Compact(codes)

		patterns := make([]string, 0, len(rule.KeywordPatterns))
		seen := make(map[string]struct{}, len(rule.KeywordPatterns))
		for _, pattern := range rule.KeywordPatterns {
			pattern = strings.TrimSpace(pattern)
			if pattern == "" {
				continue
			}
			if _, ok := seen[pattern]; ok {
				continue
			}
			seen[pattern] = struct{}{}
			patterns = append(patterns, pattern)
		}
		rule.KeywordPatterns = patterns
	}

	policies.APIKeyAutoDisableRules = rules
	return nil
}

// UpdateChannel updates an existing channel with the provided input.
func (svc *ChannelService) UpdateChannel(ctx context.Context, id int, input *ent.UpdateChannelInput) (*ent.Channel, error) {
	log.Debug(ctx, "UpdateChannel", log.Int("id", id))
	// Read one write-authorized snapshot for provider identity, credentials and
	// egress. Any settings or credential write is guarded against this version.
	existingIdentity, err := authz.RunWithScopeDecision(ctx, scopes.ScopeWriteChannels, func(queryCtx context.Context) (*ent.Channel, error) {
		return svc.entFromContext(queryCtx).Channel.Get(queryCtx, id)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to load channel update snapshot: %w", err)
	}

	// Old clients omit this field from full settings writes. Preserve exclusions
	// for nil input, but keep an explicit empty slice as the clear operation.
	if input.Settings != nil && input.Settings.AxoExcludedRoutingGroups == nil && existingIdentity.Settings != nil {
		input.Settings.AxoExcludedRoutingGroups = existingIdentity.Settings.AxoExcludedRoutingGroups
	}

	effectiveType := existingIdentity.Type
	if input.Type != nil {
		effectiveType = *input.Type
	}

	effectiveCredentials := existingIdentity.Credentials
	if input.Credentials != nil {
		effectiveCredentials = *input.Credentials
		if effectiveCredentials.ManagementAPIKey == "" && isZenmuxChannelType(effectiveType) {
			effectiveCredentials.ManagementAPIKey = existingIdentity.Credentials.ManagementAPIKey
		}
	}

	commandCodeQuotaSettings := input.Settings != nil &&
		(isCommandCodeChannelType(effectiveType) ||
			(input.Settings.ProviderQuota != nil && input.Settings.ProviderQuota.CommandCode != nil))
	providerRouteWrite := input.Type != nil || input.BaseURL != nil || input.Endpoints != nil
	guardProviderIdentity := providerRouteWrite || commandCodeQuotaSettings

	// A cleared Command Code quota cookie must invalidate the old persisted
	// status, regardless of whether the client sent null or an empty object.
	quotaCookieCleared := false

	if input.Settings != nil {
		if isCommandCodeChannelType(effectiveType) && (input.Settings.ProviderQuota == nil || commandCodeQuotaCookieIsBlank(input.Settings)) {
			input.Settings = clearCommandCodeQuotaSettings(input.Settings)
			quotaCookieCleared = true
		}

		sanitizedSettings, err := normalizeCommandCodeQuotaCookieSettings(input.Settings, effectiveType)
		if err != nil {
			return nil, err
		}
		if sanitizedSettings != nil {
			input.Settings = sanitizedSettings
		}
	}

	clearStaleQuotaSettings := input.Settings == nil && input.Type != nil &&
		!isCommandCodeChannelType(*input.Type)

	if err := NormalizeAPIKeyAutoDisableRules(input.Policies); err != nil {
		return nil, err
	}
	officialBaseURL := xaisubscription.DefaultBaseURL
	if input.Type != nil && *input.Type == channel.TypeXaiSubscription {
		input.BaseURL = &officialBaseURL
		input.Endpoints = []objects.ChannelEndpoint{}
	} else if input.Type == nil && (input.BaseURL != nil || input.Endpoints != nil) {
		existing, err := svc.entFromContext(ctx).Channel.Query().Where(channel.IDEQ(id), channel.TypeEQ(channel.TypeXaiSubscription)).Exist(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to check xAI subscription channel: %w", err)
		}
		if existing {
			input.BaseURL = &officialBaseURL
			input.Endpoints = []objects.ChannelEndpoint{}
		}
	}
	effectiveBaseURL := existingIdentity.BaseURL
	if input.BaseURL != nil {
		effectiveBaseURL = *input.BaseURL
	}
	if isCommandCodeChannelType(effectiveType) {
		if err := validateCommandCodeBaseURL(effectiveBaseURL); err != nil {
			return nil, err
		}
	}

	// Check if name is being updated and if it conflicts with existing channels
	if input.Name != nil {
		existing, err := svc.entFromContext(ctx).Channel.Query().
			Where(
				channel.Name(*input.Name),
				channel.IDNEQ(id),
			).
			First(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return nil, fmt.Errorf("failed to check channel name: %w", err)
		}

		if existing != nil {
			return nil, xerrors.DuplicateNameError("channel", *input.Name)
		}
	}

	// Synchronize overrides even for callers that have write_channels without
	// read_channels. The scoped decision permits only this internal read required
	// to preserve the write invariant; it does not expose channel data to callers.
	if input.SupportedModels != nil {
		settings := input.Settings
		if settings == nil {
			existing, err := authz.RunWithScopeDecision(ctx, scopes.ScopeWriteChannels, func(queryCtx context.Context) (*ent.Channel, error) {
				return svc.entFromContext(queryCtx).Channel.Query().
					Where(channel.IDEQ(id)).
					Select(channel.FieldSettings).
					Only(queryCtx)
			})
			if err != nil {
				return nil, fmt.Errorf("failed to load channel settings for model protocol sync: %w", err)
			}
			settings = existing.Settings
		}

		if settings != nil && RemoveRemovedModelProtocolOverrides(settings, input.SupportedModels) && input.Settings == nil {
			input.Settings = settings
		}
	}

	if input.Settings != nil {
		// Always normalize and validate override settings.
		if input.Settings.BodyOverrideOperations != nil {
			if err := ValidateBodyOverrideOperations(input.Settings.BodyOverrideOperations); err != nil {
				return nil, fmt.Errorf("invalid body override operations: %w", err)
			}
		}

		if input.Settings.HeaderOverrideOperations != nil {
			if err := ValidateOverrideHeaders(input.Settings.HeaderOverrideOperations); err != nil {
				return nil, fmt.Errorf("invalid header override operations: %w", err)
			}
		}

		if err := ValidateRateLimit(input.Settings.RateLimit); err != nil {
			return nil, fmt.Errorf("invalid rate limit: %w", err)
		}

		if err := NormalizeRetryableStatusCodes(input.Settings); err != nil {
			return nil, err
		}

		if err := NormalizeRetryableErrorPatterns(input.Settings); err != nil {
			return nil, err
		}
	}

	// Per-model protocol overrides must always reference the effective endpoint
	// surface. They can arrive together with the settings, or already be stored in
	// settings while this update only changes endpoints / channel type.
	effectiveEndpoints := existingIdentity.Endpoints
	if input.Endpoints != nil {
		effectiveEndpoints = input.Endpoints
	}
	protocolSettings := input.Settings
	if protocolSettings == nil && (input.Endpoints != nil || input.Type != nil) {
		protocolSettings = existingIdentity.Settings
	}

	if protocolSettings != nil && len(protocolSettings.ModelProtocols) > 0 {
		if err := ValidateModelProtocols(protocolSettings, effectiveType, effectiveEndpoints); err != nil {
			return nil, fmt.Errorf("invalid model protocols: %w", err)
		}
	}

	if input.Endpoints != nil || input.Type != nil {
		if err := validateEndpointsForChannelType(effectiveType, effectiveEndpoints); err != nil {
			return nil, fmt.Errorf("invalid endpoints: %w", err)
		}
	}

	var updated *ent.Channel
	providerIdentityChanged := false
	if clearStaleQuotaSettings && input.Settings != nil {
		input.Settings = clearCommandCodeQuotaSettings(input.Settings)
	}
	err = svc.RunInTransaction(ctx, func(ctx context.Context) error {
		if err := prepareChannelEgressUpdate(ctx, existingIdentity, input, effectiveCredentials); err != nil {
			return err
		}
		settings := existingIdentity.Settings
		if input.Settings != nil {
			settings = input.Settings
		} else if clearStaleQuotaSettings {
			settings = clearCommandCodeQuotaSettings(settings)
		}
		status := existingIdentity.Status
		if input.Status != nil {
			status = *input.Status
		}
		// Only the selected standard HTTPS backend restricts route-only edits.
		if status == channel.StatusEnabled && (input.Status != nil || input.Settings != nil || input.Credentials != nil ||
			(providerRouteWrite && axo.UsesStandardResponsesHTTPS(existingIdentity))) {
			prospective := *existingIdentity
			prospective.Status = status
			prospective.Type = effectiveType
			prospective.BaseURL = effectiveBaseURL
			prospective.Endpoints = effectiveEndpoints
			prospective.Settings = settings
			prospective.Credentials = effectiveCredentials
			if err := axo.CheckEgressRuntime(&prospective); err != nil {
				return fmt.Errorf("channel cannot run: %w", err)
			}
		}
		db := svc.entFromContext(ctx)
		// Settings carry egress even when it was omitted by the caller. Guard all
		// settings and credential writes so a stale snapshot cannot replace it.
		mut := db.Channel.UpdateOneID(id).
			SetNillableType(input.Type).
			SetNillableBaseURL(input.BaseURL).
			SetNillableName(input.Name).
			SetNillableDefaultTestModel(input.DefaultTestModel).
			SetNillableOrderingWeight(input.OrderingWeight).
			SetNillableStatus(input.Status).
			SetNillableAutoSyncSupportedModels(input.AutoSyncSupportedModels)
		if guardProviderIdentity || input.Settings != nil || input.Credentials != nil || input.Status != nil {
			mut.Where(channel.UpdatedAtEQ(existingIdentity.UpdatedAt))
		}

		if input.SupportedModels != nil {
			mut.SetSupportedModels(input.SupportedModels)
		}

		if input.ManualModels != nil {
			mut.SetManualModels(input.ManualModels)
		}

		if input.Tags != nil {
			mut.SetTags(input.Tags)
		}

		if input.Settings != nil || clearStaleQuotaSettings {
			mut.SetSettings(settings)
		}

		if input.Policies != nil {
			mut.SetPolicies(*input.Policies)
		}

		if input.Credentials != nil {
			mut.SetCredentials(effectiveCredentials)
		}

		if input.Remark != nil {
			mut.SetRemark(*input.Remark)
		}

		if input.ClearRemark {
			mut.ClearRemark()
		}

		if input.ClearAutoSyncModelPattern {
			mut.ClearAutoSyncModelPattern()
		} else if input.AutoSyncModelPattern != nil {
			mut.SetAutoSyncModelPattern(*input.AutoSyncModelPattern)
		}

		if input.Endpoints != nil {
			mut.SetEndpoints(input.Endpoints)
		}

		if input.ClearErrorMessage {
			mut.ClearErrorMessage()
		}

		channel, err := mut.Save(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				return fmt.Errorf("channel was updated concurrently; retry the operation")
			}
			return fmt.Errorf("failed to update channel: %w", err)
		}
		if guardProviderIdentity {
			providerIdentityChanged = channel.Type != existingIdentity.Type ||
				channel.BaseURL != existingIdentity.BaseURL
		}

		if input.SupportedModels != nil {
			if _, err := svc.ensureChannelModelPrices(ctx, id, input.SupportedModels); err != nil {
				return err
			}
		}

		updated = channel

		return nil
	})
	if err != nil {
		return nil, err
	}
	if ent.TxFromContext(ctx) == nil {
		updated.Unwrap()
	}
	if providerIdentityChanged || quotaCookieCleared {
		runAfterCommit(ctx, func(ctx context.Context) {
			svc.invalidateProviderQuota(ctx, id)
		})
	}

	// Intentionally NO forgetLimiter call: ChannelLimiterManager.GetOrCreate
	// already detects rate-limit changes via cfg equality and rebuilds on the
	// next request. Calling Forget on every update (including unrelated
	// settings) would orphan in-flight slots and let the next batch of
	// requests transiently exceed MaxConcurrent.
	svc.reloadChannelsAfterCommit(ctx)

	return updated, nil
}

func requireChannelEgressOwner(ctx context.Context) error {
	owner, ok := contexts.GetUser(ctx)
	if !ok || owner == nil || !owner.IsOwner || owner.Status != user.StatusActivated || owner.DeletedAt != 0 {
		return xerrors.ForbiddenError("an activated system owner is required to change channel egress")
	}
	return nil
}

// sameChannelEgress treats omitted bindings as retained and compares explicit
// bindings without order sensitivity. Defaults alone do not change behavior.
func sameChannelEgress(prior, input *objects.ChannelEgressSettings) bool {
	var before, after objects.ChannelEgressSettings
	if prior != nil {
		before = *prior
	}
	if input != nil {
		after = *input
	}
	objects.NormalizeChannelEgressConfig(&before.Config)
	objects.NormalizeChannelEgressConfig(&after.Config)
	if before.Config != after.Config || after.DefaultAccountID != 0 || after.AccountExitPresetURL != nil {
		return false
	}
	return sameChannelEgressBindings(before.Bindings, after.Bindings)
}

func sameChannelEgressBindings(prior, input []objects.ChannelEgressBinding) bool {
	if input == nil || slices.Equal(prior, input) {
		return true
	}
	if len(prior) != len(input) {
		return false
	}
	bindings := make(map[string]int, len(prior))
	for _, binding := range prior {
		if _, duplicate := bindings[binding.CredentialID]; duplicate {
			return false
		}
		bindings[binding.CredentialID] = binding.AccountID
	}
	for _, binding := range input {
		accountID, exists := bindings[binding.CredentialID]
		if !exists || accountID != binding.AccountID {
			return false
		}
		delete(bindings, binding.CredentialID)
	}
	return true
}

func prepareChannelEgressUpdate(ctx context.Context, existing *ent.Channel, input *ent.UpdateChannelInput, credentials objects.ChannelCredentials) error {
	var prior *objects.ChannelEgressSettings
	if existing.Settings != nil {
		prior = existing.Settings.AxoEgress
	}
	egress := prior
	submitted := input.Settings != nil && input.Settings.AxoEgress != nil
	if submitted {
		egress = input.Settings.AxoEgress
		// Even validation of a no-op selection reads a private local preset.
		if egress.AccountExitPresetURL != nil {
			if err := requireChannelEgressOwner(ctx); err != nil {
				return err
			}
			// The selector never clears the independent ordinary-channel proxy.
			// An explicit proxy block remains an ordinary settings edit.
			if input.Settings.Proxy == nil && existing.Settings != nil {
				input.Settings.Proxy = existing.Settings.Proxy
			}
		}
	}
	if egress == nil {
		return nil
	}
	// An unchanged strict block still cannot authorize a channel with no
	// usable identity. This check needs neither owner privileges nor the store.
	if input.Settings != nil && egress.Config.Isolation == axo.IsolationStrict {
		if err := axo.ValidateStrictCredentialRefs(credentials); err != nil {
			return err
		}
	}

	changed := submitted && !sameChannelEgress(prior, egress)
	newRefs := []string(nil)
	if input.Credentials != nil {
		newRefs = axo.NewCredentialRefs(existing.Credentials, credentials)
	}
	checkReserved := submitted && egress.Config.Isolation == axo.IsolationStrict && axo.StrictExitScopeRestricted()
	if changed || checkReserved || input.Credentials != nil || (input.Status != nil && *input.Status == channel.StatusEnabled) {
		var priorBindings []objects.ChannelEgressBinding
		if prior != nil {
			priorBindings = prior.Bindings
		}
		prospective := *egress
		if !submitted {
			// An omitted egress block cannot reapply a persisted input default.
			prospective.Bindings = nil
			prospective.DefaultAccountID = 0
		}
		if sameChannelEgressBindings(priorBindings, prospective.Bindings) {
			// Full-settings callers resend unchanged assignments. Treat these as
			// retained bindings so removing credentials prunes their old digests.
			prospective.Bindings = nil
		}
		requiresAccount := axo.Protected(&ent.Channel{Settings: &objects.ChannelSettings{AxoEgress: &prospective}})
		wasAccountProtected := axo.Protected(existing)
		if requiresAccount && !wasAccountProtected && prospective.DefaultAccountID == 0 {
			newRefs = credentials.GetAllCredentialRefs()
		}
		var normalized objects.ChannelEgressSettings
		var err error
		if len(newRefs) > 0 && requiresAccount {
			if err := requireChannelEgressOwner(ctx); err != nil {
				return err
			}
		}
		if len(newRefs) > 0 || prospective.AccountExitPresetURL != nil {
			baseURL := existing.BaseURL
			if input.BaseURL != nil {
				baseURL = *input.BaseURL
			}
			var proxy *httpclient.ProxyConfig
			if input.Settings != nil {
				proxy = input.Settings.Proxy
			}
			if proxy == nil && existing.Settings != nil {
				proxy = existing.Settings.Proxy
			}
			normalized, err = axo.PrepareChannelAccount(ctx, existing.ID, existing.Name, baseURL, credentials, priorBindings, prospective, newRefs, proxy)
		} else {
			normalized, err = axo.NormalizeEgressSettings(existing.ID, credentials, priorBindings, prospective)
		}
		if err != nil {
			return fmt.Errorf("invalid channel egress: %w", err)
		}
		if changed && !sameChannelEgress(prior, &normalized) {
			if err := requireChannelEgressOwner(ctx); err != nil {
				return err
			}
		}
		egress = &normalized
	} else {
		egress = prior
	}

	if input.Settings == nil {
		if input.Credentials == nil {
			return nil
		}
		settings := *existing.Settings
		input.Settings = &settings
	}
	input.Settings.AxoEgress = egress
	return nil
}

// UpdateChannelEgress is the REST bridge for an atomic egress/header patch. The
// runtime helper preserves unrelated settings, including unknown JSON fields.
func (svc *ChannelService) UpdateChannelEgress(ctx context.Context, id int, input objects.ChannelEgressSettings, headers *[]objects.OverrideOperation) (*ent.Channel, error) {
	if err := requireChannelEgressOwner(ctx); err != nil {
		return nil, err
	}
	if headers != nil {
		if err := ValidateOverrideHeaders(*headers); err != nil {
			return nil, fmt.Errorf("invalid header override operations: %w", err)
		}
	}
	db := svc.entFromContext(ctx)
	ch, err := db.Channel.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to load channel for egress update: %w", err)
	}
	updated, err := axo.SaveChannelEgress(ctx, db, ch, input, headers)
	if err != nil {
		return nil, fmt.Errorf("failed to update channel egress: %w", err)
	}
	svc.reloadChannelsAfterCommit(ctx)
	if svc.enabledChannelsCache != nil && ent.TxFromContext(ctx) == nil {
		if err := svc.ReloadEnabledChannelsCache(ctx); err != nil {
			return updated, fmt.Errorf("channel egress was saved, but the enabled channels cache could not be refreshed: %w", err)
		}
	}
	return updated, nil
}

func isZenmuxChannelType(channelType channel.Type) bool {
	switch channelType {
	case channel.TypeZenmux, channel.TypeZenmuxResponses, channel.TypeZenmuxAnthropic, channel.TypeZenmuxGemini:
		return true
	default:
		return false
	}
}

// UpdateChannelStatus updates the status of a channel.
func (svc *ChannelService) UpdateChannelStatus(ctx context.Context, id int, status channel.Status) (*ent.Channel, error) {
	update := svc.entFromContext(ctx).Channel.UpdateOneID(id)
	if status == channel.StatusEnabled {
		ch, err := authz.RunWithScopeDecision(ctx, scopes.ScopeWriteChannels, func(queryCtx context.Context) (*ent.Channel, error) {
			return svc.entFromContext(queryCtx).Channel.Get(queryCtx, id)
		})
		if err != nil {
			return nil, fmt.Errorf("failed to load channel for enable: %w", err)
		}
		if err := axo.ValidateChannelEgressRuntime(ch); err != nil {
			return nil, fmt.Errorf("channel cannot be enabled: %w", err)
		}
		update.Where(channel.UpdatedAtEQ(ch.UpdatedAt))
	}
	// A manual status change takes the channel out of the auto-disable lifecycle,
	// so the auto-enable schedule no longer applies to it.
	channel, err := update.
		SetStatus(status).
		ClearAutoDisabledAt().
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to update channel status: %w", err)
	}

	svc.reloadChannelsAfterCommit(ctx)

	return channel, nil
}

// For test, disable async reload.
var asyncReloadDisabled = false

func (svc *ChannelService) asyncReloadChannels() {
	if asyncReloadDisabled {
		return
	}

	if err := svc.channelNotifier.Notify(context.Background(), live.NewForceRefreshEvent[struct{}]()); err != nil {
		log.Warn(context.Background(), "channel cache watcher notify failed", log.Cause(err))
	}
}

// reloadChannelsAfterCommit waits for a caller-owned Ent transaction, including
// the GraphQL Transactioner, before publishing the channel cache refresh.
func (svc *ChannelService) reloadChannelsAfterCommit(ctx context.Context) {
	runAfterCommit(ctx, func(context.Context) {
		svc.asyncReloadChannels()
	})
}

// SaveChannelEndpoints updates the endpoints field for a channel.
// Validates user-configured endpoint overrides before storing them. Runtime
// endpoint resolution merges matching api_format entries with defaults.
func (svc *ChannelService) SaveChannelEndpoints(ctx context.Context, input SaveChannelEndpointsInput) (*ent.Channel, error) {
	ch, err := svc.entFromContext(ctx).Channel.Get(ctx, input.ChannelID.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to get channel: %w", err)
	}
	if err := validateEndpointsForChannelType(ch.Type, input.Endpoints); err != nil {
		return nil, fmt.Errorf("invalid endpoints: %w", err)
	}
	if ch.Type == channel.TypeXaiSubscription {
		return nil, errors.New("xAI subscription channels do not support custom endpoints")
	}

	// Endpoint changes can invalidate per-model protocol overrides that reference
	// removed api formats.
	if err := ValidateModelProtocols(ch.Settings, ch.Type, input.Endpoints); err != nil {
		return nil, fmt.Errorf("invalid endpoints for configured model protocols: %w", err)
	}

	if ch.Status == channel.StatusEnabled && axo.UsesStandardResponsesHTTPS(ch) {
		ch.Endpoints = input.Endpoints
		if err := axo.CheckEgressRuntime(ch); err != nil {
			return nil, fmt.Errorf("channel cannot run: %w", err)
		}
	}

	ch, err = svc.entFromContext(ctx).Channel.UpdateOneID(ch.ID).
		Where(channel.UpdatedAtEQ(ch.UpdatedAt)).
		SetEndpoints(input.Endpoints).
		Save(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, errors.New("channel was updated concurrently; retry the operation")
		}
		return nil, fmt.Errorf("failed to update channel endpoints: %w", err)
	}

	svc.reloadChannelsAfterCommit(ctx)

	return ch, nil
}

// DeleteChannel deletes a channel by ID.
func (svc *ChannelService) DeleteChannel(ctx context.Context, id int) error {
	if err := svc.entFromContext(ctx).Channel.DeleteOneID(id).Exec(ctx); err != nil {
		return fmt.Errorf("failed to delete channel: %w", err)
	}

	svc.forgetLimiter(id)
	svc.reloadChannelsAfterCommit(ctx)

	return nil
}

// GetEnabledAPIKeys returns cached enabled API keys.
func (c *Channel) GetEnabledAPIKeys() []string {
	return c.cachedEnabledAPIKeys
}

// IsAPIKeyDisabled checks if a key is disabled (O(1) lookup).
func (c *Channel) IsAPIKeyDisabled(key string) bool {
	_, ok := c.cachedDisabledKeySet[key]
	return ok
}

// normalizeCommandCodeQuotaCookieSettings is the biz-local gateway to the
// shared Command Code cookie normalizer (provider_quota package). It keeps
// channel persistence decoupled from the quota checker while guaranteeing the
// exact same allowlist is applied before anything is stored. On the two
// Command Code channel types the raw paste is canonicalized to the allowlisted
// cookie; on every other type a supplied Command Code quota block is cleared
// so the browser cookie never persists outside Command Code channels. A nil
// result means no Command Code quota block was present; callers keep their
// settings.
func normalizeCommandCodeQuotaCookieSettings(settings *objects.ChannelSettings, typ channel.Type) (*objects.ChannelSettings, error) {
	if settings == nil || settings.ProviderQuota == nil || settings.ProviderQuota.CommandCode == nil {
		return nil, nil
	}

	if !isCommandCodeChannelType(typ) {
		// The quota cookie only belongs on the two Command Code channel types.
		// A type switch away (or a create/update that supplies a quota block on
		// an unrelated type) must not persist the raw cookie.
		return clearCommandCodeQuotaSettings(settings), nil
	}

	cookie, err := provider_quota.NormalizeCommandCodeCookie(settings.ProviderQuota.CommandCode.AuthCookie)
	if err != nil {
		return nil, fmt.Errorf("invalid Command Code quota auth cookie: %w", err)
	}

	providerQuota := *settings.ProviderQuota
	commandCode := *providerQuota.CommandCode
	commandCode.AuthCookie = cookie
	providerQuota.CommandCode = &commandCode

	sanitized := *settings
	sanitized.ProviderQuota = &providerQuota
	return &sanitized, nil
}

// clearCommandCodeQuotaSettings removes the Command Code quota-only settings
// block. It is applied when a type change leaves a cookie orphaned on a
// non-Command Code channel, or when a Command Code settings update explicitly
// blanks the quota auth cookie: the cookie must not survive outside the two
// Command Code types. settings == nil stays nil (nothing to clear).
func clearCommandCodeQuotaSettings(settings *objects.ChannelSettings) *objects.ChannelSettings {
	if settings == nil {
		return settings
	}
	sanitized := *settings
	if sanitized.ProviderQuota != nil {
		providerQuota := *sanitized.ProviderQuota
		providerQuota.CommandCode = nil
		if providerQuota == (objects.ChannelProviderQuotaSettings{}) {
			sanitized.ProviderQuota = nil
		} else {
			sanitized.ProviderQuota = &providerQuota
		}
	}
	return &sanitized
}

// commandCodeQuotaCookieIsBlank reports whether a settings update carries a
// Command Code quota block whose auth cookie is empty or whitespace-only: the
// explicit "clear the stored quota cookie" signal from the UI.
func commandCodeQuotaCookieIsBlank(settings *objects.ChannelSettings) bool {
	return settings != nil &&
		settings.ProviderQuota != nil &&
		settings.ProviderQuota.CommandCode != nil &&
		strings.TrimSpace(settings.ProviderQuota.CommandCode.AuthCookie) == ""
}
