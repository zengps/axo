package axobench

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/require"
)

func TestReadingRotationSurvivesRestartAndDoesNotTouchWorks(t *testing.T) {
	root := t.TempDir()
	bench := New(root)
	s := bench.Keepalive()
	input := Input{CLI: "codex", ChannelID: "gid://axonhub/Channel/16", Model: "sample"}
	require.Error(t, s.SetTasks(1, []string{" "}))
	require.NoError(t, s.SetTasks(1, []string{"概括论据", "解释结论"}))
	_, _, err := s.reserveRun(1, "A", input, "", false)
	require.ErrorContains(t, err, "添加论文")
	require.Zero(t, s.ActiveWindows())
	for _, name := range []string{"../x.txt", "cmd.exe", "not-a.pdf"} {
		_, err := s.AddPaper(1, name, strings.NewReader("not a PDF"))
		require.Error(t, err)
	}
	const count = 100
	for i := range count {
		_, err := s.AddPaper(1, fmt.Sprintf("paper %d.md", i), strings.NewReader(fmt.Sprintf("content %d", i)))
		require.NoError(t, err)
	}
	lib, err := s.Library(1)
	require.NoError(t, err)
	require.Len(t, lib.Papers, count)
	require.ErrorIs(t, s.DeletePaper(2, lib.Papers[0].ID), ErrMissing)
	_, err = s.SetSchedule(1, 1, "A", ScheduleInput{Input: input, IntervalMinutes: 60})
	require.NoError(t, err)
	_, err = bench.SetSchedule(1, 1, "A", ScheduleInput{Input: input, IntervalMinutes: 90})
	require.NoError(t, err)
	for i := range 2 {
		run, messages, err := s.reserveRun(1, "A", input, "", false)
		require.NoError(t, err)
		k := runKey{1, run.ID}
		work := s.workDir(k)
		data, readErr := os.ReadFile(filepath.Join(work, "paper.md"))
		s.closeRun(k, nil, false)
		require.NoError(t, readErr)
		require.Equal(t, fmt.Sprintf("content %d", i), string(data))
		require.Contains(t, messages[0], lib.Tasks[i])
		require.NotContains(t, messages[0], "index.html")
		require.Equal(t, lib.TaskIDs[i], run.TaskID)
		require.Equal(t, lib.TaskCategories[i], run.TaskCategory)
		require.Equal(t, 1, run.TaskMessageCount)
		require.NoDirExists(t, work)
		bench.Close()
		bench = New(root)
		s = bench.Keepalive()
	}
	defer bench.Close()
	bench.StartScheduler(nil)
	s.StartScheduler(nil)
	_, due := s.claimDue(time.Now())
	require.False(t, due)
	for instance, want := range map[*Service]int{bench: 90, s: 60} {
		rows, err := instance.Schedules(1)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, want, rows[0].IntervalMinutes)
	}
	works, err := bench.List(1)
	require.NoError(t, err)
	require.Empty(t, works)
	require.NoError(t, s.DeletePaper(1, lib.Papers[0].ID))
	require.NoFileExists(t, filepath.Join(s.libraryDir(1), lib.Papers[0].ID))
}

