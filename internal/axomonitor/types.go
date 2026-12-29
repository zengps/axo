package axomonitor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	ModeBasic            = "basic"
	ModeIQ               = "iq"
	Retention            = 24 * time.Hour
	TickInterval         = 10 * time.Second
	DefaultQuestion      = "在一个黑色的袋子里放有三种口味的糖果, 每种糖果有两种不同的形状(圆形和五角星形, 不同的形状靠手感可以分辨)。现已知不同口味的糖和不同形状的数量统计如下表。参赛者需要在活动前决定摸出的糖果数目, 那么, 最少取出多少个糖果才能保证手中同时拥有不同形状的苹果味和桃子味的糖?(圆形苹果配五角星桃子, 或圆形桃子配五角星苹果, 均满足要求)圆形糖果: 苹果味 7 个, 桃子味 9 个, 西瓜味 8 个; 五角星形糖果: 苹果味 7 个, 桃子味 6 个, 西瓜味 4 个。只要给我答案，我只需要答案的数字。"
	DefaultQuestionTitle = "糖果题"
	DefaultAnswer        = "21"
	LegacyQuestionID     = "legacy"
	MaxTaskQuestions     = 50
	MaxQuestionTitleLen  = 200
)

var (
	ErrNotFound             = errors.New("monitor task not found")
	ErrBusy                 = errors.New("another monitor probe is running; wait for its result")
	ErrClosed               = errors.New("monitor is closed")
	ErrQuestionBankConflict = errors.New("shared question bank changed elsewhere; reload before saving question edits")
)

const uninitializedQuestionBankRevision = "unset"

// Target stores only stable host IDs, never raw credentials or copied channels.
// Ordering is the flat channel/model/credential rotation order.
type Target struct {
	ChannelID    int    `json:"channel_id"`
	Model        string `json:"model"`
	CredentialID string `json:"credential_id"`
}

// QuestionItem is one ordered answer-check prompt in a task's question bank.
type QuestionItem struct {
	ID       string `json:"id"`
	Title    string `json:"title,omitempty"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Enabled  bool   `json:"enabled"`
}

// DefaultQuestions returns the built-in multi-dimension IQ question bank.
func DefaultQuestions() []QuestionItem {
	return []QuestionItem{
		{
			ID:       LegacyQuestionID,
			Title:    DefaultQuestionTitle,
			Question: DefaultQuestion,
			Answer:   DefaultAnswer,
			Enabled:  true,
		},
		{
			ID:       "default-grid-path",
			Title:    "网格限步路径题",
			Question: "在平面直角坐标系中，一个机器人从原点 (0,0) 出发前往终点 (5,4)，每次只能向右走 1 步（x 加 1）或向上走 1 步（y 加 1）。路径不能经过障碍点 (3,1)，且不能连续朝同一个方向走 3 步（即最多连续向右 2 步，也最多连续向上 2 步）。请问从 (0,0) 到 (5,4) 共有多少条不同的合法路径？只要给我答案，我只需要答案的数字。",
			Answer:   "33",
			Enabled:  true,
		},
		{
			ID:       "default-five-logic",
			Title:    "五人真假逻辑题",
			Question: "甲、乙、丙、丁、戊五人分别持有编号 11、14、17、20、23，每人要么只说真话，要么只说假话。他们各自说了一句话：甲说「乙、丙、丁三人中至少有两人说真话」；乙说「甲和戊属于同一类人，要么都说真话，要么都说假话」；丙说「五个人中说真话的总人数是奇数」；丁说「乙和丙不可能都说真话」；戊说「所有说真话的人的编号之和大于 70」。已知恰有一种唯一成立的情况，请问所有说真话的人的编号之和是多少？只要给我答案，我只需要答案的数字。",
			Answer:   "48",
			Enabled:  true,
		},
		{
			ID:       "default-mod-binary",
			Title:    "余数二进制题",
			Question: "请找出满足以下全部条件的最小正整数 N：第一，N 除以 7 余 1；第二，N 除以 9 余 4；第三，N 的二进制表示中恰好有 4 个数字 1；第四，N 不是 5 的倍数。只要给我答案，我只需要答案的数字。",
			Answer:   "337",
			Enabled:  true,
		},
		{
			ID:       "default-dag-schedule",
			Title:    "并行调度耗时题",
			Question: "有 6 个不可拆分的任务 A、B、C、D、E、F，耗时分别为 3、5、6、4、6、4 小时，使用 2 台相同的机器并行执行（同一时刻最多运行 2 个任务）。依赖关系如下：A、B、C 无前置依赖；D 必须在 A 完成后才能开始；E 必须在 B 完成后才能开始；F 必须在 C 和 D 都完成后才能开始。此外，D 和 E 共用一台专用设备，因此不能在任何时间重叠执行。请问完成全部 6 个任务的最短总耗时是多少小时？只要给我答案，我只需要答案的数字。",
			Answer:   "15",
			Enabled:  true,
		},
	}
}

type TaskInput struct {
	Name              string         `json:"name"`
	Targets           []Target       `json:"targets"`
	IntervalMinutes   int            `json:"interval_minutes"`
	Enabled           bool           `json:"enabled"`
	Mode              string         `json:"mode"`
	Weekdays          int            `json:"weekdays"`
	StartHour         int            `json:"start_hour"`
	EndHour           int            `json:"end_hour"`
	Question          string         `json:"question"`
	Answer            string         `json:"answer"`
	Questions         []QuestionItem `json:"questions,omitempty"`
	QuestionsRevision string         `json:"questions_revision,omitempty"`
}

type Task struct {
	TaskInput
	ID        string `json:"id"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
	// Store-owned, never accepted in TaskInput. Older paused replicas could retain enabled=true
	// even though their owners had no way to schedule tasks there.
	ReplicaScheduleOptIn bool `json:"replica_schedule_opt_in,omitempty"`
}

