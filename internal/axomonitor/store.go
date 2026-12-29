package axomonitor

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type QuestionCursor struct {
	Target         Target `json:"target"`
	NextQuestionID string `json:"next_question_id"`
}

type diskState struct {
	Version         int                         `json:"version"`
	Questions       *[]QuestionItem             `json:"questions,omitempty"`
	Tasks           []Task                      `json:"tasks"`
	Samples         []Sample                    `json:"samples"`
	QuestionCursors map[string][]QuestionCursor `json:"question_cursors,omitempty"`
}

type sharedBankState struct {
	items        []QuestionItem
	initialized  bool
	revision     string
	taskIDRemaps map[string]map[string]string
}

type questionContentKey struct {
	question string
	answer   string
}

func collisionFreeQuestionID(taskID, rawID, question, answer string, taken map[string]int) string {
	for attempt := 0; ; attempt++ {
		h := sha256.New()
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%d", taskID, rawID, question, answer, attempt)
		candidate := "merged-" + hex.EncodeToString(h.Sum(nil)[:8])
		if _, exists := taken[candidate]; !exists {
			return candidate
		}
	}
}

func resolveSharedBank(data diskState) sharedBankState {
	if data.Questions != nil {
		items := cloneQuestionItems(*data.Questions)
		if items == nil {
			items = []QuestionItem{}
		}
		return sharedBankState{
			items:       items,
			initialized: true,
			revision:    questionBankRevision(items, true),
		}
	}
	var merged []QuestionItem
	byID := make(map[string]int)
	byContent := make(map[questionContentKey]int)
	var remaps map[string]map[string]string
	recordRemap := func(taskID, fromID, toID string) {
		if fromID == "" || toID == "" || fromID == toID {
			return
		}
		if remaps == nil {
			remaps = make(map[string]map[string]string)
		}
		if remaps[taskID] == nil {
			remaps[taskID] = make(map[string]string)
		}
		remaps[taskID][fromID] = toID
	}
	for _, task := range data.Tasks {
		for _, item := range EffectiveQuestions(task.TaskInput) {
			origID := strings.TrimSpace(item.ID)
			item.ID = origID
			item.Title = strings.TrimSpace(item.Title)
			item.Question = strings.TrimSpace(item.Question)
			item.Answer = strings.TrimSpace(item.Answer)
			key := questionContentKey{question: item.Question, answer: item.Answer}
			if idx, ok := byID[item.ID]; ok && merged[idx].Question == item.Question && merged[idx].Answer == item.Answer {
				if merged[idx].Title == "" && item.Title != "" {
					merged[idx].Title = item.Title
				}
				merged[idx].Enabled = merged[idx].Enabled || item.Enabled
				continue
			}
			if idx, ok := byContent[key]; ok {
				if merged[idx].Title == "" && item.Title != "" {
					merged[idx].Title = item.Title
				}
				merged[idx].Enabled = merged[idx].Enabled || item.Enabled
				recordRemap(task.ID, origID, merged[idx].ID)
				continue
			}
			if _, taken := byID[item.ID]; taken {
				item.ID = collisionFreeQuestionID(task.ID, origID, item.Question, item.Answer, byID)
				recordRemap(task.ID, origID, item.ID)
			}
			idx := len(merged)
			merged = append(merged, item)
			byID[item.ID] = idx
			byContent[key] = idx
		}
	}
	if len(merged) == 0 {
		return sharedBankState{
			initialized: false,
			revision:    uninitializedQuestionBankRevision,
		}
	}
	return sharedBankState{
		items:        merged,
		initialized:  true,
		revision:     questionBankRevision(merged, true),
		taskIDRemaps: remaps,
	}
}

type store struct {
	mu                  sync.Mutex
	ioMu                sync.Mutex // always acquired before mu; serializes atomic disk writes without blocking reads
	path                string
	data                diskState
	requireReplicaOptIn bool
	dirty               bool // pruned/unpersisted samples; a read-only empty instance needs no periodic disk writes
	gen                 uint64
	sampleGen           uint64
}

func newID() string {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		panic(fmt.Errorf("monitor ID entropy: %w", err))
	}
	return hex.EncodeToString(bytes[:])
}

