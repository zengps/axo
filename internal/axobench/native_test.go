package axobench

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNativeDeliveryRequiresFinalReplyAndFile(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	var passed []string
	s.OnCompleted(func(project int, result Run) {
		require.Equal(t, 1, project)
		require.True(t, result.Artifact)
		passed = append(passed, result.ID)
	})
	desktop := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("题目"), 0600))
	input := Input{ChannelID: "1", CLI: "codex", Model: "model"}
	run, _, err := s.reserveRun(1, "test", input, desktop, false)
	require.NoError(t, err)
	k := runKey{1, run.ID}
	t.Cleanup(func() { s.closeRun(k, nil, false) })
	_, _, err = s.reserveRun(1, "test", input, desktop, false)
	require.ErrorIs(t, err, ErrBusy)
	s.messageSent(k)
	require.Zero(t, *run.MessagesSent, "the original snapshot must stay immutable")

	const html = "<!doctype html><html><body>work</body></html>"
	require.NoError(t, os.WriteFile(filepath.Join(s.workDir(k), "index.html"), []byte(html), 0600))
	send := func(chunks ...string) Run {
		t.Helper()
		s.observe(k, func(_ context.Context, w http.ResponseWriter, _ http.Header, _ []byte) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.(http.Flusher).Flush()
			for _, c := range chunks {
				_, err := w.Write([]byte(c))
				require.NoError(t, err)
			}
		})(t.Context(), httptest.NewRecorder(), nil, nil)
		r, err := s.record(1, run.ID)
		require.NoError(t, err)
		return r
	}
	r := send("event: response.output_item.added\ndata: {\"item\":{\"type\":\"function_call\"}}\n\n", "event: response.completed\ndata: {\"response\":{\"status\":\"completed\"}}\n\n")
	require.Equal(t, "running", r.Status)
	require.Equal(t, 1, r.Responses)
	require.Equal(t, 1, r.ToolRounds)
	_, err = s.Artifact(1, run.ID)
	require.ErrorIs(t, err, ErrMissing)
	r = send(": keepalive\n\n", "event: response.output_text.delta\ndata: {\"delta\":\"部分输出\"}\n\n", "event: response.completed\n\n")
	require.Equal(t, "running", r.Status)
	require.NotEmpty(t, r.Error)
	require.Equal(t, 1, r.Responses)
	require.Empty(t, passed)
	r = send("event: response.com", "pleted\ndata: {\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\"}]}}\n\n")
	require.Equal(t, "completed", r.Status)
	require.Equal(t, 3, r.Requests)
	require.Equal(t, 2, r.Responses)
	require.Equal(t, 1, *r.MessagesSent, "a tool continuation and retry are not new prompts")
	require.Equal(t, []string{run.ID}, passed)
	require.True(t, r.Artifact)
	// Once archived, further edits in the interactive window cannot rewrite it.
	require.NoError(t, os.WriteFile(filepath.Join(s.workDir(k), "index.html"), []byte("different"), 0600))
	got, err := s.Artifact(1, run.ID)
	require.NoError(t, err)
	require.Equal(t, html, got)
	_, err = s.Artifact(2, run.ID)
	require.ErrorIs(t, err, ErrMissing)
}

