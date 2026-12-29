package axobench

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func benchTestGroup() Group {
	return Group{Name: "长任务", IntervalMinutes: 30, Targets: []GroupTarget{
		{Input: Input{ChannelID: "gid://axonhub/Channel/11", Model: "alpha", CLI: "codex"}, Channel: "甲"},
		{Input: Input{ChannelID: "gid://axonhub/Channel/22", Model: "beta", CLI: "claude"}, Channel: "乙"},
	}}
}

func TestGroupSavedWithoutRunsAndScopedToBenchProject(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	g, err := s.SetGroup(1, 4, benchTestGroup())
	require.NoError(t, err)
	s.Close()

	s = New(root)
	t.Cleanup(s.Close)
	require.Equal(t, []Group{g}, s.Groups(1))
	require.Empty(t, s.Groups(2))
	require.Empty(t, s.Keepalive().Groups(1))
	_, err = s.Keepalive().SetGroup(1, 4, g)
	require.ErrorIs(t, err, ErrMissing)
	_, err = s.SetGroup(2, 4, g)
	require.ErrorIs(t, err, ErrMissing)
	_, err = s.claimNextGroup(2, g.ID)
	require.ErrorIs(t, err, ErrMissing)
	require.ErrorIs(t, s.DeleteGroup(2, g.ID), ErrMissing)
	raw, err := json.Marshal(s.Groups(1))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "next_at")
	require.NotContains(t, string(raw), "owner")
	_, due := s.claimDue(time.Now().Add(24 * time.Hour))
	require.False(t, due)

	// A manual failure advances a paused group, without starting its timer.
	failure := errors.New("channel unavailable")
	_, err = s.NextGroup(1, g.ID, func(input Input) (Run, error) {
		require.Equal(t, g.Targets[0].Input, input)
		return Run{}, failure
	})
	require.ErrorIs(t, err, failure)
	paused := s.Groups(1)[0]
	require.False(t, paused.Enabled)
	require.True(t, paused.NextAt.IsZero())
	require.Equal(t, 1, paused.NextIndex)
	paused.Targets[0], paused.Targets[1] = paused.Targets[1], paused.Targets[0]
	paused.Enabled = true
	enabled, err := s.SetGroup(1, 4, paused)
	require.NoError(t, err)
	require.Equal(t, 0, enabled.NextIndex)
	require.Equal(t, g.Targets[1], enabled.Targets[0])
	require.False(t, enabled.NextAt.IsZero())
	enabled.Enabled = false
	paused, err = s.SetGroup(1, 4, enabled)
	require.NoError(t, err)
	require.True(t, paused.NextAt.IsZero())
	_, due = s.claimDue(enabled.NextAt)
	require.False(t, due)
}

func TestKeepaliveGroupRotatesTargetsAndTheirOwnTasksAcrossRestart(t *testing.T) {
	root := t.TempDir()
	bench := New(root)
	defer func() { bench.Close() }()
	s := bench.Keepalive()
	other, err := bench.SetGroup(1, 4, benchTestGroup())
	require.NoError(t, err)
	require.NoError(t, s.SetReadingTasks(1, []string{"对账", "复核"}, []bool{false, false}))
	lib, err := s.Library(1)
	require.NoError(t, err)
	g, err := s.SetGroup(1, 4, benchTestGroup())
	require.NoError(t, err)
	_, due := s.claimDue(time.Now().Add(time.Hour))
	require.False(t, due)
	for turn, target := range []int{0, 1, 0} {
		run, err := s.NextGroup(1, g.ID, func(input Input) (Run, error) {
			run, _, err := s.reserveRun(1, g.Targets[target].Channel, input, "", false)
			return run, err
		})
		require.NoError(t, err)
		s.closeRun(runKey{1, run.ID}, nil, false)
		require.Equal(t, g.Targets[target].ChannelID, run.ChannelID)
		require.Equal(t, g.Targets[target].Model, run.Model)
		require.Equal(t, lib.TaskIDs[turn/2], run.TaskID)
		if turn == 0 {
			bench.Close()
			bench = New(root)
			s = bench.Keepalive()
			s.StartScheduler(nil)
		}
	}
	g.Enabled = true
	g, err = s.SetGroup(1, 4, g)
	require.NoError(t, err)
	_, due = s.claimDue(g.NextAt.Add(-time.Second))
	require.False(t, due)
	job, due := s.claimDue(g.NextAt)
	require.True(t, due)
	require.Equal(t, g.Targets[1].Input, job.Input)
	s.finishGroupLaunch(job, "", nil)
	require.Equal(t, 0, s.Groups(1)[0].NextIndex)
	require.NoError(t, s.DeleteGroup(1, g.ID))
	require.Empty(t, s.Groups(1))
	require.Equal(t, []Group{other}, bench.Groups(1))
	remaining, err := s.Library(1)
	require.NoError(t, err)
	require.Equal(t, lib, remaining)
	history, err := s.List(1)
	require.NoError(t, err)
	require.Len(t, history, 3)
}