func openStore(path string) (*store, error) {
	s := &store{path: path, data: diskState{Version: 1, Tasks: []Task{}, Samples: []Sample{}}}
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read monitor store: %w", err)
	}
	if err := json.Unmarshal(body, &s.data); err != nil {
		return nil, fmt.Errorf("decode monitor store (not replaced): %w", err)
	}
	if s.data.Version != 1 {
		return nil, fmt.Errorf("unsupported monitor store version %d", s.data.Version)
	}
	if s.data.Questions != nil {
		if _, _, _, err := normalizeQuestionBank(*s.data.Questions, false); err != nil {
			return nil, fmt.Errorf("invalid saved monitor shared question bank: %w", err)
		}
	}
	for _, task := range s.data.Tasks {
		if _, err := normalizeInputBaseWithMax(task.TaskInput, false); err != nil {
			return nil, fmt.Errorf("invalid saved monitor task %s: %w", task.ID, err)
		}
	}
	bank := resolveSharedBank(s.data)
	enabled := enabledFromSlice(bank.items)
	for _, task := range s.data.Tasks {
		if task.Mode == ModeIQ && len(enabled) == 0 {
			return nil, fmt.Errorf("invalid saved monitor task %s: IQ probes require at least one enabled question", task.ID)
		}
	}
	if err := validateQuestionCursors(s.data.Tasks, s.data.QuestionCursors); err != nil {
		return nil, err
	}
	s.pruneLocked(time.Now())
	return s, nil
}

func (s *store) pruneLocked(now time.Time) {
	cutoff := now.Add(-Retention).UnixMilli()
	kept := s.data.Samples[:0]
	for _, sample := range s.data.Samples {
		if sample.ProbedAt >= cutoff {
			kept = append(kept, sample)
		}
	}
	if len(kept) != len(s.data.Samples) {
		s.dirty = true
		s.sampleGen++
		s.gen++
	}
	s.data.Samples = kept
}

func writeMonitorStateFile(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".monitor-*.json")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(body); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// persistLatestLocked writes a snapshot with ioMu held; reads can continue during I/O.
func (s *store) persistLatestLocked(prune bool) error {
	s.mu.Lock()
	if prune {
		s.pruneLocked(time.Now())
	}
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	body, err := json.Marshal(s.data)
	gen := s.gen
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := writeMonitorStateFile(s.path, body); err != nil {
		return err
	}
	s.mu.Lock()
	if s.gen == gen {
		s.dirty = false
	}
	s.mu.Unlock()
	return nil
}

func (s *store) flush() error {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	return s.persistLatestLocked(true)
}

// Mask legacy enablement and project the instance shared question bank on reads,
// without rewriting tasks or retained samples on open/flush.
func (s *store) effectiveTaskLocked(task Task, bank sharedBankState) Task {
	task = cloneTask(task)
	if s.requireReplicaOptIn && !task.ReplicaScheduleOptIn {
		task.Enabled = false
	}
	task.QuestionsRevision = bank.revision
	if !bank.initialized {
		return task
	}
	if s.data.Questions == nil && len(task.Questions) == 0 && len(bank.items) == 1 &&
		bank.items[0].ID == LegacyQuestionID &&
		strings.TrimSpace(task.Question) == bank.items[0].Question &&
		strings.TrimSpace(task.Answer) == bank.items[0].Answer {
		return task
	}
	if len(bank.items) > 0 {
		task.Questions = cloneQuestionItems(bank.items)
		task.Question, task.Answer = firstEnabledQuestion(bank.items)
	} else {
		task.Questions = nil
		task.Question = ""
		task.Answer = ""
	}
	return task
}

func (s *store) sharedQuestionBank() ([]QuestionItem, bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bank := resolveSharedBank(s.data)
	if !bank.initialized {
		return nil, false, bank.revision
	}
	items := cloneQuestionItems(bank.items)
	if items == nil {
		items = []QuestionItem{}
	}
	return items, true, bank.revision
}

