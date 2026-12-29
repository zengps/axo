package orchestrator

import (
	"context"
	"sync/atomic"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// PersistenceState holds shared state with channel management and retry capabilities.
// TODO: move the dependencies out of the state to make it a real state.
type PersistenceState struct {
	APIKey *ent.APIKey

	RequestService      *biz.RequestService
	UsageLogService     *biz.UsageLogService
	SystemService       *biz.SystemService
	ChannelService      *biz.ChannelService
	PromptProvider      PromptProvider
	PromptProtecter     PromptProtecter
	RetryPolicyProvider RetryPolicyProvider
	CandidateSelector   CandidateSelector
	LoadBalancers       map[string]*LoadBalancer
	RoutingPolicy       EffectiveRoutingPolicy
	// ModelEligibility classifies a configured model whose current candidates are
	// unavailable, while preserving request-condition filtering for hold recovery.
	ModelEligibility         func(context.Context, *llm.Request, *biz.ManagedRoutingScope) (bool, error)
	groupAdmission           routingGroupAdmission // automatic selection's group and cache generation
	failoverFailures         failoverRequestFailures
	managedTurn              *managedRoutingTurn
	managedResponseChannelID int              // channel that owns a verified provider response reference
	preOutput                *preOutputRoutes // non-nil only on authenticated A/B client requests
	capacity                 failoverCapacity
	nativeTurn               *nativeTurn // one authenticated HTTP Responses call only

	// Request state
	ModelMapper *ModelMapper
	// Proxy config, will be used to override channel's default proxy config.
	Proxy *httpclient.ProxyConfig

	// OriginalModel is the model after API key profile mapping, used for channel selection
	OriginalModel string
	RawRequest    *httpclient.Request
	// AXO round identity is captured after the actual candidate/key is selected.
	// It is consumed by CustomizeExecutor, whose interface has no context argument.
	AXOCredentialRef   string
	AXORequestURL      string
	AXOChannelProxy    *httpclient.ProxyConfig
	duduDispatched     bool // current attempt only, set by the transport before dispatch
	duduExcludedID     int  // site and its original channel excluded for the rest of this request
	AXOOriginalRaw     *httpclient.Request
	ompAtTurnLimit     bool // immutable evidence, not a decision for every candidate
	AXORoundRaw        *httpclient.Request
	AXOFilteredRaw     *httpclient.Request
	AXOHistoryPrepared bool
	AXOHistoryError    error
	AXOPrompts         []*ent.Prompt
	AXORoundPrompts    []*ent.Prompt
	LlmRequest         *llm.Request

	// OriginalRequestStream stores the client's original stream intent before any
	// candidate-specific forcing to provider-side streaming happens.
	OriginalRequestStream *bool

	// Persistence state
	Request               *ent.Request
	RequestExec           *ent.RequestExecution
	reasoningEffortSource reasoningEffortEvidence // reset for every outbound attempt

	// Optional pre-normalization client evidence for Responses session requests.
	clientResponsesEffort *reasoningEffortEvidence

	// ChannelModelsCandidates is the primary state for channel selection
	ChannelModelsCandidates []*ChannelModelsCandidate
	// Candidate state - current candidate index of ChannelModelsCandidates
	CurrentCandidateIndex int
	// CurrentCandidate is the currently selected candidate of ChannelModelsCandidates
	CurrentCandidate *ChannelModelsCandidate
	// CurrentModelIndex is the current model index in CurrentCandidate.Models
	CurrentModelIndex int

	// Perf is the performance record for the current request.
	Perf *biz.PerformanceRecord

	// StreamCompleted tracks whether the stream has response successfully completed.
	// This is used to distinguish between a stream that was canceled mid-way
	// versus a stream that completed successfully but the client disconnected
	// immediately after receiving the last chunk.
	StreamCompleted   bool
	rejectedAggregate bool // a private aggregate must not complete the client request on Close

	// RawProviderResponse stores the raw provider response for non-stream response pass-through.
	RawProviderResponse *httpclient.Response

	// RawProviderRequest stores the actual outbound provider request for pass-through checks.
	RawProviderRequest *httpclient.Request

	// RawStreamCh receives raw provider stream events for stream response pass-through.
	RawStreamCh chan *httpclient.StreamEvent

	// RawStreamErrRef points to the current attempt's local error variable used by the
	// captureRawProviderStream fan-out goroutine. Using a per-attempt pointer (instead of
	// a single shared field) prevents data races when retries spawn a new goroutine before
	// the previous one has exited.
	RawStreamErrRef *error

	// RawStreamCancel cancels the current attempt's fan-out goroutines started by
	// captureRawProviderStream. Must be called in PrepareForRetry and NextChannel so the
	// abandoned goroutines exit promptly and release their upstream HTTP connection.
	RawStreamCancel context.CancelFunc

	// RawStreamClaimed marks that applyPassThroughStream has taken ownership of
	// RawStreamCh, so natural pipeline drain Close() must not drop buffered raw events.
	RawStreamClaimed *atomic.Bool

	// PassThroughApplied records whether the inbound request body was substituted during pass-through.
	PassThroughApplied bool
}
