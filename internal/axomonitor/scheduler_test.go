package axomonitor

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
)

func rotationFixture(t *testing.T) (*Service, Task) {
	t.Helper()
	data, err := openStore(filepath.Join(t.TempDir(), "monitor.json"))
	require.NoError(t, err)
	task, err := data.put("", TaskInput{
		Name: "rotation", Targets: []Target{{ChannelID: 1, Model: "one", CredentialID: "a"}, {ChannelID: 2, Model: "two", CredentialID: "b"}},
		IntervalMinutes: 10, Enabled: true, Mode: ModeIQ, Question: "old question", Answer: "old answer",
	})
	require.NoError(t, err)
	task.Enabled = true
	task, err = data.put(task.ID, task.TaskInput)
	require.NoError(t, err)
	return &Service{ctx: context.Background(), store: data, gate: make(chan struct{}, 1), schedules: make(map[string]*schedule)}, task
}

func TestReplicaLegacyEnablementNeedsFreshOwnerOptIn(t *testing.T) {
	legacy, task := rotationFixture(t) // v1 tasks without the new replica opt-in
	require.NoError(t, legacy.store.appendSample(Sample{ID: "retained", TaskID: task.ID, Target: task.Targets[0], ProbedAt: time.Now().Add(-time.Hour).UnixMilli()}))
	before := legacy.store.snapshot()
	bytes, err := os.ReadFile(legacy.store.path)
	require.NoError(t, err)
	t.Setenv("AXO_PAUSE_SCHEDULED_TASKS", "")
	dev := openMonitorFixture(t, filepath.Dir(legacy.store.path), &ent.Client{})
	require.Equal(t, before, dev.store.snapshot(), "development keeps its original enablement and history")
	require.Equal(t, task.ID, dev.nextScheduled(time.Now()))

	t.Setenv("AXO_PAUSE_SCHEDULED_TASKS", "1")
	dir := t.TempDir()
	path := filepath.Join(dir, "monitor.json")
	require.NoError(t, os.WriteFile(path, bytes, 0600)) // simulate previously paused replica contents
	replica := openMonitorFixture(t, dir, &ent.Client{})
	require.Empty(t, replica.nextScheduled(time.Now()))
	_, _, _, err = replica.begin(task.ID, RunInput{}, "scheduled")
	require.ErrorContains(t, err, "disabled")
	view, err := replica.store.task(task.ID)
	require.NoError(t, err)
	require.False(t, view.Enabled, "a normal edit must not echo an armed legacy bit")
	require.Equal(t, before.Samples, replica.store.snapshot().Samples)
	require.NoError(t, replica.Close())
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, bytes, unchanged, "startup/shutdown must not bulk-convert the old store")

	replica = openMonitorFixture(t, dir, &ent.Client{})
	view.Name = "ordinary edit"
	_, err = replica.saveTask(task.ID, view.TaskInput)
	require.NoError(t, err)
	require.Empty(t, replica.nextScheduled(time.Now()))
	view.Enabled = true
	_, err = replica.saveTask(task.ID, view.TaskInput)
	require.NoError(t, err)
	require.NoError(t, replica.Close())
	restarted := openMonitorFixture(t, dir, &ent.Client{})
	require.Equal(t, task.ID, restarted.nextScheduled(time.Now()), "explicit opt-in survives subsequent restarts")
	require.Equal(t, before.Samples, restarted.store.snapshot().Samples)
	fresh := openMonitorFixture(t, t.TempDir(), &ent.Client{})
	require.Empty(t, fresh.nextScheduled(time.Now()))
	require.Empty(t, fresh.store.snapshot().Tasks)
	require.Equal(t, before, dev.store.snapshot(), "no state propagates back to development")
}

func TestSaveDuringProbeKeepsSnapshotAndNextTarget(t *testing.T) {
	s, original := rotationFixture(t)
	active, target, index, err := s.begin(original.ID, RunInput{}, "manual")
	require.NoError(t, err)
	require.Equal(t, original.Targets[0], target)
	input := original.TaskInput
	input.Name, input.Question, input.Answer = "edited", "new question", "new answer"
	input.IntervalMinutes, input.Mode = 20, ModeBasic
	updated, err := s.saveTask(original.ID, input)
	require.NoError(t, err)
	require.Equal(t, "old question", active.Question)
	require.Equal(t, "old answer", active.Answer)
	require.Equal(t, ModeIQ, active.Mode)
	require.Equal(t, original.Targets[1], updated.Targets[s.schedules[original.ID].cursor])
	_, _, _, err = s.begin(original.ID, RunInput{}, "manual")
	require.ErrorIs(t, err, ErrBusy)
	require.NoError(t, s.store.appendSample(Sample{TaskID: active.ID, Target: target, ProbedAt: time.Now().UnixMilli(), Question: active.Question, ExpectedAnswer: active.Answer, Error: "fixture failure"}))
	s.finish(active, index)
	state := s.schedules[original.ID]
	require.InDelta(t, float64((10 * time.Minute).Milliseconds()), float64(state.nextDueAt-state.finishedAt), float64((30 * time.Second).Milliseconds()))
	pending, next, nextIndex, err := s.begin(original.ID, RunInput{}, "manual")
	require.NoError(t, err)
	require.Equal(t, original.Targets[1], next)
	require.Equal(t, "new question", pending.Question)
	require.Equal(t, ModeBasic, pending.Mode)
	s.finish(pending, nextIndex)
	require.Equal(t, "old question", s.store.snapshot().Samples[0].Question)
}