func TestNativeParallelTitleNeverSettlesToolTurn(t *testing.T) {
	for _, order := range []string{"title first", "title last", "title fails"} {
		t.Run(order, func(t *testing.T) {
			s := New(t.TempDir())
			t.Cleanup(s.Close)
			desktop := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("inventory"), 0600))
			run, _, err := s.reserveRun(1, "test", Input{ChannelID: "1", CLI: "codex", Model: "model"}, desktop, false)
			require.NoError(t, err)
			k := runKey{1, run.ID}
			t.Cleanup(func() { s.closeRun(k, nil, false) })
			file := filepath.Join(s.workDir(k), "index.html")
			require.NoError(t, os.WriteFile(file, []byte("<!doctype html><html><body>draft</body></html>"), 0600))
			const title = `{"client_metadata":{"x-codex-turn-metadata":"{\"thread_source\":\"thread_title\"}"}}`
			const user = `{"client_metadata":{"x-codex-turn-metadata":"{\"thread_source\":\"user\"}"},"input":"thread_title"}`
			const final = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message"}]}}`
			const tool = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"custom_tool_call","call_id":"write"}]}}`
			send := func(body, reply string, during func()) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				s.observe(k, func(_ context.Context, dest http.ResponseWriter, _ http.Header, _ []byte) {
					if during != nil {
						during()
					}
					if reply == "" {
						dest.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					dest.Header().Set("Content-Type", "text/event-stream")
					_, err := io.WriteString(dest, "event: response.completed\ndata: "+reply+"\n\n")
					require.NoError(t, err)
				})(t.Context(), w, nil, []byte(body))
				return w
			}
			main := func() { send(user, tool, nil) }
			switch order {
			case "title first":
				send(user, tool, func() { require.Contains(t, send(title, final, nil).Body.String(), final) })
			case "title last":
				require.Contains(t, send(title, final, main).Body.String(), final)
			case "title fails":
				main()
				require.Equal(t, http.StatusServiceUnavailable, send(title, "", nil).Code)
			}
			current, err := s.record(1, run.ID)
			require.NoError(t, err)
			require.Equal(t, "running", current.Status)
			require.Empty(t, current.Error)
			require.False(t, current.Artifact)
			const done = "<!doctype html><html><body>reviewed</body></html>"
			require.NoError(t, os.WriteFile(file, []byte(done), 0600))
			send(user, final, nil)
			current, err = s.record(1, run.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", current.Status)
			require.Equal(t, 2, current.Responses)
			require.Equal(t, 1, current.ToolCalls)
			got, err := s.Artifact(1, run.ID)
			require.NoError(t, err)
			require.Equal(t, done, got)
		})
	}
}

func TestNativeRetentionAndQuestionRotation(t *testing.T) {
	root, desktop := t.TempDir(), t.TempDir()
	bank := filepath.Join(desktop, "AXO 专项题库")
	require.NoError(t, os.Mkdir(bank, 0700))
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "ignore.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(bank, name), []byte(name), 0600))
	}
	input := Input{ChannelID: "account-a", CLI: "claude", Model: "model"}
	var oldest string
	for i := range 13 {
		// The question cursor comes from the last saved run, not process memory.
		s := New(root)
		r, messages, err := s.reserveRun(1, "same name", input, desktop, false)
		if err == nil {
			s.closeRun(runKey{1, r.ID}, nil, false)
		}
		s.Close()
		require.NoError(t, err)
		if i == 0 {
			oldest = r.ID
		}
		want := []string{"a.txt", "b.txt", "c.txt"}[i%3]
		require.Equal(t, want, r.Question)
		require.Contains(t, messages[0], want)
	}
	s := New(root)
	t.Cleanup(s.Close)
	input.ChannelID = "account-b"
	r, _, err := s.reserveRun(1, "same name", input, desktop, false)
	require.NoError(t, err)
	s.closeRun(runKey{1, r.ID}, nil, false)
	require.Equal(t, "a.txt", r.Question)
	rows, err := s.List(1)
	require.NoError(t, err)
	require.Len(t, rows, 11)
	_, err = s.record(1, oldest)
	require.ErrorIs(t, err, ErrMissing)
}

func TestScheduleIsOptInAndDoesNotCatchUp(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	input := ScheduleInput{Input: Input{ChannelID: "1", Model: "test", CLI: "codex"}, IntervalMinutes: 15}
	_, due := s.claimDue(time.Now())
	require.False(t, due)
	created, err := s.SetSchedule(1, 2, "site", input)
	require.NoError(t, err)
	s.Close()

	s = New(root)
	t.Cleanup(s.Close)
	s.StartScheduler(nil)
	other, err := s.Schedules(2)
	require.NoError(t, err)
	require.Empty(t, other)
	_, due = s.claimDue(created.NextAt.Add(-time.Second))
	require.False(t, due)
	late := created.NextAt.Add(3 * time.Hour)
	selected, due := s.claimDue(late)
	require.True(t, due)
	require.Equal(t, created.ID, selected.ID)
	require.Equal(t, 2, selected.Owner)
	require.Equal(t, late.Add(15*time.Minute), selected.NextAt)
	_, due = s.claimDue(late)
	require.False(t, due)
	require.ErrorIs(t, s.DeleteSchedule(2, created.ID), ErrMissing)
	require.NoError(t, s.DeleteSchedule(1, created.ID))
	_, due = s.claimDue(late.Add(time.Hour))
	require.False(t, due)
}

func TestNativeTaskDoesNotWriteToManualGallery(t *testing.T) {
	prompt := taskQuestion("请检验 SVG。保存 C:\\Example\\AI_Bench\\entries\\<渠道>_<模型>.html\n元数据：<你当前对话窗口所走的axo渠道>、<你的模型名字>\n仅保留成品。")
	require.NotContains(t, prompt, "AI_Bench\\entries")
	require.NotContains(t, prompt, "<你的模型名字>")
	require.Contains(t, prompt, "index.html")
	require.Contains(t, prompt, "请检验 SVG")
}

func TestNativeFailedVisualCheckKeepsOnlyCompleteWork(t *testing.T) {
	const document = "<!doctype html><html><body>finished page</body></html>"
	for _, tc := range []struct {
		name, html string
		scheduled  bool
		wantSaved  bool
	}{
		{"manual", document, false, true},
		{"scheduled", document, true, true},
		{"partial write", "<html><body>partial", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(t.TempDir())
			t.Cleanup(s.Close)
			desktop := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("题目"), 0600))
			called := false
			s.OnCompleted(func(int, Run) { called = true })
			r, _, err := s.reserveRun(1, "test", Input{ChannelID: "1", CLI: "codex", Model: "m"}, desktop, tc.scheduled)
			require.NoError(t, err)
			k := runKey{1, r.ID}
			func() {
				defer s.closeRun(k, nil, false)
				sendReadingTurn(t, s, k, "event: response.completed\ndata: {\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"custom_tool_call\",\"call_id\":\"write\"}]}}\n\n")
				require.NoError(t, os.WriteFile(filepath.Join(s.workDir(k), "index.html"), []byte(tc.html), 0600))
				s.observe(k, func(_ context.Context, w http.ResponseWriter, _ http.Header, _ []byte) {
					w.WriteHeader(http.StatusGatewayTimeout)
				})(t.Context(), httptest.NewRecorder(), nil, nil)
				_, err := s.Artifact(1, r.ID)
				require.ErrorIs(t, err, ErrMissing)
			}()
			require.False(t, called)
			require.NoDirExists(t, s.workDir(k))
			result, err := s.record(1, r.ID)
			require.NoError(t, err)
			require.Equal(t, "failed", result.Status)
			require.Contains(t, result.Error, "504")
			require.Equal(t, tc.wantSaved, result.Artifact)
			page, err := s.Artifact(1, r.ID)
			if tc.wantSaved {
				require.NoError(t, err)
				require.Equal(t, tc.html, page)
			} else {
				require.ErrorIs(t, err, ErrMissing)
			}
		})
	}
}

func TestNativeDeliveryDoesNotDependOnFilename(t *testing.T) {
	dir := t.TempDir()
	const html = "<!doctype html><html><body>作品</body></html>"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "凤凰画作.HTML"), []byte(html), 0600))
	require.Equal(t, html, string(deliveredHTML(dir)))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "draft.html"), []byte(html), 0600))
	require.Nil(t, deliveredHTML(dir))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte(html), 0600))
	require.Equal(t, html, string(deliveredHTML(dir)))
}

func sendReadingTurn(t *testing.T, s *Service, k runKey, payload string) {
	t.Helper()
	s.observe(k, func(_ context.Context, w http.ResponseWriter, _ http.Header, _ []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w, payload)
		require.NoError(t, err)
	})(t.Context(), httptest.NewRecorder(), nil, nil)
}

func TestToolCallsCountedOncePerProtocolIDAndPreserveToolRounds(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	desktop := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("题目"), 0600))
	input := Input{ChannelID: "gid://axonhub/Channel/1", CLI: "claude", Model: "model"}
	run, _, err := s.reserveRun(1, "test", input, desktop, false)
	require.NoError(t, err)
	k := runKey{1, run.ID}
	t.Cleanup(func() { s.closeRun(k, nil, false) })

	// Anthropic stream: two tool_use blocks, with added/done/start duplication
	// for the same stable id and index; must count 2 calls and 1 tool round.
	anthropic := "" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_a\",\"name\":\"Read\",\"input\":{}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_a\",\"name\":\"Read\",\"input\":{}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_b\",\"name\":\"Bash\",\"input\":{}}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	sendReadingTurn(t, s, k, anthropic)
	r, err := s.record(1, run.ID)
	require.NoError(t, err)
	require.Equal(t, 1, r.Responses)
	require.Equal(t, 1, r.ToolRounds)
	require.Equal(t, 2, r.ToolCalls)
	require.True(t, r.ToolCallsKnown)

	// Codex/Responses stream: added/done for the same item id and output_index
	// plus response.completed output duplication; must add 1 call and 1 round.
	responses := "" +
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"call_id\":\"call_1\",\"type\":\"function_call\"}}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"call_id\":\"call_1\",\"type\":\"function_call\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"id\":\"fc_1\",\"call_id\":\"call_1\",\"type\":\"function_call\"},{\"id\":\"msg_1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}]}}\n\n"
	sendReadingTurn(t, s, k, responses)
	r, err = s.record(1, run.ID)
	require.NoError(t, err)
	require.Equal(t, 2, r.Responses)
	require.Equal(t, 2, r.ToolRounds)
	require.Equal(t, 3, r.ToolCalls)
	require.True(t, r.ToolCallsKnown)
}

func TestToolCallsUnknownWhenProtocolIdentityMissing(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	desktop := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("题目"), 0600))
	input := Input{ChannelID: "gid://axonhub/Channel/1", CLI: "codex", Model: "model"}
	run, _, err := s.reserveRun(1, "test", input, desktop, false)
	require.NoError(t, err)
	k := runKey{1, run.ID}
	t.Cleanup(func() { s.closeRun(k, nil, false) })
	sendReadingTurn(t, s, k, "event: response.output_item.added\ndata: {\"item\":{\"type\":\"function_call\"}}\n\nevent: response.completed\ndata: {}\n\n")
	r, err := s.record(1, run.ID)
	require.NoError(t, err)
	require.Equal(t, 1, r.ToolRounds)
	require.False(t, r.ToolCallsKnown)
	require.Zero(t, r.ToolCalls)
}

func TestReadingRetentionPerChannelModelTaskAndLegacyBucket(t *testing.T) {
	s := New(t.TempDir()).Keepalive()
	t.Cleanup(s.Close)
	_, err := s.SaveReadingTasks(1, ReadingTasksInput{
		Tasks:          []string{"复核排程", "核算库存"},
		TaskCategories: []string{"算法求解", "数据对账"},
	})
	require.NoError(t, err)
	lib, err := s.Library(1)
	require.NoError(t, err)
	input := Input{CLI: "codex", ChannelID: "gid://axonhub/Channel/16", Model: "sample"}
	completed := "event: response.output_text.delta\ndata: {\"delta\":\"done\"}\n\nevent: response.completed\ndata: {}\n\n"
	for task := range 2 {
		input.ReadingTask = task + 1
		for range retainedRuns + 1 {
			run, _, err := s.reserveRun(1, "A", input, "", false)
			require.NoError(t, err)
			k := runKey{1, run.ID}
			func() {
				defer s.closeRun(k, nil, false)
				require.Equal(t, lib.TaskIDs[task], run.TaskID)
				sendReadingTurn(t, s, k, completed)
			}()
		}
	}
	runs, err := s.List(1)
	require.NoError(t, err)
	byTask := map[string]int{}
	for _, r := range runs {
		byTask[r.TaskID]++
	}
	require.Len(t, byTask, 2)
	require.Equal(t, retainedRuns, byTask[lib.TaskIDs[0]])
	require.Equal(t, retainedRuns, byTask[lib.TaskIDs[1]])

	// Legacy runs without a task id stay in their old channel/model bucket.
	legacy := Run{ChannelID: input.ChannelID, Model: input.Model, Status: "failed", Native: true}
	for range retainedRuns + 1 {
		legacy.ID = uuid.NewString()
		legacy.CreatedAt = time.Now().UTC()
		require.NoError(t, saveJSON(s.runBase(runKey{1, legacy.ID})+".json", legacy))
	}
	s.pruneLocked(1, legacy)
	rows, err := s.List(1)
	require.NoError(t, err)
	legacyCount := 0
	for _, r := range rows {
		if r.TaskID == "" {
			legacyCount++
		}
	}
	require.Equal(t, retainedRuns, legacyCount)
	require.Len(t, rows, retainedRuns*3)
}

func TestStaleWorkspaceCleanupSafety(t *testing.T) {
	s := New(t.TempDir())
	defer s.Close()
	now := time.Now().UTC()
	old := now.Add(-staleWorkAge - time.Minute)
	fresh := now.Add(-time.Hour)
	oldID, freshID, activeID, linkID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	work := filepath.Join(s.dir(1), "work")
	require.NoError(t, os.MkdirAll(work, 0700))
	mkdirOld := func(name string) string {
		path := filepath.Join(work, name)
		require.NoError(t, os.MkdirAll(path, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "artifact.txt"), []byte("x"), 0600))
		require.NoError(t, os.Chtimes(filepath.Join(path, "artifact.txt"), old, old))
		require.NoError(t, os.Chtimes(path, old, old))
		return path
	}
	oldPath := mkdirOld(oldID)
	freshPath := filepath.Join(work, freshID)
	require.NoError(t, os.MkdirAll(freshPath, 0700))
	require.NoError(t, os.Chtimes(freshPath, fresh, fresh))
	activePath := mkdirOld(activeID)
	s.active[runKey{1, activeID}] = Run{ID: activeID, Status: "running"}

	// Papers, run summaries and non-UUID directories are never touched.
	papers := filepath.Join(s.dir(1), "papers")
	require.NoError(t, os.MkdirAll(papers, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(papers, "keep.txt"), []byte("paper"), 0600))
	require.NoError(t, os.Chtimes(papers, old, old))
	summary := filepath.Join(s.dir(1), "summary.json")
	require.NoError(t, os.WriteFile(summary, []byte("{}"), 0600))
	require.NoError(t, os.Chtimes(summary, old, old))
	otherDir := filepath.Join(work, "not-a-run")
	require.NoError(t, os.MkdirAll(otherDir, 0700))
	require.NoError(t, os.Chtimes(otherDir, old, old))

	// A symlink/junction is skipped even when its target is old, and its
	// external target must never be removed through the link.
	outsideRoot := t.TempDir()
	outsideTarget := filepath.Join(outsideRoot, "outside")
	require.NoError(t, os.MkdirAll(outsideTarget, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(outsideTarget, "keep.txt"), []byte("keep"), 0600))
	require.NoError(t, os.Chtimes(outsideTarget, old, old))
	linkPath := filepath.Join(work, linkID)
	linkCreated := os.Symlink(outsideTarget, linkPath) == nil
	if linkCreated {
		require.NoError(t, os.Chtimes(linkPath, old, old))
	}

	require.Zero(t, s.cleanupProjectWork(1, now), "never sweep interactive benchmark directories")
	s.reading = true
	removed := s.cleanupProjectWork(1, now)
	require.Equal(t, 1, removed)
	require.NoDirExists(t, oldPath)
	require.DirExists(t, freshPath)
	require.DirExists(t, activePath)
	require.FileExists(t, filepath.Join(papers, "keep.txt"))
	require.FileExists(t, summary)
	require.DirExists(t, otherDir)
	require.FileExists(t, filepath.Join(outsideTarget, "keep.txt"))
	if linkCreated {
		_, err := os.Lstat(linkPath)
		require.NoError(t, err, "symlink entry is never treated as a run directory")
	}
}
