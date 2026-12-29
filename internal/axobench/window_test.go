package axobench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWindowReadsCurrentQuestionVerbatim(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "测试题.txt")
	_, err := desktopQuestion(dir)
	require.Error(t, err)
	for _, text := range []string{"日本語\r\n\"quote\" & echo %TEMP%\n$var | 你好", "第二版题目"} {
		require.NoError(t, os.WriteFile(path, []byte("\ufeff"+text), 0600))
		got, err := desktopQuestion(dir)
		require.NoError(t, err)
		require.Equal(t, text, got)
		for _, cli := range []string{"codex", "claude"} {
			args, _ := windowArgs(Input{CLI: cli, Model: "deepseek-v4.1-flash"}, "单独渠道", got, "http://127.0.0.1:8800", "window-secret")
			last := args[len(args)-1]
			require.True(t, strings.HasSuffix(last, text))
			require.Contains(t, last, "单独渠道")
			require.Contains(t, last, "deepseek-v4.1-flash")
			require.NotContains(t, strings.Join(args, " "), "window-secret")
		}
	}
	for _, invalid := range []string{"\r\n ", "x\x00", "\xff"} {
		require.NoError(t, os.WriteFile(path, []byte(invalid), 0600))
		_, err := desktopQuestion(dir)
		require.Error(t, err)
	}
}

func TestWindowConnectionsStaySeparateAcrossTurns(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	desktop := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("问题"), 0600))
	type window struct {
		base, key string
		done      chan error
	}
	open := func(label string) *window {
		t.Helper()
		win := &window{done: make(chan error)}
		_, err := s.openRun(1, "codex", label, Input{ChannelID: label, CLI: "codex", Model: "same-model"}, desktop, false, func(ctx context.Context, w http.ResponseWriter, headers http.Header, body []byte) {
			if headers.Get("Authorization") != "" || headers.Get("X-Api-Key") != "" {
				t.Error("window credential forwarded")
			}
			io.WriteString(w, label+":"+string(body))
		}, func(_ context.Context, _, _ string, args []string, env map[string]string) (<-chan error, error) {
			win.key = env["AXO_BENCH_API_KEY"]
			for _, arg := range args {
				if _, v, ok := strings.Cut(arg, `.base_url="`); ok {
					win.base = strings.TrimSuffix(v, `"`)
				}
			}
			return win.done, nil
		})
		require.NoError(t, err)
		require.NotEmpty(t, win.key)
		require.NotEmpty(t, win.base)
		return win
	}
	a, b := open("first"), open("second")
	require.Equal(t, 2, s.ActiveWindows())
	call := func(win *window, key, turn string, status int, want string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, win.base+"/responses", strings.NewReader(turn))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+key)
		client := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		res, err := client.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, status, res.StatusCode)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Contains(t, string(body), want)
	}
	call(a, a.key, "question", 200, "first:question")
	call(b, a.key, "question", 401, "invalid")
	call(b, b.key, "question", 200, "second:question")
	call(a, a.key, "tool_result", 200, "first:tool_result")
	close(a.done)
	require.Eventually(t, func() bool { return s.ActiveWindows() == 1 }, time.Second, time.Millisecond)
	call(b, b.key, "more", 200, "second:more")
	close(b.done)
	require.Eventually(t, func() bool { return s.ActiveWindows() == 0 }, time.Second, time.Millisecond)
	runs, err := s.List(1)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	require.Equal(t, "first", runs[1].ChannelID)
	require.Equal(t, 2, runs[1].Requests)
	require.Equal(t, "failed", runs[1].Status)
}

