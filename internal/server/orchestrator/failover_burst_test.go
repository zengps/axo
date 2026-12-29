package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/providerquotastatus"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// This is the enabled/participating development shape captured read-only on
// 2026-12-04: synthetic IDs only, no account, credential or production sender.
var failoverBurstDevelopmentShape = [][2]int{
	{100, 3}, {100, 3}, {100, 5}, {100, 5}, {100, 5}, {100, 5}, {100, 5},
	{90, 5}, {90, 5}, {85, 5}, {85, 5}, {83, 5}, {83, 5}, {83, 5},
	{80, 3}, {80, 3}, {75, 10}, {75, 10}, {74, 5}, {74, 5}, {74, 5},
	{70, 3}, {65, 5}, {60, 5}, {58, 3}, {58, 3}, {58, 3}, {55, 3},
	{55, 5}, {50, 5}, {50, 5}, {50, 5}, {40, 5}, {40, 5}, {40, 5},
	{40, 5}, {40, 5}, {30, 3}, {30, 3}, {30, 3},
}

func failoverBurstCandidates(shape [][2]int) []*ChannelModelsCandidate {
	candidates := make([]*ChannelModelsCandidate, len(shape))
	for i, item := range shape {
		candidate := failoverOrderCandidate(i+1, 0, item[0], "synthetic-model")
		candidate.Channel.Name = fmt.Sprintf("synthetic-%d", i+1)
		if item[1] > 0 {
			candidate.Channel.Settings = &objects.ChannelSettings{RateLimit: &objects.ChannelRateLimit{
				MaxConcurrent: lo.ToPtr(int64(item[1])), QueueSize: lo.ToPtr(int64(20)),
			}}
		}
		candidates[i] = candidate
	}
	return candidates
}

func failoverBurstBalancer(manager *ChannelLimiterManager, tracker *ChannelRequestTracker, health *biz.GroupFailoverHealth) *LoadBalancer {
	policy := &mockRetryPolicyProvider{policy: &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 3}}
	quota := NewQuotaAwareStrategy(nil, &mockQuotaEnforcementSettingsProvider{settings: &biz.QuotaEnforcementSettings{}})
	return NewLoadBalancer(policy, nil, NewWeightStrategy(), NewRandomStrategy(), newFailoverBurstStrategy(tracker, manager), quota).WithGroupFailover(health)
}

func TestFailoverBurstSmallPressureAndNativeHardLimits(t *testing.T) {
	channel := failoverBurstCandidates([][2]int{{100, 5}})[0].Channel
	regular := NewRateLimitAwareStrategy(NewChannelRequestTracker(), nil)
	burst := newFailoverBurstStrategy(NewChannelRequestTracker(), nil)
	for _, test := range []struct {
		inFlight, waiting int
		wantBurst, wantRegular float64
	}{{0, 0, 100, 100}, {1, 0, 99, 86}, {4, 0, 96, 44}, {5, 0, 30, 30}, {5, 10, 15, 15}, {5, 20, rateLimitExhaustedScore, rateLimitExhaustedScore}} {
		actual, reason := burst.scoreValues(channel, time.Time{}, false, 0, 0, test.inFlight, test.waiting, true, nil)
		native, nativeReason := regular.scoreValues(channel, time.Time{}, false, 0, 0, test.inFlight, test.waiting, true, nil)
		require.InDelta(t, test.wantBurst, actual, 1e-10)
		require.InDelta(t, test.wantRegular, native, 1e-10, "non-failover curve is unchanged")
		require.Equal(t, nativeReason, reason)
	}
	channel.Settings.RateLimit.QueueSize = nil
	for _, waiting := range []int{0, 1, 20} {
		actual, reason := burst.scoreValues(channel, time.Time{}, false, 0, 0, 5, waiting, true, nil)
		native, nativeReason := regular.scoreValues(channel, time.Time{}, false, 0, 0, 5, waiting, true, nil)
		require.Equal(t, native, actual, "unbounded queue remains bounded in score, not capacity")
		require.Equal(t, nativeReason, reason)
	}
	channel.Settings.RateLimit.RPM = lo.ToPtr(int64(100))
	channel.Settings.RateLimit.TPM = lo.ToPtr(int64(1000))
	for _, test := range []struct {
		rpm, tpm int64
		cooling bool
		want float64
		why string
	}{{40, 0, false, 60, ""}, {100, 0, false, rateLimitExhaustedScore, "rpm_or_tpm"}, {0, 1000, false, rateLimitExhaustedScore, "rpm_or_tpm"}, {0, 0, true, rateLimitExhaustedScore, "cooldown"}} {
		actual, reason := burst.scoreValues(channel, time.Now().Add(time.Minute), test.cooling, test.rpm, test.tpm, 1, 0, true, nil)
		require.Equal(t, test.want, actual)
		require.Equal(t, test.why, reason)
	}
}

