package axobench

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	retainedRuns           = 10
	staleWorkAge           = 24 * time.Hour
	staleWorkSweepInterval = time.Hour
)

var ErrBusy = errors.New("该渠道模型已有专项测试在运行")

// Only the native client writes in its workspace. The archive is a snapshot,
// so an open interactive window cannot change an already delivered work.
type runKey struct {
	project int
	id      string
}

func (s *Service) workDir(k runKey) string {
	return filepath.Join(s.dir(k.project), "work", k.id)
}

func (s *Service) targetBusyLocked(project int, input Input) bool {
	for k, r := range s.active {
		if k.project == project && r.ChannelID == input.ChannelID && r.Model == input.Model && r.Status == "running" {
			return true
		}
	}
	return false
}

func (s *Service) reserveRun(project int, channel string, input Input, desktop string, scheduled bool) (Run, []string, error) {
	if project <= 0 || strings.TrimSpace(input.Model) == "" || strings.HasPrefix(input.Model, "-") || strings.ContainsAny(input.Model+channel, "\r\n\x00") {
		return Run{}, nil, errors.New("无效的项目、渠道或模型")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Run{}, nil, errors.New("AXO 正在关闭")
	}
	if s.targetBusyLocked(project, input) {
		return Run{}, nil, ErrBusy
	}
	runs, err := s.listLocked(project)
	if err != nil {
		return Run{}, nil, err
	}
	var previous Run
	for _, r := range runs {
		if r.Native && r.ChannelID == input.ChannelID && r.Model == input.Model {
			previous = r
			break
		}
	}
	r := Run{ID: uuid.NewString(), ChannelID: input.ChannelID, Channel: strings.TrimSpace(channel), Model: input.Model, CLI: input.CLI,
		Status: "running", Phase: "starting", Native: true, Scheduled: scheduled, MessagesSent: new(int), CreatedAt: time.Now().UTC()}
	k := runKey{project, r.ID}
	dir := s.workDir(k)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return Run{}, nil, errors.New("无法创建专项工作目录")
	}
	var messages []string
	if s.reading {
		messages, err = s.prepareReading(project, previous, &r, dir, input.ReadingTask)
	} else {
		var prompt string
		r.Question, prompt, err = pickQuestion(desktop, previous.Question)
		if err == nil {
			messages = []string{taskQuestion(prompt)}
		}
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return Run{}, nil, err
	}
	if err := saveJSON(s.runBase(k)+".json", r); err != nil {
		_ = os.RemoveAll(dir)
		return Run{}, nil, errors.New("无法保存专项测试记录")
	}
	s.active[k] = r
	s.wg.Add(1)
	s.windows++
	return r, messages, nil
}

func (s *Service) runBase(k runKey) string { return filepath.Join(s.dir(k.project), k.id) }

func saveJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return saveFile(path, data)
}

func saveFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".bench-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return os.Rename(f.Name(), path)
}

// A message is delivered to the CLI once; its tool continuations and retries
// can generate many HTTP requests. Never mutate a pointer in a prior snapshot.
func (s *Service) messageSent(k runKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.active[k]; ok && r.Status == "running" {
		r.MessagesSent = new(*r.MessagesSent + 1)
		s.active[k] = r
	}
}

func (s *Service) observe(k runKey, serve Serve) Serve {
	return func(ctx context.Context, w http.ResponseWriter, h http.Header, body []byte) {
		if isTitleTurn(body) {
			// Keep normal routing, execution logs and live counts. The title
			// cannot settle the task, overwrite its error or consume a tool turn.
			serve(ctx, w, h, body)
			return
		}
		s.mu.Lock()
		r, tracked := s.active[k]
		tracked = tracked && r.Status == "running"
		if tracked {
			r.Requests++
			r.pending++
			r.Phase = "request"
			s.active[k] = r
		}
		s.mu.Unlock()
		if !tracked {
			serve(ctx, w, h, body)
			return
		}
		out := turnWriter{ResponseWriter: w, requireText: s.reading}
		// The HTTP server also uses a transport abort to report broken SSE.
		// Account for that path without recovering or changing the wire result.
		defer func() { s.finishTurn(k, r.Requests, out.result()) }()
		serve(ctx, &out, h, body)
	}
}