func TestReadingLibraryUpgradesOnlyUntouchedLegacyTasks(t *testing.T) {
	original := []string{
		"请用中文概括这篇论文的研究问题、方法和主要发现，并指出一项研究局限。",
		"请写一则读书笔记：作者最重要的结论是什么？哪一段证据最能支持它？",
		"请为组会准备三个讨论问题，分别涉及研究动机、实验设计和结果的适用范围。",
	}
	for _, tc := range []struct {
		name          string
		tasks         []string
		requiresPaper []bool
		upgrades      bool
	}{
		{name: "old defaults", tasks: original, upgrades: true},
		{name: "old custom list", tasks: []string{original[0], original[1], "给出两个可复现实验"}},
		{name: "explicitly saved originals", tasks: original, requiresPaper: []bool{false, true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bench := New(t.TempDir())
			defer bench.Close()
			s := bench.Keepalive()
			paper, err := s.AddPaper(1, "report.txt", strings.NewReader("fixture"))
			require.NoError(t, err)
			index := struct {
				Papers        []Paper  `json:"papers"`
				Tasks         []string `json:"tasks"`
				RequiresPaper []bool   `json:"requires_paper,omitempty"`
			}{[]Paper{paper}, tc.tasks, tc.requiresPaper}
			path := filepath.Join(s.libraryDir(1), "index.json")
			require.NoError(t, saveJSON(path, index))
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			lib, err := s.Library(1)
			require.NoError(t, err)
			again, err := s.Library(1)
			require.NoError(t, err)
			require.Equal(t, lib.TaskIDs, again.TaskIDs)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after, "viewing a legacy bank must not rewrite it")
			require.Equal(t, []Paper{paper}, lib.Papers)
			require.Len(t, lib.RequiresPaper, len(lib.Tasks))
			if !tc.upgrades {
				require.Equal(t, emptyFollowUps(len(tc.tasks)), lib.FollowUpMessages)
				require.Equal(t, tc.tasks, lib.Tasks)
				wantModes := tc.requiresPaper
				if wantModes == nil {
					wantModes = []bool{true, true, true}
				}
				require.Equal(t, wantModes, lib.RequiresPaper)
				return
			}
			require.NotEmpty(t, lib.FollowUpMessages[0])
			require.True(t, slices.ContainsFunc(lib.FollowUpMessages, func(f []string) bool { return len(f) >= 2 }))
			require.Equal(t, builtInBank.Tasks, lib.Tasks)
			require.Equal(t, expandedLegacyTaskPrompts[:], lib.Tasks[:len(expandedLegacyTaskPrompts)])
			require.Equal(t, []bool{true, true, true}, lib.RequiresPaper[:len(original)])

			require.NoError(t, s.DeletePaper(1, paper.ID))
			lib, err = s.Library(1)
			require.NoError(t, err)
			require.True(t, lib.Runnable(), "upgraded defaults must include a runnable task even without papers")
			plans, err := s.Schedules(1)
			require.NoError(t, err)
			require.Empty(t, plans, "upgrading the library must not enable scheduled runs")
			next := slices.Index(lib.RequiresPaper, false)
			require.NotEqual(t, -1, next)
			input := Input{CLI: "codex", ChannelID: "gid://axonhub/Channel/16", Model: "sample"}
			requireReadingRun(t, s, input, 0, next+1, lib.Tasks[next], nil)
		})
	}
}

func TestReadingDefaultsRespectClearedFollowUps(t *testing.T) {
	s := New(t.TempDir()).Keepalive()
	defer s.Close()
	bank := defaultLibrary()
	empty := emptyFollowUps(len(bank.Tasks))
	_, err := s.SaveReadingTasks(1, ReadingTasksInput{Tasks: bank.Tasks, TaskIDs: bank.TaskIDs, TaskCategories: bank.TaskCategories, FollowUpMessages: empty})
	require.NoError(t, err)
	lib, err := s.Library(1)
	require.NoError(t, err)
	require.Equal(t, empty, lib.FollowUpMessages)
}

func TestDefaultReadingTasksHaveConciseStructuredTitlesAndDiverseCategories(t *testing.T) {
	lib := defaultLibrary()
	require.Len(t, lib.Tasks, 365)
	require.Len(t, lib.TaskIDs, len(lib.Tasks))
	require.Len(t, lib.TaskCategories, len(lib.Tasks))
	require.Len(t, lib.FollowUpMessages, len(lib.Tasks))

	seen := make(map[string]bool, len(lib.TaskIDs))
	titles := make(map[string]bool, len(lib.Tasks))
	papers, nonPaper := 0, 0
	for i, task := range lib.Tasks {
		lines := strings.Split(task, "\n")
		heading := strings.TrimSpace(lines[0])
		require.True(t, strings.HasPrefix(heading, "【") && strings.HasSuffix(heading, "】"), "task %d lacks a structured short title: %q", i+1, heading)
		require.NotContains(t, strings.ToLower(heading), ".pdf")
		parts := strings.SplitN(strings.TrimSuffix(strings.TrimPrefix(heading, "【"), "】"), " · ", 2)
		require.Len(t, parts, 2, "task %d title should use category · short name", i+1)
		require.Equal(t, lib.TaskCategories[i], parts[0])
		require.False(t, titles[heading], "duplicate heading %q", heading)
		titles[heading] = true
		require.Greater(t, len(lines), 1, "task requires instructions after the short title")
		require.False(t, seen[lib.TaskIDs[i]], "duplicate task ID at %d", i+1)
		seen[lib.TaskIDs[i]] = true
		require.Equal(t, lib.TaskCategories[i] == PaperTaskCategory, lib.RequiresPaper[i])
		if lib.RequiresPaper[i] {
			papers++
		} else {
			nonPaper++
		}
	}
	require.Equal(t, 6, papers)
	require.Equal(t, 359, nonPaper)
	for _, category := range []string{"城市韧性", "能源系统", "交通系统", "生态数据", "公共卫生", "供应链", "公共服务", "平台安全", "科学计算"} {
		require.Contains(t, lib.TaskCategories, category)
	}
}