func TestClaudeBatchStreamsFollowUpsAsDistinctTurnsInOneProcess(t *testing.T) {
	var stdout bytes.Buffer
	stdout.WriteString(`{"type":"system","subtype":"init"}` + "\n")
	stdout.WriteString(`{"type":"result","subtype":"success","is_error":false,"result":"ok1"}` + "\n")
	stdout.WriteString(`{"type":"result","subtype":"success","is_error":false,"result":"ok2"}` + "\n")
	var stdin bytes.Buffer
	sent := 0
	writer := messageWriter{&stdin, func() { sent++ }}
	require.NoError(t, driveClaudeBatch(writer, func() error { return nil }, &stdout, []string{"主消息", "追问一"}, "渠道", "model"))
	require.Equal(t, 2, sent)
	lines := strings.Split(strings.TrimSpace(stdin.String()), "\n")
	require.Len(t, lines, 2)
	require.Contains(t, lines[0], "AXO 渠道：渠道")
	require.Contains(t, lines[0], "主消息")
	require.NotContains(t, lines[0], "追问一")
	require.Contains(t, lines[1], "追问一")
	require.NotContains(t, lines[1], "AXO 渠道：渠道", "channel/model prelude belongs only to the first turn")
	var first, second map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &second))
	require.Equal(t, "user", first["type"])
	require.Equal(t, "user", second["type"])

	args, env := claudeBatchArgs(Input{CLI: "claude", Model: "claude-sonnet-4-5"}, "http://127.0.0.1:1", "secret")
	require.Contains(t, args, "--input-format")
	require.Contains(t, args, "stream-json")
	require.Contains(t, args, "--no-session-persistence")
	require.NotContains(t, strings.Join(args, " "), "secret")
	require.Equal(t, "X-AXO-Window: secret", env["ANTHROPIC_CUSTOM_HEADERS"])

	// Early error result aborts the remaining turns.
	var errOut bytes.Buffer
	errOut.WriteString(`{"type":"result","subtype":"error_during_execution","is_error":true}` + "\n")
	stdin.Reset()
	sent = 0
	require.Error(t, driveClaudeBatch(writer, func() error { return nil }, &errOut, []string{"主消息", "追问一"}, "渠道", "model"))
	require.Equal(t, 1, sent)
	require.Contains(t, stdin.String(), "主消息")
	require.NotContains(t, stdin.String(), "追问一")

	// Missing result for all messages is reported as incomplete follow-ups.
	var shortOut bytes.Buffer
	shortOut.WriteString(`{"type":"result","subtype":"success","is_error":false,"result":"ok1"}` + "\n")
	stdin.Reset()
	require.Error(t, driveClaudeBatch(&stdin, func() error { return nil }, &shortOut, []string{"主消息", "追问一"}, "渠道", "model"))
}

func TestCodexOutputScannerCapturesThreadIDWithoutBufferingPayload(t *testing.T) {
	var id string
	scanner := &codexOutputScanner{onThread: func(found string) {
		if id == "" {
			id = found
		}
	}}
	chunk := `{"type":"thread.started","thread_id":"01a2b056-8999-7831-8b07-c16907a276d2"}` + "\n" +
		`{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"` + strings.Repeat("x", 2000) + `"}}` + "\n"
	half := len(chunk) / 2
	n, err := scanner.Write([]byte(chunk[:half]))
	require.NoError(t, err)
	require.Equal(t, half, n)
	_, err = scanner.Write([]byte(chunk[half:]))
	require.NoError(t, err)
	require.Equal(t, "01a2b056-8999-7831-8b07-c16907a276d2", id)

	// Oversized event lines are skipped without failing the stream.
	var skippedID string
	skipped := &codexOutputScanner{onThread: func(found string) { skippedID = found }}
	_, err = skipped.Write(append([]byte(`{"type":"thread.started","thread_id":"`), make([]byte, maxCodexEventLine+10)...))
	require.NoError(t, err)
	_, err = skipped.Write([]byte("\n" + `{"type":"thread.started","thread_id":"second"}` + "\n"))
	require.NoError(t, err)
	require.Equal(t, "second", skippedID)
}

