package orchestrator

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func activityTestContext(ctx context.Context, project int) context.Context {
	return contexts.WithProjectID(contexts.WithAPIKey(ctx, &ent.APIKey{ID: project}), project)
}

func TestRequestActivityStagesScopeAndOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const project = 79001
		ctx, finish := beginRequestActivity(activityTestContext(t.Context(), project))
		defer finish()
		setRequestActivityModel(ctx, "kk")
		bindActivityRequest(ctx, project, 40924)
		bindActivityRequest(ctx, project+1, 99)
		_, duplicate := beginRequestActivity(ctx)
		require.Nil(t, duplicate)
		old := trackRequestStage(ctx, activityAdmitted)
		wait := trackRequestStage(ctx, activityRecovering)
		old()
		old()
		snapshot := RequestActivity(project)
		require.Equal(t, 1, snapshot.Total)
		require.Equal(t, 1, snapshot.Recovering)
		require.Equal(t, map[int]string{40924: "recovering"}, snapshot.WaitingRequests)
		require.Equal(t, []int{40924}, snapshot.APIRequestIDs)
		require.Empty(t, RequestActivity(project+1).APIRequestIDs)
		require.Empty(t, RequestActivity(project+1).WaitingRequests)
		require.Zero(t, snapshot.Admitted)
		require.Equal(t, []RequestActivityModel{{Model: "kk", Total: 1}}, snapshot.Models)
		require.Zero(t, RequestActivity(project+1).Total)
		wait()
		require.Equal(t, 1, RequestActivity(project).Other)
		require.Empty(t, RequestActivity(project).WaitingRequests)
		finish()
		finish()
		old()
		snapshot = RequestActivity(project)
		require.Zero(t, snapshot.Total)
		require.Equal(t, 1, snapshot.EnteredLastMinute)
		require.Equal(t, 1, snapshot.FinishedLastMinute)
		time.Sleep(time.Minute)
		snapshot = RequestActivity(project)
		require.Zero(t, snapshot.EnteredLastMinute)
		require.Zero(t, snapshot.FinishedLastMinute)
	})
}

func TestRequestActivityBenchTurnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const project = 79004
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx, finish := startRequestActivity(parent, project, true)
		defer finish()
		require.Empty(t, RequestActivity(project).BenchRequestIDs)
		bindActivityRequest(ctx, project, 42)
		defer trackRequestStage(ctx, activityAdmitted)()
		snapshot := RequestActivity(project)
		require.Equal(t, []int{42}, snapshot.BenchRequestIDs)
		require.Empty(t, RequestActivity(project+1).BenchRequestIDs)
		require.Empty(t, snapshot.APIRequestIDs)
		require.Zero(t, snapshot.Total)
		require.Zero(t, snapshot.Admitted)
		require.Zero(t, snapshot.EnteredLastMinute)
		cancel()
		synctest.Wait()
		require.Empty(t, RequestActivity(project).BenchRequestIDs)
		require.Zero(t, RequestActivity(project).FinishedLastMinute)
	})
}

func TestRequestActivityIgnoresUnauthenticatedUnscopedAndProbes(t *testing.T) {
	for _, ctx := range []context.Context{
		t.Context(), contexts.WithAPIKey(t.Context(), &ent.APIKey{ID: 1}),
		contexts.WithSource(activityTestContext(t.Context(), 79002), entrequest.SourceTest),
		context.WithValue(activityTestContext(t.Context(), 79002), singleProbeContextKey{}, true),
	} {
		_, finish := beginRequestActivity(ctx)
		require.Nil(t, finish)
	}
}

func TestRequestActivityRecoveryEndsBeforeRedispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const project = 79003
		ctx, finish := beginRequestActivity(activityTestContext(t.Context(), project))
		bindActivityRequest(ctx, project, 42)
		defer finish()
		ctx, h := newHoldRecoveryFixture(t, ctx, 600)
		h.outbound = &PersistentOutboundTransformer{state: h.state}
		h.selectCandidates = pipeline.OnLlmRequest("reselected", func(_ context.Context, r *llm.Request) (*llm.Request, error) { return r, nil })
		result := make(chan error, 1)
		go func() {
			_, err := h.recover(ctx, &llm.Request{Model: "kk"}, ErrNoAvailableCandidates)
			result <- err
		}()
		synctest.Wait()
		require.Equal(t, 1, RequestActivity(project).Recovering)
		require.Equal(t, map[int]string{42: "recovering"}, RequestActivity(project).WaitingRequests)
		_, found := holdRecoveryActiveWait(h.id)
		require.True(t, found)
		require.NoError(t, <-result)
		require.Equal(t, 1, RequestActivity(project).Other)
		require.Empty(t, RequestActivity(project).WaitingRequests)
		wait, found := holdRecoveryActiveWait(h.id)
		require.True(t, found, "recovery must keep the owner's cancel and release guard")
		require.True(t, wait.Retrying)
		require.True(t, wait.NextRetryAt.IsZero(), "a fresh attempt must not retain the previous wait timestamp")
	})
}

