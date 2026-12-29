//go:build windows

package axobench

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestKeepaliveFinalResultDoesNotReplaceLockedRunningRecord(t *testing.T) {
	s := New(t.TempDir()).Keepalive()
	var k runKey
	var handle windows.Handle
	defer func() {
		if s.isActiveRun(k) {
			if handle != 0 {
				_ = windows.CloseHandle(handle)
			}
			s.closeRun(k, nil, false)
		}
		if handle != 0 {
			_ = windows.CloseHandle(handle)
		}
		s.Close()
	}()
	_, err := s.SaveReadingTasks(1, ReadingTasksInput{
		Tasks: []string{"test task"}, TaskCategories: []string{"data check"},
	})
	require.NoError(t, err)
	input := Input{ChannelID: "gid://axonhub/Channel/1", CLI: "codex", Model: "model"}
	run, _, err := s.reserveRun(1, "channel", input, "", false)
	require.NoError(t, err)
	k = runKey{1, run.ID}
	path := s.runBase(k) + ".json"
	handle, err = windows.CreateFile(windows.StringToUTF16Ptr(path), windows.GENERIC_READ,
		windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	sendReadingTurn(t, s, k, `event: response.completed
data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}

`)
	s.closeRun(k, nil, false)
	final, err := s.record(1, run.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", final.Status)
	require.Equal(t, 1, final.Responses)
	require.FileExists(t, s.runBase(k)+finalRunSuffix)
	require.NoError(t, windows.CloseHandle(handle))
	handle = 0
	require.NoError(t, s.DeleteRun(1, run.ID))
	require.NoFileExists(t, s.runBase(k)+finalRunSuffix)
}

func TestWindowWindowsMultilineArgs(t *testing.T) {
	for _, cli := range []string{"codex", "claude"} {
		args, _ := windowArgs(Input{CLI: cli, Model: "deepseek-v4.1-flash"}, "单渠道 2", "\"双引号\"\r\n日本語 & | `%` <script>\nE:\\本地 目录\\", "http://127.0.0.1:12345", "local-only")
		want := append([]string{`D:\Program Files\client.exe`}, args...)
		got, err := windows.DecomposeCommandLine(windows.ComposeCommandLine(want))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestCodexTurnArgsUseStdinForFirstAndResumedMessages(t *testing.T) {
	base := []string{"--model", "m", "-c", `model_provider="axo_bench"`}
	first := codexTurnArgs(base, "")
	require.Equal(t, []string{"exec", "--skip-git-repo-check", "--json", "--model", "m", "-c", `model_provider="axo_bench"`, "-"}, first)
	thread := "thread-123"
	resumed := codexTurnArgs(base, thread)
	require.Equal(t, []string{"exec", "resume", "--skip-git-repo-check", "--json", "--model", "m", "-c", `model_provider="axo_bench"`, thread, "-"}, resumed)
}