func (s *Service) finishTurn(k runKey, seq int, result turnResult) {
	var notify func()
	defer func() {
		if notify != nil {
			notify()
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	r, tracked := s.active[k]
	if !tracked || r.Status != "running" {
		return
	}
	r.pending--
	if seq > r.lastTurn {
		r.lastTurn, r.HTTPStatus, r.Error = seq, result.status, result.problem
		r.finalReply = result.complete && !result.tools
	}
	if r.pending == 0 {
		r.Phase = "waiting"
	}
	if result.complete {
		r.Responses++
		if result.tools {
			r.ToolRounds++
		}
		if result.toolCallsKnown {
			r.ToolCalls += result.toolCalls
			if !r.toolCallsUnknown {
				r.ToolCallsKnown = true
			}
		} else {
			r.toolCallsUnknown = true
			r.ToolCallsKnown = false
			r.ToolCalls = 0
		}
	}
	s.active[k] = r
	// A tool turn or HTTP 200 alone does not attest to the work. Scheduled
	// jobs additionally require the native client to exit successfully.
	if !s.reading && !r.Scheduled && r.pending == 0 && r.finalReply {
		if html := deliveredHTML(s.workDir(k)); html != nil {
			notify = s.finishLocked(k, r, "completed", "", html)
		}
	}
}

// Windows can hold a handle briefly after a child exits. Leave persistent
// failures to the keepalive-only stale workspace sweep.
func removeDirWithRetry(dir string) error {
	for range 6 {
		if err := os.RemoveAll(dir); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return os.RemoveAll(dir)
}

func (s *Service) closeRun(k runKey, runErr error, shutdown bool) {
	defer s.wg.Done()
	var notify func()
	s.mu.Lock()
	if r, exists := s.active[k]; exists && r.Status == "running" {
		status, reason := "failed", r.Error
		var html []byte
		switch {
		case shutdown:
			status, reason = "stopped", "AXO 已关闭，原生任务未完成"
		case r.Requests == 0 && runErr == nil && !r.Scheduled && !s.reading:
			status, reason = "stopped", "终端在发送请求前关闭"
		case reason != "":
		case runErr != nil:
			reason = runErr.Error()
		case r.Responses == 0 || !r.finalReply || r.pending != 0:
			reason = "原生任务未收到最终回复"
		case s.reading && r.TaskMessageCount > 1 && r.Responses < r.TaskMessageCount:
			reason = "原生任务未完成全部跟进消息"
		default:
			status = "completed"
		}
		// A native client can finish writing the page and then lose the
		// connection during visual checks. Only snapshot after it exits;
		// a saved file never converts an interrupted turn into a success.
		if !s.reading && !shutdown && (status == "completed" || r.ToolRounds > 0) {
			html = deliveredHTML(s.workDir(k))
			if html == nil && status == "completed" {
				status, reason = "failed", "没有找到可归档的单文件 HTML；详情见原生客户端"
			}
		}
		notify = s.finishLocked(k, r, status, reason, html)
	}
	s.windows--
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	if !shutdown || s.reading {
		// The window has exited; never clean a work directory it still owns.
		if err := removeDirWithRetry(s.workDir(k)); err != nil {
			slog.Warn("cannot remove finished bench workspace", "run", k.id, "error", err)
		}
	}
}

func (s *Service) finishLocked(k runKey, r Run, status, problem string, html []byte) func() {
	if html != nil {
		if err := saveFile(s.runBase(k)+".html", html); err == nil {
			r.Artifact = true
		} else {
			status, problem = "failed", "无法归档已交付的作品"
		}
	}
	if !r.ToolCallsKnown {
		r.ToolCalls = 0
	}
	now := time.Now().UTC()
	r.Status, r.Phase, r.Error, r.FinishedAt = status, "", problem, &now
	if err := saveJSON(s.runBase(k)+finalRunSuffix, r); err != nil {
		slog.Error("cannot save bench result", "run", k.id, "error", err)
		// Keep an observable result for the remainder of this server run;
		// the initial durable record will be marked stopped after a restart.
		r.Status, r.Error = "failed", "无法写入专项测试结果"
		s.active[k] = r
		return nil
	}
	delete(s.active, k)
	delete(s.health, k.project)
	s.pruneLocked(k.project, r)
	if fn := s.onCompleted; fn != nil && r.Status == "completed" && r.Native && r.Responses > 0 {
		return func() { fn(k.project, r) }
	}
	return nil
}

func (s *Service) pruneLocked(project int, finished Run) {
	runs, err := s.listLocked(project)
	if err != nil {
		return
	}
	// Do not let a failing task evict the samples used for its averages.
	var samples, other int
	for _, r := range runs {
		if !r.Native || r.ChannelID != finished.ChannelID || r.Model != finished.Model || r.TaskID != finished.TaskID || r.Status == "running" {
			continue
		}
		count := &other
		if s.reading && r.TaskID != "" && r.Status == "completed" {
			count = &samples
		}
		*count++
		if *count > retainedRuns {
			if err := s.deleteRun(project, r.ID); err != nil {
				slog.Warn("cannot prune bench result", "run", r.ID, "error", err)
			}
		}
	}
}

// Started once when constructing the keepalive service. Interactive benchmark
// windows can outlive their archived result and are never swept.
func (s *Service) startWorkspaceCleanup() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.cleanupStaleWork(time.Now())
		tick := time.NewTicker(staleWorkSweepInterval)
		defer tick.Stop()
		for {
			select {
			case <-s.closeCtx.Done():
				return
			case now := <-tick.C:
				s.cleanupStaleWork(now)
			}
		}
	}()
}

func (s *Service) isActiveRun(k runKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.active[k]
	return ok
}

func (s *Service) cleanupStaleWork(now time.Time) int {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		if entry.Type() != fs.ModeDir {
			continue
		}
		name := entry.Name()
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 || strconv.Itoa(pid) != name {
			continue
		}
		removed += s.cleanupProjectWork(pid, now)
	}
	return removed
}

