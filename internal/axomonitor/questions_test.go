package axomonitor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/datastorage"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestQuestionBankValidationAndLegacyCompat(t *testing.T) {
	baseTarget := []Target{{ChannelID: 1, Model: "m", CredentialID: "c"}}

	// Legacy single question still validates and exposes a single effective item.
	legacy, err := normalizeInput(TaskInput{
		Name: "legacy", Targets: baseTarget, IntervalMinutes: 10, Mode: ModeIQ,
		Question: "1+1?", Answer: "2",
	})
	require.NoError(t, err)
	require.Nil(t, legacy.Questions)
	require.Equal(t, []QuestionItem{{ID: LegacyQuestionID, Question: "1+1?", Answer: "2", Enabled: true}}, EffectiveQuestions(legacy))

	// IQ mode with all bank questions disabled is rejected.
	_, err = normalizeInput(TaskInput{
		Name: "disabled-bank", Targets: baseTarget, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: []QuestionItem{{ID: "q1", Question: "Q1", Answer: "1", Enabled: false}},
	})
	require.ErrorContains(t, err, "at least one enabled question")

	// Basic mode retains disabled questions and mirrors empty scalars when none are enabled.
	basicRetained, err := normalizeInput(TaskInput{
		Name: "basic-bank", Targets: baseTarget, IntervalMinutes: 10, Mode: ModeBasic,
		Questions: []QuestionItem{{ID: "q1", Question: "Q1", Answer: "1", Enabled: false}},
	})
	require.NoError(t, err)
	require.Len(t, basicRetained.Questions, 1)
	require.Empty(t, basicRetained.Question)
	require.Empty(t, basicRetained.Answer)
	// Basic mode with explicit empty slice clears questions.
	cleared, err := normalizeInput(TaskInput{
		Name: "basic-empty", Targets: baseTarget, IntervalMinutes: 10, Mode: ModeBasic,
		Question: "old", Answer: "old", Questions: []QuestionItem{},
	})
	require.NoError(t, err)
	require.NotNil(t, cleared.Questions, "explicit clear must survive validation until the update commits")
	require.Empty(t, cleared.Questions)
	require.Empty(t, cleared.Question)
	require.Empty(t, cleared.Answer)

	// Duplicate ID rejected.
	_, err = normalizeInput(TaskInput{
		Name: "dup", Targets: baseTarget, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: []QuestionItem{
			{ID: "same", Question: "Q1", Answer: "1", Enabled: true},
			{ID: "same", Question: "Q2", Answer: "2", Enabled: true},
		},
	})
	require.ErrorContains(t, err, "duplicate question id")

	// Over MaxTaskQuestions rejected.
	tooMany := make([]QuestionItem, MaxTaskQuestions+1)
	for i := range tooMany {
		tooMany[i] = QuestionItem{ID: newID(), Question: "Q", Answer: "1", Enabled: true}
	}
	_, err = normalizeInput(TaskInput{
		Name: "too-many", Targets: baseTarget, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: tooMany,
	})
	require.ErrorContains(t, err, "at most 50 questions")
}

func TestLegacyUpdatePreservesQuestionBank(t *testing.T) {
	dir := t.TempDir()
	st, err := openStore(filepath.Join(dir, "monitor.json"))
	require.NoError(t, err)
	target := Target{ChannelID: 1, Model: "m", CredentialID: "c"}
	svc := &Service{ctx: context.Background(), store: st, gate: make(chan struct{}, 1), schedules: make(map[string]*schedule)}
	task, err := svc.saveTask("", TaskInput{
		Name: "bank", Targets: []Target{target}, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: []QuestionItem{
			{ID: "q1", Question: "First?", Answer: "1", Enabled: true},
			{ID: "q2", Question: "Second?", Answer: "2", Enabled: true},
		},
	})
	require.NoError(t, err)
	require.Len(t, task.Questions, 2)

	// An older client toggles enabled without sending Questions (Questions == nil).
	updated, err := svc.saveTask(task.ID, TaskInput{
		Name: "bank", Targets: []Target{target}, IntervalMinutes: 10, Enabled: true, Mode: ModeIQ,
		Question: task.Question, Answer: task.Answer,
	})
	require.NoError(t, err)
	require.True(t, updated.Enabled)
	require.Len(t, updated.Questions, 2)
}

