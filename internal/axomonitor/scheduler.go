package axomonitor

import (
	"context"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/looplj/axonhub/internal/log"
)

type schedule struct {
	nextDueAt  int64
	finishedAt int64
	cursor     int
	round      uint64
}

func amortizedPeriod(task Task) time.Duration {
	period := time.Duration(task.IntervalMinutes) * time.Minute / time.Duration(len(task.Targets))
	if period < TickInterval {
		period = TickInterval
	}
	return period.Truncate(time.Second)
}

func jitter(taskID string, round uint64, period time.Duration) time.Duration {
	amplitude := min(30*time.Second, period/4).Milliseconds()
	if amplitude <= 0 {
		return 0
	}
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(taskID))
	value := hash.Sum64() + round*40503
	return time.Duration(int64(value%uint64(2*amplitude+1))-amplitude) * time.Millisecond
}

func nextProbeAt(task Task, round uint64, finishedAt int64) int64 {
	period := amortizedPeriod(task)
	delay := max(TickInterval, period+jitter(task.ID, round, period))
	return finishedAt + delay.Milliseconds()
}

// Completed failures advance rotation too. Recover one pending position, never
// replay missed intervals or create catch-up batches after a restart.
func restoredSchedule(task Task, samples []Sample) *schedule {
	state := &schedule{}
	var latest *Sample
	for i := range samples {
		sample := &samples[i]
		if sample.TaskID != task.ID {
			continue
		}
		state.round++
		if latest == nil || sample.ProbedAt >= latest.ProbedAt {
			latest = sample
		}
	}
	if latest != nil {
		for index, target := range task.Targets {
			if target == latest.Target {
				state.cursor = (index + 1) % len(task.Targets)
				break
			}
		}
		state.finishedAt = latest.ProbedAt + max(0, latest.LatencyMS)
		state.nextDueAt = nextProbeAt(task, state.round, state.finishedAt)
	}
	return state
}

func remapCursor(previous, current []Target, cursor int) int {
	for offset := range previous {
		pending := previous[(cursor+offset)%len(previous)]
		for index, target := range current {
			if target == pending {
				return index
			}
		}
	}
	return 0
}

func (s *Service) runScheduler(ctx context.Context) {
	ticker := time.NewTicker(TickInterval)
	defer ticker.Stop()
	pruneTicker := time.NewTicker(time.Minute)
	defer pruneTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-pruneTicker.C:
			if err := s.store.flush(); err != nil {
				log.Error(ctx, "failed to prune/flush monitor samples", log.Cause(err))
			}
		case now := <-ticker.C:
			if id := s.nextScheduled(now); id != "" {
				if _, err := s.run(ctx, id, RunInput{}, "scheduled"); err != nil && err != ErrBusy && err != ErrClosed {
					log.Warn(ctx, "monitor scheduled probe failed", log.String("task_id", id), log.Cause(err))
				}
			}
		}
	}
}

func (s *Service) nextScheduled(now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.runningTaskID != "" {
		return ""
	}
	data := s.store.snapshot()
	alive := make(map[string]bool, len(data.Tasks))
	start := 0
	for i, task := range data.Tasks {
		alive[task.ID] = true
		if task.ID == s.lastTaskID {
			start = (i + 1) % len(data.Tasks)
		}
	}
	for id := range s.schedules {
		if !alive[id] {
			delete(s.schedules, id)
		}
	}
	for offset := range data.Tasks {
		task := data.Tasks[(start+offset)%len(data.Tasks)]
		if !task.Enabled || !task.WindowOpen(now) {
			continue
		}
		state := s.schedules[task.ID]
		if state == nil {
			state = restoredSchedule(task, data.Samples)
			s.schedules[task.ID] = state
		}
		if now.UnixMilli() >= state.nextDueAt {
			return task.ID
		}
	}
	return ""
}

// begin takes the single global monitor lane without queuing blind requests.
// Holding mu around WaitGroup.Add makes Close safe against incoming manual runs.
func (s *Service) begin(id string, input RunInput, source string) (Task, Target, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Task{}, Target{}, 0, ErrClosed
	}
	select {
	case s.gate <- struct{}{}:
	default:
		return Task{}, Target{}, 0, ErrBusy
	}
	release := func() { <-s.gate }
	task, err := s.store.task(id)
	if err != nil {
		release()
		return Task{}, Target{}, 0, err
	}
	if source == "scheduled" && (!task.Enabled || !task.WindowOpen(time.Now())) {
		release()
		return Task{}, Target{}, 0, fmt.Errorf("scheduled task is disabled or outside its window")
	}
	mode := input.Mode
	if mode == "" {
		mode = task.Mode
	}
	if mode != ModeBasic && mode != ModeIQ {
		release()
		return Task{}, Target{}, 0, fmt.Errorf("mode must be basic or iq")
	}
	state := s.schedules[id]
	if state == nil {
		state = restoredSchedule(task, s.store.snapshot().Samples)
		s.schedules[id] = state
	}
	index := state.cursor % len(task.Targets)
	if input.Target != nil {
		found := false
		for i, target := range task.Targets {
			if target == *input.Target {
				index = i
				found = true
				break
			}
		}
		if !found {
			release()
			return Task{}, Target{}, 0, fmt.Errorf("manual target does not belong to this task")
		}
	}
	task.Mode = mode
	target := task.Targets[index]
	var chosenQuestion *QuestionItem
	var nextQuestionID string
	if mode == ModeIQ {
		chosen, successor, ok := s.store.nextQuestionFor(task, target)
		if !ok {
			release()
			return Task{}, Target{}, 0, fmt.Errorf("save at least one enabled IQ question and answer before running IQ")
		}
		chosenQuestion = &chosen
		nextQuestionID = successor
		task.Question = chosen.Question
		task.Answer = chosen.Answer
	}
	// Reserve the successor before execution so editing can remap it by identity.
	state.cursor = (index + 1) % len(task.Targets)
	s.runningTarget = &target
	s.runningTaskID = id
	s.runningQuestion = chosenQuestion
	s.runningNextQuestionID = nextQuestionID
	s.lastTaskID = id
	s.wg.Add(1)
	return task, target, index, nil
}

func (s *Service) finish(task Task, _ int) {
	s.mu.Lock()
	state := s.schedules[task.ID]
	current, err := s.store.task(task.ID)
	if state != nil && err == nil {
		state.round++
		state.finishedAt = time.Now().UnixMilli()
		state.nextDueAt = nextProbeAt(current, state.round, state.finishedAt)
	}
	s.runningTaskID = ""
	s.runningTarget = nil
	s.runningQuestion = nil
	s.runningNextQuestionID = ""
	<-s.gate
	s.mu.Unlock()
	s.wg.Done()
}
