package axobench

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrGroupBusy = errors.New("该分组已有任务在运行")

type GroupTarget struct {
	Input
	Channel string `json:"channel"`
}

type Group struct {
	ID              string        `json:"id"`
	Name            string        `json:"name"`
	Enabled         bool          `json:"enabled"`
	IntervalMinutes int           `json:"interval_minutes"`
	Targets         []GroupTarget `json:"targets"`
	NextIndex       int           `json:"next_index"`
	NextAt          time.Time     `json:"next_at,omitzero"`
	Error           string        `json:"error,omitempty"`
}

type storedGroup struct {
	Group
	Project int `json:"project"`
	Owner   int `json:"owner"`

	// Only this process can own a launch or a live native run. Preserve both
	// across edits, even if the running target is removed from the group.
	revision  uint64
	launching bool
	runID     string
}

func validateGroup(g Group) error {
	if strings.TrimSpace(g.Name) == "" || strings.ContainsAny(g.Name, "\r\n\x00") {
		return errors.New("请填写分组名称")
	}
	if g.IntervalMinutes < minInterval || g.IntervalMinutes > maxInterval {
		return errors.New("循环间隔须为 15 至 10080 分钟")
	}
	if len(g.Targets) == 0 {
		return errors.New("请至少选择一个渠道和模型")
	}
	// Rotation, busy checks and history all identify a target by channel/model,
	// independent of which native client is selected to exercise it.
	seen := make(map[[2]string]bool, len(g.Targets))
	for _, target := range g.Targets {
		// Use the canonical full GID as the same-channel exclusion key.
		id, ok := strings.CutPrefix(target.ChannelID, "gid://axonhub/Channel/")
		n, err := strconv.Atoi(id)
		if !ok || err != nil || n <= 0 || strconv.Itoa(n) != id || strings.TrimSpace(target.Channel) == "" ||
			strings.TrimSpace(target.Model) == "" || strings.HasPrefix(target.Model, "-") ||
			strings.ContainsAny(target.Model, "\r\n\x00") || (target.CLI != "codex" && target.CLI != "claude") {
			return errors.New("请检查分组的渠道、模型和客户端")
		}
		key := [2]string{target.ChannelID, target.Model}
		if seen[key] {
			return errors.New("同一分组中不能重复添加相同的测试目标")
		}
		seen[key] = true
	}
	return nil
}

func (s *Service) groupFile() string { return filepath.Join(s.root, "groups.json") }

// Loading is independent of CLI availability: a saved group can be paused or
// removed even on a machine where the scheduler was not started.
func (s *Service) loadGroupsLocked() {
	if s.groups != nil || s.groupErr != nil {
		return
	}
	raw, err := os.ReadFile(s.groupFile())
	if errors.Is(err, os.ErrNotExist) {
		s.groups = []storedGroup{}
		return
	}
	var rows []storedGroup
	if err == nil {
		err = json.Unmarshal(raw, &rows)
	}
	seen := make(map[string]bool, len(rows))
	for i, row := range rows {
		if row.ID == "" || seen[row.ID] || row.Project <= 0 || row.Owner <= 0 || validateGroup(row.Group) != nil ||
			row.NextIndex < 0 || row.NextIndex >= len(row.Targets) || row.Enabled == row.NextAt.IsZero() {
			err = errors.New("invalid bench group")
			break
		}
		seen[row.ID] = true
		rows[i].revision = 1
	}
	if err != nil || rows == nil {
		s.groupErr = errors.New("分组配置无法读取，已停止分组调度")
		return
	}
	s.groups = rows
}

func (s *Service) saveGroupsLocked(rows []storedGroup) error {
	if os.MkdirAll(s.root, 0700) != nil || saveJSON(s.groupFile(), rows) != nil {
		return errors.New("无法保存分组配置")
	}
	s.groups, s.groupErr = rows, nil
	return nil
}

func (s *Service) Groups(project int) []Group {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadGroupsLocked()
	views := []Group{}
	for _, row := range s.groups {
		if row.Project == project {
			g := row.Group
			g.Targets = slices.Clone(g.Targets)
			views = append(views, g)
		}
	}
	return views
}

func (s *Service) groupIndexLocked(project int, id string) int {
	return slices.IndexFunc(s.groups, func(row storedGroup) bool { return row.Project == project && row.ID == id })
}

