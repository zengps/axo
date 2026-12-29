package axomonitor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

// Dependencies uses the host tester, so probes share normal protocol, proxy,
// persona, logging and usage accounting rather than owning an HTTP stack.
type Dependencies struct {
	Client         *ent.Client
	ChannelService *biz.ChannelService
	Tester         *orchestrator.TestChannelOrchestrator
}

type Service struct {
	deps                  Dependencies
	store                 *store
	mu                    sync.Mutex
	ctx                   context.Context
	cancel                context.CancelFunc
	wg                    sync.WaitGroup
	gate                  chan struct{}
	closed                bool
	started               bool
	lastTaskID            string
	runningTaskID         string
	runningTarget         *Target
	runningQuestion       *QuestionItem
	runningNextQuestionID string
	schedules             map[string]*schedule
}

// New opens only this runtime's independent JSON task/sample store. A missing
// store starts empty and never imports tasks or credentials from another runtime.
func New(stateDir string, deps Dependencies) (*Service, error) {
	if stateDir == "" || deps.Client == nil || deps.ChannelService == nil || deps.Tester == nil {
		return nil, fmt.Errorf("monitor requires state directory, client, channel service and tester")
	}
	data, err := openStore(filepath.Join(stateDir, "monitor.json"))
	if err != nil {
		return nil, err
	}
	// Do not interpret an enabled bit from a previously hidden replica (or a development
	// store) as permission to probe. Only a local owner update can record the opt-in.
	data.requireReplicaOptIn = os.Getenv("AXO_PAUSE_SCHEDULED_TASKS") == "1"
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		deps:      deps,
		store:     data,
		ctx:       ctx,
		cancel:    cancel,
		gate:      make(chan struct{}, 1),
		schedules: make(map[string]*schedule),
	}, nil
}

// Start checks the caller's startup context, then uses its own lifetime context.
func (s *Service) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("monitor is closed")
	}
	if s.started {
		return nil
	}
	s.started = true
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error(s.ctx, "monitor scheduler panicked", log.String("panic", fmt.Sprint(recovered)), log.String("stack", string(debug.Stack())))
			}
		}()
		s.runScheduler(s.ctx)
	}()
	return nil
}

// Close cancels the scheduler and active probes, waits for their records, then
// flushes the independent store. It does not touch host channel/credential state.
func (s *Service) Close() error {
	s.mu.Lock()
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
	return s.store.flush()
}