// A different title or subject should not hide a shared prompt template.
func TestReadingTasksAreDistinct(t *testing.T) {
	lib := defaultLibrary()
	type pair [2]rune
	for _, withFollowUps := range []bool{false, true} {
		seen := make(map[pair][]int)
		sizes := make([]int, len(lib.Tasks))
		common := make([]int, len(lib.Tasks))
		for i, task := range lib.Tasks {
			_, body, _ := strings.Cut(task, "\n")
			if withFollowUps {
				body += strings.Join(lib.FollowUpMessages[i], "")
			}
			clear(common[:i])
			var prev rune
			for _, r := range strings.ToLower(body) {
				if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
					continue
				}
				if prev != 0 {
					key := pair{prev, r}
					prior := seen[key]
					if len(prior) == 0 || prior[len(prior)-1] != i {
						sizes[i]++
						for _, j := range prior {
							common[j]++
						}
						seen[key] = append(prior, i)
					}
				}
				prev = r
			}
			for j, overlap := range common[:i] {
				if 20*overlap > 3*(sizes[i]+sizes[j]) {
					t.Fatalf("tasks %d and %d exceed 30%% bigram Dice similarity (follow-ups: %t)", i+1, j+1, withFollowUps)
				}
			}
		}
	}
}

func TestReadingAnnualBankUpgradePreservesEditsAndRotation(t *testing.T) {
	s := New(t.TempDir()).Keepalive()
	defer s.Close()
	paper, err := s.AddPaper(1, "source.txt", strings.NewReader("original"))
	require.NoError(t, err)
	bank := defaultLibrary()
	old := Library{
		Papers:           []Paper{paper},
		Tasks:            bank.Tasks[:originalBankSize],
		RequiresPaper:    bank.RequiresPaper[:originalBankSize],
		TaskIDs:          bank.TaskIDs[:originalBankSize],
		TaskCategories:   bank.TaskCategories[:originalBankSize],
		FollowUpMessages: bank.FollowUpMessages[:originalBankSize],
	}
	old.TaskIDs[0] = stableTaskUUID(0, "original installation")
	path := filepath.Join(s.libraryDir(1), "index.json")
	require.NoError(t, saveJSON(path, old))
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	lib, err := s.Library(1)
	require.NoError(t, err)
	require.Equal(t, bank.TaskIDs, lib.TaskIDs)
	require.Equal(t, bank.Tasks, lib.Tasks)
	require.Equal(t, old.Papers, lib.Papers)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after, "reading must not rewrite an installed bank")

	dir := t.TempDir()
	for _, tc := range []struct{ prev, selected, want int }{{20, 0, 21}, {364, 0, 365}, {0, 365, 365}, {365, 0, 1}} {
		var next Run
		messages, err := s.prepareReading(1, Run{TaskNumber: tc.prev}, &next, dir, tc.selected)
		require.NoError(t, err)
		require.Equal(t, tc.want, next.TaskNumber)
		require.Equal(t, lib.TaskIDs[tc.want-1], next.TaskID)
		require.Contains(t, messages[0], lib.Tasks[tc.want-1])
		require.Equal(t, lib.FollowUpMessages[tc.want-1], messages[1:])
	}
	_, err = s.prepareReading(1, Run{}, &Run{}, dir, 366)
	require.Error(t, err)
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{Tasks: lib.Tasks, TaskIDs: lib.TaskIDs, TaskCategories: lib.TaskCategories, FollowUpMessages: lib.FollowUpMessages})
	require.NoError(t, err)
	saved, err := s.Library(1)
	require.NoError(t, err)
	require.Equal(t, lib, saved)
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{Tasks: make([]string, maxReadingTasks+1)})
	require.ErrorContains(t, err, "请保留")

	// An explicitly shortened bank, even the same prefix, must stay short.
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{Tasks: old.Tasks, TaskIDs: old.TaskIDs, TaskCategories: old.TaskCategories, FollowUpMessages: old.FollowUpMessages})
	require.NoError(t, err)
	checkOld := func() {
		t.Helper()
		got, err := s.Library(1)
		require.NoError(t, err)
		require.Equal(t, old, got)
	}
	checkOld()
	old.FollowUpMessages[0] = []string{}
	require.NoError(t, saveJSON(path, old))
	checkOld()
	old.FollowUpMessages[0] = lib.FollowUpMessages[0]
	old.Tasks[1] = "自定义内容"
	require.NoError(t, saveJSON(path, old))
	checkOld()
}

