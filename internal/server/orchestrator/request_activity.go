package orchestrator

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/looplj/axonhub/internal/contexts"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

type activityStage uint8

const (
	activityOther activityStage = iota // ingress, routing, retry gap or downstream delivery
	activityQueued
	activityAdmitted
	activityRecovering
)

type requestActivityKey struct{}

type requestActivity struct {
	projectID  int
	requestID  int
	bench      bool // visible to the owner's request log, never part of API traffic totals
	model      string
	stage      activityStage
	generation uint64
	active     bool // all fields are protected by requestActivities.Mutex
}

type activityFlow struct{ entered, finished int }
type activityBucket struct {
	second   int64
	projects map[int]activityFlow
}

// Retain only live turns plus 60 fixed time buckets, never database statuses or
// completed request metadata. A WebSocket exchange may contain several turns.
var requestActivities = struct {
	sync.Mutex
	projects map[int]map[*requestActivity]struct{}
	flow     [60]activityBucket
}{projects: make(map[int]map[*requestActivity]struct{})}

type RequestActivityModel struct {
	Model string `json:"model"`
	Total int    `json:"total"`
}

type RequestActivitySnapshot struct {
	SampledAt          time.Time              `json:"sampledAt"`
	Total              int                    `json:"total"`
	Admitted           int                    `json:"admitted"`
	Queued             int                    `json:"queued"`
	Recovering         int                    `json:"recovering"`
	Other              int                    `json:"other"`
	EnteredLastMinute  int                    `json:"enteredLastMinute"`
	FinishedLastMinute int                    `json:"finishedLastMinute"`
	Models             []RequestActivityModel `json:"models"`
	OtherModelRequests int                    `json:"otherModelRequests"`
	WaitingRequests    map[int]string         `json:"waitingRequests,omitempty"`
	APIRequestIDs      []int                  `json:"apiRequestIDs,omitempty"`
	BenchRequestIDs    []int                  `json:"benchRequestIDs,omitempty"`
}

// RequestActivity reports only the selected project's in-process logical turns.
// The HTTP caller must enforce owner authorization and a positive project ID.
func RequestActivity(projectID int) RequestActivitySnapshot {
	requestActivities.Lock()
	now := time.Now()
	result := RequestActivitySnapshot{SampledAt: now.UTC(), Models: []RequestActivityModel{}}
	models := make(map[string]RequestActivityModel)
	for a := range requestActivities.projects[projectID] {
		if a.bench {
			if a.requestID > 0 {
				result.BenchRequestIDs = append(result.BenchRequestIDs, a.requestID)
			}
			continue
		}
		if a.requestID > 0 {
			result.APIRequestIDs = append(result.APIRequestIDs, a.requestID)
		}
		result.Total++
		switch a.stage {
		case activityAdmitted:
			result.Admitted++
		case activityQueued:
			result.Queued++
		case activityRecovering:
			result.Recovering++
			if a.requestID > 0 {
				if result.WaitingRequests == nil {
					result.WaitingRequests = make(map[int]string)
				}
				result.WaitingRequests[a.requestID] = "recovering"
			}
		default:
			result.Other++
		}
		model := models[a.model]
		model.Model, model.Total = a.model, model.Total+1
		models[a.model] = model
	}
	for i := range requestActivities.flow {
		bucket := &requestActivities.flow[i]
		if bucket.second > now.Unix() {
			continue
		}
		if bucket.second <= now.Unix()-60 {
			bucket.projects = nil
			continue
		}
		flow := bucket.projects[projectID]
		result.EnteredLastMinute += flow.entered
		result.FinishedLastMinute += flow.finished
	}
	requestActivities.Unlock()
	for _, model := range models {
		result.Models = append(result.Models, model)
	}
	sort.Slice(result.Models, func(i, j int) bool {
		if result.Models[i].Total != result.Models[j].Total {
			return result.Models[i].Total > result.Models[j].Total
		}
		return result.Models[i].Model < result.Models[j].Model
	})
	if len(result.Models) > 12 {
		for _, model := range result.Models[12:] {
			result.OtherModelRequests += model.Total
		}
		result.Models = result.Models[:12]
	}
	return result
}

func recordActivityFlow(projectID int, entered bool) {
	second := time.Now().Unix()
	bucket := &requestActivities.flow[second%60]
	if bucket.second != second || bucket.projects == nil {
		*bucket = activityBucket{second: second, projects: make(map[int]activityFlow)}
	}
	flow := bucket.projects[projectID]
	if entered {
		flow.entered++
	} else {
		flow.finished++
	}
	bucket.projects[projectID] = flow
}

func activityFromContext(ctx context.Context) *requestActivity {
	a, _ := ctx.Value(requestActivityKey{}).(*requestActivity)
	return a
}

