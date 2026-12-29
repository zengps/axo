package biz

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGroupFailoverPeerRecoveryUsesFreshEvidencePerGroup(t *testing.T) {
	var h GroupFailoverHealth
	at := time.Unix(1800000000, 0)
	const model = "gpt-6.3-astra"
	for _, group := range []string{"any", "gpt", "ds"} {
		for range 2 {
			h.Observe(group, 61, model, false, at)
		}
	}
	h.Observe("any", 53, model, false, at)
	h.Observe("any", 61, "other", false, at)
	h.Observe("glm", 61, model, false, at.Add(2*time.Minute))
	now := at.Add(9 * time.Minute)
	h.RecoverAttempt("gpt", 61, model, at.Add(time.Minute), now)
	require.Equal(t, 2, h.Debt("gpt", 61, model, now))
	for _, group := range []string{"any", "ds"} {
		require.Equal(t, 3, h.Debt(group, 61, model, now))
		require.Equal(t, 2, h.Debt(group, 61, model, at.Add(10*time.Minute)), "keep partial aging interval")
	}
	require.Equal(t, 2, h.Debt("glm", 61, model, now), "newer failure in one group is protected")
	require.Equal(t, 2, h.Debt("any", 53, model, now))
	require.Equal(t, 2, h.Debt("any", 61, "other", now))
	h.Observe("new", 61, model, true, now)
	require.Equal(t, 2, h.Debt("any", 61, model, now))
	require.Equal(t, 1, h.Debt("glm", 61, model, now))
	require.Zero(t, h.Debt("new", 61, model, now))
	h.RecoverExchange("new", 61, model, now, now)
	require.Equal(t, 2, h.Debt("any", 61, model, now))
	h.ConfirmCheck(t.Context(), ChannelCheck{Project: 1, Channel: 61, Model: model, ID: "monitor:1"}, now, now)
	require.Equal(t, 1, h.Debt("any", 61, model, now))
	h.RecoverAttempt("gpt", 61, model, now, now)
	require.Zero(t, h.Debt("any", 61, model, now))
	h.Observe("any", 61, model, false, now)
	require.Equal(t, 2, h.Debt("any", 61, model, now), "no credit banked")
}

func TestGroupFailoverCheckEvidenceSurvivesRestartWithoutReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checks.json")
	at := time.Unix(1800000000, 0)
	check := ChannelCheck{Project: 7, Channel: 4, Model: "actual", ID: "execution:1"}
	var h GroupFailoverHealth
	require.NoError(t, h.OpenCheckHistory(path))
	h.Observe("any", 4, "actual", false, at)
	h.ConfirmCheck(t.Context(), check, at, at.Add(time.Second))
	h.ConfirmCheck(t.Context(), check, at, at.Add(2*time.Second))
	check.ID = "run:2"
	h.ConfirmCheck(t.Context(), check, at.Add(3*time.Second), at.Add(4*time.Second))
	require.Zero(t, h.Debt("any", 4, "actual", at.Add(5*time.Second)))
	var restarted GroupFailoverHealth
	restarted.Observe("any", 4, "actual", false, at)
	require.NoError(t, restarted.OpenCheckHistory(path))
	restarted.ConfirmCheck(t.Context(), check, at.Add(5*time.Second), at.Add(6*time.Second))
	require.Equal(t, 2, restarted.Debt("any", 4, "actual", at.Add(7*time.Second)), "the persisted execution ID must not pay off a new incident after restart")
	require.Empty(t, restarted.RecentChecks(8, at.Add(time.Minute)))
	require.Empty(t, restarted.RecentChecks(7, at))
	require.Equal(t, 2, restarted.RecentChecks(7, at.Add(time.Minute))[4]["actual"].Count)
	require.Equal(t, 1, restarted.RecentChecks(7, at.Add(24*time.Hour+3*time.Second))[4]["actual"].Count)
	require.InDelta(t, 1, restarted.RecentChecks(7, at.Add(time.Hour+2*time.Second))[4]["actual"].Weight, 0.0001)
	require.Empty(t, restarted.RecentChecks(7, at.Add(25*time.Hour)))
}