func (s *store) viewSnapshot() (diskState, sharedBankState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	bank := resolveSharedBank(s.data)
	data := diskState{
		Version:         1,
		Tasks:           make([]Task, len(s.data.Tasks)),
		Samples:         append([]Sample{}, s.data.Samples...),
		QuestionCursors: cloneQuestionCursors(s.data.QuestionCursors),
	}
	if s.data.Questions != nil {
		copied := cloneQuestionItems(*s.data.Questions)
		if copied == nil {
			copied = []QuestionItem{}
		}
		data.Questions = &copied
	}
	for i, task := range s.data.Tasks {
		data.Tasks[i] = s.effectiveTaskLocked(task, bank)
	}
	return data, bank
}

func (s *store) snapshot() diskState {
	data, _ := s.viewSnapshot()
	return data
}

func (s *store) samplesForTask(id string) []Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	var out []Sample
	for _, sample := range s.data.Samples {
		if sample.TaskID == id {
			out = append(out, sample)
		}
	}
	return out
}

func (s *store) task(id string) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bank := resolveSharedBank(s.data)
	for _, task := range s.data.Tasks {
		if task.ID == id {
			return s.effectiveTaskLocked(task, bank), nil
		}
	}
	return Task{}, ErrNotFound
}

func (s *store) put(id string, input TaskInput) (Task, error) {
	return s.putWithOptions(id, input, false)
}

