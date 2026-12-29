package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zhenzou/executors"
)

func TestScheduler_PausedSkipsNormalTasksAndAllowsOptInMaintenance(t *testing.T) {
	t.Parallel()

	exec := executors.NewPoolScheduleExecutor(executors.WithMaxConcurrent(2))
	t.Cleanup(func() {
		_ = exec.Shutdown(context.Background())
	})

	s := New(exec)
	s.paused = true

	var blockedRuns atomic.Int32
	var allowedRuns atomic.Int32

	ctx := context.Background()
	require.NoError(t, s.Register(ctx, TaskSpec{
		Name:    "external-probe",
		FixRate: 20 * time.Millisecond,
	}, func(context.Context) {
		blockedRuns.Add(1)
	}))

	require.NoError(t, s.Register(ctx, TaskSpec{
		Name:            "gc",
		FixRate:         20 * time.Millisecond,
		AllowWhenPaused: true,
	}, func(context.Context) {
		allowedRuns.Add(1)
	}))

	require.Eventually(t, func() bool {
		return allowedRuns.Load() >= 1
	}, 2*time.Second, 15*time.Millisecond)

	time.Sleep(80 * time.Millisecond)
	s.Shutdown(ctx)

	require.Zero(t, blockedRuns.Load(), "normal scheduled task must stay paused on replicas")
	require.GreaterOrEqual(t, allowedRuns.Load(), int32(1), "AllowWhenPaused task must still run on replicas")
}