func TestFailoverBurstPreviewProductionDebugParityAndEqualWeightRanges(t *testing.T) {
	manager, tracker := NewChannelLimiterManager(), NewChannelRequestTracker()
	candidates := failoverBurstCandidates([][2]int{{100, 5}, {99, 5}, {90, 5}, {90, 5}, {10000, 5}})
	occupied := manager.GetOrCreate(candidates[0].Channel)
	require.NoError(t, occupied.Acquire(t.Context()))
	t.Cleanup(occupied.Release)
	lb := failoverBurstBalancer(manager, tracker, &biz.GroupFailoverHealth{})
	quota := lb.strategies[3].(*QuotaAwareStrategy)
	quota.provider = &mockQuotaStatusProvider{statuses: map[int]*biz.QuotaChannelStatus{5: {Status: providerquotastatus.StatusExhausted, Ready: true}}}
	quota.systemService = &mockQuotaEnforcementSettingsProvider{settings: &biz.QuotaEnforcementSettings{Enabled: true, Mode: biz.QuotaEnforcementModeDePrioritize}}
	o := &ChatCompletionOrchestrator{failoverLoadBalancer: lb}
	now := time.Now()
	ctx := contextWithRequestedModel(contextWithRoutingNow(t.Context(), now), "synthetic-group")
	beforeTracker, beforeLimiters := tracker.snapshot(), manager.Snapshot()
	explained, err := o.ExplainRoutingScores(ctx, biz.LoadBalancerStrategyFailover, "synthetic-group", false, 0, candidates, now)
	require.NoError(t, err)
	ranges := routingRankRanges(explained, candidates, nil, lb, 4)
	for i, score := range explained {
		total := 0.0
		for _, native := range lb.strategies {
			if _, random := native.(*RandomStrategy); random {
				continue
			}
			production := native.Score(ctx, score.Candidate.Channel)
			debug, _ := native.ScoreWithDebug(ctx, score.Candidate.Channel)
			require.Equal(t, production, debug)
			total += production
		}
		require.InDelta(t, total, score.Score, 1e-10)
		require.InDelta(t, total+.5, score.ScoreMax, 1e-10)
		if score.Candidate.Channel.ID <= 2 {
			require.Equal(t, routingRankRange{1, 2, "within"}, ranges[i], "adjacent weights overlap at one occupied slot")
		} else if score.Candidate.Channel.ID <= 4 {
			require.Equal(t, routingRankRange{3, 4, "within"}, ranges[i], "same weight has no stored configuration order")
		} else {
			require.Equal(t, "hard-unavailable", score.Health)
			require.Equal(t, routingRankRange{5, 5, "outside"}, ranges[i])
		}
	}
	require.Equal(t, beforeTracker, tracker.snapshot())
	require.Equal(t, beforeLimiters, manager.Snapshot(), "preview must not reserve a slot")
	// Random draws may reorder only the reported overlapping intervals. Both
	// native production and debug paths must stay inside those same intervals.
	for _, debug := range []bool{false, true} {
		for range 8 {
			var actual []*ChannelModelsCandidate
			if debug {
				actual = lb.sortWithDebug(ctx, candidates, "synthetic-group", len(candidates), false)
			} else {
				actual = lb.sortProduction(ctx, candidates, len(candidates), false)
			}
			for rank, candidate := range actual {
				for i, score := range explained {
					if score.Candidate == candidate {
						require.GreaterOrEqual(t, rank+1, ranges[i].Min)
						require.LessOrEqual(t, rank+1, ranges[i].Max)
					}
				}
			}
		}
	}
}

type failoverBurstEvidence struct {
	Preferred []int `json:"preferred"`
	Sent map[int]int `json:"sent"`
	Peak map[int]int `json:"physical_peak"`
	PeakTotal int `json:"physical_peak_total"`
	Queued map[int]int `json:"queued_before_release,omitempty"`
}