func (s *store) putWithOptions(id string, input TaskInput, requireBankRevision bool) (Task, error) {
	normalizedInput, err := normalizeInputBase(input)
	if err != nil {
		return Task{}, err
	}
	input = normalizedInput
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	now := time.Now().UnixMilli()
	input.Targets = append([]Target(nil), input.Targets...)
	if input.Questions != nil {
		input.Questions = cloneQuestionItems(input.Questions)
	}
	curBank := resolveSharedBank(s.data)
	old := s.data.Tasks
	var previous Task
	editIndex := -1
	if id == "" {
		if len(old) >= 200 {
			s.mu.Unlock()
			return Task{}, fmt.Errorf("monitor supports at most 200 tasks")
		}
	} else {
		for i := range old {
			if old[i].ID == id {
				previous = old[i]
				editIndex = i
				break
			}
		}
		if editIndex < 0 {
			s.mu.Unlock()
			return Task{}, ErrNotFound
		}
	}

	var nextBankItems []QuestionItem
	nextBankInitialized := curBank.initialized
	bankExplicitlyEdited := false
	if input.Questions != nil {
		bankChanged := !curBank.initialized || !questionItemsEqual(input.Questions, curBank.items)
		if input.QuestionsRevision != "" && input.QuestionsRevision != curBank.revision {
			s.mu.Unlock()
			return Task{}, ErrQuestionBankConflict
		}
		if input.QuestionsRevision == "" && requireBankRevision && curBank.initialized && bankChanged {
			s.mu.Unlock()
			return Task{}, ErrQuestionBankConflict
		}
		nextBankItems = cloneQuestionItems(input.Questions)
		nextBankInitialized = true
		bankExplicitlyEdited = true
	} else if curBank.initialized {
		curFirstQ, curFirstA := firstEnabledQuestion(curBank.items)
		unchangedScalar := (input.Question == "" && input.Answer == "") ||
			(input.Question == curFirstQ && input.Answer == curFirstA) ||
			(editIndex >= 0 && input.Question == strings.TrimSpace(previous.Question) && input.Answer == strings.TrimSpace(previous.Answer))
		if unchangedScalar {
			nextBankItems = cloneQuestionItems(curBank.items)
		} else if editIndex >= 0 && len(old) == 1 && s.data.Questions == nil && len(previous.Questions) == 0 &&
			len(curBank.items) == 1 && curBank.items[0].ID == LegacyQuestionID && input.Question != "" && input.Answer != "" {
			nextBankItems = EffectiveQuestions(input)
		} else {
			s.mu.Unlock()
			return Task{}, fmt.Errorf("this task uses the shared question bank; reload it before editing questions")
		}
	} else if input.Question != "" && input.Answer != "" {
		nextBankItems = EffectiveQuestions(input)
		nextBankInitialized = true
	}

	task := Task{TaskInput: input, ID: id, UpdatedAt: now}
	task.QuestionsRevision = ""
	next := make([]Task, len(old), len(old)+1)
	for i := range old {
		next[i] = cloneTask(old[i])
		next[i].QuestionsRevision = ""
	}
	if editIndex < 0 {
		task.ID = newID()
		task.CreatedAt = now
		// A create request can never silently arm a new upstream probe.
		task.Enabled = false
		next = append(next, task)
		editIndex = len(next) - 1
	} else {
		task.CreatedAt = previous.CreatedAt
		task.ReplicaScheduleOptIn = s.requireReplicaOptIn && input.Enabled
		next[editIndex] = task
	}

	nextEnabled := enabledFromSlice(nextBankItems)
	if task.Mode == ModeIQ && len(nextEnabled) == 0 {
		s.mu.Unlock()
		if len(nextBankItems) > 0 {
			return Task{}, fmt.Errorf("IQ probes require at least one enabled question")
		}
		return Task{}, fmt.Errorf("IQ probes require both a question and an answer")
	}
	for i := range next {
		if i != editIndex && next[i].Mode == ModeIQ && len(nextEnabled) == 0 {
			s.mu.Unlock()
			return Task{}, fmt.Errorf("cannot disable or remove all questions while Answer-check task %q is configured", next[i].Name)
		}
	}

	var nextDiskQuestions *[]QuestionItem
	materializeShared := s.data.Questions != nil || bankExplicitlyEdited ||
		(nextBankInitialized && (len(next) > 1 || len(nextBankItems) > 1 || (editIndex >= 0 && len(previous.Questions) > 0)))
	if materializeShared {
		persisted := cloneQuestionItems(nextBankItems)
		if persisted == nil {
			persisted = []QuestionItem{}
		}
		nextDiskQuestions = &persisted
		firstQ, firstA := firstEnabledQuestion(persisted)
		for i := range next {
			if len(persisted) > 0 {
				next[i].Questions = cloneQuestionItems(persisted)
				next[i].Question = firstQ
				next[i].Answer = firstA
			} else {
				next[i].Questions = nil
				next[i].Question = ""
				next[i].Answer = ""
			}
		}
	} else if editIndex >= 0 && input.Questions == nil && curBank.initialized && input.Question == "" && input.Answer == "" {
		next[editIndex].Question = previous.Question
		next[editIndex].Answer = previous.Answer
	}

	prevEnabled := enabledFromSlice(curBank.items)
	nextCursors := reconcileAllQuestionCursors(s.data.QuestionCursors, next, prevEnabled, nextEnabled, curBank.taskIDRemaps)
	prevSampleGen := s.sampleGen
	nextState := diskState{
		Version:         1,
		Questions:       nextDiskQuestions,
		Tasks:           next,
		Samples:         s.data.Samples,
		QuestionCursors: cleanQuestionCursors(nextCursors),
	}
	body, err := json.Marshal(nextState)
	s.mu.Unlock()
	if err != nil {
		return Task{}, err
	}
	if err := writeMonitorStateFile(s.path, body); err != nil {
		return Task{}, err
	}
	s.mu.Lock()
	s.data.Questions = nextDiskQuestions
	s.data.Tasks = next
	s.data.QuestionCursors = cleanQuestionCursors(nextCursors)
	s.gen++
	if s.sampleGen == prevSampleGen {
		s.dirty = false
	} else {
		s.dirty = true
	}
	saved := s.effectiveTaskLocked(next[editIndex], resolveSharedBank(s.data))
	s.mu.Unlock()
	return saved, nil
}

func (s *store) setEnabled(id string, enabled bool) error {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	editIndex := -1
	for i := range s.data.Tasks {
		if s.data.Tasks[i].ID == id {
			editIndex = i
			break
		}
	}
	if editIndex < 0 {
		s.mu.Unlock()
		return ErrNotFound
	}
	if enabled && s.data.Tasks[editIndex].Mode == ModeIQ {
		bank := resolveSharedBank(s.data)
		if len(enabledFromSlice(bank.items)) == 0 {
			s.mu.Unlock()
			return fmt.Errorf("IQ probes require at least one enabled question")
		}
	}
	next := make([]Task, len(s.data.Tasks))
	for i := range s.data.Tasks {
		next[i] = cloneTask(s.data.Tasks[i])
	}
	next[editIndex].Enabled = enabled
	next[editIndex].ReplicaScheduleOptIn = s.requireReplicaOptIn && enabled
	next[editIndex].UpdatedAt = time.Now().UnixMilli()
	prevSampleGen := s.sampleGen
	body, err := json.Marshal(diskState{
		Version:         1,
		Questions:       s.data.Questions,
		Tasks:           next,
		Samples:         s.data.Samples,
		QuestionCursors: cleanQuestionCursors(s.data.QuestionCursors),
	})
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := writeMonitorStateFile(s.path, body); err != nil {
		return err
	}
	s.mu.Lock()
	s.data.Tasks = next
	s.gen++
	if s.sampleGen == prevSampleGen {
		s.dirty = false
	} else {
		s.dirty = true
	}
	s.mu.Unlock()
	return nil
}