func TestPauseDuringProbeKeepsQuestionBankAndRotation(t *testing.T) {
	s, task := rotationFixture(t)
	task.Questions = DefaultQuestions()
	task, err := s.saveTask(task.ID, task.TaskInput)
	require.NoError(t, err)
	active, target, index, err := s.begin(task.ID, RunInput{}, "scheduled")
	require.NoError(t, err)
	require.NoError(t, s.store.appendSample(Sample{TaskID: task.ID, Target: target, Mode: ModeIQ, QuestionID: task.Questions[0].ID, ProbedAt: time.Now().UnixMilli()}))
	before := s.store.snapshot()
	require.NotEmpty(t, before.QuestionCursors[task.ID])
	require.NoError(t, s.setSchedule(context.Background(), task.ID, false))
	require.True(t, active.Enabled)
	require.Equal(t, task.ID, s.runningTaskID)
	s.finish(active, index)
	after := s.store.snapshot()
	require.Equal(t, before.QuestionCursors, after.QuestionCursors)
	require.Equal(t, task.Questions, after.Tasks[0].Questions)
	require.Equal(t, 1, s.schedules[task.ID].cursor)
	require.Empty(t, s.nextScheduled(time.Now().Add(time.Hour)))
	_, _, _, err = s.begin(task.ID, RunInput{}, "scheduled")
	require.Error(t, err)
}

func TestEditingRebasesRotationWithoutResettingDue(t *testing.T) {
	s, original := rotationFixture(t)
	active, _, index, err := s.begin(original.ID, RunInput{}, "manual")
	require.NoError(t, err)
	input := original.TaskInput
	input.Targets = []Target{{ChannelID: 3, Model: "three", CredentialID: "c"}, original.Targets[1]}
	_, err = s.saveTask(original.ID, input)
	require.NoError(t, err)
	require.Equal(t, 1, s.schedules[original.ID].cursor)
	s.finish(active, index)
	due := s.schedules[original.ID].nextDueAt
	input.Enabled = false
	_, err = s.saveTask(original.ID, input)
	require.NoError(t, err)
	input.Enabled = true
	_, err = s.saveTask(original.ID, input)
	require.NoError(t, err)
	require.Equal(t, due, s.schedules[original.ID].nextDueAt)
	nextTask, target, nextIndex, err := s.begin(original.ID, RunInput{}, "manual")
	require.NoError(t, err)
	require.Equal(t, original.Targets[1], target)
	s.finish(nextTask, nextIndex)
	require.Zero(t, s.schedules[original.ID].cursor)
}

func TestRestartRestoresFailedTargetSuccessorAndDue(t *testing.T) {
	s, task := rotationFixture(t)
	started := time.Now().Add(-time.Minute).UnixMilli()
	require.NoError(t, s.store.appendSample(Sample{TaskID: task.ID, Target: task.Targets[0], ProbedAt: started, LatencyMS: 1000, Error: "fixture failure"}))
	data, err := openStore(s.store.path)
	require.NoError(t, err)
	restarted := &Service{store: data, gate: make(chan struct{}, 1), schedules: make(map[string]*schedule)}
	require.Empty(t, restarted.nextScheduled(time.Now()), "restart must not immediately duplicate a recent probe")
	state := restarted.schedules[task.ID]
	require.Equal(t, 1, state.cursor)
	require.Equal(t, task.ID, restarted.nextScheduled(time.UnixMilli(state.nextDueAt+1)))
	active, target, index, err := restarted.begin(task.ID, RunInput{}, "manual")
	require.NoError(t, err)
	require.Equal(t, task.Targets[1], target)
	restarted.finish(active, index)
}

func TestOnlyRunningTaskDeletionIsBlocked(t *testing.T) {
	s, task := rotationFixture(t)
	other, err := s.store.put("", task.TaskInput)
	require.NoError(t, err)
	active, _, index, err := s.begin(task.ID, RunInput{}, "manual")
	require.NoError(t, err)
	require.NoError(t, s.Delete(other.ID))
	require.ErrorIs(t, s.Delete(task.ID), ErrBusy)
	s.finish(active, index)
}

func TestProbeFaultIsRetainedAndDoesNotStopRotation(t *testing.T) {
	s, task := rotationFixture(t)
	// Fault injection at the real probe boundary. No host dependencies exist in
	// this fixture, so the adapter dereference panics before any network access.
	first, err := s.Run(context.Background(), task.ID, RunInput{})
	require.NoError(t, err)
	require.False(t, first.OK)
	require.NotEmpty(t, first.Error)
	require.Equal(t, task.Targets[0], first.Target)
	second, err := s.Run(context.Background(), task.ID, RunInput{})
	require.NoError(t, err)
	require.False(t, second.OK)
	require.NotEmpty(t, second.Error)
	require.Equal(t, task.Targets[1], second.Target)
	samples := s.store.snapshot().Samples
	require.Len(t, samples, 2)
	require.Equal(t, first.ID, samples[0].ID)
	require.Equal(t, second.ID, samples[1].ID)
	require.Empty(t, s.runningTaskID)
	require.Empty(t, s.nextScheduled(time.Now()), "a recorded fault still observes the configured interval")
}