func TestGroupFailoverAliasCapAndExpiry(t *testing.T) {
	var h GroupFailoverHealth
	at := time.Unix(1800000000, 0)
	for i := range maxGroupDebts {
		h.Observe(strconv.Itoa(i), 1, "m", false, at)
	}
	h.Observe("overflow", 2, "m", false, at)
	require.Zero(t, h.Debt("overflow", 2, "m", at))
	h.Observe("0", 1, "m", false, at)
	require.Equal(t, 4, h.Debt("0", 1, "m", at), "an existing debt can still increase at capacity")
	h.RecoverAttempt("1", 1, "m", at, at)
	h.Observe("admitted", 2, "m", false, at)
	require.Equal(t, 2, h.Debt("admitted", 2, "m", at))
	// A paid-off route retains its ranking anchor until the natural window ends.
	later := at.Add(40 * time.Minute)
	h.Observe("new", 3, "m", false, later)
	require.Equal(t, 2, h.Debt("new", 3, "m", later))
	require.Equal(t, 1, h.entries)
	require.Len(t, h.routes, 1, "sweeping the last alias must release its index entry")
}

func TestGroupFailoverCopyIncidentGradualRecovery(t *testing.T) {
	// Four any failures on one channel, then successes through gpt and ds.
	// The independent time-based recovery clock must keep running.
	var h GroupFailoverHealth
	start := time.Date(2026, 12, 16, 10, 28, 0, 0, time.UTC)
	const model = "gpt-6.3-astra"
	for _, offset := range []time.Duration{34, 35, 38, 38} {
		h.Observe("any", 61, model, false, start.Add(offset*time.Second))
	}
	// The lower-weight route had only two failures. Its aging clock runs
	// independently; the other account's successes must not reset it.
	for _, offset := range []time.Duration{104, 112} {
		h.Observe("any", 85, model, false, start.Add(offset*time.Second))
	}
	now := start.Add(6*time.Minute + 2*time.Second)
	require.Equal(t, 8, h.Debt("any", 61, model, now))
	h.RecoverAttempt("gpt", 61, model, now.Add(-11*time.Second), now)
	require.Equal(t, 7, h.Debt("any", 61, model, now))
	require.Equal(t, 4, h.Debt("any", 85, model, now))
	now = start.Add(21*time.Minute + 56*time.Second)
	require.Equal(t, 5, h.Debt("any", 61, model, now))
	h.RecoverAttempt("ds", 61, model, now.Add(-12*time.Second), now)
	require.Equal(t, 4, h.Debt("any", 61, model, now))
	now = start.Add(28*time.Minute + 8*time.Second)
	h.RecoverAttempt("gpt", 61, model, now.Add(-52*time.Second), now)
	require.Equal(t, 3, h.Debt("any", 61, model, now))
	require.Equal(t, 2, h.Debt("any", 85, model, now))
	now = start.Add(30*time.Minute + 38*time.Second)
	first := h.DebtSnapshot("any", 61, model, now)
	second := h.DebtSnapshot("any", 85, model, now)
	require.Equal(t, 2, first.Debt)
	require.Equal(t, first.Debt, second.Debt)
	require.True(t, first.LastFailure.Before(second.LastFailure), "success must not move the older failure to the tail")
}

func TestGroupFailoverRecoveryFreshnessAndAging(t *testing.T) {
	var h GroupFailoverHealth
	t0 := time.Unix(1800000000, 0)
	for range 16 {
		h.Observe("any", 1, "model", false, t0)
	}
	debt := func(d time.Duration) int { return h.Debt("any", 1, "model", t0.Add(d)) }
	require.Equal(t, 8, debt(0))
	h.ConfirmCheck(t.Context(), ChannelCheck{Project: 1, Channel: 1, Model: "model", ID: "monitor:1"}, t0.Add(-time.Second), t0.Add(time.Minute))
	h.ConfirmCheck(t.Context(), ChannelCheck{Project: 1, Channel: 1, Model: "wrong", ID: "monitor:2"}, t0, t0.Add(time.Minute))
	h.ConfirmCheck(t.Context(), ChannelCheck{Project: 1, Channel: 2, Model: "model", ID: "monitor:3"}, t0, t0.Add(time.Minute))
	require.Equal(t, 8, debt(time.Minute))
	h.ConfirmCheck(t.Context(), ChannelCheck{Project: 1, Channel: 1, Model: "model", ID: "monitor:4"}, t0.Add(2*time.Minute), t0.Add(9*time.Minute))
	require.Equal(t, 7, debt(9*time.Minute))
	require.Equal(t, 6, debt(10*time.Minute), "probe must not reset aging")
	h.Observe("any", 1, "model", true, t0.Add(10*time.Minute))
	require.Equal(t, 4, debt(10*time.Minute))
	require.Zero(t, debt(50*time.Minute))
	h.Observe("any", 1, "model", true, t0.Add(80*time.Minute))
	require.Empty(t, h.routes, "no long-running bonus for successful or expired routes")
}