func TestReadingMixedRotationAndManualSelectionPreservePaperPosition(t *testing.T) {
	root := t.TempDir()
	bench := New(root)
	defer func() { bench.Close() }()
	s := bench.Keepalive()
	input := Input{CLI: "codex", ChannelID: "gid://axonhub/Channel/16", Model: "sample"}
	tasks := []string{"阅读并归纳", "核算库存", "复核论文表格", "检查订单"}
	modes := []bool{true, false, true, false}
	require.NoError(t, s.SetReadingTasks(1, tasks, modes))
	require.Error(t, s.SetReadingTasks(1, tasks, []bool{}))
	for _, tc := range []struct {
		number int
		error  string
	}{{-1, "任务编号"}, {len(tasks) + 1, "任务编号"}, {1, "所选任务需要论文"}} {
		invalid := input
		invalid.ReadingTask = tc.number
		_, _, err := s.reserveRun(1, "A", invalid, "", false)
		require.ErrorContains(t, err, tc.error)
	}
	require.Zero(t, s.ActiveWindows())
	requireReadingRun(t, s, input, 4, 4, tasks[3], nil)
	for _, number := range []int{2, 4, 2} {
		requireReadingRun(t, s, input, 0, number, tasks[number-1], nil)
	}

	var papers [3]Paper
	for i := range papers {
		name := fmt.Sprintf("report%d.txt", i+1)
		paper, err := s.AddPaper(1, name, strings.NewReader(name))
		require.NoError(t, err)
		papers[i] = paper
	}
	// The manual choice jumps over the usual next task (task 3), and the
	// subsequent automatic run starts after the chosen task, not after task 2.
	requireReadingRun(t, s, input, 1, 1, tasks[0], &papers[0])
	requireReadingRun(t, s, input, 0, 2, tasks[1], nil)
	otherModel := input
	otherModel.Model = "different"
	requireReadingRun(t, s, otherModel, 0, 1, tasks[0], &papers[0])
	tasks[2] = "编辑后的论文表格任务"
	require.NoError(t, s.SetReadingTasks(1, tasks, modes))
	bench.Close()
	bench = New(root)
	s = bench.Keepalive()
	requireReadingRun(t, s, input, 0, 3, tasks[2], &papers[1])

	// Let the last paper run fall out of the retained run history.
	require.NoError(t, s.SetReadingTasks(1, []string{tasks[3]}, []bool{false}))
	for range retainedRuns + 1 {
		requireReadingRun(t, s, input, 0, 1, tasks[3], nil)
	}
	require.NoError(t, s.SetReadingTasks(1, tasks[:1], modes[:1]))
	requireReadingRun(t, s, input, 0, 1, tasks[0], &papers[2])
}