func TestReadingShutdownWaitsForExitBeforeWorkspaceCleanup(t *testing.T) {
	root := t.TempDir()
	bench := New(root)
	t.Cleanup(bench.Close)
	s := bench.Keepalive()
	paper, err := s.AddPaper(1, "source.md", strings.NewReader("paper content"))
	require.NoError(t, err)
	exited := make(chan bool, 1)
	s.batchStart = func(ctx context.Context, req batchRequest) (<-chan error, error) {
		home := filepath.Join(req.dir, ".codex-home")
		require.NoError(t, os.Mkdir(home, 0700))
		state := filepath.Join(home, "session.json")
		require.NoError(t, os.WriteFile(state, []byte("{}"), 0600))
		done := make(chan error)
		go func() {
			<-ctx.Done()
			_, err := os.Stat(state)
			exited <- err == nil
			close(done)
		}()
		return done, nil
	}
	run, err := s.openRun(1, "exe", "channel", Input{ChannelID: "c", CLI: "codex", Model: "m"}, "", true, nil, nil)
	require.NoError(t, err)
	bench.Close()
	require.True(t, <-exited, "client must still own its files until exit")
	require.NoDirExists(t, s.workDir(runKey{1, run.ID}))
	data, err := os.ReadFile(filepath.Join(s.libraryDir(1), paper.ID))
	require.NoError(t, err)
	require.Equal(t, "paper content", string(data))
	archived, err := s.record(1, run.ID)
	require.NoError(t, err)
	require.Equal(t, "stopped", archived.Status)
	health, err := s.ReadingHealth(1)
	require.NoError(t, err)
	require.Empty(t, health)
}

func TestBatchOpenRunUsesStarterAndStopsOnFailure(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(s.Close)
	desktop := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("题目"), 0600))
	s.reading = true
	_, err := s.SaveReadingTasks(1, ReadingTasksInput{
		Tasks:            []string{"任务一"},
		TaskCategories:   []string{"数据对账"},
		FollowUpMessages: [][]string{{"继续"}},
	})
	require.NoError(t, err)
	starter := func(_ context.Context, req batchRequest) (<-chan error, error) {
		require.Len(t, req.messages, 2)
		require.True(t, strings.HasPrefix(req.messages[0], "任务一"))
		require.Equal(t, "继续", req.messages[1])
		scratch := req.env["TMP"]
		require.Equal(t, filepath.Join(req.dir, ".tmp"), scratch)
		require.Equal(t, scratch, req.env["TEMP"])
		require.Equal(t, scratch, req.env["TMPDIR"])
		require.NoError(t, os.WriteFile(filepath.Join(scratch, "tool-output"), []byte("temp"), 0600))
		req.onSent()
		done := make(chan error, 1)
		done <- errors.New("boom")
		return done, nil
	}
	s.batchStart = starter
	run, err := s.openRun(1, "exe", "渠道", Input{ChannelID: "c", CLI: "claude", Model: "m"}, desktop, false, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 2, run.TaskMessageCount)
	require.Eventually(t, func() bool {
		r, err := s.record(1, run.ID)
		return err == nil && r.Status == "failed"
	}, time.Second, time.Millisecond)
	s.Close()
	archived, err := s.record(1, run.ID)
	require.NoError(t, err)
	require.Equal(t, 1, *archived.MessagesSent, "failed before the follow-up")
	require.NoDirExists(t, s.workDir(runKey{1, run.ID}))
}

func TestWindowFailedLaunchReleasesRoute(t *testing.T) {
	s := New(t.TempDir())
	defer s.Close()
	desktop := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(desktop, desktopQuestionName), []byte("题目"), 0600))
	bad := errors.New("cannot start")
	_, err := s.openRun(1, "file", "channel", Input{ChannelID: "channel", CLI: "claude", Model: "m"}, desktop, false, nil,
		func(context.Context, string, string, []string, map[string]string) (<-chan error, error) {
			return nil, bad
		})
	require.ErrorIs(t, err, bad)
	require.Zero(t, s.ActiveWindows())
}