func (s *store) remove(id string) error {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	curBank := resolveSharedBank(s.data)
	nextCursors := cloneQuestionCursors(s.data.QuestionCursors)
	delete(nextCursors, id)
	nextTasks := make([]Task, 0, len(s.data.Tasks))
	found := false
	for _, task := range s.data.Tasks {
		if task.ID == id {
			found = true
		} else {
			nextTasks = append(nextTasks, cloneTask(task))
		}
	}
	if !found {
		s.mu.Unlock()
		return ErrNotFound
	}
	nextDiskQuestions := s.data.Questions
	if nextDiskQuestions == nil && curBank.initialized && len(curBank.items) > 0 {
		persisted := cloneQuestionItems(curBank.items)
		nextDiskQuestions = &persisted
		firstQ, firstA := firstEnabledQuestion(persisted)
		for i := range nextTasks {
			nextTasks[i].Questions = cloneQuestionItems(persisted)
			nextTasks[i].Question = firstQ
			nextTasks[i].Answer = firstA
		}
		enabled := enabledFromSlice(persisted)
		nextCursors = reconcileAllQuestionCursors(nextCursors, nextTasks, enabled, enabled, curBank.taskIDRemaps)
	}
	next := diskState{
		Version:         1,
		Questions:       nextDiskQuestions,
		Tasks:           nextTasks,
		Samples:         []Sample{},
		QuestionCursors: cleanQuestionCursors(nextCursors),
	}
	for _, sample := range s.data.Samples {
		if sample.TaskID != id {
			next.Samples = append(next.Samples, sample)
		}
	}
	prevSampleGen := s.sampleGen
	body, err := json.Marshal(next)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := writeMonitorStateFile(s.path, body); err != nil {
		return err
	}
	s.mu.Lock()
	keptSamples := make([]Sample, 0, len(s.data.Samples))
	for _, sample := range s.data.Samples {
		if sample.TaskID != id {
			keptSamples = append(keptSamples, sample)
		}
	}
	s.data.Questions = nextDiskQuestions
	s.data.Tasks = nextTasks
	s.data.Samples = keptSamples
	s.data.QuestionCursors = cleanQuestionCursors(nextCursors)
	s.gen++
	if s.sampleGen == prevSampleGen {
		s.dirty = false
	} else {
		s.dirty = true
	}
	s.mu.Unlock()
	return nil
}

func (s *store) appendSample(sample Sample) error {
	return s.appendSampleWithCursor(sample, "")
}

func (s *store) appendSampleWithCursor(sample Sample, fallbackNextID string) error {
	// An edit must not commit an older cursor after this sample advances it.
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	s.pruneLocked(time.Now())
	s.data.Samples = append(s.data.Samples, sample)
	if sample.Mode == ModeIQ && sample.QuestionID != "" {
		bank := resolveSharedBank(s.data)
		enabled := enabledFromSlice(bank.items)
		for _, task := range s.data.Tasks {
			if task.ID != sample.TaskID {
				continue
			}
			if !taskHasTarget(task.Targets, sample.Target) {
				break
			}
			if len(enabled) >= 2 {
				remap := bank.taskIDRemaps[task.ID]
				probedID := applyIDRemap(sample.QuestionID, remap)
				fallbackID := applyIDRemap(fallbackNextID, remap)
				nextID := advanceQuestionID(enabled, probedID, fallbackID)
				if s.data.QuestionCursors == nil {
					s.data.QuestionCursors = make(map[string][]QuestionCursor)
				}
				s.data.QuestionCursors[task.ID] = upsertQuestionCursor(s.data.QuestionCursors[task.ID], sample.Target, nextID)
			} else if s.data.QuestionCursors != nil {
				s.data.QuestionCursors[task.ID] = removeQuestionCursor(s.data.QuestionCursors[task.ID], sample.Target)
				s.data.QuestionCursors = cleanQuestionCursors(s.data.QuestionCursors)
			}
			break
		}
	}
	s.dirty = true
	s.sampleGen++
	s.gen++
	s.mu.Unlock()
	// Keep the completed result in memory even if persistence fails; the error
	// is returned to the caller and Close/a later sample can retry the flush.
	return s.persistLatestLocked(false)
}

