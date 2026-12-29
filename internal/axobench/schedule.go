package axobench

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
)

const (
	minInterval = 15
	maxInterval = 7 * 24 * 60
)

type ScheduleInput struct {
	Input
	IntervalMinutes int `json:"interval_minutes"`
}

type Schedule struct {
	ID string `json:"id"`
	Input
	Channel         string    `json:"channel"`
	IntervalMinutes int       `json:"interval_minutes"`
	NextAt          time.Time `json:"next_at"`
	Error           string    `json:"error,omitempty"`
}

type storedSchedule struct {
	Schedule
	Project int `json:"project"`
	Owner   int `json:"owner"`
}

type ScheduledLauncher func(ctx context.Context, project, owner int, input Input) error

func (s *Service) scheduleFile() string { return filepath.Join(s.root, "schedules.json") }

func (s *Service) StartScheduler(launch ScheduledLauncher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.started {
		return
	}
	s.started, s.launchDue = true, launch
	s.loadGroupsLocked()
	raw, err := os.ReadFile(s.scheduleFile())
	if err == nil {
		err = json.Unmarshal(raw, &s.schedules)
		if err == nil {
			for _, row := range s.schedules {
				if row.ID == "" || row.Project <= 0 || row.Owner <= 0 || row.ChannelID == "" || row.Model == "" || row.NextAt.IsZero() ||
					row.IntervalMinutes < minInterval || row.IntervalMinutes > maxInterval || (row.CLI != "claude" && row.CLI != "codex") {
					err = errors.New("invalid schedule")
					break
				}
			}
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.schedules = nil
		s.scheduleErr = errors.New("单渠道循环配置无法读取，已停止单渠道定时测试")
	}
	if launch == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-s.closeCtx.Done():
				return
			case <-tick.C:
				s.runDue(time.Now().UTC())
			}
		}
	}()
}

func (s *Service) Schedules(project int) ([]Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	views := []Schedule{}
	for _, row := range s.schedules {
		if row.Project == project {
			views = append(views, row.Schedule)
		}
	}
	s.loadGroupsLocked()
	return views, errors.Join(s.scheduleErr, s.groupErr)
}

func (s *Service) SetSchedule(project, owner int, channel string, input ScheduleInput) (Schedule, error) {
	if input.IntervalMinutes < minInterval || input.IntervalMinutes > maxInterval {
		return Schedule{}, errors.New("循环间隔须为 15 至 10080 分钟")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.scheduleErr != nil {
		return Schedule{}, errors.New("专项循环配置不可用")
	}
	row := storedSchedule{Project: project, Owner: owner, Schedule: Schedule{ID: uuid.NewString(), Input: input.Input, Channel: channel,
		IntervalMinutes: input.IntervalMinutes, NextAt: advanceSchedule(time.Now().UTC(), input.IntervalMinutes)}}
	next := slices.Clone(s.schedules)
	if i := slices.IndexFunc(next, func(old storedSchedule) bool {
		return old.Project == project && old.ChannelID == input.ChannelID && old.Model == input.Model
	}); i == -1 {
		next = append(next, row)
	} else {
		// A new ID fences the result of any already-admitted old schedule.
		next[i] = row
	}
	if err := s.saveSchedulesLocked(next); err != nil {
		return Schedule{}, err
	}
	return row.Schedule, nil
}

func (s *Service) DeleteSchedule(project int, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scheduleErr != nil {
		return s.scheduleErr
	}
	i := slices.IndexFunc(s.schedules, func(row storedSchedule) bool { return row.Project == project && row.ID == id })
	if i < 0 {
		return ErrMissing
	}
	return s.saveSchedulesLocked(slices.Delete(slices.Clone(s.schedules), i, i+1))
}

func advanceSchedule(now time.Time, minutes int) time.Time {
	return now.Add(time.Duration(minutes) * time.Minute)
}

func (s *Service) saveSchedulesLocked(rows []storedSchedule) error {
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return errors.New("无法创建专项循环存储目录")
	}
	if err := saveJSON(s.scheduleFile(), rows); err != nil {
		return errors.New("无法保存专项循环配置")
	}
	s.schedules = rows
	return nil
}

// The two configuration stores share only admission and the native launcher.
// A nonzero revision identifies a group, including across edits of the same ID.
type scheduledJob struct {
	ID string
	Input
	Project, Owner int
	NextAt         time.Time
	groupRevision  uint64
}

// Admit a single scheduled job at a time, never catch up missed intervals, and
// commit its next due time before opening the native process.
func (s *Service) claimDue(now time.Time) (scheduledJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return scheduledJob{}, false
	}
	for _, r := range s.active {
		if r.Scheduled && r.Status == "running" {
			return scheduledJob{}, false
		}
	}
	candidate, group := -1, -1
	var earliest time.Time
	if s.scheduleErr == nil {
		for i, row := range s.schedules {
			if row.NextAt.After(now) || (!earliest.IsZero() && !row.NextAt.Before(earliest)) {
				continue
			}
			if !s.targetBusyLocked(row.Project, row.Input) {
				candidate, earliest = i, row.NextAt
			}
		}
	}
	if s.groupErr == nil {
		for i, row := range s.groups {
			if !row.Enabled || row.NextAt.After(now) || (!earliest.IsZero() && !row.NextAt.Before(earliest)) || s.groupBusyLocked(row) {
				continue
			}
			group, earliest = i, row.NextAt
		}
	}
	if group >= 0 {
		job, err := s.claimGroupLocked(group, now)
		if err != nil {
			s.groupErr = err
		}
		return job, err == nil
	}
	if candidate < 0 {
		return scheduledJob{}, false
	}
	next := slices.Clone(s.schedules)
	row := &next[candidate]
	row.NextAt, row.Error = advanceSchedule(now, row.IntervalMinutes), ""
	if err := s.saveSchedulesLocked(next); err != nil {
		// Fail closed rather than issuing requests on every tick.
		s.scheduleErr = err
		return scheduledJob{}, false
	}
	return scheduledJob{ID: row.ID, Input: row.Input, Project: row.Project, Owner: row.Owner, NextAt: row.NextAt}, true
}

func (s *Service) runDue(now time.Time) {
	row, ok := s.claimDue(now)
	if !ok {
		return
	}
	err := s.launchDue(s.closeCtx, row.Project, row.Owner, row.Input)
	if row.groupRevision != 0 {
		s.finishGroupLaunch(row, "", err)
		return
	}
	if err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		idx := slices.IndexFunc(s.schedules, func(item storedSchedule) bool { return item.ID == row.ID })
		if idx >= 0 {
			next := slices.Clone(s.schedules)
			next[idx].Error = err.Error()
			if err := s.saveSchedulesLocked(next); err != nil {
				slog.Warn("cannot save bench schedule failure", "error", err)
			}
		}
	}
}
