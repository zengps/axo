package biz

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/pkg/xcache"
)

func TestSystemService_RetryPolicyHoldDefaults(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()
	service := NewSystemService(SystemServiceParams{CacheConfig: xcache.Config{Mode: xcache.ModeMemory}, Ent: client})
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))

	policy, err := service.RetryPolicy(ctx)
	require.NoError(t, err)
	require.False(t, policy.OMPErrorInterception)
	require.False(t, policy.HoldOnTotalFailure)
	require.Equal(t, 600, policy.HoldMaxWaitSeconds)

	// Legacy policy reads add only the new default, preserving existing false/zero values.
	require.NoError(t, service.setSystemValue(ctx, SystemKeyRetryPolicy, `{"enabled":false,"max_channel_retries":0,"max_single_channel_retries":1,"retry_delay_ms":250,"load_balancer_strategy":"failover","trace_sticky_mode":"DISABLED","stream_first_event_timeout_seconds":12,"non_stream_response_timeout_seconds":45,"empty_response_detection":true,"auto_disable_channel":{"enabled":true,"statuses":[{"status":429,"times":3}]},"upstream_error_policy":{"mode":"custom","custom_message":"Try later"}}`))
	policy, err = service.RetryPolicy(ctx)
	require.NoError(t, err)
	require.False(t, policy.OMPErrorInterception)
	require.False(t, policy.HoldOnTotalFailure)
	require.Equal(t, 600, policy.HoldMaxWaitSeconds)
	require.False(t, policy.Enabled)
	require.Zero(t, policy.MaxChannelRetries)
	require.Equal(t, 1, policy.MaxSingleChannelRetries)
	require.Equal(t, 250, policy.RetryDelayMs)
	require.Equal(t, LoadBalancerStrategyFailover, policy.LoadBalancerStrategy)
	require.Equal(t, TraceStickyDisabled, policy.TraceStickyMode)
	require.Equal(t, 12, policy.StreamFirstEventTimeoutSeconds)
	require.Equal(t, 45, policy.NonStreamResponseTimeoutSeconds)
	require.True(t, policy.EmptyResponseDetection)
	require.Equal(t, AutoDisableChannel{Enabled: true, Statuses: []AutoDisableChannelStatus{{Status: 429, Times: 3}}}, policy.AutoDisableChannel)
	require.Equal(t, UpstreamErrorPolicy{Mode: UpstreamErrorModeCustom, CustomMessage: "Try later"}, policy.UpstreamErrorPolicy)
}

func TestSystemService_RetryPolicyHoldRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name         string
		interception bool
		hold         bool
		seconds      int
	}{
		{name: "unlimited hold with interception switch off", hold: true, seconds: 0},
		{name: "interception without hold", interception: true, seconds: 600},
		{name: "bounded hold", interception: true, hold: true, seconds: 120},
		{name: "hold timeout clamps to configured default maximum", hold: true, seconds: 900},
		{name: "negative hold timeout keeps finite default", hold: true, seconds: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
			defer client.Close()
			service := NewSystemService(SystemServiceParams{CacheConfig: xcache.Config{Mode: xcache.ModeMemory}, Ent: client})
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
			policy := defaultRetryPolicy
			policy.MaxChannelRetries = 4
			policy.MaxSingleChannelRetries = 1
			policy.RetryDelayMs = 1500
			policy.StreamFirstEventTimeoutSeconds = 20
			policy.NonStreamResponseTimeoutSeconds = 50
			policy.LoadBalancerStrategy = LoadBalancerStrategyRoundRobin
			policy.TraceStickyMode = TraceStickyDisabled
			policy.EmptyResponseDetection = true
			policy.OMPErrorInterception = tc.interception
			policy.HoldOnTotalFailure = tc.hold
			wantSeconds := min(max(tc.seconds, 0), maxRetryResponseTimeoutSeconds)
			if tc.seconds < 0 {
				wantSeconds = defaultRetryPolicy.HoldMaxWaitSeconds
			}
			policy.HoldMaxWaitSeconds = tc.seconds
			policy.AutoDisableChannel = AutoDisableChannel{Enabled: true, Statuses: []AutoDisableChannelStatus{{Status: 503, Times: 2}}}
			policy.UpstreamErrorPolicy = UpstreamErrorPolicy{Mode: UpstreamErrorModeCustom, CustomMessage: "Please retry"}
			want := policy

			require.NoError(t, service.SetRetryPolicy(ctx, &policy))
			got, err := service.RetryPolicy(ctx)
			require.NoError(t, err)
			want.HoldMaxWaitSeconds = wantSeconds
			require.Equal(t, want, *got)

			raw, err := service.getSystemValue(ctx, SystemKeyRetryPolicy)
			require.NoError(t, err)
			var stored map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &stored))
			require.Equal(t, tc.interception, stored["omp_error_interception"])
			require.Equal(t, tc.hold, stored["hold_on_total_failure"])
			require.Equal(t, float64(wantSeconds), stored["hold_max_wait_seconds"])
		})
	}
}

func TestHoldEpochWakesOnlyOnCommittedDisable(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()
	service := NewSystemService(SystemServiceParams{CacheConfig: xcache.Config{Mode: xcache.ModeMemory}, Ent: client})
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	require.NoError(t, service.SetRetryPolicy(ctx, &RetryPolicy{HoldOnTotalFailure: true}))
	old := service.HoldEpoch()
	for _, commit := range []bool{false, true} {
		tx, err := client.Tx(ctx)
		require.NoError(t, err)
		txCtx := ent.NewTxContext(ent.NewContext(ctx, tx.Client()), tx)
		require.NoError(t, service.SetRetryPolicy(txCtx, &RetryPolicy{}))
		require.NoError(t, old.Err())
		if !commit {
			require.NoError(t, tx.Rollback())
			require.NoError(t, old.Err())
		} else {
			require.NoError(t, tx.Commit())
			require.Error(t, old.Err())
		}
	}
	require.NoError(t, service.SetRetryPolicy(ctx, &RetryPolicy{HoldOnTotalFailure: true}))
	require.NoError(t, service.HoldEpoch().Err(), "next admission starts a new epoch")
}
