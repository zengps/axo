package biz

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// ChannelCheck identifies one accepted execution or one finished native run.
// Never retain prompts, replies, credentials or client sessions here.
type ChannelCheck struct {
	Project int    `json:"project"`
	Channel int    `json:"channel"`
	Model   string `json:"model"`
	ID      string `json:"id"`
	At      int64  `json:"at"`
}

const maxCheckHistory = 4096

type checkHistory struct {
	writer sync.Mutex // serialize commits without blocking previews during file I/O
	mu     sync.RWMutex
	path   string
	rows   []ChannelCheck
}

// OpenCheckHistory restores display samples only. A restart must never pay off
// new failures with old checks. Called before the first request or scheduled job.
func (h *GroupFailoverHealth) OpenCheckHistory(path string) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var rows []ChannelCheck
	if err == nil {
		if err := json.Unmarshal(data, &rows); err != nil {
			return err
		}
	}
	h.checks.path = path
	h.checks.rows = rows[max(0, len(rows)-maxCheckHistory):]
	return nil
}

func (s *checkHistory) save() error {
	f, err := os.CreateTemp(filepath.Dir(s.path), ".checks-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	writeErr := json.NewEncoder(f).Encode(s.rows)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}

// ConfirmCheck is called only after the caller has judged the final answer.
// Each accepted dispatch pays one recovery step; its execution ID makes storage
// and retries of that result idempotent.
func (h *GroupFailoverHealth) ConfirmCheck(ctx context.Context, check ChannelCheck, started, now time.Time) {
	if h == nil || check.Project <= 0 || check.Channel <= 0 || check.Model == "" || check.ID == "" || ctx.Err() != nil || started.IsZero() || now.Before(started) {
		return
	}
	check.At = now.UnixNano()
	runAfterCommit(ctx, func(context.Context) {
		s := &h.checks
		s.writer.Lock()
		defer s.writer.Unlock()
		cutoff := now.Add(-24 * time.Hour).UnixNano()
		s.mu.RLock()
		for _, prev := range s.rows {
			if prev.Project == check.Project && prev.ID == check.ID {
				s.mu.RUnlock()
				return
			}
		}
		s.mu.RUnlock()
		s.mu.Lock()
		s.rows = slices.DeleteFunc(s.rows, func(c ChannelCheck) bool { return c.At < cutoff })
		if len(s.rows) >= maxCheckHistory {
			s.rows = s.rows[1:]
		}
		s.rows = append(s.rows, check)
		s.mu.Unlock()
		h.recover(groupFailoverTarget{check.Channel, check.Model}, "", true, started, now)
		if s.path != "" {
			if err := s.save(); err != nil {
				slog.Warn("cannot persist channel check history", "error", err)
			}
		}
	})
}

// RecentHealthWeight is display-only. Routing already ages failure debt and
// applies successes at delivery; feeding the rolling rate back would pay twice.
func RecentHealthWeight(age time.Duration) float64 {
	return math.Exp2(-max(0, age.Hours()))
}

type CheckSummary struct {
	Count  int
	Weight float64
}

// RecentChecks takes one project-scoped snapshot per preview, not per member.
func (h *GroupFailoverHealth) RecentChecks(project int, at time.Time) map[int]map[string]CheckSummary {
	if h == nil {
		return nil
	}
	start, end := at.Add(-24*time.Hour).UnixNano(), at.UnixNano()
	s := &h.checks
	s.mu.RLock()
	defer s.mu.RUnlock()
	counts := make(map[int]map[string]CheckSummary)
	for _, row := range s.rows {
		if row.Project != project || row.At < start || row.At > end {
			continue
		}
		if counts[row.Channel] == nil {
			counts[row.Channel] = make(map[string]CheckSummary)
		}
		summary := counts[row.Channel][row.Model]
		summary.Count++
		summary.Weight += RecentHealthWeight(time.Duration(end - row.At))
		counts[row.Channel][row.Model] = summary
	}
	return counts
}
