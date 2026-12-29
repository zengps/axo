package scheduler

import (
	"context"
	"os"

	"github.com/zhenzou/executors"
	"go.uber.org/fx"
)

var Module = fx.Module("scheduler",
	fx.Provide(func(exec executors.ScheduledExecutor) *Scheduler {
		s := New(exec)
		s.paused = os.Getenv("AXO_PAUSE_SCHEDULED_TASKS") == "1"
		return s
	}),
	fx.Invoke(func(lc fx.Lifecycle, s *Scheduler) {
		lc.Append(fx.Hook{
			OnStop: func(ctx context.Context) error {
				s.Shutdown(ctx)
				return nil
			},
		})
	}),
)
