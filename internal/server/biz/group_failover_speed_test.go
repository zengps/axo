package biz

import (
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// These tests pass completion times explicitly. No sleeps, provider calls or
// routing/monitor side effects are needed to advance the evidence clock.
func observeShortReply(h *GroupFailoverHealth, elapsed time.Duration, at time.Time) int {
	h.ObserveSpeed("any", 1, "actual", elapsed, 1024, 128, at)
	return h.SpeedPenalty("any", 1, "actual", at)
}

func TestGroupFailoverSpeedWorkAndThresholds(t *testing.T) {
	start := time.Unix(1800000000, 0)
	for _, tc := range []struct {
		name          string
		elapsed       time.Duration
		input, output int64
		want          int
	}{
		{"one minute is acceptable", time.Minute, 4096, 256, 3},
		{"just above one minute is neutral", time.Minute + time.Nanosecond, 4096, 256, 6},
		{"just below ninety seconds is neutral", 90*time.Second - time.Nanosecond, 32, 1, 6},
		{"ninety second short reply", 90 * time.Second, 32, 1, 7},
		{"two minute short tool result", 120 * time.Second, 1024, 128, 7},
		{"150 second short reply", 150 * time.Second, 4096, 256, 8},
		{"three minute short reply", 180 * time.Second, 4096, 256, 9},
		{"three minutes but 1000 output", 180 * time.Second, 1024, 1000, 6},
		{"300s with 2000 total output including reasoning", 300 * time.Second, 1024, 2000, 6},
		{"300s with 3000 total output", 300 * time.Second, 1024, 3000, 3},
		{"400s still slow after credit for 2000 total output", 400 * time.Second, 1024, 2000, 9},
		{"long prompt", 180 * time.Second, 4096 + 120*256, 128, 3},
		{"credit both prompt and generation", 230 * time.Second, 4096 + 90*256, 256 + 80*8, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h GroupFailoverHealth
			for i := range 3 {
				observeShortReply(&h, 180*time.Second, start.Add(time.Duration(i)*time.Second))
			}
			at := start.Add(time.Minute)
			require.Equal(t, 6, h.SpeedPenalty("any", 1, "actual", at))
			h.ObserveSpeed("any", 1, "actual", tc.elapsed, tc.input, tc.output, at)
			require.Equal(t, tc.want, h.SpeedPenalty("any", 1, "actual", at))
		})
	}
}

func TestGroupFailoverSpeedGradualAndIdleRecovery(t *testing.T) {
	var h GroupFailoverHealth
	start := time.Unix(1800000000, 0)
	var last time.Time
	for i, want := range []int{0, 3, 6, 9, 12, 12} {
		last = start.Add(time.Duration(i) * time.Second)
		require.Equal(t, want, observeShortReply(&h, 3*time.Minute, last))
	}
	penaltyAfter := func(gap time.Duration) int { return h.SpeedPenalty("any", 1, "actual", last.Add(gap)) }
	require.Zero(t, penaltyAfter(time.Hour), "an idle route cannot remain buried")
	require.Equal(t, 12, penaltyAfter(10*time.Minute-time.Nanosecond), "a future preview must not mutate the route")
	require.Equal(t, 10, penaltyAfter(10*time.Minute))
	require.Equal(t, 2, penaltyAfter(60*time.Minute-time.Nanosecond))

	// No intervening slow evidence. One new slow completion must neither
	// revive the old confirmation nor postpone the next natural repayment.
	require.Equal(t, 10, observeShortReply(&h, 3*time.Minute, last.Add(19*time.Minute)))
	require.Equal(t, 8, penaltyAfter(20*time.Minute))
	// A neutral late completion retains a watermark but cannot refresh the score.
	require.Equal(t, 2, observeShortReply(&h, 75*time.Second, last.Add(59*time.Minute)))
	require.Zero(t, observeShortReply(&h, 3*time.Minute, last.Add(time.Hour)))
	require.Equal(t, 3, observeShortReply(&h, 3*time.Minute, last.Add(time.Hour+time.Second)))
}

