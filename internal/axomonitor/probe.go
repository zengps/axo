package axomonitor

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

type RunInput struct {
	Target *Target `json:"target,omitempty"`
	Mode   string  `json:"mode,omitempty"`
}

// Run performs exactly one manually selected (or next rotating) target. It does
// not arm the task; the same global lane is shared by manual and scheduled runs.
func (s *Service) Run(ctx context.Context, id string, input RunInput) (Sample, error) {
	return s.run(ctx, id, input, "manual")
}

func (s *Service) run(caller context.Context, id string, input RunInput, source string) (Sample, error) {
	if err := caller.Err(); err != nil {
		return Sample{}, err
	}
	task, target, index, err := s.begin(id, input, source)
	if err != nil {
		return Sample{}, err
	}
	defer s.finish(task, index)
	s.mu.Lock()
	var activeQuestionID string
	var activeQuestionTitle string
	if s.runningQuestion != nil {
		activeQuestionID = s.runningQuestion.ID
		activeQuestionTitle = s.runningQuestion.Title
	}
	fallbackNextQuestionID := s.runningNextQuestionID
	s.mu.Unlock()
	limit := 45 * time.Second
	if task.Mode == ModeIQ {
		limit = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(s.ctx, limit)
	defer cancel()
	stopCaller := context.AfterFunc(caller, cancel)
	defer stopCaller()
	ctx = authz.WithSystemBypass(ctx, "axo-monitor-single-probe")
	// Scheduled probes start from a service context, not the HTTP middleware.
	// Cache misses in request/data-storage services still require the DB client.
	ctx = ent.NewContext(ctx, s.deps.Client)
	started := time.Now()
	sample := Sample{
		ID: newID(), TaskID: id, Target: target,
		Source: source, Mode: task.Mode, ProbedAt: started.UnixMilli(),
		ChannelName:     "—",
		CredentialLabel: "Missing credential",
	}
	if task.Mode == ModeIQ {
		sample.QuestionID = activeQuestionID
		sample.QuestionTitle = activeQuestionTitle
		sample.Question = task.Question
		sample.ExpectedAnswer = task.Answer
	}
	// Even local target/configuration failures produce a visible retained result.
	result, probeErr := s.probe(ctx, task, target, &sample)
	sample.LatencyMS = time.Since(started).Milliseconds()
	if probeErr != nil {
		sample.Error = probeErr.Error()
	} else if result == nil {
		sample.Error = "Probe returned no result"
	} else {
		sample.OK = result.Success
		sample.LatencyMS = int64(result.Latency * 1000)
		if result.Message != nil {
			sample.Reply = *result.Message
		}
		if result.Error != nil {
			sample.Error = *result.Error
		}
		if sample.OK && strings.TrimSpace(sample.Reply) == "" {
			sample.OK = false
			sample.Error = "No visible answer in channel response"
		}
	}
	if task.Mode == ModeIQ && sample.OK {
		correct := gradeIQ(sample.Reply, task.Answer)
		sample.IQCorrect = &correct
		sample.IQAnswer = iqAnswer(sample.Reply)
	}
	if err := s.store.appendSampleWithCursor(sample, fallbackNextQuestionID); err != nil {
		return sample, fmt.Errorf("probe completed but persisting its result failed: %w", err)
	}
	if s.deps.ChannelService != nil && sample.OK && (task.Mode != ModeIQ || sample.IQCorrect != nil && *sample.IQCorrect) {
		s.deps.ChannelService.GroupFailover.ConfirmCheck(ctx, result.Check, started, time.Now())
	}
	return sample, nil
}

func (s *Service) probe(ctx context.Context, task Task, target Target, sample *Sample) (result *orchestrator.TestChannelResult, err error) {
	// A failing provider adapter must produce a failed sample, not terminate the
	// scheduler goroutine. Keep the full fault and stack in the local service log.
	defer func() {
		if fault := recover(); fault != nil {
			log.Error(ctx, "monitor probe crashed",
				log.String("sample_id", sample.ID), log.String("task_id", task.ID),
				log.Int("channel_id", target.ChannelID),
				log.String("panic", fmt.Sprint(fault)), log.String("stack", string(debug.Stack())))
			result = nil
			err = fmt.Errorf("Monitor probe crashed; see service log (sample %s)", sample.ID)
		}
	}()
	ch, err := s.deps.ChannelService.GetChannel(ctx, target.ChannelID)
	if err != nil {
		return nil, fmt.Errorf("resolve probe channel: %w", err)
	}
	sample.ChannelName = ch.Name
	if ch.Status == channel.StatusArchived {
		return nil, fmt.Errorf("channel is archived")
	}
	if _, ok := ch.GetDirectModelEntries()[target.Model]; !ok {
		return nil, fmt.Errorf("model is no longer configured on this channel")
	}
	key := ""
	found := false
	for i, ref := range ch.Credentials.GetAllCredentialRefs() {
		if axo.CredentialID(ref) != target.CredentialID {
			continue
		}
		found = true
		if ref == objects.OAuthCredentialRef {
			sample.CredentialLabel = "OAuth"
		} else {
			key = ref
			sample.CredentialLabel = fmt.Sprintf("Key %d", i+1)
		}
		break
	}
	if !found {
		return nil, fmt.Errorf("credential is no longer configured on this channel")
	}
	// The default single-user project is deliberately resolved from this runtime,
	// not hardcoded and not inherited from a browser's current project header.
	defaultProject, err := s.deps.Client.Project.Query().Order(ent.Asc(project.FieldID)).First(ctx)
	if err != nil {
		return nil, fmt.Errorf("monitor needs an initialized default project: %w", err)
	}
	ctx = contexts.WithProjectID(ctx, defaultProject.ID)
	input := orchestrator.ProbeRequest{
		ChannelID: objects.GUID{Type: ent.TypeChannel, ID: target.ChannelID},
		Model:     target.Model, APIKey: key,
	}
	if task.Mode == ModeIQ {
		input.UserPrompt = task.Question
	}
	result, err = s.deps.Tester.Probe(ctx, input)
	// Provider errors sometimes echo an Authorization value; do not persist it
	// into the independent sample file or expose it through monitor REST.
	if key != "" {
		if err != nil {
			err = fmt.Errorf("%s", strings.ReplaceAll(err.Error(), key, "[credential]"))
		}
		if result != nil {
			if result.Error != nil {
				message := strings.ReplaceAll(*result.Error, key, "[credential]")
				result.Error = &message
			}
			if result.Message != nil {
				message := strings.ReplaceAll(*result.Message, key, "[credential]")
				result.Message = &message
			}
		}
	}
	return result, err
}