func (s *Service) SetGroup(project, owner int, g Group) (Group, error) {
	g.Name = strings.TrimSpace(g.Name)
	if err := validateGroup(g); err != nil {
		return Group{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadGroupsLocked()
	if s.closed || s.groups == nil || project <= 0 || owner <= 0 {
		return Group{}, errors.New("分组配置不可用")
	}
	// The caller supplies configuration only. Carry the next target through
	// reordering and pause/resume; never accept a caller-provided cursor.
	g.NextIndex, g.NextAt, g.Error = 0, time.Time{}, ""
	var row storedGroup
	idx := len(s.groups)
	if g.ID == "" {
		g.ID = uuid.NewString()
	} else {
		idx = s.groupIndexLocked(project, g.ID)
		if idx < 0 {
			return Group{}, ErrMissing
		}
		row = s.groups[idx]
		wanted := row.Targets[row.NextIndex].Input
		if i := slices.IndexFunc(g.Targets, func(t GroupTarget) bool {
			return t.ChannelID == wanted.ChannelID && t.Model == wanted.Model
		}); i >= 0 {
			g.NextIndex = i
		}
		if g.Enabled && row.Enabled && g.IntervalMinutes == row.IntervalMinutes {
			g.NextAt = row.NextAt
		}
	}
	if g.Enabled && g.NextAt.IsZero() {
		g.NextAt = advanceSchedule(time.Now().UTC(), g.IntervalMinutes)
	}
	row.Group, row.Project, row.Owner = g, project, owner
	row.Targets = slices.Clone(g.Targets)
	row.revision++
	next := make([]storedGroup, max(len(s.groups), idx+1))
	copy(next, s.groups)
	next[idx] = row
	if err := s.saveGroupsLocked(next); err != nil {
		return Group{}, err
	}
	return g, nil
}

func (s *Service) DeleteGroup(project int, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadGroupsLocked()
	if s.closed || s.groups == nil {
		return errors.New("分组配置不可用")
	}
	idx := s.groupIndexLocked(project, id)
	if idx < 0 {
		return ErrMissing
	}
	return s.saveGroupsLocked(slices.Delete(slices.Clone(s.groups), idx, idx+1))
}

func (s *Service) groupBusyLocked(row storedGroup) bool {
	return row.launching || (row.runID != "" && s.active[runKey{row.Project, row.runID}].Status == "running") ||
		s.targetBusyLocked(row.Project, row.Targets[row.NextIndex].Input)
}

// Commit before calling out to channel validation or the CLI. A failed target
// consumes its turn too, so a stale channel cannot strand the rest of the group.
func (s *Service) claimGroupLocked(idx int, now time.Time) (scheduledJob, error) {
	next := slices.Clone(s.groups)
	row := &next[idx]
	target := row.Targets[row.NextIndex]
	row.NextIndex = (row.NextIndex + 1) % len(row.Targets)
	if row.Enabled {
		row.NextAt = advanceSchedule(now, row.IntervalMinutes)
	}
	row.launching, row.runID, row.Error = true, "", ""
	if err := s.saveGroupsLocked(next); err != nil {
		return scheduledJob{}, err
	}
	return scheduledJob{ID: row.ID, Input: target.Input, Project: row.Project, Owner: row.Owner,
		NextAt: row.NextAt, groupRevision: row.revision}, nil
}

func (s *Service) claimNextGroup(project int, id string) (scheduledJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadGroupsLocked()
	if s.closed || s.groups == nil {
		return scheduledJob{}, errors.New("分组配置不可用")
	}
	idx := s.groupIndexLocked(project, id)
	if idx < 0 {
		return scheduledJob{}, ErrMissing
	}
	if s.groupBusyLocked(s.groups[idx]) {
		return scheduledJob{}, ErrGroupBusy
	}
	return s.claimGroupLocked(idx, time.Now().UTC())
}

// NextGroup is a manual, interactive launch even when the timer is off.
func (s *Service) NextGroup(project int, id string, launch func(Input) (Run, error)) (Run, error) {
	job, err := s.claimNextGroup(project, id)
	if err != nil {
		return Run{}, err
	}
	run, err := launch(job.Input)
	s.finishGroupLaunch(job, run.ID, err)
	return run, err
}

func (s *Service) finishGroupLaunch(job scheduledJob, runID string, launchErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.groupIndexLocked(job.Project, job.ID)
	if idx < 0 {
		return // Deleted during launch. The run archive is independent.
	}
	row := &s.groups[idx]
	row.launching = false
	if launchErr == nil {
		// Manual launches return the exact run ID. The original scheduler
		// callback returns only an error and admits one scheduled run at a time.
		if runID == "" {
			for k, run := range s.active {
				if run.Scheduled && k.project == job.Project && run.Status == "running" && run.ChannelID == job.ChannelID && run.Model == job.Model {
					runID = k.id
					break
				}
			}
		}
		row.runID = runID
		return
	}
	if row.revision != job.groupRevision {
		return // Do not attach a stale error to an edited configuration.
	}
	target := row.Targets[(row.NextIndex+len(row.Targets)-1)%len(row.Targets)]
	row.Error = fmt.Sprintf("%s · %s：%v", target.Channel, target.Model, launchErr)
	if err := s.saveGroupsLocked(s.groups); err != nil {
		slog.Warn("cannot save bench group failure", "error", err)
	}
}