func TestGroupFailoverSpeedConfirmationWindowAndQuickRecovery(t *testing.T) {
	var h GroupFailoverHealth
	at := time.Unix(1800000000, 0)
	require.Zero(t, observeShortReply(&h, 5*time.Minute, at), "one unusually heavy attempt is not a trend")
	require.Zero(t, observeShortReply(&h, 75*time.Second, at.Add(9*time.Minute)))
	at = at.Add(10 * time.Minute)
	require.Zero(t, observeShortReply(&h, 3*time.Minute, at), "neutral use cannot keep an old slow confirmation alive")
	at = at.Add(10*time.Minute - time.Nanosecond)
	require.Equal(t, 1, observeShortReply(&h, 90*time.Second, at), "a second recent mild sample costs only one point")
	for _, want := range []int{4, 7, 10, 12} {
		at = at.Add(time.Second)
		require.Equal(t, want, observeShortReply(&h, 3*time.Minute, at))
	}
	lastSlow := at
	at = at.Add(9 * time.Minute)
	require.Equal(t, 9, observeShortReply(&h, 45*time.Second, at))
	at = lastSlow.Add(10 * time.Minute)
	require.Equal(t, 7, h.SpeedPenalty("any", 1, "actual", at), "quick success must not reset the idle clock")
	for _, want := range []int{4, 1, 0} {
		require.Equal(t, want, observeShortReply(&h, time.Minute, at))
		at = at.Add(time.Second)
	}
	require.Zero(t, observeShortReply(&h, 3*time.Minute, at), "fast recovery cleared the slow confirmation")
}

func TestGroupFailoverSpeedInvalidEvidence(t *testing.T) {
	at := time.Unix(1800000000, 0)
	var empty GroupFailoverHealth
	var nilHealth *GroupFailoverHealth
	nilHealth.ObserveSpeed("any", 1, "actual", time.Second, 1, 1, at)
	require.Zero(t, nilHealth.SpeedPenalty("any", 1, "actual", at))
	for id := 1; id < 100; id++ {
		require.Zero(t, empty.SpeedPenalty("any", id, "actual", at))
	}
	require.Nil(t, empty.speed.routes, "preview should not allocate a sample cache")

	for _, tc := range []struct {
		name          string
		group, actual string
		id            int
		elapsed       time.Duration
		input, output int64
		at            time.Time
	}{
		{"group missing", "", "actual", 1, time.Minute, 100, 1, at},
		{"model blank", "any", " \t", 1, time.Minute, 100, 1, at},
		{"channel missing", "any", "actual", 0, time.Minute, 100, 1, at},
		{"clock missing", "any", "actual", 1, time.Minute, 100, 1, time.Time{}},
		{"duration missing", "any", "actual", 1, 0, 100, 1, at},
		{"negative duration", "any", "actual", 1, -time.Second, 100, 1, at},
		{"implausible duration", "any", "actual", 1, time.Hour + time.Nanosecond, 100, 1, at},
		{"missing input", "any", "actual", 1, 3 * time.Minute, 0, 128, at},
		{"negative input", "any", "actual", 1, time.Minute, -1, 128, at},
		{"missing output", "any", "actual", 1, 3 * time.Minute, 100, 0, at},
		{"negative output", "any", "actual", 1, time.Minute, 100, -1, at},
		{"implausible input", "any", "actual", 1, time.Minute, 4<<20 + 1, 128, at},
		{"implausible output", "any", "actual", 1, time.Minute, 100, 256<<10 + 1, at},
		{"overflowing counters", "any", "actual", 1, time.Minute, math.MaxInt64, math.MaxInt64, at},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apply := func(h *GroupFailoverHealth) {
				h.ObserveSpeed(tc.group, tc.id, tc.actual, tc.elapsed, tc.input, tc.output, tc.at)
			}
			var h GroupFailoverHealth
			apply(&h)
			require.Empty(t, h.speed.routes, "insufficient evidence cannot create a route")
			observeShortReply(&h, 3*time.Minute, at.Add(-2*time.Second))
			require.Equal(t, 3, observeShortReply(&h, 3*time.Minute, at.Add(-time.Second)))
			apply(&h)
			require.Equal(t, 3, h.SpeedPenalty("any", 1, "actual", at), "not even a fast recovery")
			require.Equal(t, 6, observeShortReply(&h, 3*time.Minute, at), "invalid data cannot consume this timestamp")
		})
	}
}

func TestGroupFailoverSpeedCompletionOrdering(t *testing.T) {
	var h GroupFailoverHealth
	at := time.Unix(1800000000, 0)
	require.Zero(t, observeShortReply(&h, 3*time.Minute, at))
	require.Zero(t, observeShortReply(&h, 3*time.Minute, at))
	require.Zero(t, observeShortReply(&h, 3*time.Minute, at.Add(-time.Second)))
	at = at.Add(time.Second)
	require.Equal(t, 3, observeShortReply(&h, 3*time.Minute, at))
	require.Equal(t, 3, observeShortReply(&h, time.Second, at), "same completion cannot both hurt and heal")
	at = at.Add(10 * time.Minute)
	require.Equal(t, 1, observeShortReply(&h, 75*time.Second, at))
	require.Equal(t, 1, observeShortReply(&h, time.Second, at.Add(-5*time.Minute)), "rollback cannot undo observed aging")
	at = at.Add(time.Second)
	require.Zero(t, observeShortReply(&h, time.Second, at))
	// Replaying old calls after full recovery must not start a new slow streak.
	require.Zero(t, observeShortReply(&h, 3*time.Minute, at.Add(-2*time.Second)))
	require.Zero(t, observeShortReply(&h, 3*time.Minute, at.Add(-time.Second)))
	require.Zero(t, observeShortReply(&h, 3*time.Minute, at.Add(time.Second)))
}