func TestQuestionCursorPerTargetPersistenceAndEditRemap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "monitor.json")
	st, err := openStore(path)
	require.NoError(t, err)
	tA := Target{ChannelID: 1, Model: "a", CredentialID: "k1"}
	tB := Target{ChannelID: 2, Model: "b", CredentialID: "k2"}
	svc := &Service{ctx: context.Background(), store: st, gate: make(chan struct{}, 1), schedules: make(map[string]*schedule)}
	task, err := svc.saveTask("", TaskInput{
		Name: "multi", Targets: []Target{tA, tB}, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: []QuestionItem{
			{ID: "q1", Question: "Q1?", Answer: "11", Enabled: true},
			{ID: "q2", Question: "Q2?", Answer: "22", Enabled: true},
			{ID: "q3", Question: "Q3?", Answer: "33", Enabled: false},
		},
	})
	require.NoError(t, err)

	// 1. Target A runs IQ -> gets Q1 (even on failed sample), cursor moves to Q2.
	active, pickedTarget, idx, err := svc.begin(task.ID, RunInput{Target: &tA, Mode: ModeIQ}, "manual")
	require.NoError(t, err)
	require.Equal(t, tA, pickedTarget)
	require.Equal(t, "Q1?", active.Question)
	require.Equal(t, "11", active.Answer)
	require.NoError(t, svc.store.appendSampleWithCursor(Sample{
		ID: newID(), TaskID: task.ID, Target: tA, Source: "manual", Mode: ModeIQ,
		ProbedAt: time.Now().UnixMilli(), OK: false, Error: "upstream timeout",
		QuestionID: "q1", Question: active.Question, ExpectedAnswer: active.Answer,
	}, "q2"))
	svc.finish(active, idx)

	// 2. Basic run on Target A does NOT consume Q2.
	activeBasic, _, idxBasic, err := svc.begin(task.ID, RunInput{Target: &tA, Mode: ModeBasic}, "manual")
	require.NoError(t, err)
	require.NoError(t, svc.store.appendSampleWithCursor(Sample{
		ID: newID(), TaskID: task.ID, Target: tA, Source: "manual", Mode: ModeBasic,
		ProbedAt: time.Now().UnixMilli(), OK: true, Reply: "hi",
	}, ""))
	svc.finish(activeBasic, idxBasic)

	// 3. Target B independently still starts at Q1.
	qB, _, ok := svc.store.nextQuestionFor(task, tB)
	require.True(t, ok)
	require.Equal(t, "q1", qB.ID)
	qA, _, ok := svc.store.nextQuestionFor(task, tA)
	require.True(t, ok)
	require.Equal(t, "q2", qA.ID)

	// 4. Unadmitted run (invalid target) does not move Target A off Q2.
	_, _, _, err = svc.begin(task.ID, RunInput{Target: &Target{ChannelID: 99, Model: "x", CredentialID: "y"}, Mode: ModeIQ}, "manual")
	require.Error(t, err)
	qA, _, _ = svc.store.nextQuestionFor(task, tA)
	require.Equal(t, "q2", qA.ID)

	// 5. Restart after >24h sample expiry still remembers Target A -> Q2.
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var persisted diskState
	require.NoError(t, json.Unmarshal(raw, &persisted))
	for i := range persisted.Samples {
		persisted.Samples[i].ProbedAt = time.Now().Add(-30 * time.Hour).UnixMilli()
	}
	aged, err := json.Marshal(persisted)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, aged, 0600))

	reopened, err := openStore(path)
	require.NoError(t, err)
	require.Empty(t, reopened.snapshot().Samples, "samples older than 24h are pruned")
	reloadedTask, err := reopened.task(task.ID)
	require.NoError(t, err)
	qA, _, ok = reopened.nextQuestionFor(reloadedTask, tA)
	require.True(t, ok)
	require.Equal(t, "q2", qA.ID, "persisted question cursor survives restart past 24h sample retention")

	// 6. Mid-flight edit disabling pending Q2 and enabling Q3 remaps cleanly.
	svc2 := &Service{ctx: context.Background(), store: reopened, gate: make(chan struct{}, 1), schedules: make(map[string]*schedule)}
	inFlight, _, idxFlight, err := svc2.begin(task.ID, RunInput{Target: &tA, Mode: ModeIQ}, "manual")
	require.NoError(t, err)
	require.Equal(t, "Q2?", inFlight.Question)
	require.Equal(t, "22", inFlight.Answer)

	// While inFlight runs Q2, disable Q2 and enable Q3.
	editedInput := reloadedTask.TaskInput
	editedInput.Questions = []QuestionItem{
		{ID: "q1", Question: "Q1?", Answer: "11", Enabled: true},
		{ID: "q2", Question: "Q2?", Answer: "22", Enabled: false},
		{ID: "q3", Question: "Q3?", Answer: "33", Enabled: true},
	}
	editedTask, err := svc2.saveTask(task.ID, editedInput)
	require.NoError(t, err)
	// Running probe still carries its captured Q2 snapshot.
	require.Equal(t, "Q2?", inFlight.Question)
	require.NoError(t, svc2.store.appendSampleWithCursor(Sample{
		ID: newID(), TaskID: task.ID, Target: tA, Source: "manual", Mode: ModeIQ,
		ProbedAt: time.Now().UnixMilli(), OK: true, Reply: "22",
		QuestionID: "q2", Question: inFlight.Question, ExpectedAnswer: inFlight.Answer,
	}, "q1"))
	svc2.finish(inFlight, idxFlight)

	// Q2 was deleted/disabled during flight; fallbackNextID "q1" is still enabled so cursor lands on q1.
	qNext, _, ok := svc2.store.nextQuestionFor(editedTask, tA)
	require.True(t, ok)
	require.Equal(t, "q1", qNext.ID)
}

