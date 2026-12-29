// Package axobench runs native-client benchmarks and stores their results locally.
package axobench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type Input struct {
	ChannelID   string `json:"channel_id"`
	Model       string `json:"model"`
	CLI         string `json:"cli"`
	ReadingTask int    `json:"-"` // One manual keepalive launch, never part of a schedule or group.
}

type Run struct {
	ID               string     `json:"id"`
	ChannelID        string     `json:"channel_id"`
	Channel          string     `json:"channel"`
	Model            string     `json:"model"`
	CLI              string     `json:"cli"`
	Status           string     `json:"status"`
	CreatedAt        time.Time  `json:"created_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	Error            string     `json:"error,omitempty"`
	Artifact         bool       `json:"artifact"`
	Requests         int        `json:"requests"`
	MessagesSent     *int       `json:"messages_sent,omitempty"` // Actual task inputs, nil on pre-counter archives.
	Native           bool       `json:"native,omitempty"`
	Scheduled        bool       `json:"scheduled,omitempty"`
	Question         string     `json:"question,omitempty"`
	PaperID          string     `json:"paper_id,omitempty"`
	TaskNumber       int        `json:"task_number,omitempty"`
	TaskID           string     `json:"task_id,omitempty"`
	TaskCategory     string     `json:"task_category,omitempty"`
	TaskMessageCount int        `json:"task_message_count,omitempty"`
	Phase            string     `json:"phase,omitempty"`
	Responses        int        `json:"responses,omitempty"`
	ToolRounds       int        `json:"tool_rounds,omitempty"`
	ToolCalls        int        `json:"tool_calls"`
	ToolCallsKnown   bool       `json:"tool_calls_known"`
	HTTPStatus       int        `json:"http_status,omitempty"`

	pending          int
	lastTurn         int
	finalReply       bool
	toolCallsUnknown bool
}

type Event struct {
	Seq  int    `json:"seq"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}
type Detail struct {
	Run    Run     `json:"run"`
	Events []Event `json:"events"`
}
type Serve func(context.Context, http.ResponseWriter, http.Header, []byte)

const finalRunSuffix = ".result"

var ErrMissing = errors.New("未找到本项目的测试记录")
var ErrNotFinished = errors.New("只能删除已结束的专项测试记录")

type Service struct {
	root        string
	reader      *Service
	reading     bool
	health      map[int]map[string][]ReadingSample
	mu          sync.Mutex
	windows     int
	active      map[runKey]Run
	schedules   []storedSchedule
	scheduleErr error
	groups      []storedGroup
	groupErr    error
	launchDue   ScheduledLauncher
	onCompleted func(int, Run)
	batchStart  batchStarter
	started     bool
	closed      bool
	wg          sync.WaitGroup
	closeCtx    context.Context
	closeCancel context.CancelFunc
	renderCover func(context.Context, string) ([]byte, error)
	coverMu     sync.Mutex
	covers      map[string]*coverCall
	coverSlots  chan struct{}
	// Cache only availability for immutable, pre-checkpoint archives, never the HTML.
	savedWork sync.Map // project-scoped events path -> bool
}

func New(root string) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		root:        root,
		active:      make(map[runKey]Run),
		closeCtx:    ctx,
		closeCancel: cancel,
		renderCover: captureCover,
		coverSlots:  make(chan struct{}, 1),
	}
}

// OnCompleted is installed before starting the scheduler. It receives only a
// newly committed result, never a tool round, archive read or resume.
func (s *Service) OnCompleted(fn func(int, Run)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onCompleted = fn
}

func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.closeCancel()
	reader := s.reader
	s.mu.Unlock()
	if reader != nil {
		reader.Close()
	}
	s.wg.Wait()
}
func (s *Service) dir(project int) string { return filepath.Join(s.root, fmt.Sprint(project)) }

// DeleteRun removes one finished archive, never the gateway request log.
func (s *Service) DeleteRun(project int, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteRun(project, id)
}

