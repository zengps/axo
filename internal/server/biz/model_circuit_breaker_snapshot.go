package biz

import (
	"context"
	"sync/atomic"
	"time"
)

// CircuitBreakerSnapshot is an immutable, read-only copy of one
// channel+model circuit breaker entry. It never shares pointers or locks with
// the live breaker, so evaluating a snapshot cannot create, restore, or mutate
// circuit breaker state.
type CircuitBreakerSnapshot struct {
	ChannelID           int
	ModelID             string
	State               CircuitBreakerState
	ConsecutiveFailures int
	LastFailureAt       time.Time
	LastSuccessAt       time.Time
	NextProbeAt         time.Time
	ProbeInProgress     bool
	// TTLRecovered reports whether the snapshot reflects an expired
	// FailureStatsTTL lazy recovery (the live entry would be closed on read).
	TTLRecovered bool
}

// CircuitBreakerOrderKey addresses one circuit breaker entry for enumeration.
type CircuitBreakerOrderKey struct {
	ChannelID int
	ModelID   string
}

// ModelCircuitBreakerStatsSnapshotsAt captures the live policy once and copies
// only existing entries. It performs no TTL recovery writes or probe accounting.
func (m *ModelCircuitBreaker) ModelCircuitBreakerStatsSnapshotsAt(ctx context.Context, keys []CircuitBreakerOrderKey, now time.Time) (map[CircuitBreakerOrderKey]*CircuitBreakerSnapshot, *ModelCircuitBreakerPolicy) {
	policy := *m.GetPolicy(ctx)
	snapshots := make(map[CircuitBreakerOrderKey]*CircuitBreakerSnapshot, len(keys))
	for _, key := range keys {
		if _, copied := snapshots[key]; copied {
			continue
		}
		stats, exists := m.modelStats.Load(m.ChannelModelKey(key.ChannelID, key.ModelID))
		if exists {
			snapshots[key] = m.snapshotStats(stats, now, &policy)
		} else {
			snapshots[key] = nil
		}
	}
	return snapshots, &policy
}

func (m *ModelCircuitBreaker) snapshotStats(stats *ModelCircuitBreakerStats, now time.Time, policy *ModelCircuitBreakerPolicy) *CircuitBreakerSnapshot {
	stats.RLock()
	defer stats.RUnlock()

	snapshot := &CircuitBreakerSnapshot{
		ChannelID:           stats.ChannelID,
		ModelID:             stats.ModelID,
		State:               stats.State,
		ConsecutiveFailures: stats.ConsecutiveFailures,
		LastFailureAt:       stats.LastFailureAt,
		LastSuccessAt:       stats.LastSuccessAt,
		NextProbeAt:         stats.NextProbeAt,
		ProbeInProgress:     atomic.LoadInt32(&stats.probingInProgress) != 0,
	}

	if circuitBreakerStatsExpired(snapshot, policy, now) {
		snapshot.TTLRecovered = true
		snapshot.State = StateClosed
		snapshot.ConsecutiveFailures = 0
		snapshot.NextProbeAt = time.Time{}
		snapshot.ProbeInProgress = false
	}

	return snapshot
}

// circuitBreakerStatsExpired reports whether the failure stats are older than
// the policy TTL, which the live breaker treats as auto-recovery.
func circuitBreakerStatsExpired(snapshot *CircuitBreakerSnapshot, policy *ModelCircuitBreakerPolicy, now time.Time) bool {
	if snapshot == nil || policy == nil {
		return false
	}

	return circuitBreakerFailureStatsExpired(snapshot.State, snapshot.ConsecutiveFailures, snapshot.LastFailureAt, policy, now)
}

func circuitBreakerFailureStatsExpired(state CircuitBreakerState, consecutiveFailures int, lastFailureAt time.Time, policy *ModelCircuitBreakerPolicy, now time.Time) bool {
	return state != StateClosed && consecutiveFailures > 0 && !lastFailureAt.IsZero() && now.Sub(lastFailureAt) > policy.FailureStatsTTL
}

// CircuitBreakerSnapshotEffectiveWeight computes the effective weight a
// snapshot would produce, given the probe window state at now. It is the pure
// counterpart of ModelCircuitBreaker.GetEffectiveWeight and performs no I/O,
// no lazy recovery, and no probe accounting.
func CircuitBreakerSnapshotEffectiveWeight(snapshot *CircuitBreakerSnapshot, policy *ModelCircuitBreakerPolicy, now time.Time, baseWeight float64) float64 {
	if snapshot == nil {
		return baseWeight
	}

	if policy == nil {
		policy = DefaultModelCircuitBreakerPolicy()
	}

	state := snapshot.State
	if circuitBreakerStatsExpired(snapshot, policy, now) {
		state = StateClosed
	}

	return circuitBreakerEffectiveWeight(state, snapshot.NextProbeAt, snapshot.ProbeInProgress, policy, now, baseWeight)
}

func circuitBreakerEffectiveWeight(state CircuitBreakerState, nextProbeAt time.Time, probeInProgress bool, policy *ModelCircuitBreakerPolicy, now time.Time, baseWeight float64) float64 {
	switch state {
	case StateClosed:
		return baseWeight
	case StateHalfOpen:
		return baseWeight * policy.HalfOpenWeight
	case StateOpen:
		// Lazy probe window: a single request may pass once NextProbeAt has
		// passed and no probe is already in progress.
		if now.After(nextProbeAt) && !probeInProgress {
			return baseWeight * policy.HalfOpenWeight
		}

		return 0.0
	default:
		return baseWeight
	}
}

// CircuitBreakerSnapshotHealth classifies a snapshot for reporting:
// "healthy", "unhealthy", or "hard-unavailable".
func CircuitBreakerSnapshotHealth(snapshot *CircuitBreakerSnapshot, policy *ModelCircuitBreakerPolicy, now time.Time) string {
	if snapshot == nil {
		return "healthy"
	}

	if policy == nil {
		policy = DefaultModelCircuitBreakerPolicy()
	}

	state := snapshot.State
	if circuitBreakerStatsExpired(snapshot, policy, now) {
		state = StateClosed
	}

	switch state {
	case StateOpen:
		if now.After(snapshot.NextProbeAt) && !snapshot.ProbeInProgress {
			return "unhealthy"
		}

		return "hard-unavailable"
	case StateHalfOpen:
		return "unhealthy"
	default:
		return "healthy"
	}
}

