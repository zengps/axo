package biz

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestModelCircuitBreakerSnapshots_NoCreationTTLWriteOrProbe(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	breaker := NewModelCircuitBreaker()
	missing := CircuitBreakerOrderKey{ChannelID: 90, ModelID: "missing"}
	stale := breaker.getStats(1, "stale")
	stale.State = StateOpen
	stale.ConsecutiveFailures = 8
	stale.LastFailureAt = now.Add(-2 * breaker.GetPolicy(ctx).FailureStatsTTL)
	stale.NextProbeAt = now.Add(time.Minute)
	atomic.StoreInt32(&stale.probingInProgress, 1)
	live := breaker.getStats(2, "live")
	live.State = StateOpen
	live.ConsecutiveFailures = 5
	live.LastFailureAt = now.Add(-time.Minute)
	live.NextProbeAt = now.Add(-time.Second)
	keys := []CircuitBreakerOrderKey{missing, {ChannelID: 1, ModelID: "stale"}, {ChannelID: 2, ModelID: "live"}}
	snapshots, policy := breaker.ModelCircuitBreakerStatsSnapshotsAt(ctx, keys, now)
	require.Nil(t, snapshots[missing])
	_, exists := breaker.modelStats.Load(breaker.ChannelModelKey(missing.ChannelID, missing.ModelID))
	require.False(t, exists, "snapshot must not create breaker stats")
	recovered := snapshots[keys[1]]
	require.True(t, recovered.TTLRecovered)
	require.Equal(t, StateClosed, recovered.State)
	require.Equal(t, StateOpen, stale.State)
	require.Equal(t, 8, stale.ConsecutiveFailures)
	require.Equal(t, int32(1), atomic.LoadInt32(&stale.probingInProgress))
	require.Equal(t, now.Add(time.Minute), stale.NextProbeAt)
	require.NotSame(t, breaker.GetPolicy(ctx), policy)
	policy.HalfOpenWeight = .19
	require.NotEqual(t, policy.HalfOpenWeight, breaker.GetPolicy(ctx).HalfOpenWeight)
	probe := snapshots[keys[2]]
	require.Equal(t, .19, CircuitBreakerSnapshotEffectiveWeight(probe, policy, now, 1))
	require.Equal(t, int32(0), atomic.LoadInt32(&live.probingInProgress), "weight inspection cannot claim a probe")
	probe.ProbeInProgress = true
	require.Zero(t, CircuitBreakerSnapshotEffectiveWeight(probe, policy, now, 1))
	require.Equal(t, int32(0), atomic.LoadInt32(&live.probingInProgress), "snapshot changes must remain isolated")
}

func TestModelCircuitBreakerSnapshots_NativeWeightParityAndBoundary(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	breaker := NewModelCircuitBreaker()
	states := []struct {
		model string
		state CircuitBreakerState
		probeAt time.Time
		probing bool
	}{
		{"closed", StateClosed, time.Time{}, false},
		{"half", StateHalfOpen, time.Time{}, false},
		{"open-not-due", StateOpen, now.Add(time.Hour), false},
		{"open-due", StateOpen, now.Add(-time.Hour), false},
		{"open-probing", StateOpen, now.Add(-time.Hour), true},
	}
	for _, state := range states {
		stats := breaker.getStats(1, state.model)
		stats.State, stats.NextProbeAt = state.state, state.probeAt
		stats.ConsecutiveFailures, stats.LastFailureAt = 5, now
		if state.probing {
			atomic.StoreInt32(&stats.probingInProgress, 1)
		}
		key := CircuitBreakerOrderKey{ChannelID: 1, ModelID: state.model}
		snapshots, policy := breaker.ModelCircuitBreakerStatsSnapshotsAt(ctx, []CircuitBreakerOrderKey{key}, now)
		require.Equal(t, breaker.GetEffectiveWeight(ctx, 1, state.model, 2.5), CircuitBreakerSnapshotEffectiveWeight(snapshots[key], policy, now, 2.5), state.model)
	}
	policy := *breaker.GetPolicy(ctx)
	boundary := &CircuitBreakerSnapshot{State: StateOpen, NextProbeAt: now}
	require.Zero(t, CircuitBreakerSnapshotEffectiveWeight(boundary, &policy, now, 1), "probe window uses strict After")
	require.Equal(t, policy.HalfOpenWeight, CircuitBreakerSnapshotEffectiveWeight(boundary, &policy, now.Add(time.Nanosecond), 1))
}

func TestChannelMetricsSnapshots_PreserveMissingAndDeepCopy(t *testing.T) {
	now := time.Now()
	svc := &ChannelService{channelPerfMetrics: map[int]*channelMetrics{1: newChannelMetrics(1)}}
	svc.channelPerfMetrics[1].aggregatedMetrics.LastSelectedAt = &now
	snapshots := svc.ChannelMetricsSnapshots([]int{1, 2})
	require.NotNil(t, snapshots[1])
	require.Nil(t, snapshots[2])
	require.Len(t, svc.channelPerfMetrics, 1, "snapshot cannot create missing metrics")
	*snapshots[1].LastSelectedAt = now.Add(time.Hour)
	require.Equal(t, now, *svc.channelPerfMetrics[1].aggregatedMetrics.LastSelectedAt)
	liveMissing, err := svc.GetChannelMetrics(context.Background(), 2)
	require.NoError(t, err)
	require.NotNil(t, liveMissing, "production getter must retain zero-history semantics")
	require.Equal(t, int64(0), liveMissing.RequestCount)
	require.Len(t, svc.channelPerfMetrics, 1)
}

func TestChannelMetricsSnapshots_PerformanceTimestampOwnership(t *testing.T) {
	now := time.Now()
	svc := &ChannelService{channelPerfMetrics: make(map[int]*channelMetrics)}
	perf := &PerformanceRecord{ChannelID: 1, StartTime: now.Add(-time.Second), EndTime: now, Success: true}
	svc.recordPerformanceMetrics(perf)
	perf.EndTime = now.Add(time.Hour)
	snapshot := svc.ChannelMetricsSnapshots([]int{1})[1]
	require.Equal(t, now, *snapshot.LastSelectedAt, "stored aggregate must not alias the mutable performance record")
	perf.Success = false
	svc.recordPerformanceMetrics(perf)
	failureAt := perf.EndTime
	perf.EndTime = now.Add(2 * time.Hour)
	snapshot = svc.ChannelMetricsSnapshots([]int{1})[1]
	require.Equal(t, failureAt, *snapshot.LastFailureAt)
}