func TestGroupInvalidEditPreservesSavedTargets(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	saved, err := s.SetGroup(1, 4, benchTestGroup())
	require.NoError(t, err)
	for _, change := range []func(*Group){
		func(g *Group) { g.Name = "  " },
		func(g *Group) { g.IntervalMinutes = minInterval - 1 },
		func(g *Group) { g.IntervalMinutes = maxInterval + 1 },
		func(g *Group) { g.Targets = nil },
		func(g *Group) { g.Targets[0].ChannelID = "11" },
		func(g *Group) { g.Targets[0].ChannelID = "gid://axonhub/Channel/011" },
		func(g *Group) { g.Targets[0].CLI = "shell" },
		func(g *Group) { g.Targets[0].Model = "-v" },
		func(g *Group) { g.Targets[1] = g.Targets[0] },
		func(g *Group) { g.Targets[1] = g.Targets[0]; g.Targets[1].CLI = "claude" },
	} {
		edited := s.Groups(1)[0]
		change(&edited)
		_, err := s.SetGroup(1, 4, edited)
		require.Error(t, err)
		require.Equal(t, []Group{saved}, s.Groups(1))
	}
}

func TestGroupCursorCommittedBeforeLaunchAndNoCatchUp(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	in := benchTestGroup()
	in.Enabled = true
	g, err := s.SetGroup(1, 4, in)
	require.NoError(t, err)
	late := g.NextAt.Add(24 * time.Hour)
	next := late.Add(30 * time.Minute)
	var attempts []Input
	s.launchDue = func(_ context.Context, project, owner int, input Input) error {
		require.Equal(t, 1, project)
		require.Equal(t, 4, owner)
		attempts = append(attempts, input)
		// Simulate recovery after admission but before opening the CLI.
		recovered := New(root)
		defer recovered.Close()
		row := recovered.Groups(project)[0]
		require.Equal(t, 1, row.NextIndex)
		require.Equal(t, next, row.NextAt)
		_, err := s.claimNextGroup(project, g.ID)
		require.ErrorIs(t, err, ErrGroupBusy)
		return errors.New("channel disabled")
	}
	s.runDue(g.NextAt.Add(-time.Second))
	s.runDue(late)
	s.runDue(late)
	s.Close()
	require.Equal(t, []Input{g.Targets[0].Input}, attempts)

	s = New(root)
	t.Cleanup(s.Close)
	s.StartScheduler(nil)
	require.Contains(t, s.Groups(1)[0].Error, "channel disabled")
	job, due := s.claimDue(next)
	require.True(t, due)
	require.Equal(t, g.Targets[1].Input, job.Input)
	g.Name = "改名"
	updated, err := s.SetGroup(1, 5, g)
	require.NoError(t, err)
	s.finishGroupLaunch(job, "", errors.New("late failure"))
	require.Equal(t, []Group{updated}, s.Groups(1))
	require.Equal(t, 0, updated.NextIndex)
	require.Empty(t, updated.Error)
}

func TestGroupDoesNotSkipTargetAlreadyRunningOutsideGroup(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	desktop := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("题目"), 0600))
	in := benchTestGroup()
	in.Enabled = true
	g, err := s.SetGroup(1, 4, in)
	require.NoError(t, err)
	manual := g.Targets[0].Input
	manual.CLI = "claude" // The same channel/model is busy even across clients.
	run, _, err := s.reserveRun(1, "甲", manual, desktop, false)
	require.NoError(t, err)
	func() {
		defer s.closeRun(runKey{1, run.ID}, nil, false)
		_, due := s.claimDue(g.NextAt)
		require.False(t, due)
		_, err := s.claimNextGroup(1, g.ID)
		require.ErrorIs(t, err, ErrGroupBusy)
		require.Equal(t, g, s.Groups(1)[0])
	}()
	job, due := s.claimDue(g.NextAt.Add(time.Second))
	require.True(t, due)
	require.Equal(t, g.Targets[0].Input, job.Input)
	require.Equal(t, 1, s.Groups(1)[0].NextIndex)
}