func (s *store) nextQuestionFor(task Task, target Target) (QuestionItem, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bank := resolveSharedBank(s.data)
	enabled := enabledFromSlice(bank.items)
	if len(enabled) == 0 {
		return QuestionItem{}, "", false
	}
	var cursors []QuestionCursor
	if s.data.QuestionCursors != nil {
		cursors = s.data.QuestionCursors[task.ID]
	}
	nextID := resolveNextQuestionID(enabled, task.ID, target, cursors, s.data.Samples, bank.taskIDRemaps[task.ID])
	idx := 0
	for i, item := range enabled {
		if item.ID == nextID {
			idx = i
			break
		}
	}
	chosen := enabled[idx]
	successor := enabled[(idx+1)%len(enabled)].ID
	return chosen, successor, true
}

func cloneTask(task Task) Task {
	task.Targets = append([]Target(nil), task.Targets...)
	if task.Questions != nil {
		task.Questions = append([]QuestionItem(nil), task.Questions...)
	}
	return task
}

func cloneQuestionCursors(src map[string][]QuestionCursor) map[string][]QuestionCursor {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string][]QuestionCursor, len(src))
	for id, entries := range src {
		if len(entries) == 0 {
			continue
		}
		out[id] = append([]QuestionCursor(nil), entries...)
	}
	return cleanQuestionCursors(out)
}

func cleanQuestionCursors(src map[string][]QuestionCursor) map[string][]QuestionCursor {
	if len(src) == 0 {
		return nil
	}
	for id, entries := range src {
		if len(entries) == 0 {
			delete(src, id)
		}
	}
	if len(src) == 0 {
		return nil
	}
	return src
}

func validateQuestionCursors(tasks []Task, cursors map[string][]QuestionCursor) error {
	if len(cursors) == 0 {
		return nil
	}
	byID := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		byID[task.ID] = true
	}
	for taskID, entries := range cursors {
		if !byID[taskID] {
			return fmt.Errorf("invalid saved monitor question cursor owner %s", taskID)
		}
		seen := make(map[Target]bool, len(entries))
		for _, entry := range entries {
			if entry.Target.ChannelID <= 0 || strings.TrimSpace(entry.Target.Model) == "" || entry.Target.CredentialID == "" {
				return fmt.Errorf("invalid saved monitor question cursor target in task %s", taskID)
			}
			if strings.TrimSpace(entry.NextQuestionID) == "" {
				return fmt.Errorf("invalid saved monitor question cursor next_question_id in task %s", taskID)
			}
			if seen[entry.Target] {
				return fmt.Errorf("duplicate saved monitor question cursor in task %s", taskID)
			}
			seen[entry.Target] = true
		}
	}
	return nil
}

func taskHasTarget(targets []Target, target Target) bool {
	for _, candidate := range targets {
		if candidate == target {
			return true
		}
	}
	return false
}

func upsertQuestionCursor(entries []QuestionCursor, target Target, nextID string) []QuestionCursor {
	for i := range entries {
		if entries[i].Target == target {
			entries[i].NextQuestionID = nextID
			return entries
		}
	}
	return append(entries, QuestionCursor{Target: target, NextQuestionID: nextID})
}

func removeQuestionCursor(entries []QuestionCursor, target Target) []QuestionCursor {
	out := entries[:0]
	for _, entry := range entries {
		if entry.Target != target {
			out = append(out, entry)
		}
	}
	return out
}

func advanceQuestionID(enabled []QuestionItem, probedID, fallbackNextID string) string {
	for i, item := range enabled {
		if item.ID == probedID {
			return enabled[(i+1)%len(enabled)].ID
		}
	}
	if fallbackNextID != "" {
		for _, item := range enabled {
			if item.ID == fallbackNextID {
				return fallbackNextID
			}
		}
	}
	return enabled[0].ID
}