func TestLegacyTaskUpgradedToTwoQuestionsAdvancesFromRetainedSample(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "monitor.json")
	st, err := openStore(path)
	require.NoError(t, err)
	tA := Target{ChannelID: 1, Model: "a", CredentialID: "k1"}
	svc := &Service{ctx: context.Background(), store: st, gate: make(chan struct{}, 1), schedules: make(map[string]*schedule)}

	legacyTask, err := svc.saveTask("", TaskInput{
		Name: "legacy", Targets: []Target{tA}, IntervalMinutes: 10, Mode: ModeIQ,
		Question: "Candy?", Answer: "21",
	})
	require.NoError(t, err)
	require.NoError(t, st.appendSample(Sample{
		ID: newID(), TaskID: legacyTask.ID, Target: tA, Source: "scheduled", Mode: ModeIQ,
		ProbedAt: time.Now().Add(-time.Minute).UnixMilli(), OK: true, Reply: "21",
		Question: "Candy?", ExpectedAnswer: "21",
	}))

	// Owner adds a second question while keeping the legacy question first.
	upgraded, err := svc.saveTask(legacyTask.ID, TaskInput{
		Name: "legacy", Targets: []Target{tA}, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: []QuestionItem{
			{ID: LegacyQuestionID, Question: "Candy?", Answer: "21", Enabled: true},
			{ID: "q2", Question: "New Q2?", Answer: "42", Enabled: true},
		},
	})
	require.NoError(t, err)
	nextQ, _, ok := st.nextQuestionFor(upgraded, tA)
	require.True(t, ok)
	require.Equal(t, "q2", nextQ.ID, "retained legacy sample should advance immediately to the newly added second question")
}