func TestGroupManualAndScheduledAdmissionShareRunningGuard(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	desktop := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("题目"), 0600))
	in := benchTestGroup()
	in.Enabled = true
	g, err := s.SetGroup(1, 4, in)
	require.NoError(t, err)
	run, err := s.NextGroup(1, g.ID, func(input Input) (Run, error) {
		_, due := s.claimDue(g.NextAt.Add(time.Hour))
		require.False(t, due)
		run, _, err := s.reserveRun(1, "甲", input, desktop, false)
		return run, err
	})
	require.NoError(t, err)
	k := runKey{1, run.ID}
	func() {
		defer s.closeRun(k, nil, false)
		g.Targets = g.Targets[1:]
		_, err := s.SetGroup(1, 4, g)
		require.NoError(t, err)
		_, err = s.claimNextGroup(1, g.ID)
		require.ErrorIs(t, err, ErrGroupBusy)
		_, due := s.claimDue(g.NextAt.Add(time.Hour))
		require.False(t, due)
	}()
	job, due := s.claimDue(g.NextAt.Add(time.Hour))
	require.True(t, due)
	require.Equal(t, g.Targets[0].Input, job.Input)
	require.NoError(t, s.DeleteGroup(1, g.ID))
	s.finishGroupLaunch(job, "", errors.New("deleted during launch"))
	require.Empty(t, s.Groups(1))
	archived, err := s.record(1, run.ID)
	require.NoError(t, err)
	require.Equal(t, "stopped", archived.Status)
}

func TestGroupScheduledRunBlocksManualNextUntilFinished(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	desktop := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("题目"), 0600))
	in := benchTestGroup()
	in.Enabled = true
	g, err := s.SetGroup(1, 4, in)
	require.NoError(t, err)
	s.launchDue = func(_ context.Context, project, owner int, input Input) error {
		run, _, err := s.reserveRun(project, "甲", input, desktop, true)
		if err == nil {
			t.Cleanup(func() { s.closeRun(runKey{project, run.ID}, nil, false) })
		}
		return err
	}
	s.runDue(g.NextAt)
	_, err = s.claimNextGroup(1, g.ID)
	require.ErrorIs(t, err, ErrGroupBusy)
	require.Equal(t, 1, s.Groups(1)[0].NextIndex)
}

func TestGroupAndLegacyTimersIsolateFailures(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	in := benchTestGroup()
	in.Enabled = true
	g, err := s.SetGroup(1, 4, in)
	require.NoError(t, err)
	legacy, err := s.SetSchedule(1, 4, "甲", ScheduleInput{Input: in.Targets[0].Input, IntervalMinutes: 15})
	require.NoError(t, err)
	late := g.NextAt.Add(time.Hour)
	job, due := s.claimDue(late)
	require.True(t, due)
	require.Equal(t, legacy.ID, job.ID)
	require.Equal(t, 0, s.Groups(1)[0].NextIndex)
	job, due = s.claimDue(late)
	require.True(t, due)
	require.Equal(t, g.ID, job.ID)
	s.Close()

	// An unreadable single-channel store must not disable group rotation.
	require.NoError(t, os.WriteFile(s.scheduleFile(), []byte("["), 0600))
	s = New(root)
	s.StartScheduler(nil)
	job, due = s.claimDue(late.Add(30 * time.Minute))
	require.True(t, due)
	require.Equal(t, g.Targets[1].Input, job.Input)
	s.Close()

	// Invalid cursors must fail closed, not get overwritten on the next edit.
	g.NextIndex = len(g.Targets)
	require.NoError(t, saveJSON(s.groupFile(), []storedGroup{{Group: g, Project: 1, Owner: 4}}))
	require.NoError(t, os.Remove(s.scheduleFile()))
	s = New(root)
	t.Cleanup(s.Close)
	s.StartScheduler(nil)
	_, err = s.Schedules(1)
	require.Error(t, err)
	_, err = s.SetGroup(1, 4, in)
	require.Error(t, err)
	legacy, err = s.SetSchedule(1, 4, "甲", ScheduleInput{Input: in.Targets[0].Input, IntervalMinutes: 15})
	require.NoError(t, err)
	job, due = s.claimDue(legacy.NextAt)
	require.True(t, due)
	require.Equal(t, legacy.ID, job.ID)
}

func TestGroupSaveFailureNeverLaunchesUncommittedTarget(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	in := benchTestGroup()
	in.Enabled = true
	g, err := s.SetGroup(1, 4, in)
	require.NoError(t, err)
	require.NoError(t, os.Remove(s.groupFile()))
	require.NoError(t, os.Mkdir(s.groupFile(), 0700))
	_, err = s.NextGroup(1, g.ID, func(Input) (Run, error) {
		t.Fatal("manual launch without durable cursor")
		return Run{}, nil
	})
	require.Error(t, err)
	_, due := s.claimDue(g.NextAt)
	require.False(t, due)
	require.Equal(t, []Group{g}, s.Groups(1))
}