func beginRequestActivity(ctx context.Context) (context.Context, func()) {
	if activityFromContext(ctx) != nil || IsSingleProbe(ctx) || contexts.GetSourceOrDefault(ctx, entrequest.SourceAPI) != entrequest.SourceAPI {
		return ctx, nil
	}
	key, authenticated := contexts.GetAPIKey(ctx)
	projectID, scoped := contexts.GetProjectID(ctx)
	// Production auth supplies both. Never attribute a malformed direct call
	// with conflicting scopes to a different project's panel.
	if !authenticated || key == nil || !scoped || projectID <= 0 || (key.ProjectID > 0 && key.ProjectID != projectID) {
		return ctx, nil
	}
	return startRequestActivity(ctx, projectID, false)
}

func startRequestActivity(ctx context.Context, projectID int, bench bool) (context.Context, func()) {
	a := &requestActivity{projectID: projectID, active: true, bench: bench}
	requestActivities.Lock()
	if requestActivities.projects[projectID] == nil {
		requestActivities.projects[projectID] = make(map[*requestActivity]struct{})
	}
	requestActivities.projects[projectID][a] = struct{}{}
	if !bench {
		recordActivityFlow(projectID, true)
	}
	requestActivities.Unlock()
	stop := context.AfterFunc(ctx, a.finish)
	return context.WithValue(ctx, requestActivityKey{}, a), func() { stop(); a.finish() }
}

func (a *requestActivity) finish() {
	requestActivities.Lock()
	defer requestActivities.Unlock()
	if !a.active {
		return
	}
	a.active = false
	delete(requestActivities.projects[a.projectID], a)
	if len(requestActivities.projects[a.projectID]) == 0 {
		delete(requestActivities.projects, a.projectID)
	}
	if !a.bench {
		recordActivityFlow(a.projectID, false)
	}
}

// A stage lease always returns to the unoccupied stage. Its generation check
// prevents an old attempt's delayed Close from erasing a newer attempt or wait.
func trackRequestStage(ctx context.Context, stage activityStage) func() {
	a := activityFromContext(ctx)
	if a == nil {
		return func() {}
	}
	requestActivities.Lock()
	a.generation++
	generation := a.generation
	a.stage = stage
	requestActivities.Unlock()
	return func() {
		requestActivities.Lock()
		if a.active && a.generation == generation {
			a.generation++
			a.stage = activityOther
		}
		requestActivities.Unlock()
	}
}

func bindActivityRequest(ctx context.Context, projectID, requestID int) {
	a := activityFromContext(ctx)
	if a == nil || a.projectID != projectID {
		return
	}
	requestActivities.Lock()
	a.requestID = requestID
	requestActivities.Unlock()
}

func setRequestActivityModel(ctx context.Context, model string) {
	a := activityFromContext(ctx)
	if a == nil {
		return
	}
	// Only the parsed model field is retained, never body, headers or diagnostics.
	if len(model) > 256 {
		model = ""
	}
	requestActivities.Lock()
	a.model = model
	requestActivities.Unlock()
}

// BeginRequestLifecycle uses the same HTTP/per-WS-turn boundary as B, but
// presence does not depend on B being enabled. The response owner releases it.
func BeginRequestLifecycle(ctx context.Context, path string, service *biz.SystemService) (context.Context, func()) {
	var finish func()
	if isActivityPath(path) {
		ctx, finish = beginRequestActivity(ctx)
	}
	ctx, releaseHold := BeginRequestHold(ctx, path, service)
	if releaseHold == nil {
		return ctx, finish
	}
	return ctx, func() {
		releaseHold()
		if finish != nil {
			finish()
		}
	}
}

func isActivityPath(path string) bool {
	switch path {
	case "/v1/chat/completions", "/v1/completions", "/v1/responses", "/v1/responses/compact", "/v1/messages", "/anthropic/v1/messages",
		"/v1/embeddings", "/v1/moderations", "/v1/alpha/search", "/v1/images/generations", "/v1/images/edits", "/v1/videos",
		"/v1/audio/speech", "/v1/audio/transcriptions", "/v1/audio/translations", "/v1/rerank", "/jina/v1/embeddings", "/jina/v1/rerank", "/doubao/v3/contents/generations/tasks":
		return true
	default:
		return isGeminiGenerationPath(path)
	}
}

type requestActivityStream struct {
	streams.Stream[*httpclient.StreamEvent]
	finish func()
}

func (s *requestActivityStream) Next() bool {
	if s.Stream.Next() {
		return true
	}
	s.finish()
	return false
}

func (s *requestActivityStream) Close() error {
	defer s.finish()
	return s.Stream.Close()
}