func TestGroupFailoverSpeedIsolationAndAvailabilityDebt(t *testing.T) {
	var h, separateInstance GroupFailoverHealth
	at := time.Unix(1800000000, 0)
	h.Observe("any", 1, "actual", false, at)
	for i := range 3 {
		observeShortReply(&h, 3*time.Minute, at.Add(time.Duration(i)*time.Second))
	}
	at = at.Add(time.Minute)
	require.Equal(t, 2, h.Debt("any", 1, "actual", at), "success timing does not pay availability debt")
	require.Equal(t, 6, h.SpeedPenalty("any", 1, "actual", at))
	for _, k := range []groupRouteKey{{"other", "actual", 1}, {"any", "another", 1}, {"any", "actual", 2}} {
		require.Zero(t, h.SpeedPenalty(k.inbound, k.channelID, k.actual, at))
		h.ObserveSpeed(k.inbound, k.channelID, k.actual, time.Second, 100, 1, at)
	}
	require.Zero(t, separateInstance.SpeedPenalty("any", 1, "actual", at))
	h.ConfirmCheck(t.Context(), ChannelCheck{Project: 1, Channel: 1, Model: "actual", ID: "monitor:1"}, at, at)
	require.Equal(t, 1, h.Debt("any", 1, "actual", at))
	h.Observe("any", 1, "actual", true, at)
	require.Zero(t, h.Debt("any", 1, "actual", at))
	require.Equal(t, 6, h.SpeedPenalty("any", 1, "actual", at), "neither a probe nor success without timing proves recovery")
}

func TestGroupFailoverSpeedBoundedCache(t *testing.T) {
	var h GroupFailoverHealth
	at := time.Unix(1800000000, 0)
	observe := func(id int, when time.Time) { h.ObserveSpeed("any", id, "actual", 3*time.Minute, 100, 1, when) }
	for id := 1; id <= maxGroupSpeedKeys; id++ {
		observe(id, at)
	}
	overflow := maxGroupSpeedKeys + 1
	for i := 1; i <= 2; i++ {
		when := at.Add(time.Duration(i) * time.Second)
		observe(1, when)
		observe(overflow, when)
	}
	require.Len(t, h.speed.routes, maxGroupSpeedKeys)
	require.Equal(t, 6, h.SpeedPenalty("any", 1, "actual", at.Add(time.Minute)), "an admitted key still gets new evidence")
	require.Zero(t, h.SpeedPenalty("any", overflow, "actual", at.Add(time.Minute)), "at capacity new keys stay neutral")
	h.Observe("any", overflow, "actual", false, at)
	require.Equal(t, 2, h.Debt("any", overflow, "actual", at), "the two stores have separate capacity")

	resume := at.Add(11 * time.Minute)
	observe(overflow, resume)
	observe(overflow, resume.Add(time.Second))
	require.Equal(t, 3, h.SpeedPenalty("any", overflow, "actual", resume.Add(time.Second)))
	require.Equal(t, 4, h.SpeedPenalty("any", 1, "actual", resume))
	require.Len(t, h.speed.routes, 2, "cold confirmations release capacity, not the still-impaired route")
	observe(2, at)
	observe(2, at.Add(time.Second))
	require.Zero(t, h.SpeedPenalty("any", 2, "actual", resume), "swept stale completions must not rebuild an old deduction")
}

func TestGroupFailoverSpeedConcurrentDuplicateDelivery(t *testing.T) {
	var h GroupFailoverHealth
	base := time.Unix(1800000000, 0)
	for i, want := range []int{0, 3, 6, 9, 12, 12} {
		at := base.Add(time.Duration(i) * time.Second)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 16 {
			wg.Go(func() {
				<-start
				observeShortReply(&h, 3*time.Minute, at)
				h.SpeedPenalty("any", 1, "actual", at.Add(time.Hour))
			})
		}
		close(start)
		wg.Wait()
		require.Equal(t, want, h.SpeedPenalty("any", 1, "actual", at))
	}
}