type CredentialView struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Enabled bool   `json:"enabled"`
}

type ChannelView struct {
	ID          int              `json:"id"`
	Name        string           `json:"name"`
	Type        string           `json:"type"`
	Enabled     bool             `json:"enabled"`
	Models      []string         `json:"models"`
	Credentials []CredentialView `json:"credentials"`
}

type Catalog struct {
	Channels             []ChannelView   `json:"channels"`
	Timezone             string          `json:"timezone"`
	DefaultQuestionTitle string          `json:"default_question_title,omitempty"`
	DefaultQuestion      string          `json:"default_question"`
	DefaultAnswer        string          `json:"default_answer"`
	DefaultQuestions     []QuestionItem  `json:"default_questions,omitempty"`
	Questions            *[]QuestionItem `json:"questions,omitempty"`
	QuestionsRevision    string          `json:"questions_revision,omitempty"`
}

type Sample struct {
	ID              string `json:"id"`
	TaskID          string `json:"task_id"`
	Target          Target `json:"target"`
	ChannelName     string `json:"channel_name"`
	CredentialLabel string `json:"credential_label"`
	Source          string `json:"source"`
	Mode            string `json:"mode"`
	ProbedAt        int64  `json:"probed_at"`
	LatencyMS       int64  `json:"latency_ms"`
	OK              bool   `json:"ok"`
	Reply           string `json:"reply"`
	Error           string `json:"error"`
	QuestionID      string `json:"question_id,omitempty"`
	QuestionTitle   string `json:"question_title,omitempty"`
	Question        string `json:"question,omitempty"`
	ExpectedAnswer  string `json:"expected_answer,omitempty"`
	IQAnswer        string `json:"iq_answer,omitempty"`
	IQCorrect       *bool  `json:"iq_correct,omitempty"`
}

type History struct {
	Total            int      `json:"total"`
	SuccessRate      float64  `json:"success_rate"`
	AverageLatencyMS int64    `json:"average_latency_ms"`
	IQTotal          int      `json:"iq_total"`
	IQSuccessRate    float64  `json:"iq_success_rate"`
	Recent           []Sample `json:"recent"`
}