func TestQuestionBankLoopbackRotationPerTarget(t *testing.T) {
	var mu sync.Mutex
	var prompts []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		prompts = append(prompts, body)
		mu.Unlock()
		answer := "ok"
		switch {
		case strings.Contains(body, "PROMPT_A"):
			answer = "101"
		case strings.Contains(body, "PROMPT_B"):
			answer = "202"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"q-loopback","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"` + answer + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))
	}))
	defer upstream.Close()

	client := enttest.NewEntClient(t, "sqlite3", "file:monitor_question_loopback?mode=memory&_fk=0")
	defer client.Close()
	seed := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	_, err := client.Project.Create().SetName("q-project").Save(seed)
	require.NoError(t, err)
	storage, err := client.DataStorage.Create().SetName("q-db").SetDescription("db").SetPrimary(true).SetType(datastorage.TypeDatabase).
		SetSettings(&objects.DataStorageSettings{}).SetStatus(datastorage.StatusActive).Save(seed)
	require.NoError(t, err)
	ch, err := client.Channel.Create().SetName("loopback-ch").SetType(channel.TypeOpenai).SetBaseURL(upstream.URL).
		SetCredentials(objects.ChannelCredentials{APIKeys: []string{"key-a", "key-b"}}).
		SetSupportedModels([]string{"m1"}).SetDefaultTestModel("m1").Save(seed)
	require.NoError(t, err)

	cacheConfig := xcache.Config{Mode: xcache.ModeMemory}
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: client, CacheConfig: cacheConfig})
	require.NoError(t, system.SetDefaultDataStorageID(seed, storage.ID))
	channels := biz.NewChannelServiceForTest(client)
	defer channels.Stop()
	dataStorage := &biz.DataStorageService{AbstractService: &biz.AbstractService{}, SystemService: system, Cache: xcache.NewFromConfig[ent.DataStorage](cacheConfig)}
	usage := biz.NewUsageLogService(client, system, channels)
	requests := biz.NewRequestService(client, cacheConfig, system, usage, dataStorage, biz.NewLiveStreamRegistry())
	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: client, CacheConfig: cacheConfig})
	defer protection.Stop()
	tester := orchestrator.NewTestChannelOrchestrator(channels, requests, system, usage, protection, httpclient.NewHttpClient())

	st, err := openStore(filepath.Join(t.TempDir(), "monitor.json"))
	require.NoError(t, err)
	svc := &Service{
		ctx:       context.Background(),
		deps:      Dependencies{Client: client, ChannelService: channels, Tester: tester},
		store:     st,
		gate:      make(chan struct{}, 1),
		schedules: make(map[string]*schedule),
	}
	t1 := Target{ChannelID: ch.ID, Model: "m1", CredentialID: axo.CredentialID("key-a")}
	t2 := Target{ChannelID: ch.ID, Model: "m1", CredentialID: axo.CredentialID("key-b")}
	created, err := svc.Save(context.Background(), "", TaskInput{
		Name: "cycle", Targets: []Target{t1, t2}, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: []QuestionItem{
			{ID: "qa", Title: "标题 A", Question: "PROMPT_A", Answer: "101", Enabled: true},
			{ID: "qb", Title: "标题 B", Question: "PROMPT_B", Answer: "202", Enabled: true},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "qa", created.Rows[0].NextQuestionID)
	require.Equal(t, "qa", created.Rows[1].NextQuestionID)

	// Enable task for scheduled run test.
	enableInput := created.TaskInput
	enableInput.Enabled = true
	_, err = svc.Save(context.Background(), created.ID, enableInput)
	require.NoError(t, err)

	// Manual IQ on t1 -> qa (correct) -> t1 next becomes qb, t2 stays qa.
	s1, err := svc.Run(context.Background(), created.ID, RunInput{Target: &t1, Mode: ModeIQ})
	require.NoError(t, err)
	require.True(t, s1.OK && s1.IQCorrect != nil && *s1.IQCorrect)
	require.Equal(t, "qa", s1.QuestionID)
	require.Equal(t, "标题 A", s1.QuestionTitle)
	require.Equal(t, "PROMPT_A", s1.Question)

	// Manual basic on t1 -> must NOT advance t1's question cursor!
	sBasic, err := svc.Run(context.Background(), created.ID, RunInput{Target: &t1, Mode: ModeBasic})
	require.NoError(t, err)
	require.True(t, sBasic.OK)
	require.Empty(t, sBasic.QuestionID)

	// Scheduled IQ (cursor picks t2 since t1 was just probed!) -> t2 gets qa.
	s2, err := svc.run(context.Background(), created.ID, RunInput{}, "scheduled")
	require.NoError(t, err)
	require.Equal(t, t2, s2.Target)
	require.Equal(t, "qa", s2.QuestionID)
	require.True(t, s2.OK && s2.IQCorrect != nil && *s2.IQCorrect)

	// Scheduled IQ (cursor returns to t1) -> t1 gets qb!
	s3, err := svc.run(context.Background(), created.ID, RunInput{}, "scheduled")
	require.NoError(t, err)
	require.Equal(t, t1, s3.Target)
	require.Equal(t, "qb", s3.QuestionID)
	require.Equal(t, "标题 B", s3.QuestionTitle)
	require.Equal(t, "PROMPT_B", s3.Question)
	require.True(t, s3.OK && s3.IQCorrect != nil && *s3.IQCorrect)

	// Manual IQ on t1 -> wraps back to qa!
	s4, err := svc.Run(context.Background(), created.ID, RunInput{Target: &t1, Mode: ModeIQ})
	require.NoError(t, err)
	require.Equal(t, "qa", s4.QuestionID)
	require.True(t, s4.OK && s4.IQCorrect != nil && *s4.IQCorrect)

	// Verify TaskView reports t1 -> qb, t2 -> qb.
	view, err := svc.view(context.Background(), created.ID)
	require.NoError(t, err)
	require.Equal(t, "qb", view.Rows[0].NextQuestionID)
	require.Equal(t, "qb", view.Rows[1].NextQuestionID)

	mu.Lock()
	wirePrompts := append([]string(nil), prompts...)
	mu.Unlock()
	require.Len(t, wirePrompts, 5)
	for i, want := range []string{"PROMPT_A", "", "PROMPT_A", "PROMPT_B", "PROMPT_A"} {
		if want == "" {
			require.NotContains(t, wirePrompts[i], "PROMPT_")
		} else {
			require.Contains(t, wirePrompts[i], want)
		}
	}

	// An older page cannot drop the bank by submitting just a changed scalar.
	legacyEdit := view.TaskInput
	legacyEdit.Questions = nil
	legacyEdit.Question = "Stale editor"
	_, err = svc.Save(context.Background(), view.ID, legacyEdit)
	require.ErrorContains(t, err, "reload")

	// A deliberate clear from the new UI must work even when every question is off.
	off := view.TaskInput
	off.Mode = ModeBasic
	for i := range off.Questions {
		off.Questions[i].Enabled = false
	}
	paused, err := svc.Save(context.Background(), view.ID, off)
	require.NoError(t, err)
	require.Len(t, paused.Questions, 2)
	clear := paused.TaskInput
	clear.Questions = []QuestionItem{}
	empty, err := svc.Save(context.Background(), view.ID, clear)
	require.NoError(t, err)
	require.Empty(t, empty.Questions)
	require.Empty(t, empty.Question)
	require.Empty(t, empty.Rows[0].NextQuestionID)
}

func TestDefaultQuestionsAndTitleValidation(t *testing.T) {
	defaults := DefaultQuestions()
	require.Len(t, defaults, 5)
	require.Equal(t, LegacyQuestionID, defaults[0].ID)
	require.Equal(t, DefaultQuestionTitle, defaults[0].Title)
	require.Equal(t, DefaultQuestion, defaults[0].Question)
	require.Equal(t, DefaultAnswer, defaults[0].Answer)
	baseTarget := []Target{{ChannelID: 1, Model: "m", CredentialID: "c"}}
	normalized, err := normalizeInput(TaskInput{
		Name: "defaults", Targets: baseTarget, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: defaults,
	})
	require.NoError(t, err)
	require.Len(t, normalized.Questions, 5)
	for _, item := range normalized.Questions {
		require.NotEmpty(t, item.Title)
		require.True(t, item.Enabled)
	}

	// Legacy default candy task resolves to 糖果题 without rewriting stored JSON.
	eff := EffectiveQuestions(TaskInput{Question: DefaultQuestion, Answer: DefaultAnswer})
	require.Len(t, eff, 1)
	require.Equal(t, DefaultQuestionTitle, eff[0].Title)

	// Title exceeding 200 UTF-8 bytes is rejected.
	_, err = normalizeInput(TaskInput{
		Name: "long-title", Targets: baseTarget, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: []QuestionItem{{ID: "q1", Title: strings.Repeat("题", 67), Question: "Q?", Answer: "1", Enabled: true}},
	})
	require.ErrorContains(t, err, "question title")
}

func TestSharedQuestionBankLegacyMergeDedupAndReadOnlyStartup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "monitor.json")
	defaults := DefaultQuestions()
	custom1 := QuestionItem{ID: "custom-1", Title: "自定义1", Question: "Q6?", Answer: "6", Enabled: true}
	custom2 := QuestionItem{ID: "custom-2", Title: "自定义2", Question: "Q7?", Answer: "7", Enabled: true}
	dupContentDiffID := QuestionItem{ID: "dup-id", Title: "", Question: "Q6?", Answer: "6", Enabled: true}
	sameIDDiffContent := QuestionItem{ID: "custom-1", Title: "同名不同题", Question: "Q8?", Answer: "8", Enabled: true}

	tGemini := Target{ChannelID: 1, Model: "gemini", CredentialID: "k1"}
	tGPT := Target{ChannelID: 2, Model: "gpt", CredentialID: "k2"}
	tLinxi := Target{ChannelID: 3, Model: "linxi", CredentialID: "k3"}
	tExtra := Target{ChannelID: 4, Model: "extra", CredentialID: "k4"}

	// Simulate existing v1 store without top-level questions:
	// GPT (5 defaults), Linxi (5 defaults, basic), Gemini (5 defaults + 2 custom), Extra (dup content + ID collision).
	gptDefaults := append([]QuestionItem(nil), defaults...)
	gptDefaults[1].Enabled = false // disabled in one task, enabled in others -> merged stays enabled
	legacyState := diskState{
		Version: 1,
		Tasks: []Task{
			{ID: "gpt", TaskInput: TaskInput{Name: "GPT", Targets: []Target{tGPT}, IntervalMinutes: 30, Enabled: true, Mode: ModeIQ, Questions: gptDefaults}},
			{ID: "linxi", TaskInput: TaskInput{Name: "林夕", Targets: []Target{tLinxi}, IntervalMinutes: 60, Enabled: false, Mode: ModeBasic, Questions: defaults}},
			{ID: "gemini", TaskInput: TaskInput{Name: "哈基米", Targets: []Target{tGemini}, IntervalMinutes: 15, Enabled: true, Mode: ModeIQ, Questions: append(append([]QuestionItem(nil), defaults...), custom1, custom2)}},
			{ID: "extra", TaskInput: TaskInput{Name: "附加", Targets: []Target{tExtra}, IntervalMinutes: 20, Enabled: false, Mode: ModeIQ, Questions: []QuestionItem{dupContentDiffID, sameIDDiffContent}}},
		},
		Samples: []Sample{
			{ID: "s1", TaskID: "gemini", Target: tGemini, Mode: ModeIQ, ProbedAt: time.Now().Add(-time.Minute).UnixMilli(), OK: true, QuestionID: "custom-1"},
		},
		QuestionCursors: map[string][]QuestionCursor{
			"gpt":    {{Target: tGPT, NextQuestionID: defaults[2].ID}},
			"gemini": {{Target: tGemini, NextQuestionID: "custom-2"}},
			"extra":  {{Target: tExtra, NextQuestionID: "dup-id"}},
		},
	}
	raw, err := json.Marshal(legacyState)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0600))

	st, err := openStore(path)
	require.NoError(t, err)
	require.NoError(t, st.flush(), "read-only startup and flush must not rewrite v1 monitor.json")
	afterRead, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, afterRead, "v1 store bytes remain untouched on startup")

	// Merged bank has 5 defaults + custom1 + custom2 + sameIDDiffContent (8 unique, zero lost, zero duplicated).
	shared, initialized, rev1 := st.sharedQuestionBank()
	require.True(t, initialized)
	require.NotEmpty(t, rev1)
	require.Len(t, shared, 8)
	require.Equal(t, defaults[0].ID, shared[0].ID)
	require.True(t, shared[1].Enabled, "question enabled in any task remains enabled after merge")
	require.Equal(t, "custom-1", shared[5].ID)
	require.Equal(t, "custom-2", shared[6].ID)
	require.True(t, strings.HasPrefix(shared[7].ID, "merged-"), "same ID with different content gets deterministic collision-free ID")
	require.Equal(t, "Q8?", shared[7].Question)

	// Reopening produces the exact same deterministic merged ID and revision.
	st2, err := openStore(path)
	require.NoError(t, err)
	shared2, _, rev2 := st2.sharedQuestionBank()
	require.Equal(t, shared, shared2)
	require.Equal(t, rev1, rev2)

	// Each task keeps its own mode, enabled state, targets, history and per-target cursor.
	gptTask, err := st.task("gpt")
	require.NoError(t, err)
	require.Equal(t, ModeIQ, gptTask.Mode)
	require.True(t, gptTask.Enabled)
	require.Len(t, gptTask.Questions, 8)
	linxiTask, err := st.task("linxi")
	require.NoError(t, err)
	require.Equal(t, ModeBasic, linxiTask.Mode)
	require.False(t, linxiTask.Enabled)
	require.Len(t, linxiTask.Questions, 8)

	qGPT, _, ok := st.nextQuestionFor(gptTask, tGPT)
	require.True(t, ok)
	require.Equal(t, defaults[2].ID, qGPT.ID)
	geminiTask, err := st.task("gemini")
	require.NoError(t, err)
	qGemini, _, ok := st.nextQuestionFor(geminiTask, tGemini)
	require.True(t, ok)
	require.Equal(t, "custom-2", qGemini.ID)
	extraTask, err := st.task("extra")
	require.NoError(t, err)
	qExtra, _, ok := st.nextQuestionFor(extraTask, tExtra)
	require.True(t, ok)
	require.Equal(t, "custom-1", qExtra.ID, "deduplicated cursor remaps cleanly to canonical question ID")

	// Deleting Gemini materializes the shared bank so GPT and Linxi never lose Gemini's custom questions.
	require.NoError(t, st.remove("gemini"))
	reopenedAfterDelete, err := openStore(path)
	require.NoError(t, err)
	afterDelBank, initAfterDel, _ := reopenedAfterDelete.sharedQuestionBank()
	require.True(t, initAfterDel)
	require.Equal(t, shared, afterDelBank)
}

func TestSharedQuestionBankCrossTaskMutationConflictsEmptyAndInFlight(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "monitor.json")
	st, err := openStore(path)
	require.NoError(t, err)
	svc := &Service{ctx: context.Background(), store: st, gate: make(chan struct{}, 1), schedules: make(map[string]*schedule)}

	tA := Target{ChannelID: 1, Model: "a", CredentialID: "ka"}
	tB := Target{ChannelID: 2, Model: "b", CredentialID: "kb"}
	tC := Target{ChannelID: 3, Model: "c", CredentialID: "kc"}

	// Create Task A (IQ) with initial bank [q1, q2].
	taskA, err := svc.saveTaskWithOptions("", TaskInput{
		Name: "Task A", Targets: []Target{tA}, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: []QuestionItem{
			{ID: "q1", Question: "Q1?", Answer: "1", Enabled: true},
			{ID: "q2", Question: "Q2?", Answer: "2", Enabled: true},
		},
		QuestionsRevision: uninitializedQuestionBankRevision,
	}, true)
	require.NoError(t, err)
	rev1 := taskA.QuestionsRevision
	require.NotEqual(t, uninitializedQuestionBankRevision, rev1)

	// Create Task B (Basic) without sending questions -> inherits shared bank [q1, q2].
	taskB, err := svc.saveTaskWithOptions("", TaskInput{
		Name: "Task B", Targets: []Target{tB}, IntervalMinutes: 20, Mode: ModeBasic,
	}, true)
	require.NoError(t, err)
	require.Len(t, taskB.Questions, 2)
	require.Equal(t, rev1, taskB.QuestionsRevision)

	// Advance Task A's cursor to q2; Task B stays at q1.
	activeA, _, idxA, err := svc.begin(taskA.ID, RunInput{Target: &tA, Mode: ModeIQ}, "manual")
	require.NoError(t, err)
	require.Equal(t, "Q1?", activeA.Question)
	require.NoError(t, st.appendSampleWithCursor(Sample{
		ID: newID(), TaskID: taskA.ID, Target: tA, Source: "manual", Mode: ModeIQ,
		ProbedAt: time.Now().UnixMilli(), OK: true, Reply: "1", QuestionID: "q1",
	}, "q2"))
	svc.finish(activeA, idxA)

	// Task B edits shared bank to add q3 and disable q2 -> affects Task A and reconciles Task A's cursor from q2 to q3.
	taskBUpdated, err := svc.saveTaskWithOptions(taskB.ID, TaskInput{
		Name: "Task B", Targets: []Target{tB}, IntervalMinutes: 20, Mode: ModeBasic,
		Questions: []QuestionItem{
			{ID: "q1", Question: "Q1?", Answer: "1", Enabled: true},
			{ID: "q2", Question: "Q2?", Answer: "2", Enabled: false},
			{ID: "q3", Question: "Q3?", Answer: "3", Enabled: true},
		},
		QuestionsRevision: rev1,
	}, true)
	require.NoError(t, err)
	rev2 := taskBUpdated.QuestionsRevision
	require.NotEqual(t, rev1, rev2)

	reloadedA, err := st.task(taskA.ID)
	require.NoError(t, err)
	require.Len(t, reloadedA.Questions, 3)
	nextA, _, ok := st.nextQuestionFor(reloadedA, tA)
	require.True(t, ok)
	require.Equal(t, "q3", nextA.ID, "disabling q2 via Task B remaps Task A's pending cursor from q2 to q3")

	// Stale draft from rev1 trying to edit questions is rejected with ErrQuestionBankConflict.
	_, err = svc.saveTaskWithOptions(taskA.ID, TaskInput{
		Name: "Task A", Targets: []Target{tA}, IntervalMinutes: 10, Mode: ModeIQ,
		Questions:         []QuestionItem{{ID: "q1", Question: "Stale Q1?", Answer: "1", Enabled: true}},
		QuestionsRevision: rev1,
	}, true)
	require.ErrorIs(t, err, ErrQuestionBankConflict)

	// Pre-upgrade stale HTTP client omitting QuestionsRevision cannot overwrite shared bank.
	_, err = svc.saveTaskWithOptions(taskA.ID, TaskInput{
		Name: "Task A", Targets: []Target{tA}, IntervalMinutes: 10, Mode: ModeIQ,
		Questions: []QuestionItem{{ID: "q1", Question: "Old client?", Answer: "1", Enabled: true}},
	}, true)
	require.ErrorIs(t, err, ErrQuestionBankConflict)

	// Stale tab editing ONLY non-question fields (omitting Questions) succeeds without overwriting rev2.
	taskAEdited, err := svc.saveTaskWithOptions(taskA.ID, TaskInput{
		Name: "Task A Renamed", Targets: []Target{tA}, IntervalMinutes: 15, Mode: ModeIQ,
	}, true)
	require.NoError(t, err)
	require.Equal(t, "Task A Renamed", taskAEdited.Name)
	require.Equal(t, rev2, taskAEdited.QuestionsRevision)
	require.Len(t, taskAEdited.Questions, 3)

	// Task B (Basic) cannot empty the shared bank while Task A is still ModeIQ.
	_, err = svc.saveTaskWithOptions(taskB.ID, TaskInput{
		Name: "Task B", Targets: []Target{tB}, IntervalMinutes: 20, Mode: ModeBasic,
		Questions: []QuestionItem{}, QuestionsRevision: rev2,
	}, true)
	require.ErrorContains(t, err, "Answer-check task")

	// Switch Task A to Basic, start a manual IQ probe on Task A, then clear the shared bank mid-flight via Task B.
	taskABasic, err := svc.saveTaskWithOptions(taskA.ID, TaskInput{
		Name: "Task A Renamed", Targets: []Target{tA}, IntervalMinutes: 15, Mode: ModeBasic,
	}, true)
	require.NoError(t, err)
	inFlight, _, idxFlight, err := svc.begin(taskABasic.ID, RunInput{Target: &tA, Mode: ModeIQ}, "manual")
	require.NoError(t, err)
	require.Equal(t, "Q3?", inFlight.Question)

	clearedB, err := svc.saveTaskWithOptions(taskB.ID, TaskInput{
		Name: "Task B", Targets: []Target{tB}, IntervalMinutes: 20, Mode: ModeBasic,
		Questions: []QuestionItem{}, QuestionsRevision: rev2,
	}, true)
	require.NoError(t, err)
	require.Empty(t, clearedB.Questions)
	revEmpty := clearedB.QuestionsRevision
	require.NotEqual(t, uninitializedQuestionBankRevision, revEmpty)

	// In-flight manual IQ probe completes cleanly against the now-empty shared bank.
	require.NoError(t, st.appendSampleWithCursor(Sample{
		ID: newID(), TaskID: taskA.ID, Target: tA, Source: "manual", Mode: ModeIQ,
		ProbedAt: time.Now().UnixMilli(), OK: true, Reply: "3", QuestionID: "q3",
		Question: inFlight.Question, ExpectedAnswer: inFlight.Answer,
	}, "q1"))
	svc.finish(inFlight, idxFlight)

	// Restart preserves explicit empty shared bank (initialized=true, len=0) and rejects manual IQ until re-populated.
	reopened, err := openStore(path)
	require.NoError(t, err)
	items, initialized, reopenedRev := reopened.sharedQuestionBank()
	require.True(t, initialized)
	require.Empty(t, items)
	require.Equal(t, revEmpty, reopenedRev)

	svc2 := &Service{ctx: context.Background(), store: reopened, gate: make(chan struct{}, 1), schedules: make(map[string]*schedule)}
	_, _, _, err = svc2.begin(taskB.ID, RunInput{Target: &tB, Mode: ModeIQ}, "manual")
	require.ErrorContains(t, err, "enabled IQ question")

	// Creating a new Basic task on an explicitly empty bank succeeds without resurrecting defaults.
	taskC, err := svc2.saveTaskWithOptions("", TaskInput{
		Name: "Task C", Targets: []Target{tC}, IntervalMinutes: 30, Mode: ModeBasic,
	}, true)
	require.NoError(t, err)
	require.Empty(t, taskC.Questions)
	require.Equal(t, revEmpty, taskC.QuestionsRevision)
}