func (s *Service) cleanupProjectWork(project int, now time.Time) int {
	if !s.reading || project <= 0 {
		return 0
	}
	workRoot := filepath.Join(s.dir(project), "work")
	rootInfo, err := os.Lstat(workRoot)
	if err != nil || rootInfo.Mode().Type() != fs.ModeDir {
		return 0
	}
	entries, err := os.ReadDir(workRoot)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		if !isCanonicalUUID(name) {
			continue
		}
		k := runKey{project, name}
		if s.isActiveRun(k) {
			continue
		}
		path := filepath.Join(workRoot, name)
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Type() != fs.ModeDir {
			continue
		}
		if now.Sub(info.ModTime()) <= staleWorkAge || !workspaceIdleSince(path, now.Add(-staleWorkAge)) {
			continue
		}
		if s.isActiveRun(k) {
			continue
		}
		// Re-verify real directory immediately before removal.
		info, err = os.Lstat(path)
		if err != nil || info.Mode().Type() != fs.ModeDir {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			slog.Warn("cannot remove stale bench workspace", "project", project, "run", name, "error", err)
			continue
		}
		removed++
	}
	return removed
}

func workspaceIdleSince(root string, before time.Time) bool {
	// Skip links and junctions; an unreadable subtree is not evidence of idleness.
	return filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.ModTime().Before(before) {
			return ErrBusy
		}
		return nil
	}) == nil
}

func deliveredHTML(dir string) []byte {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	if data := readWorkHTML(root, "index.html"); data != nil {
		return data
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil
	}
	var name string
	for _, entry := range entries {
		if entry.Name() == "index.html" || !entry.Type().IsRegular() || !strings.EqualFold(filepath.Ext(entry.Name()), ".html") {
			continue
		}
		if name != "" {
			return nil // Do not choose between several candidate works.
		}
		name = entry.Name()
	}
	if name == "" {
		return nil
	}
	return readWorkHTML(root, name)
}

func readWorkHTML(root *os.Root, name string) []byte {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return nil
	}
	f, err := root.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (4<<20)+1))
	if err != nil || !isHTMLDocument(string(data)) {
		return nil
	}
	return data
}

const desktopQuestionName = "测试题.txt"

var manualDestination = regexp.MustCompile(`(?im)[a-z]:[\\/][^\r\n` + "`" + `]*?AI_Bench[\\/]entries[\\/][^\r\n` + "`" + `]*?\.html`)

func pickQuestion(desktop, previous string) (string, string, error) {
	dir := filepath.Join(desktop, "AXO 专项题库")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", errors.New("无法读取桌面 AXO 专项题库")
	}
	var files []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.EqualFold(filepath.Ext(entry.Name()), ".txt") {
			files = append(files, entry.Name())
		}
	}
	if len(files) == 0 {
		text, err := desktopQuestion(desktop)
		return desktopQuestionName, text, err
	}
	// The name survives process restarts and changes to unrelated questions.
	var index int
	if i, ok := slices.BinarySearch(files, previous); ok {
		index = (i + 1) % len(files)
	} else if i < len(files) {
		index = i
	}
	name := files[index]
	text, err := readQuestion(filepath.Join(dir, name))
	return name, text, err
}

func taskQuestion(text string) string {
	// Keep the desktop question itself unchanged. Supply this run's delivery
	// contract in place of the hand-managed gallery destination and identity.
	text = manualDestination.ReplaceAllString(text, "index.html")
	text = strings.NewReplacer(
		"<你当前对话窗口所走的axo渠道>", "AXO 自动归档",
		"<你的模型名字>", "AXO 自动归档",
	).Replace(text)
	return "交付：在当前工作目录保存一份完整的 HTML（建议 index.html）。AXO 按选定的渠道和模型归档，无须查询渠道身份或用它给文件命名。不要写入旧 AI_Bench。" +
		"如需截图自检，原图留在本地检查，优先回传精简缩略图或局部，避免把多张全尺寸截图反复带入后续对话。其余题意不变。\n\n" + text
}