func remapQuestionID(prevEnabled, currEnabled, current []QuestionItem, pendingID string) string {
	// A disabled item still has a position. Prefer its successor in the
	// edited bank (including newly added questions) before wrapping around.
	for pos, item := range current {
		if item.ID == pendingID && !item.Enabled {
			for step := 1; step < len(current); step++ {
				if next := current[(pos+step)%len(current)]; next.Enabled {
					return next.ID
				}
			}
		}
	}
	currSet := make(map[string]bool, len(currEnabled))
	for _, item := range currEnabled {
		currSet[item.ID] = true
	}
	if currSet[pendingID] {
		return pendingID
	}
	start := -1
	for i, item := range prevEnabled {
		if item.ID == pendingID {
			start = i
			break
		}
	}
	if start >= 0 {
		for offset := 1; offset < len(prevEnabled); offset++ {
			candidate := prevEnabled[(start+offset)%len(prevEnabled)].ID
			if currSet[candidate] {
				return candidate
			}
		}
	}
	return currEnabled[0].ID
}

func applyIDRemap(id string, remap map[string]string) string {
	if id == "" || len(remap) == 0 {
		return id
	}
	if mapped, ok := remap[id]; ok {
		return mapped
	}
	return id
}

func reconcileAllQuestionCursors(
	cursors map[string][]QuestionCursor,
	tasks []Task,
	prevEnabled, currEnabled []QuestionItem,
	remaps map[string]map[string]string,
) map[string][]QuestionCursor {
	if len(cursors) == 0 || len(currEnabled) <= 1 {
		return nil
	}
	next := make(map[string][]QuestionCursor, len(cursors))
	for _, task := range tasks {
		entries := cursors[task.ID]
		if len(entries) == 0 {
			continue
		}
		remap := remaps[task.ID]
		kept := make([]QuestionCursor, 0, len(entries))
		seen := make(map[Target]bool, len(entries))
		for _, entry := range entries {
			if !taskHasTarget(task.Targets, entry.Target) || seen[entry.Target] {
				continue
			}
			seen[entry.Target] = true
			pendingID := applyIDRemap(entry.NextQuestionID, remap)
			kept = append(kept, QuestionCursor{
				Target:         entry.Target,
				NextQuestionID: remapQuestionID(prevEnabled, currEnabled, task.Questions, pendingID),
			})
		}
		if len(kept) > 0 {
			next[task.ID] = kept
		}
	}
	return cleanQuestionCursors(next)
}

func resolveNextQuestionID(enabled []QuestionItem, taskID string, target Target, cursors []QuestionCursor, samples []Sample, idRemap map[string]string) string {
	if len(enabled) == 0 {
		return ""
	}
	if len(enabled) == 1 {
		return enabled[0].ID
	}
	for _, entry := range cursors {
		if entry.Target == target {
			targetNextID := applyIDRemap(entry.NextQuestionID, idRemap)
			for _, item := range enabled {
				if item.ID == targetNextID {
					return item.ID
				}
			}
			break
		}
	}
	// Fallback when no persisted cursor exists yet (e.g. a legacy task gained a 2nd question):
	// pick the question after this target's most recent retained IQ sample.
	var latest *Sample
	for i := range samples {
		sample := &samples[i]
		if sample.TaskID != taskID || sample.Target != target || sample.Mode != ModeIQ {
			continue
		}
		if latest == nil || sample.ProbedAt >= latest.ProbedAt {
			latest = sample
		}
	}
	if latest != nil {
		if latest.QuestionID != "" {
			latestID := applyIDRemap(latest.QuestionID, idRemap)
			for idx, item := range enabled {
				if item.ID == latestID {
					return enabled[(idx+1)%len(enabled)].ID
				}
			}
		}
		q := strings.TrimSpace(latest.Question)
		a := strings.TrimSpace(latest.ExpectedAnswer)
		if q != "" && a != "" {
			for i, item := range enabled {
				if item.Question == q && item.Answer == a {
					return enabled[(i+1)%len(enabled)].ID
				}
			}
		}
	}
	return enabled[0].ID
}