func requireReadingRun(t *testing.T, s *Service, input Input, requested, taskNumber int, task string, paper *Paper) {
	t.Helper()
	input.ReadingTask = requested
	run, messages, err := s.reserveRun(1, "A", input, "", false)
	require.NoError(t, err)
	k := runKey{1, run.ID}
	defer s.closeRun(k, nil, false)
	require.Equal(t, taskNumber, run.TaskNumber)
	require.NotEmpty(t, run.TaskID)
	require.NotEmpty(t, run.TaskCategory)
	require.Equal(t, len(messages), run.TaskMessageCount)
	require.Contains(t, messages[0], task)
	if paper == nil {
		files, err := os.ReadDir(s.workDir(k))
		require.NoError(t, err)
		require.Empty(t, files, "an independent run must not receive a paper")
		require.True(t, strings.HasPrefix(messages[0], task), "an independent prompt starts with the task itself")
		return
	}
	require.Equal(t, paper.ID, run.PaperID)
	require.FileExists(t, filepath.Join(s.workDir(k), "paper.txt"))
}

func TestReadingHealthCountsOnlyFinalTextOnce(t *testing.T) {
	bench := New(t.TempDir())
	defer bench.Close()
	s := bench.Keepalive()
	passed := make(map[string]int)
	s.OnCompleted(func(project int, run Run) {
		require.Equal(t, 1, project)
		passed[run.ID]++
	})
	paper, err := s.AddPaper(1, "report.txt", strings.NewReader("Paper"))
	require.NoError(t, err)
	const channel = "gid://axonhub/Channel/12"
	for i, tc := range []struct {
		cli, last, status string
	}{
		{"codex", "event: response.output_text.delta\ndata: {\"delta\":\"结论\"}\n\nevent: response.completed\ndata: {}\n\n", "completed"},
		{"claude", "event: content_block_delta\ndata: {\"delta\":{\"type\":\"text_delta\",\"text\":\"answer\"}}\n\nevent: message_stop\ndata: {}\n\n", "completed"},
		{"codex", "data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"answer\"}]}]}}\n\n", "completed"},
		{"codex", "event: response.completed\ndata: {}\n\n", "failed"},
		{"claude", "event: message_stop\ndata: {}\n\n", "failed"},
		{"codex", "event: response.output_text.delta\ndata: {\"delta\":\"part\"}\n\n", "failed"},
		{"codex", "", "failed"},
	} {
		input := Input{CLI: tc.cli, ChannelID: channel, Model: "m"}
		run, _, err := s.reserveRun(1, "A", input, "", i%2 == 0)
		require.NoError(t, err)
		k := runKey{1, run.ID}
		require.NoError(t, os.WriteFile(filepath.Join(s.workDir(k), "generated.txt"), []byte("transient"), 0600))
		send := func(payload string) {
			s.observe(k, func(_ context.Context, w http.ResponseWriter, _ http.Header, _ []byte) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, payload[:len(payload)/2])
				_, _ = io.WriteString(w, payload[len(payload)/2:])
			})(t.Context(), httptest.NewRecorder(), nil, nil)
		}
		send("event: response.output_item.added\ndata: {\"item\":{\"type\":\"function_call\"}}\n\nevent: response.completed\ndata: {}\n\n")
		before, healthErr := s.ReadingHealth(1)
		if tc.last != "" {
			send(tc.last)
		}
		s.closeRun(k, nil, false)
		require.NoDirExists(t, s.workDir(k))
		require.FileExists(t, filepath.Join(s.libraryDir(1), paper.ID))
		require.NoError(t, healthErr)
		require.Len(t, before[channel], i)
		result, err := s.record(1, run.ID)
		require.NoError(t, err)
		require.Equal(t, tc.status, result.Status, i)
		require.False(t, result.Artifact)
		require.Equal(t, 1, result.ToolRounds)
		after, err := s.ReadingHealth(1)
		require.NoError(t, err)
		require.Len(t, after[channel], i+1)
		require.Equal(t, tc.status == "completed", after[channel][0].OK)
		if tc.status == "completed" {
			require.Equal(t, 1, passed[run.ID])
		} else {
			require.Zero(t, passed[run.ID])
		}
	}
	other, err := s.ReadingHealth(2)
	require.NoError(t, err)
	require.Empty(t, other)
	history, err := s.List(1)
	require.NoError(t, err)
	require.NoError(t, s.DeleteRun(1, history[0].ID))
	afterDelete, err := s.ReadingHealth(1)
	require.NoError(t, err)
	require.Len(t, afterDelete[channel], len(history)-1)
}