// runFailoverBurstSenders passes real selections through the real per-attempt
// limiter middleware before HTTP sends to a loopback server. The server holds
// responses open until the caller has observed overlap; neither ranks nor
// selection counters are reported as executions. There is no routing lock.
func runFailoverBurstSenders(t *testing.T, candidates []*ChannelModelsCandidate, manager *ChannelLimiterManager, lb *LoadBalancer, barrier bool) failoverBurstEvidence {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	hold := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(hold) }) }
	defer release()
	admitted := make(chan int, 20)
	var mu sync.Mutex
	active, sent, peak := map[int]int{}, map[int]int{}, map[int]int{}
	activeTotal, peakTotal := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.Header.Get("X-Synthetic-Channel"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		active[id]++
		sent[id]++
		activeTotal++
		peak[id] = max(peak[id], active[id])
		peakTotal = max(peakTotal, activeTotal)
		mu.Unlock()
		admitted <- id
		select {
		case <-hold:
		case <-r.Context().Done():
		}
		mu.Lock()
		active[id]--
		activeTotal--
		mu.Unlock()
		_, _ = w.Write([]byte("synthetic-completion"))
	}))
	defer func() {
		release()
		cancel()
		server.Close()
	}()
	client := server.Client()
	selected, done := make(chan int, 20), make(chan error, 20)
	selectionGate := make(chan struct{})
	var gateOnce sync.Once
	openGate := func() { gateOnce.Do(func() { close(selectionGate) }) }
	defer openGate()
	start := func() {
		go func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Error(ctx, "synthetic failover sender panic", log.Any("panic", recovered))
					done <- fmt.Errorf("synthetic sender panic: %v", recovered)
				}
			}()
			selector := WithLoadBalancedSelector(&staticChannelSelector{candidates: candidates}, lb, lb.systemService)
			preferred, err := selector.Select(ctx, &llm.Request{Model: "synthetic-group"})
			if err != nil || len(preferred) == 0 {
				done <- fmt.Errorf("select: %v", err)
				return
			}
			channel := preferred[0].Channel
			selected <- channel.ID
			select {
			case <-selectionGate:
			case <-ctx.Done():
				done <- ctx.Err()
				return
			}
			middleware := withChannelLimiter(newTestOutbound(channel), manager, nil).(*channelLimiterMiddleware)
			if _, err := middleware.OnOutboundRawRequest(ctx, &httpclient.Request{}); err != nil {
				done <- err
				return
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, nil)
			if err != nil {
				middleware.OnOutboundRawError(ctx, err)
				done <- err
				return
			}
			request.Header.Set("X-Synthetic-Channel", strconv.Itoa(channel.ID))
			response, err := client.Do(request)
			if err != nil {
				middleware.OnOutboundRawError(ctx, err)
				done <- err
				return
			}
			_, err = io.Copy(io.Discard, response.Body)
			closeErr := response.Body.Close()
			if err == nil {
				err = closeErr
			}
			if err != nil {
				middleware.OnOutboundRawError(ctx, err)
			} else {
				_, err = middleware.OnOutboundLlmResponse(ctx, &llm.Response{})
			}
			done <- err
		}()
	}
	evidence := failoverBurstEvidence{Queued: map[int]int{}}
	if barrier {
		// All 20 choose before *any* admission. This deliberately exposes the
		// real selection/admission gap instead of hiding it with a reservation.
		for range 20 {
			start()
		}
		for range 20 {
			select {
			case id := <-selected:
				evidence.Preferred = append(evidence.Preferred, id)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		openGate()
		require.Eventually(t, func() bool {
			inFlight, waiting, ok := manager.Stats(evidence.Preferred[0])
			return ok && inFlight == 3 && waiting == 17
		}, time.Second, time.Millisecond)
		for range 3 {
			select {
			case <-admitted:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		_, waiting, _ := manager.Stats(evidence.Preferred[0])
		evidence.Queued[evidence.Preferred[0]] = waiting
	} else {
		openGate()
		// Arrivals occur during the existing requests' service time. Waiting
		// for a real HTTP admission establishes visible occupancy, not a lock
		// around concurrent production selection or a fabricated reservation.
		for range 20 {
			start()
			select {
			case id := <-selected:
				evidence.Preferred = append(evidence.Preferred, id)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case <-admitted:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		mu.Lock()
		overlapped := activeTotal
		mu.Unlock()
		require.Equal(t, 20, overlapped, "all 20 real loopback senders overlap before response release")
	}
	release()
	for range 20 {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	mu.Lock()
	evidence.Sent, evidence.Peak, evidence.PeakTotal = maps.Clone(sent), maps.Clone(peak), peakTotal
	mu.Unlock()
	for _, candidate := range candidates {
		if capacity := extractLimiterConfig(candidate.Channel).capacity; capacity > 0 {
			require.LessOrEqual(t, evidence.Peak[candidate.Channel.ID], capacity, "physical sender cap")
		}
		require.Zero(t, manager.ActiveAttempts(candidate.Channel.ID), "every admitted attempt released")
	}
	encoded, err := json.Marshal(evidence)
	require.NoError(t, err)
	t.Log(string(encoded))
	return evidence
}

func TestFailoverBurstTwentyOverlappingDevelopmentShape(t *testing.T) {
	candidates := failoverBurstCandidates(failoverBurstDevelopmentShape)
	manager := NewChannelLimiterManager()
	lb := failoverBurstBalancer(manager, NewChannelRequestTracker(), &biz.GroupFailoverHealth{})
	evidence := runFailoverBurstSenders(t, candidates, manager, lb, false)
	require.Equal(t, 20, evidence.PeakTotal)
	require.Len(t, evidence.Sent, 7, "20 requests share the seven 100-weight front channels, not one per station")
	for _, id := range evidence.Preferred {
		require.LessOrEqual(t, id, 7, "old 0-100 headroom sent work to 90/85 while front capacity remained")
	}
	for _, snapshot := range manager.Snapshot() {
		require.Zero(t, snapshot.InFlight)
		require.Zero(t, snapshot.Waiting)
	}
}

func TestFailoverBurstTwentyOverlappingNearbyWeights(t *testing.T) {
	shape := append([][2]int{{100, 5}, {99, 5}, {98, 5}, {97, 5}}, failoverBurstDevelopmentShape[7:]...)
	candidates := failoverBurstCandidates(shape)
	manager := NewChannelLimiterManager()
	evidence := runFailoverBurstSenders(t, candidates, manager, failoverBurstBalancer(manager, NewChannelRequestTracker(), nil), false)
	require.Equal(t, map[int]int{1: 5, 2: 5, 3: 5, 4: 5}, evidence.Sent)
	firstUsed := 0
	for _, id := range evidence.Preferred {
		if id == 1 {
			firstUsed++
		} else {
			require.Less(t, firstUsed, 5, "nearby preference is used before the highest channel fills")
			break
		}
	}
}

func TestFailoverBurstTwentyBarrierShowsSelectionAdmissionBoundary(t *testing.T) {
	shape := append([][2]int{{100, 3}, {98, 5}}, failoverBurstDevelopmentShape[7:]...)
	candidates := failoverBurstCandidates(shape)
	manager := NewChannelLimiterManager()
	evidence := runFailoverBurstSenders(t, candidates, manager, failoverBurstBalancer(manager, NewChannelRequestTracker(), nil), true)
	require.Equal(t, map[int]int{1: 20}, evidence.Sent, "same free snapshot can choose the same channel 20 times")
	require.Equal(t, map[int]int{1: 3}, evidence.Peak)
	require.Equal(t, map[int]int{1: 17}, evidence.Queued)
	require.Equal(t, 3, evidence.PeakTotal, "ranking is not an atomic slot or execution promise")
	inFlight, waiting, _ := manager.Stats(1)
	require.Zero(t, inFlight)
	require.Zero(t, waiting)
}

func TestFailoverBurstTwentyFullOrDamagedFrontFallsBack(t *testing.T) {
	for _, mode := range []string{"full", "damaged"} {
		t.Run(mode, func(t *testing.T) {
			candidates := failoverBurstCandidates(failoverBurstDevelopmentShape)
			manager, health := NewChannelLimiterManager(), &biz.GroupFailoverHealth{}
			var occupied []*ChannelLimiter
			for _, candidate := range candidates[:7] {
				if mode == "damaged" {
					// Sustained failure, not one transient event: all seven
					// front routes have failed in four independent rounds.
					for range 4 {
						health.Observe("synthetic-group", candidate.Channel.ID, "synthetic-model", false, time.Now())
					}
					continue
				}
				limiter := manager.GetOrCreate(candidate.Channel)
				for range extractLimiterConfig(candidate.Channel).capacity {
					require.NoError(t, limiter.Acquire(t.Context()))
					occupied = append(occupied, limiter)
				}
			}
			t.Cleanup(func() {
				for _, limiter := range occupied {
					limiter.Release()
				}
			})
			evidence := runFailoverBurstSenders(t, candidates, manager, failoverBurstBalancer(manager, NewChannelRequestTracker(), health), false)
			require.Equal(t, 5, evidence.Sent[8])
			require.Equal(t, 5, evidence.Sent[9])
			for _, id := range evidence.Preferred {
				require.GreaterOrEqual(t, id, 8, "full or damaged 100-weight front yields")
				require.LessOrEqual(t, id, 14, "the next 90/85/83 front shares before the clearly lower tail")
			}
		})
	}
}

func TestFailoverBurstTwentyUnlimitedHasNoInventedSafetyCap(t *testing.T) {
	shape := append([][2]int{{100, 0}}, failoverBurstDevelopmentShape[7:]...)
	candidates := failoverBurstCandidates(shape)
	manager := NewChannelLimiterManager()
	evidence := runFailoverBurstSenders(t, candidates, manager, failoverBurstBalancer(manager, NewChannelRequestTracker(), nil), false)
	require.Equal(t, map[int]int{1: 20}, evidence.Sent)
	require.Equal(t, map[int]int{1: 20}, evidence.Peak, "unset MaxConcurrent has no hard safety cap; weights cannot invent one")
	_, _, exists := manager.Stats(1)
	require.False(t, exists)
}