type Row struct {
	Target             Target  `json:"target"`
	ChannelName        string  `json:"channel_name"`
	CredentialLabel    string  `json:"credential_label"`
	ChannelEnabled     bool    `json:"channel_enabled"`
	CredentialEnabled  bool    `json:"credential_enabled"`
	CredentialDisabled bool    `json:"credential_disabled"`
	Available          bool    `json:"available"`
	ConfigurationError string  `json:"configuration_error,omitempty"`
	NextQuestionID     string  `json:"next_question_id,omitempty"`
	Latest             *Sample `json:"latest"`
	History            History `json:"history"`
}

type TaskView struct {
	Task
	InWindow      bool    `json:"in_window"`
	NextDueAt     int64   `json:"next_due_at"`
	NextTarget    *Target `json:"next_target,omitempty"`
	Running       bool    `json:"running"`
	RunningTarget *Target `json:"running_target,omitempty"`
	Rows          []Row   `json:"rows"`
}

func (t Task) WindowOpen(at time.Time) bool {
	day := (int(at.Weekday()) + 6) % 7
	hour := at.Hour()
	// Zero mask means every weekday, but still honors a configured hour window.
	hasDay := func(day int) bool { return t.Weekdays == 0 || t.Weekdays&(1<<uint(day)) != 0 }
	if t.StartHour == t.EndHour {
		return hasDay(day)
	}
	if t.StartHour < t.EndHour {
		return hasDay(day) && hour >= t.StartHour && hour < t.EndHour
	}
	if hour >= t.StartHour {
		return hasDay(day)
	}
	return hour < t.EndHour && hasDay((day+6)%7)
}

func normalizeQuestionBank(items []QuestionItem, enforceMax bool) ([]QuestionItem, string, string, error) {
	if enforceMax && len(items) > MaxTaskQuestions {
		return nil, "", "", fmt.Errorf("a task supports at most %d questions", MaxTaskQuestions)
	}
	if len(items) == 0 {
		return []QuestionItem{}, "", "", nil
	}
	seenQuestions := make(map[string]bool, len(items))
	normalized := make([]QuestionItem, len(items))
	for i, item := range items {
		item.ID = strings.TrimSpace(item.ID)
		item.Title = strings.TrimSpace(item.Title)
		item.Question = strings.TrimSpace(item.Question)
		item.Answer = strings.TrimSpace(item.Answer)
		if item.ID == "" || len(item.ID) > 128 {
			return nil, "", "", fmt.Errorf("every question requires an id of 1–128 bytes")
		}
		if len(item.Title) > MaxQuestionTitleLen {
			return nil, "", "", fmt.Errorf("question title must fit %d bytes", MaxQuestionTitleLen)
		}
		if seenQuestions[item.ID] {
			return nil, "", "", fmt.Errorf("duplicate question id %q", item.ID)
		}
		seenQuestions[item.ID] = true
		if item.Question == "" || item.Answer == "" {
			return nil, "", "", fmt.Errorf("every question requires both question text and an expected answer")
		}
		if len(item.Question) > 16000 || len(item.Answer) > 2000 {
			return nil, "", "", fmt.Errorf("IQ question or answer is too long")
		}
		normalized[i] = item
	}
	firstQ, firstA := firstEnabledQuestion(normalized)
	return normalized, firstQ, firstA, nil
}

func firstEnabledQuestion(items []QuestionItem) (string, string) {
	for _, item := range items {
		if item.Enabled {
			return item.Question, item.Answer
		}
	}
	return "", ""
}

func enabledFromSlice(items []QuestionItem) []QuestionItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]QuestionItem, 0, len(items))
	for _, item := range items {
		if item.Enabled {
			out = append(out, item)
		}
	}
	return out
}

func cloneQuestionItems(items []QuestionItem) []QuestionItem {
	if items == nil {
		return nil
	}
	out := make([]QuestionItem, len(items))
	copy(out, items)
	return out
}