func TestReadingTasksStableIDsCategoriesAndFollowUps(t *testing.T) {
	root := t.TempDir()
	bench := New(root)
	t.Cleanup(func() { bench.Close() })
	s := bench.Keepalive()

	explicitID := "11111111-1111-4111-8111-111111111111"
	saved, err := s.SaveReadingTasks(1, ReadingTasksInput{
		Tasks:          []string{"归纳论文要点", "核算流水", "分析论文表格"},
		TaskIDs:        []string{explicitID, "", ""},
		TaskCategories: []string{"论文", "数据对账", "论文"},
		FollowUpMessages: [][]string{
			{"请补充一条局限", "再列出下一步验证"},
			{},
			{"指出表格与正文的差异"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, explicitID, saved.TaskIDs[0])
	require.Len(t, saved.TaskIDs, 3)
	require.True(t, isCanonicalUUID(saved.TaskIDs[1]))
	require.True(t, isCanonicalUUID(saved.TaskIDs[2]))
	require.NotEqual(t, saved.TaskIDs[1], saved.TaskIDs[2])
	require.Equal(t, []bool{true, false, true}, saved.RequiresPaper)
	require.Equal(t, []string{"论文", "数据对账", "论文"}, saved.TaskCategories)
	require.Equal(t, [][]string{{"请补充一条局限", "再列出下一步验证"}, {}, {"指出表格与正文的差异"}}, saved.FollowUpMessages)

	// Persist the migrated shape once and keep IDs stable across restarts.
	indexPath := filepath.Join(s.libraryDir(1), "index.json")
	raw, err := os.ReadFile(indexPath)
	require.NoError(t, err)
	require.Contains(t, string(raw), explicitID)
	bench.Close()
	bench = New(root)
	s = bench.Keepalive()
	lib, err := s.Library(1)
	require.NoError(t, err)
	require.Equal(t, saved.TaskIDs, lib.TaskIDs)
	require.Equal(t, saved.TaskCategories, lib.TaskCategories)
	require.Equal(t, saved.FollowUpMessages, lib.FollowUpMessages)
	again, err := os.ReadFile(indexPath)
	require.NoError(t, err)
	require.Equal(t, string(raw), string(again), "migration must not rewrite an already-migrated index")
}

func TestReadingTaskValidationAndLegacyCompatibility(t *testing.T) {
	s := New(t.TempDir()).Keepalive()
	t.Cleanup(s.Close)

	_, err := s.SaveReadingTasks(1, ReadingTasksInput{Tasks: []string{"任务"}, TaskCategories: []string{"论文"}, RequiresPaper: []bool{false}})
	require.ErrorContains(t, err, "冲突")
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{Tasks: []string{"任务"}, TaskCategories: []string{"", "多余"}})
	require.Error(t, err)
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{Tasks: []string{"任务"}, FollowUpMessages: [][]string{{"消息"}, {"多余"}}})
	require.Error(t, err)
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{Tasks: []string{"任务"}, FollowUpMessages: [][]string{{" "}}})
	require.Error(t, err)
	many := make([]string, maxReadingFollowUps+1)
	for i := range many {
		many[i] = "继续"
	}
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{Tasks: []string{"任务"}, FollowUpMessages: [][]string{many}})
	require.Error(t, err)
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{Tasks: []string{"任务"}, TaskIDs: []string{"not-a-uuid"}})
	require.Error(t, err)
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{Tasks: []string{"任务"}, TaskCategories: []string{"换\n行"}})
	require.Error(t, err)

	// Legacy callers keep the paper default and receive minted stable IDs.
	require.NoError(t, s.SetTasks(1, []string{"论文任务"}))
	lib, err := s.Library(1)
	require.NoError(t, err)
	require.Equal(t, []bool{true}, lib.RequiresPaper)
	require.Equal(t, []string{"论文"}, lib.TaskCategories)
	require.Len(t, lib.TaskIDs, 1)
	require.True(t, isCanonicalUUID(lib.TaskIDs[0]))
	require.Equal(t, [][]string{{}}, lib.FollowUpMessages)

	// Legacy requires_paper=false maps to a non-paper category, never 论文.
	require.NoError(t, s.SetReadingTasks(1, []string{"数据任务"}, []bool{false}))
	lib, err = s.Library(1)
	require.NoError(t, err)
	require.Equal(t, []bool{false}, lib.RequiresPaper)
	require.NotEqual(t, PaperTaskCategory, lib.TaskCategories[0])
}

