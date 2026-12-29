package axomonitor

import (
	"context"
	"strings"
	"time"
)

func localTimezone() string { return time.Local.String() }

type taskTargetKey struct {
	taskID string
	target Target
}

type targetSampleStats struct {
	total        int
	successes    int
	latencyCount int
	latencyTotal int64
	iqTotal      int
	iqCorrect    int
	recent       []Sample
}

func aggregateSamples(samples []Sample) (map[taskTargetKey]*targetSampleStats, map[string][]Sample) {
	statsByTarget := make(map[taskTargetKey]*targetSampleStats)
	samplesByTask := make(map[string][]Sample)
	for _, sample := range samples {
		samplesByTask[sample.TaskID] = append(samplesByTask[sample.TaskID], sample)
		key := taskTargetKey{taskID: sample.TaskID, target: sample.Target}
		agg := statsByTarget[key]
		if agg == nil {
			agg = &targetSampleStats{}
			statsByTarget[key] = agg
		}
		agg.total++
		if sample.OK {
			agg.successes++
			agg.latencyTotal += sample.LatencyMS
			agg.latencyCount++
		}
		if sample.IQCorrect != nil && sample.OK {
			agg.iqTotal++
			if *sample.IQCorrect {
				agg.iqCorrect++
			}
		}
		agg.recent = append(agg.recent, sample)
	}
	return statsByTarget, samplesByTask
}

func (s *Service) buildTaskView(task Task, channelsByID map[int]ChannelView, statsByTarget map[taskTargetKey]*targetSampleStats, taskSamples []Sample, taskCursors []QuestionCursor, idRemap map[string]string, now time.Time) TaskView {
	view := TaskView{Task: task, InWindow: task.WindowOpen(now), Rows: make([]Row, 0, len(task.Targets))}
	s.mu.Lock()
	view.Running = s.runningTaskID == task.ID
	if view.Running && s.runningTarget != nil {
		target := *s.runningTarget
		view.RunningTarget = &target
	}
	state := s.schedules[task.ID]
	if state == nil {
		state = restoredSchedule(task, taskSamples)
		s.schedules[task.ID] = state
	}
	if task.Enabled {
		view.NextDueAt = state.nextDueAt
	}
	if len(task.Targets) > 0 {
		target := task.Targets[state.cursor%len(task.Targets)]
		view.NextTarget = &target
	}
	s.mu.Unlock()
	enabled := EnabledQuestions(task.TaskInput)
	for _, target := range task.Targets {
		row := targetViewFromMap(target, channelsByID)
		var targetSamples []Sample
		if agg := statsByTarget[taskTargetKey{taskID: task.ID, target: target}]; agg != nil {
			targetSamples = agg.recent
			row.History.Total = agg.total
			row.History.SuccessRate = float64(agg.successes) / float64(agg.total)
			if agg.latencyCount > 0 {
				row.History.AverageLatencyMS = agg.latencyTotal / int64(agg.latencyCount)
			}
			if agg.iqTotal > 0 {
				row.History.IQTotal = agg.iqTotal
				row.History.IQSuccessRate = float64(agg.iqCorrect) / float64(agg.iqTotal)
			}
			recent := agg.recent
			if len(recent) > 48 {
				recent = recent[len(recent)-48:]
			}
			row.History.Recent = append([]Sample(nil), recent...)
			latest := recent[len(recent)-1]
			row.Latest = &latest
		}
		row.NextQuestionID = resolveNextQuestionID(enabled, task.ID, target, taskCursors, targetSamples, idRemap)
		view.Rows = append(view.Rows, row)
	}
	return view
}

// List merges persisted rolling-window samples and live host target metadata.
func (s *Service) List(ctx context.Context) ([]TaskView, error) {
	catalog, err := s.Catalog(ctx)
	if err != nil {
		return nil, err
	}
	channelsByID := catalogChannelMap(catalog)
	data, bank := s.store.viewSnapshot()
	statsByTarget, samplesByTask := aggregateSamples(data.Samples)
	now := time.Now()
	views := make([]TaskView, 0, len(data.Tasks))
	for _, task := range data.Tasks {
		views = append(views, s.buildTaskView(task, channelsByID, statsByTarget, samplesByTask[task.ID], data.QuestionCursors[task.ID], bank.taskIDRemaps[task.ID], now))
	}
	return views, nil
}

type channelHealth struct {
	Model         string `json:"model"`
	ProbedAt      int64  `json:"probed_at"`
	LatencyMS     int64  `json:"latency_ms"`
	OK            bool   `json:"ok"`
	NotApplicable bool   `json:"not_applicable,omitempty"`
}