func questionItemsEqual(a, b []QuestionItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func questionBankRevision(items []QuestionItem, initialized bool) string {
	if !initialized {
		return uninitializedQuestionBankRevision
	}
	if items == nil {
		items = []QuestionItem{}
	}
	raw, _ := json.Marshal(items)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func normalizeInputBase(input TaskInput) (TaskInput, error) {
	return normalizeInputBaseWithMax(input, true)
}

func normalizeInputBaseWithMax(input TaskInput, enforceMaxQuestions bool) (TaskInput, error) {
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" || len(input.Name) > 200 {
		return input, fmt.Errorf("task name must contain 1–200 bytes")
	}
	if input.IntervalMinutes < 1 || input.IntervalMinutes > 1440 {
		return input, fmt.Errorf("interval_minutes must be 1–1440")
	}
	if input.Weekdays < 0 || input.Weekdays > 127 || input.StartHour < 0 || input.StartHour > 23 || input.EndHour < 0 || input.EndHour > 23 {
		return input, fmt.Errorf("invalid weekday/hour window")
	}
	if input.Mode != ModeBasic && input.Mode != ModeIQ {
		return input, fmt.Errorf("mode must be basic or iq")
	}
	input.Question = strings.TrimSpace(input.Question)
	input.Answer = strings.TrimSpace(input.Answer)
	input.QuestionsRevision = strings.TrimSpace(input.QuestionsRevision)
	if len(input.Question) > 16000 || len(input.Answer) > 2000 {
		return input, fmt.Errorf("IQ question or answer is too long")
	}
	if input.Questions != nil {
		normalized, firstQ, firstA, err := normalizeQuestionBank(input.Questions, enforceMaxQuestions)
		if err != nil {
			return input, err
		}
		input.Questions = normalized
		input.Question = firstQ
		input.Answer = firstA
	}
	if len(input.Targets) == 0 || len(input.Targets) > 200 {
		return input, fmt.Errorf("a task requires 1–200 explicit targets")
	}
	seen := make(map[Target]bool, len(input.Targets))
	for i := range input.Targets {
		target := &input.Targets[i]
		target.Model = strings.TrimSpace(target.Model)
		if target.ChannelID <= 0 || target.Model == "" || target.CredentialID == "" {
			return input, fmt.Errorf("every target requires channel_id, model and credential_id")
		}
		if seen[*target] {
			return input, fmt.Errorf("duplicate channel/model/credential target")
		}
		seen[*target] = true
	}
	return input, nil
}

func normalizeInput(input TaskInput) (TaskInput, error) {
	input, err := normalizeInputBase(input)
	if err != nil {
		return input, err
	}
	if input.Mode == ModeIQ && len(EnabledQuestions(input)) == 0 {
		if len(input.Questions) > 0 {
			return input, fmt.Errorf("IQ probes require at least one enabled question")
		}
		return input, fmt.Errorf("IQ probes require both a question and an answer")
	}
	return input, nil
}

// EffectiveQuestions returns the ordered question bank for a task, treating a
// legacy single-question task as a single enabled item without rewriting disk.
func EffectiveQuestions(input TaskInput) []QuestionItem {
	if len(input.Questions) > 0 {
		return append([]QuestionItem(nil), input.Questions...)
	}
	q := strings.TrimSpace(input.Question)
	a := strings.TrimSpace(input.Answer)
	if q != "" && a != "" {
		title := ""
		if q == DefaultQuestion {
			title = DefaultQuestionTitle
		}
		return []QuestionItem{{ID: LegacyQuestionID, Title: title, Question: q, Answer: a, Enabled: true}}
	}
	return nil
}

// EnabledQuestions returns the enabled questions in configured rotation order.
func EnabledQuestions(input TaskInput) []QuestionItem {
	all := EffectiveQuestions(input)
	if len(all) == 0 {
		return nil
	}
	enabled := all[:0]
	for _, item := range all {
		if item.Enabled {
			enabled = append(enabled, item)
		}
	}
	return enabled
}