func TestReadingFollowUpsPrepareSingleRunMessages(t *testing.T) {
	s := New(t.TempDir()).Keepalive()
	defer s.Close()
	paper, err := s.AddPaper(1, "report.txt", strings.NewReader("fixture"))
	require.NoError(t, err)
	_, err = s.SaveReadingTasks(1, ReadingTasksInput{
		Tasks:            []string{"请阅读论文并总结", "独立核算"},
		TaskCategories:   []string{"论文", "数据对账"},
		FollowUpMessages: [][]string{{"请解释第二段", "给出下一步实验"}, {"重算一次"}},
	})
	require.NoError(t, err)
	lib, err := s.Library(1)
	require.NoError(t, err)
	input := Input{CLI: "codex", ChannelID: "gid://axonhub/Channel/16", Model: "sample"}
	for i, taskNumber := range []int{1, 2} {
		run, messages, err := s.reserveRun(1, "A", input, "", false)
		require.NoError(t, err)
		k := runKey{1, run.ID}
		require.Equal(t, taskNumber, run.TaskNumber)
		require.Equal(t, lib.TaskIDs[i], run.TaskID)
		require.Equal(t, lib.TaskCategories[i], run.TaskCategory)
		require.Equal(t, 3-i, run.TaskMessageCount)
		require.Len(t, messages, run.TaskMessageCount)
		require.Contains(t, messages[0], lib.Tasks[i])
		if i == 0 {
			require.Equal(t, paper.ID, run.PaperID)
			require.Contains(t, messages[0], "paper.txt")
			require.Equal(t, "请解释第二段", messages[1])
			require.Equal(t, "给出下一步实验", messages[2])
			require.NotContains(t, messages[1], "paper.txt", "paper prelude belongs only to the first turn")
		} else {
			require.NotContains(t, messages[0], "paper.txt")
			require.Equal(t, "重算一次", messages[1])
		}
		s.closeRun(k, nil, false)
	}
}

func TestReadingStableIDsSurviveTaskTextEditWithoutFollowUpCursorChange(t *testing.T) {
	s := New(t.TempDir()).Keepalive()
	defer s.Close()
	first, err := s.SaveReadingTasks(1, ReadingTasksInput{
		Tasks:          []string{"任务甲", "任务乙"},
		TaskCategories: []string{"论文", "数据对账"},
	})
	require.NoError(t, err)
	firstIDs := slices.Clone(first.TaskIDs)
	// Frontend-supplied IDs keep the same task identity across text edits.
	second, err := s.SaveReadingTasks(1, ReadingTasksInput{
		Tasks:            []string{"任务甲（修订）", "任务乙"},
		TaskIDs:          slices.Clone(firstIDs),
		TaskCategories:   []string{"论文", "数据对账"},
		FollowUpMessages: [][]string{{"追问一"}, {}},
	})
	require.NoError(t, err)
	require.Equal(t, firstIDs, second.TaskIDs)
	// Omitting IDs while only adding follow-ups keeps IDs by matching task text.
	third, err := s.SaveReadingTasks(1, ReadingTasksInput{
		Tasks:            []string{"任务甲（修订）", "任务乙"},
		TaskCategories:   []string{"论文", "数据对账"},
		FollowUpMessages: [][]string{{"追问一", "追问二"}, {}},
	})
	require.NoError(t, err)
	require.Equal(t, firstIDs, third.TaskIDs)
	lib, err := s.Library(1)
	require.NoError(t, err)
	require.Equal(t, firstIDs, lib.TaskIDs)
	require.Equal(t, [][]string{{"追问一", "追问二"}, {}}, lib.FollowUpMessages)
}