// latestChannelHealth reports monitor results, not routing eligibility.
// Paused tasks keep their last result within the normal sample retention window.
func (s *store) latestChannelHealth(now time.Time) map[int]channelHealth {
	s.mu.Lock()
	defer s.mu.Unlock()
	type taskTarget struct {
		taskID string
		target Target
	}
	activeTargets := make(map[taskTarget]struct{})
	for _, task := range s.data.Tasks {
		for _, target := range task.Targets {
			activeTargets[taskTarget{task.ID, target}] = struct{}{}
		}
	}
	cutoff := now.Add(-Retention).UnixMilli()
	result := make(map[int]channelHealth)
	for _, sample := range s.data.Samples {
		id := sample.Target.ChannelID
		_, active := activeTargets[taskTarget{sample.TaskID, sample.Target}]
		if !active || sample.ProbedAt < cutoff || sample.ProbedAt < result[id].ProbedAt {
			continue
		}
		result[id] = channelHealth{
			Model:         sample.Target.Model,
			ProbedAt:      sample.ProbedAt,
			LatencyMS:     sample.LatencyMS,
			OK:            sample.OK,
			NotApplicable: !sample.OK && strings.HasPrefix(sample.Error, "probe_not_applicable:"),
		}
	}
	return result
}

func (s *Service) view(ctx context.Context, id string) (TaskView, error) {
	if _, err := s.store.task(id); err != nil {
		return TaskView{}, err
	}
	catalog, err := s.Catalog(ctx)
	if err != nil {
		return TaskView{}, err
	}
	data, bank := s.store.viewSnapshot()
	var task Task
	found := false
	for _, candidate := range data.Tasks {
		if candidate.ID == id {
			task = candidate
			found = true
			break
		}
	}
	if !found {
		return TaskView{}, ErrNotFound
	}
	var samples []Sample
	for _, sample := range data.Samples {
		if sample.TaskID == id {
			samples = append(samples, sample)
		}
	}
	statsByTarget, _ := aggregateSamples(samples)
	return s.buildTaskView(task, catalogChannelMap(catalog), statsByTarget, samples, data.QuestionCursors[id], bank.taskIDRemaps[id], time.Now()), nil
}

func (s *Service) Save(ctx context.Context, id string, input TaskInput) (TaskView, error) {
	return s.saveWithOptions(ctx, id, input, false)
}

func (s *Service) saveWithOptions(ctx context.Context, id string, input TaskInput, requireBankRevision bool) (TaskView, error) {
	input, err := s.validateInput(ctx, input)
	if err != nil {
		return TaskView{}, err
	}
	task, err := s.saveTaskWithOptions(id, input, requireBankRevision)
	if err != nil {
		return TaskView{}, err
	}
	return s.view(ctx, task.ID)
}

// A switch changes only the stored task's enabled bit. Never submit a stale
// editor snapshot or require a retired channel to exist in order to pause.
func (s *Service) setSchedule(ctx context.Context, id string, enabled bool) error {
	var channels map[int]ChannelView
	if enabled {
		catalog, err := s.Catalog(ctx)
		if err != nil {
			return err
		}
		channels = catalogChannelMap(catalog)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	task, err := s.store.task(id)
	if err != nil {
		return err
	}
	if enabled {
		if err := validateTargets(task.Targets, channels); err != nil {
			return err
		}
	}
	return s.store.setEnabled(id, enabled)
}

// Save validates target metadata first. Commit a new task without changing the
// configuration snapshot already owned by an in-flight probe.
func (s *Service) saveTask(id string, input TaskInput) (Task, error) {
	return s.saveTaskWithOptions(id, input, false)
}

func (s *Service) saveTaskWithOptions(id string, input TaskInput, requireBankRevision bool) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Task{}, ErrClosed
	}
	var previous Task
	var state *schedule
	if id != "" {
		var err error
		previous, err = s.store.task(id)
		if err != nil {
			return Task{}, err
		}
		state = s.schedules[id]
		if state == nil {
			state = restoredSchedule(previous, s.store.snapshot().Samples)
		}
	}
	task, err := s.store.putWithOptions(id, input, requireBankRevision)
	if err != nil {
		return Task{}, err
	}
	if state == nil {
		state = &schedule{}
	} else {
		state.cursor = remapCursor(previous.Targets, task.Targets, state.cursor)
		if state.finishedAt > 0 && s.runningTaskID != task.ID && (previous.IntervalMinutes != task.IntervalMinutes || len(previous.Targets) != len(task.Targets)) {
			state.nextDueAt = nextProbeAt(task, state.round, state.finishedAt)
		}
	}
	s.schedules[task.ID] = state
	return task, nil
}

func (s *Service) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.runningTaskID == id {
		return ErrBusy
	}
	if err := s.store.remove(id); err != nil {
		return err
	}
	delete(s.schedules, id)
	return nil
}

type HistoryPage struct {
	Samples []Sample `json:"samples"`
	Total   int      `json:"total"`
	Offset  int      `json:"offset"`
}

func (s *Service) History(id string, target *Target, offset, limit int) (HistoryPage, error) {
	if _, err := s.store.task(id); err != nil {
		return HistoryPage{}, err
	}
	page := HistoryPage{Samples: []Sample{}, Offset: offset}
	data := s.store.snapshot()
	for i := len(data.Samples) - 1; i >= 0; i-- {
		sample := data.Samples[i]
		if sample.TaskID != id || (target != nil && sample.Target != *target) {
			continue
		}
		if page.Total >= offset && len(page.Samples) < limit {
			page.Samples = append(page.Samples, sample)
		}
		page.Total++
	}
	return page, nil
}