func (s *Service) deleteRun(project int, id string) error {
	if project <= 0 {
		return ErrMissing
	}
	r, err := s.recordLocked(project, id)
	if err != nil {
		return err
	}
	if r.Status != "completed" && r.Status != "failed" && r.Status != "stopped" {
		return ErrNotFinished
	}

	// Keep the summary until all sidecars are gone. Older runs can have
	// only an events file, even when an HTML preview is available.
	base := filepath.Join(s.dir(project), r.ID)
	files := [...]string{base + ".html", base + ".png", base + ".events", base + finalRunSuffix, base + ".json"}
	for _, path := range files {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("无法访问专项测试文件")
		}
	}
	s.savedWork.Delete(base + ".events")
	for _, path := range files {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("删除专项测试文件: %w", err)
		}
	}
	delete(s.active, runKey{project, id})
	delete(s.health, project)
	return nil
}

func (s *Service) List(project int) ([]Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	runs, err := s.listLocked(project)
	if err != nil {
		return nil, err
	}
	for i := range runs {
		s.includeSavedWork(project, &runs[i], nil)
	}
	return runs, nil
}

func (s *Service) listLocked(project int) ([]Run, error) {
	runs := []Run{}
	entries, err := os.ReadDir(s.dir(project))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		r, err := s.recordLocked(project, id)
		if err == nil {
			runs = append(runs, r)
		}
	}
	slices.SortFunc(runs, func(a, b Run) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return runs, nil
}
func (s *Service) record(project int, id string) (Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recordLocked(project, id)
}

func (s *Service) recordLocked(project int, id string) (Run, error) {
	if r, ok := s.active[runKey{project, id}]; ok {
		return r, nil
	}
	var r Run
	u, err := uuid.Parse(id)
	if err != nil || id != u.String() {
		return r, ErrMissing
	}
	finalPath := filepath.Join(s.dir(project), id+finalRunSuffix)
	raw, err := os.ReadFile(finalPath)
	if err == nil {
		if json.Unmarshal(raw, &r) != nil || r.ID != id {
			return Run{}, ErrMissing
		}
		return r, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Run{}, ErrMissing
	}
	raw, err = os.ReadFile(filepath.Join(s.dir(project), id+".json"))
	if err != nil || json.Unmarshal(raw, &r) != nil || r.ID != id {
		return Run{}, ErrMissing
	}
	if r.Native && r.Status == "running" {
		r.Status, r.Phase, r.Error = "stopped", "", "AXO 已重启，原生任务未完成"
	}
	return r, nil
}
func (s *Service) Get(project int, id string, after int) (Detail, error) {
	r, err := s.record(project, id)
	if err != nil {
		return Detail{}, err
	}
	if r.Native {
		return Detail{Run: r, Events: []Event{}}, nil
	}
	events, err := readEvents(filepath.Join(s.dir(project), id+".events"))
	if err != nil {
		return Detail{Run: r}, errors.New("无法读取任务日志")
	}
	s.includeSavedWork(project, &r, events)
	return Detail{Run: r, Events: pageEvents(events, after)}, nil
}
func pageEvents(events []Event, after int) []Event {
	// Events are immutable. Expose only the published prefix, never the next append slot.
	if after >= len(events) {
		return []Event{}
	}
	return events[max(0, after):len(events):len(events)]
}
func (s *Service) Artifact(project int, id string) (string, error) {
	r, err := s.record(project, id)
	if err != nil {
		return "", ErrMissing
	}
	if !r.Artifact {
		if r.canRecoverWork() {
			events, err := readEvents(filepath.Join(s.dir(project), id+".events"))
			if err == nil {
				if html := confirmedWork(r.CLI, events); html != "" {
					return html, nil
				}
			}
		}
		return "", ErrMissing
	}
	data, err := os.ReadFile(filepath.Join(s.dir(project), id+".html"))
	if err != nil {
		return "", ErrMissing
	}
	return string(data), nil
}