type activitySelector struct {
	primary, rejected *biz.Channel
	blocked           chan struct{}
}

func (s *activitySelector) Select(ctx context.Context, request *llm.Request) ([]*ChannelModelsCandidate, error) {
	if request.Model == "routing" {
		close(s.blocked)
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}
	channel := s.primary
	if request.Model == "rejected" {
		channel = s.rejected
	}
	return channelsToTestCandidates([]*biz.Channel{channel}, request.Model), nil
}

// Seven logical turns use the production Process/pipeline/limiter, an actual
// net/http SSE decoder and blocked tail on a private loopback server.
func TestRequestActivitySevenTurnsThreeSlots(t *testing.T) {
	fixture, db := setupTest(t)
	project := createTestProject(t, fixture, db)
	row := createTestChannel(t, fixture, db)
	rejectedRow := db.Channel.Create().SetType(row.Type).SetName("terminal-refusal-fixture").SetBaseURL("https://fixture.invalid").
		SetCredentials(row.Credentials).SetSupportedModels([]string{"rejected"}).SetDefaultTestModel("rejected").SaveX(fixture)
	baseline := RequestActivity(project.ID)
	caller, _, _ := affinityTestSession(t, fixture, project.ID, row.ID, rejectedRow.ID)
	row.Settings = &objects.ChannelSettings{RateLimit: &objects.ChannelRateLimit{MaxConcurrent: new(int64(3))}}
	rejectedRow.Settings = row.Settings
	tail := make(chan struct{})
	releaseTail := sync.OnceFunc(func() { close(tail) })
	var refusalCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/refusal/v1/chat/completions" {
			refusalCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			for range 1025 {
				fmt.Fprint(w, holdPrelude)
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, holdPrelude+holdFirst)
		w.(http.Flusher).Flush()
		select {
		case <-tail:
			fmt.Fprint(w, holdLast)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer releaseTail()
	provider, err := openai.NewOutboundTransformer(server.URL+"/live", "fixture")
	require.NoError(t, err)
	refusalProvider, err := openai.NewOutboundTransformer(server.URL+"/refusal", "fixture")
	require.NoError(t, err)
	primary := &biz.Channel{Channel: row, Outbound: provider}
	rejected := &biz.Channel{Channel: rejectedRow, Outbound: refusalProvider}
	selector := &activitySelector{primary: primary, rejected: rejected, blocked: make(chan struct{})}
	processor := newTestOrchestrator(t, selector, db, httpclient.NewHttpClientWithClient(server.Client()))
	system := processor.SystemService
	require.NoError(t, system.SetRetryPolicy(fixture, &biz.RetryPolicy{
		Enabled: true, OMPErrorInterception: true, HoldOnTotalFailure: true, HoldMaxWaitSeconds: 600,
	}))
	type outcome struct {
		result ChatCompletionResult
		err    error
	}
	start := func(model string, external bool) (context.CancelFunc, <-chan outcome, func()) {
		ctx, cancel := context.WithCancel(caller)
		var cleanup func()
		if external {
			ctx, cleanup = BeginRequestLifecycle(ctx, "/v1/chat/completions", system)
		}
		done := make(chan outcome, 1)
		go func() {
			defer func() {
				if p := recover(); p != nil {
					done <- outcome{err: fmt.Errorf("Process panic: %v", p)}
				}
			}()
			req := buildTestRequest(model, "fixture", true)
			req.Path = "/v1/chat/completions"
			result, err := processor.Process(ctx, req)
			done <- outcome{result, err}
		}()
		return cancel, done, cleanup
	}
	var live []streams.Stream[*httpclient.StreamEvent]
	var releases []func()
	for i := range 3 {
		cancel, done, cleanup := start("gpt-4", i == 0)
		defer cancel()
		if cleanup != nil {
			defer cleanup()
			releases = append(releases, cleanup)
		}
		select {
		case out := <-done:
			require.NoError(t, out.err)
			require.NotNil(t, out.result.ChatCompletionStream)
			live = append(live, out.result.ChatCompletionStream)
			defer out.result.ChatCompletionStream.Close()
		case <-time.After(3 * time.Second):
			t.Fatal("live stream was buffered through its tail")
		}
	}
	queueCancel, queueDone, _ := start("gpt-4", false)
	defer queueCancel()
	routingCancel, routingDone, _ := start("routing", false)
	defer routingCancel()
	select {
	case <-selector.blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("routing request did not reach selection")
	}
	cancelRefusal, refusalDone, _ := start("rejected", false)
	defer cancelRefusal()
	select {
	case out := <-refusalDone:
		require.ErrorIs(t, out.err, ErrClientTransportOnly)
		require.NotErrorIs(t, out.err, context.DeadlineExceeded)
	case <-time.After(3 * time.Second):
		t.Fatal("terminal failure left the client waiting")
	}
	_, ingressFinish := BeginRequestLifecycle(caller, "/v1/chat/completions", system)
	defer ingressFinish()
	require.Eventually(t, func() bool {
		s := RequestActivity(project.ID)
		return s.Total == 6 && s.Admitted == 3 && s.Queued == 1 && s.Recovering == 0 && s.Other == 2
	}, 3*time.Second, time.Millisecond)
	require.Equal(t, 3, processor.channelLimiterManager.ActiveAttempts(row.ID))
	require.Zero(t, processor.channelLimiterManager.ActiveAttempts(rejectedRow.ID))
	require.Empty(t, RequestActivity(project.ID).WaitingRequests)
	require.Equal(t, 7, RequestActivity(project.ID).EnteredLastMinute-baseline.EnteredLastMinute, "HTTP admission plus Process is one turn")
	require.EqualValues(t, 1, refusalCalls.Load(), "terminal refusal must not be replayed")
	require.Equal(t, 1, RequestActivity(project.ID).FinishedLastMinute-baseline.FinishedLastMinute)
	queueCancel()
	routingCancel()
	ingressFinish()
	for _, done := range []<-chan outcome{queueDone, routingDone} {
		select {
		case out := <-done:
			require.Error(t, out.err)
		case <-time.After(3 * time.Second):
			t.Fatal("canceled request did not finish")
		}
	}
	releaseTail()
	for _, s := range live {
		for s.Next() {
			_ = s.Current()
		}
		require.NoError(t, s.Err())
	}
	// Direct Process ownership ends at EOF. The HTTP-owned first turn remains
	// until its response writer finishes, regardless of upstream release.
	require.Equal(t, 1, RequestActivity(project.ID).Total)
	require.Zero(t, processor.channelLimiterManager.ActiveAttempts(row.ID), "observed EOF must release the admitted upstream attempts")
	for _, finish := range releases {
		finish()
	}
	for _, s := range live {
		require.NoError(t, s.Close())
	}
	snapshot := RequestActivity(project.ID)
	require.Zero(t, snapshot.Total)
	require.Equal(t, 7, snapshot.FinishedLastMinute-baseline.FinishedLastMinute)
	require.Zero(t, processor.channelLimiterManager.ActiveAttempts(row.ID))
}

func TestRequestActivityNoHoldRetryIsOneTurn(t *testing.T) {
	fixture, db := setupTest(t)
	project := createTestProject(t, fixture, db)
	row := createTestChannel(t, fixture, db)
	ctx, _, _ := affinityTestSession(t, fixture, project.ID, row.ID)
	baseline := RequestActivity(project.ID)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s := RequestActivity(project.ID)
		if s.Total != 1 || s.Admitted != 1 || s.EnteredLastMinute != baseline.EnteredLastMinute+1 || s.FinishedLastMinute != baseline.FinishedLastMinute {
			t.Errorf("second attempts must reuse logical presence: %+v", s)
		}
		w.Header().Set("Content-Type", "application/json")
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"message":"fixture"}}`)
			return
		}
		_, _ = w.Write(buildMockOpenAIResponse("fixture", "gpt-4", "delivered", 1, 2))
	}))
	defer server.Close()
	provider, err := openai.NewOutboundTransformer(server.URL, "fixture")
	require.NoError(t, err)
	selector := &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{{Channel: row, Outbound: provider}}, "gpt-4")}
	o := newTestOrchestrator(t, selector, db, httpclient.NewHttpClientWithClient(server.Client()))
	require.NoError(t, o.SystemService.SetRetryPolicy(fixture, &biz.RetryPolicy{Enabled: true, MaxSingleChannelRetries: 1}))
	req := buildTestRequest("gpt-4", "private fixture content", false)
	req.Path = "/v1/chat/completions"
	result, err := o.Process(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result.ChatCompletion)
	require.EqualValues(t, 2, attempts.Load())
	after := RequestActivity(project.ID)
	require.Zero(t, after.Total)
	require.Equal(t, baseline.FinishedLastMinute+1, after.FinishedLastMinute)
	require.Zero(t, o.channelLimiterManager.ActiveAttempts(row.ID))
}
