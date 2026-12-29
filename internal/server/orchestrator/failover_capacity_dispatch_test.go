package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

const capacityDispatchGroup = "capacity-group"

type capacityDispatchCallKey struct{}

type capacityDispatchResult struct {
	result ChatCompletionResult
	err    error
}

type capacityDispatchCall struct {
	token      string
	selected   chan struct{}
	proceed    chan struct{}
	reply      chan struct{}
	finished   chan struct{}
	done       chan capacityDispatchResult
	hits       chan capacityDispatchHit
	cancel     context.CancelFunc
	selectOnce sync.Once
	openOnce   sync.Once
	replyOnce  sync.Once
}

func (c *capacityDispatchCall) open()    { c.openOnce.Do(func() { close(c.proceed) }) }
func (c *capacityDispatchCall) release() { c.replyOnce.Do(func() { close(c.reply) }) }

// injectPrompts invokes this after the real select-candidates middleware and
// before outbound transformation/admission. Every caller can therefore finish
// ranking the same idle snapshot before any of them is allowed to reserve.
// This changes neither the selector, candidates, ranking nor limiter.
type capacityDispatchBarrier struct{}

func (capacityDispatchBarrier) GetEnabledPrompts(ctx context.Context, _ int) ([]*ent.Prompt, error) {
	call := ctx.Value(capacityDispatchCallKey{}).(*capacityDispatchCall)
	call.selectOnce.Do(func() { close(call.selected) })
	select {
	case <-call.proceed:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type capacityDispatchHit struct {
	token string
	model string
	path  string
	auth  string
}

// All sockets bind to httptest's IPv4 loopback address. Each test owns a file
// SQLite DB (one connection, as in enttest), an ordinary restricted API key,
// production services/constructor/DefaultSelector and the actual HTTP client.
// The only provider simulation is a valid OpenAI reply held behind a channel.
type capacityDispatchFixture struct {
	t           *testing.T
	ctx         context.Context
	fixture     context.Context
	db          *ent.Client
	o           *ChatCompletionOrchestrator
	project     *ent.Project
	key         *ent.APIKey
	routes      []*biz.Channel
	all         []*biz.Channel
	calls       []*capacityDispatchCall
	wg          sync.WaitGroup
	mu          sync.Mutex
	byToken     map[string]*capacityDispatchCall
	history     []capacityDispatchHit
	active      map[string]int
	peak        map[string]int
	failPrimary bool
}

func newCapacityDispatchFixture(t *testing.T, retry bool, sticky biz.TraceStickyMode) *capacityDispatchFixture {
	t.Helper()
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "capacity.db")) + "?_fk=0&_busy_timeout=5000"
	db := enttest.NewEntClient(t, "sqlite3", dsn)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	fixture := ent.NewContext(authz.WithTestBypass(t.Context()), db)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	f := &capacityDispatchFixture{
		t: t, ctx: ctx, fixture: fixture, db: db,
		byToken: make(map[string]*capacityDispatchCall), active: make(map[string]int), peak: make(map[string]int),
	}
	server := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	client := httpclient.NewHttpClientWithClient(server.Client())
	f.project = createTestProject(t, fixture, db)
	channels, requests, system, usage := setupTestServices(t, db)
	t.Cleanup(channels.Stop)
	selector := NewDefaultSelector(channels, newTestModelService(db), system)
	f.o = NewChatCompletionOrchestrator(channels, selector, requests, client, openai.NewInboundTransformer(), system, usage, nil, nil, nil, nil, NewChannelLimiterManager(), nil)
	f.o.PromptProvider, f.o.PromptProtecter = capacityDispatchBarrier{}, nil
	// Both cases have topK=1. Capacity admission is not a failure retry.
	require.NoError(t, system.SetRetryPolicy(fixture, &biz.RetryPolicy{
		Enabled: retry, MaxChannelRetries: 0, MaxSingleChannelRetries: 0,
		LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: sticky,
	}))
	var associations []*objects.ModelAssociation
	var enabled []*biz.Channel
	var granted []int
	add := func(name string, weight, capacity int, status channel.Status, participates, grant, mapped bool) *biz.Channel {
		t.Helper()
		settings := &objects.ChannelSettings{RateLimit: &objects.ChannelRateLimit{MaxConcurrent: lo.ToPtr(int64(capacity))}}
		if !participates {
			settings.AxoExcludedRoutingGroups = []string{capacityDispatchGroup}
		}
		actual := "upstream-" + name
		row := db.Channel.Create().SetName(name).SetType(channel.TypeOpenai).SetStatus(status).
			SetBaseURL(server.URL + "/" + name + "/v1").SetCredentials(objects.ChannelCredentials{APIKey: "fixture-" + name}).
			SetOrderingWeight(weight).SetSupportedModels([]string{actual}).SetDefaultTestModel(actual).SetSettings(settings).SaveX(fixture)
		outbound, err := openai.NewOutboundTransformer(row.BaseURL, row.Credentials.APIKey)
		require.NoError(t, err)
		ch := &biz.Channel{Channel: row, Outbound: outbound}
		f.all = append(f.all, ch)
		if status == channel.StatusEnabled {
			enabled = append(enabled, ch)
		}
		if grant {
			granted = append(granted, ch.ID)
		}
		if mapped {
			associations = append(associations, &objects.ModelAssociation{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: ch.ID, ModelID: actual}})
		}
		return ch
	}
	// Weight gaps exceed the complete burst penalty and random jitter. Thus
	// the first three really prefer channel "1", not three nearby peers.
	f.routes = []*biz.Channel{
		add("1", 100, 3, channel.StatusEnabled, true, true, true),
		add("lower", 80, 1, channel.StatusEnabled, true, true, true),
		add("beyond-top-k", 60, 1, channel.StatusEnabled, true, true, true),
	}
	// Idle higher weights must never become capacity reserves through a wider
	// order: channel status, group participation, key profile and mapping apply.
	add("disabled", 100, 1, channel.StatusDisabled, true, true, true)
	add("group-excluded", 100, 1, channel.StatusEnabled, false, true, true)
	add("profile-excluded", 100, 1, channel.StatusEnabled, true, false, true)
	add("unmapped", 100, 1, channel.StatusEnabled, true, true, false)
	channels.SetEnabledChannelsForTest(enabled)
	db.Model.Create().SetModelID(capacityDispatchGroup).SetName(capacityDispatchGroup).SetDeveloper("test").SetIcon("test").SetGroup("test").
		SetModelCard(&objects.ModelCard{}).SetStatus("enabled").SetSettings(&objects.ModelSettings{Associations: associations}).SaveX(fixture)
	user := db.User.Create().SetEmail("capacity@example.invalid").SetPassword("fixture").SaveX(fixture)
	f.key = db.APIKey.Create().SetUserID(user.ID).SetProjectID(f.project.ID).SetName("capacity").SetKey("capacity-fixture").
		SetProfiles(&objects.APIKeyProfiles{ActiveProfile: "allowed", Profiles: []objects.APIKeyProfile{{Name: "allowed", ChannelIDs: granted}}}).SaveX(fixture)
	f.key.Edges.Project = f.project
	t.Cleanup(func() {
		// Unblock every barrier even if an assertion fails. Wait for Process
		// before closing its services/DB; never leave Windows sockets behind.
		cancel()
		for _, call := range f.calls {
			call.cancel()
			call.open()
			call.release()
		}
		f.wg.Wait()
		client.CloseIdleConnections()
		server.Close()
	})
	return f
}

func (f *capacityDispatchFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model    string `json:"model"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 1 {
		http.Error(w, "invalid fixture request", http.StatusBadRequest)
		return
	}
	token := body.Messages[0].Content
	f.mu.Lock()
	call := f.byToken[token]
	if call == nil {
		f.mu.Unlock()
		http.Error(w, "unknown fixture request", http.StatusBadRequest)
		return
	}
	hit := capacityDispatchHit{token: token, model: body.Model, path: r.URL.Path, auth: r.Header.Get("Authorization")}
	f.history = append(f.history, hit)
	f.active[body.Model]++
	f.peak[body.Model] = max(f.peak[body.Model], f.active[body.Model])
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.active[body.Model]--
		f.mu.Unlock()
	}()
	select {
	case call.hits <- hit:
	case <-r.Context().Done():
		return
	}
	select {
	case <-call.reply:
		w.Header().Set("Content-Type", "application/json")
		if f.failPrimary && body.Model == "upstream-1" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"api_error","message":"transient failure"}}`))
			return
		}
		_, _ = w.Write(buildMockOpenAIResponse("reply-"+token, body.Model, "answer-"+token, 1, 1))
	case <-r.Context().Done():
	}
}

func (f *capacityDispatchFixture) start(token, model string, trace *ent.Trace, legacy bool) *capacityDispatchCall {
	f.t.Helper()
	call := &capacityDispatchCall{
		token: token, selected: make(chan struct{}), proceed: make(chan struct{}), reply: make(chan struct{}),
		finished: make(chan struct{}), done: make(chan capacityDispatchResult, 1), hits: make(chan capacityDispatchHit, 8),
	}
	// Each Process owns a fresh contexts container; sharing the API-key context
	// would also share mutable selected-credential/request fields across callers.
	ctx := ent.NewContext(f.ctx, f.db)
	ctx = contexts.WithAPIKey(contexts.WithProjectID(ctx, f.project.ID), f.key)
	if trace != nil {
		ctx = contexts.WithTrace(ctx, trace)
	}
	if legacy {
		// Single-probe deliberately retains the pre-capacity-routing raw FIFO
		// path. Keep the SAME automatic DefaultSelector and failover strategy;
		// unlike a specified-channel probe, this still ranks all legal routes.
		ctx = context.WithValue(ctx, singleProbeContextKey{}, true)
	}
	ctx = context.WithValue(ctx, capacityDispatchCallKey{}, call)
	ctx, call.cancel = context.WithCancel(ctx)
	f.calls = append(f.calls, call)
	f.mu.Lock()
	f.byToken[token] = call
	f.mu.Unlock()
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		defer close(call.finished)
		result, err := f.o.Process(ctx, buildTestRequest(model, token, false))
		call.done <- capacityDispatchResult{result: result, err: err}
	}()
	return call
}

func (f *capacityDispatchFixture) selected(calls ...*capacityDispatchCall) {
	f.t.Helper()
	for _, call := range calls {
		select {
		case <-call.selected:
		case <-call.finished:
			f.t.Fatalf("%s returned before its selection barrier: %v", call.token, (<-call.done).err)
		case <-f.ctx.Done():
			f.t.Fatalf("%s never finished selection: %v", call.token, f.ctx.Err())
		}
	}
}

func (f *capacityDispatchFixture) hit(call *capacityDispatchCall, want *biz.Channel) capacityDispatchHit {
	f.t.Helper()
	select {
	case hit := <-call.hits:
		if want != nil {
			require.Equal(f.t, want.DefaultTestModel, hit.model, call.token)
			require.Equal(f.t, "/"+want.Name+"/v1/chat/completions", hit.path, call.token)
			require.Equal(f.t, "Bearer "+want.Credentials.APIKey, hit.auth, call.token)
		}
		return hit
	case <-call.finished:
		f.t.Fatalf("%s finished without the expected provider request: %v", call.token, (<-call.done).err)
	case <-f.ctx.Done():
		f.t.Fatalf("%s did not reach loopback: %v", call.token, f.ctx.Err())
	}
	return capacityDispatchHit{}
}

func (f *capacityDispatchFixture) finish(call *capacityDispatchCall, canceled bool) {
	f.t.Helper()
	select {
	case got := <-call.done:
		if canceled {
			require.ErrorIs(f.t, got.err, context.Canceled, call.token)
		} else {
			require.NoError(f.t, got.err, call.token)
			require.NotNil(f.t, got.result.ChatCompletion, call.token)
			require.Equal(f.t, "answer-"+call.token, gjson.GetBytes(got.result.ChatCompletion.Body, "choices.0.message.content").String())
		}
	case <-f.ctx.Done():
		f.t.Fatalf("%s did not finish: %v", call.token, f.ctx.Err())
	}
}

// Eventually observes real limiter state; it is not used to manufacture an
// ordering with sleeps. Selection, dispatch and release all have explicit gates.
func (f *capacityDispatchFixture) queue(waiting int) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		inFlight, queued, ok := f.o.channelLimiterManager.Stats(f.routes[0].ID)
		return ok && inFlight == 3 && queued == waiting
	}, 3*time.Second, time.Millisecond, "preferred channel FIFO")
}

func (f *capacityDispatchFixture) occupancy(want []int, waiting int) {
	f.t.Helper()
	for i, route := range f.routes {
		inFlight, queued, _ := f.o.channelLimiterManager.Stats(route.ID)
		require.Equal(f.t, want[i], inFlight, route.Name)
		require.Equal(f.t, want[i], f.o.channelLimiterManager.ActiveAttempts(route.ID), route.Name)
		if i == 0 {
			require.Equal(f.t, waiting, queued, route.Name)
		} else {
			require.Zero(f.t, queued, route.Name)
		}
	}
	for _, route := range f.all[3:] {
		inFlight, queued, _ := f.o.channelLimiterManager.Stats(route.ID)
		require.Zero(f.t, inFlight, route.Name)
		require.Zero(f.t, queued, route.Name)
		require.Zero(f.t, f.o.channelLimiterManager.ActiveAttempts(route.ID), route.Name)
	}
}

func (f *capacityDispatchFixture) heldCounters(want []int) {
	f.t.Helper()
	for i, route := range f.all {
		count := 0
		if i < len(want) {
			count = want[i]
		}
		metrics, err := f.o.ChannelService.GetChannelMetrics(f.fixture, route.ID)
		require.NoError(f.t, err)
		require.Equal(f.t, int64(count), metrics.RequestCount, "selection charged only to actual admitted route %s", route.Name)
		require.Zero(f.t, metrics.SuccessCount, "provider responses are still held")
		require.Zero(f.t, metrics.FailureCount)
	}
}

func (f *capacityDispatchFixture) audit(canceled map[string]bool) {
	f.t.Helper()
	// Completion/cancellation synchronizes persistence. No database polling or
	// guessed request IDs: join each wire token to its actual request/execution.
	rows := f.db.Request.Query().WithExecutions().AllX(f.fixture)
	require.Len(f.t, rows, len(f.calls))
	f.mu.Lock()
	history := append([]capacityDispatchHit(nil), f.history...)
	peaks := make(map[string]int, len(f.peak))
	for model, peak := range f.peak {
		peaks[model] = peak
	}
	f.mu.Unlock()
	hits := make(map[string]capacityDispatchHit, len(history))
	for _, hit := range history {
		_, duplicate := hits[hit.token]
		require.False(f.t, duplicate, "duplicate provider execution for %s", hit.token)
		hits[hit.token] = hit
	}
	routes := make(map[string]*biz.Channel, len(f.routes))
	for _, route := range f.routes {
		routes[route.DefaultTestModel] = route
		require.LessOrEqual(f.t, peaks[route.DefaultTestModel], extractLimiterConfig(route).capacity, route.Name)
	}
	executions := 0
	for _, row := range rows {
		token := gjson.GetBytes(row.RequestBody, "messages.0.content").String()
		require.Contains(f.t, f.byToken, token)
		require.Equal(f.t, f.key.ID, row.APIKeyID)
		status := "completed"
		if canceled[token] {
			status = "canceled"
		}
		require.Equal(f.t, status, string(row.Status), token)
		hit, sent := hits[token]
		if !sent {
			require.True(f.t, canceled[token], "unsent successful request %s", token)
			require.Empty(f.t, row.Edges.Executions, "queued cancellation must not create a ghost execution")
			continue
		}
		require.Len(f.t, row.Edges.Executions, 1, "capacity redirection is the first execution, not a failed retry")
		executions++
		execution := row.Edges.Executions[0]
		route := routes[hit.model]
		require.NotNil(f.t, route, "ineligible provider received %s", hit.model)
		require.Equal(f.t, route.ID, row.ChannelID, token)
		require.Equal(f.t, route.ID, execution.ChannelID, token)
		require.Equal(f.t, hit.model, execution.ModelID, token)
		require.Equal(f.t, hit.model, gjson.GetBytes(execution.RequestBody, "model").String(), token)
		require.Equal(f.t, token, gjson.GetBytes(execution.RequestBody, "messages.0.content").String())
		require.Equal(f.t, route.BaseURL+"/chat/completions", execution.RequestURL)
		require.Equal(f.t, status, string(execution.Status), token)
	}
	require.Equal(f.t, len(history), executions)
	f.occupancy([]int{0, 0, 0}, 0)
	require.Eventually(f.t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, n := range f.active {
			if n != 0 {
				return false
			}
		}
		return true
	}, 3*time.Second, time.Millisecond, "all loopback handlers exited")
}

// The caller has already spent its primary. A cooldown and a lower
// association tier must stay outside the group being re-ranked.
func TestFailoverCapacityDispatch_LiveTailBoundaries(t *testing.T) {
	ctx := t.Context()
	pool := failoverBurstCandidates([][2]int{{100, 5}, {95, 5}, {94, 5}, {80, 5}, {99, 5}})
	pool[4].Priority = 1
	h := &biz.GroupFailoverHealth{}
	lb := failoverBurstBalancer(NewChannelLimiterManager(), NewChannelRequestTracker(), h)
	s := &PersistenceState{ChannelModelsCandidates: pool, OriginalModel: capacityDispatchGroup, LlmRequest: &llm.Request{},
		LoadBalancers:  map[string]*LoadBalancer{biz.LoadBalancerStrategyFailover: lb},
		groupAdmission: routingGroupAdmission{group: capacityDispatchGroup},
		preOutput:      &preOutputRoutes{cooldowns: map[int]time.Time{3: time.Now().Add(time.Hour)}}}
	s.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
	h.Observe(capacityDispatchGroup, 2, "synthetic-model", false, time.Now())
	p := &PersistentOutboundTransformer{state: s}
	for _, id := range []int{4, 2, 5} {
		require.True(t, p.HasMoreChannels())
		require.NoError(t, p.NextChannel(ctx))
		require.Equal(t, id, s.CurrentCandidate.Channel.ID)
	}
	require.False(t, p.HasMoreChannels())
	require.Equal(t, 2, h.Debt(capacityDispatchGroup, 2, "synthetic-model", time.Now()))
}

func TestFailoverCapacityDispatch_LiveFallbackDuringRetry(t *testing.T) {
	for _, recovering := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovery=%t", recovering), func(t *testing.T) {
			f := newCapacityDispatchFixture(t, true, biz.TraceStickyDisabled)
			f.failPrimary = true
			require.NoError(t, f.o.SystemService.SetRetryPolicy(f.fixture, &biz.RetryPolicy{
				Enabled: true, MaxChannelRetries: 2, MaxSingleChannelRetries: 2,
				LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: biz.TraceStickyDisabled,
			}))
			primary, second, third := f.routes[0], f.routes[1], f.routes[2]
			h := f.o.ChannelService.GroupFailover
			lose := func() { h.Observe(capacityDispatchGroup, second.ID, second.DefaultTestModel, false, time.Now()) }
			if recovering {
				lose()
			}
			call := f.start("switch", capacityDispatchGroup, nil, false)
			f.selected(call)
			call.open()
			f.hit(call, primary)
			want := third
			if recovering {
				for range 2 {
					h.Observe("another-group", second.ID, second.DefaultTestModel, true, time.Now())
				}
				want = second
			} else {
				lose()
			}
			call.release()
			f.hit(call, primary)
			f.hit(call, primary)
			f.hit(call, want)
			f.finish(call, false)
			require.Equal(t, 4, f.db.RequestExecution.Query().CountX(f.fixture))
			require.Equal(t, 2, h.Debt(capacityDispatchGroup, primary.ID, primary.DefaultTestModel, time.Now()))
			f.occupancy([]int{0, 0, 0}, 0)
		})
	}
}

// All callers hold the same old order. New failures are committed while
// they are in flight. Hold every reservation until the entire wave arrives.
func TestFailoverCapacityDispatch_LiveBurst(t *testing.T) {
	for _, size := range []int{11, 32} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			mgr, tracker, h := NewChannelLimiterManager(), NewChannelRequestTracker(), &biz.GroupFailoverHealth{}
			lb := failoverBurstBalancer(mgr, tracker, h)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			gate := make(chan struct{})
			results := make(chan *PersistenceState, size)
			errs := make(chan error, size)
			for range size {
				pool := failoverBurstCandidates([][2]int{{100, 5}, {89, 5}, {87, 5}, {16, 5}, {16, 5}, {16, 5}, {16, 5}, {16, 5}, {16, 5}, {16, 5}})
				s := &PersistenceState{ChannelModelsCandidates: pool, OriginalModel: capacityDispatchGroup, LlmRequest: &llm.Request{},
					LoadBalancers:  map[string]*LoadBalancer{biz.LoadBalancerStrategyFailover: lb},
					groupAdmission: routingGroupAdmission{group: capacityDispatchGroup},
					capacity:       failoverCapacity{order: pool, manager: mgr, tracker: tracker, balancer: lb}}
				s.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyFailover
				go func() {
					<-gate
					p := &PersistentOutboundTransformer{state: s}
					if err := p.NextChannel(ctx); err != nil {
						errs <- err
						return
					}
					if err := s.reserveFailoverCapacity(ctx, s.LlmRequest); err != nil {
						errs <- err
						return
					}
					results <- s
				}()
			}
			for _, id := range []int{2, 3} {
				for range 4 {
					h.Observe(capacityDispatchGroup, id, "synthetic-model", false, time.Now())
				}
			}
			start := time.Now()
			close(gate)
			counts := map[int]int{}
			for range size {
				select {
				case err := <-errs:
					t.Fatal(err)
				case s := <-results:
					defer (&PersistentOutboundTransformer{state: s}).ReleaseUnconsumedAdmission()
					id := s.capacity.reservedID
					require.Greater(t, id, 3)
					counts[id]++
					require.LessOrEqual(t, counts[id], 5)
					require.Equal(t, 1, s.ChannelModelsCandidates[0].Channel.ID)
					require.ElementsMatch(t, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, candidateChannelIDs(s.ChannelModelsCandidates))
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			t.Logf("dispatch wave=%d reservations=%v elapsed=%v (no provider time)", size, counts, time.Since(start))
		})
	}
}

func TestFailoverCapacityDispatch_OverlappingFirstDispatch(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry_enabled=%t_top_k=1", retry), func(t *testing.T) {
			f := newCapacityDispatchFixture(t, retry, biz.TraceStickyDisabled)
			var calls []*capacityDispatchCall
			for i := range 5 {
				calls = append(calls, f.start(fmt.Sprintf("burst-%d", i), capacityDispatchGroup, nil, false))
			}
			f.selected(calls...)
			f.occupancy([]int{0, 0, 0}, 0)
			require.Zero(t, f.db.RequestExecution.Query().CountX(f.fixture))
			for _, call := range calls {
				call.open()
			}
			counts := make(map[string]int)
			for _, call := range calls {
				counts[f.hit(call, nil).model]++
			}
			require.Equal(t, map[string]int{"upstream-1": 3, "upstream-lower": 1, "upstream-beyond-top-k": 1}, counts)
			f.occupancy([]int{3, 1, 1}, 0)
			f.heldCounters([]int{3, 1, 1})
			require.Equal(t, 5, f.db.RequestExecution.Query().CountX(f.fixture))
			for _, call := range calls {
				call.release()
			}
			for _, call := range calls {
				f.finish(call, false)
			}
			f.audit(nil)
		})
	}
}

func TestFailoverCapacityDispatch_CooldownAfterRankingSkipsFullQueue(t *testing.T) {
	f := newCapacityDispatchFixture(t, false, biz.TraceStickyDisabled)
	var calls []*capacityDispatchCall
	for i := range 4 {
		calls = append(calls, f.start(fmt.Sprintf("cooling-%d", i), capacityDispatchGroup, nil, false))
	}
	f.selected(calls...)
	for _, call := range calls[:3] {
		call.open()
		f.hit(call, f.routes[0])
	}
	f.o.rateLimitTracker.SetCooldown(f.routes[0].ID, time.Now().Add(time.Minute))
	calls[3].open()
	f.hit(calls[3], f.routes[1])
	f.occupancy([]int{3, 1, 0}, 0)
	f.heldCounters([]int{3, 1, 0})
	for _, call := range calls {
		call.release()
		f.finish(call, false)
	}
	f.audit(nil)
}

func TestFailoverCapacityDispatch_FullFIFORechecksLowerBeforeExecution(t *testing.T) {
	f := newCapacityDispatchFixture(t, false, biz.TraceStickyDisabled)
	var calls []*capacityDispatchCall
	for i := range 8 {
		calls = append(calls, f.start(fmt.Sprintf("fifo-%d", i), capacityDispatchGroup, nil, false))
	}
	f.selected(calls...)
	// All eight finished ranking before the first reservation. Controlled
	// releases now identify the fourth and fifth first-dispatch destinations.
	for i, call := range calls[:5] {
		call.open()
		route := f.routes[0]
		if i >= 3 {
			route = f.routes[i-2]
		}
		f.hit(call, route)
	}
	f.occupancy([]int{3, 1, 1}, 0)
	for i, call := range calls[5:] {
		call.open()
		f.queue(i + 1)
	}
	f.occupancy([]int{3, 1, 1}, 3)
	f.heldCounters([]int{3, 1, 1})
	require.Equal(t, 5, f.db.RequestExecution.Query().CountX(f.fixture), "waiting is not a provider execution")
	calls[7].cancel()
	f.finish(calls[7], true)
	f.queue(2)

	// No preferred response is released. A lower-channel release must wake
	// q1 directly, not wait for an unrelated slot or charge a phantom attempt.
	calls[3].release()
	f.finish(calls[3], false)
	f.hit(calls[5], f.routes[1])
	f.queue(1)
	f.occupancy([]int{3, 1, 1}, 1)
	require.Equal(t, 6, f.db.RequestExecution.Query().CountX(f.fixture))
	calls[5].release()
	f.finish(calls[5], false)
	f.hit(calls[6], f.routes[1])
	f.queue(0)
	f.occupancy([]int{3, 1, 1}, 0)
	for _, i := range []int{0, 1, 2, 4, 6} {
		calls[i].release()
	}
	for _, i := range []int{0, 1, 2, 4, 6} {
		f.finish(calls[i], false)
	}
	f.audit(map[string]bool{calls[7].token: true})
}

func TestFailoverCapacityDispatch_AdmittedCancellationReleasesOnce(t *testing.T) {
	f := newCapacityDispatchFixture(t, false, biz.TraceStickyDisabled)
	var calls []*capacityDispatchCall
	for i := range 4 {
		calls = append(calls, f.start(fmt.Sprintf("cancel-%d", i), capacityDispatchGroup, nil, false))
	}
	f.selected(calls...)
	for _, call := range calls[:3] {
		call.open()
		f.hit(call, f.routes[0])
	}
	calls[0].cancel()
	f.finish(calls[0], true)
	f.occupancy([]int{2, 0, 0}, 0)
	// A caller ranked before cancellation can reuse the released preferred
	// slot. Canceling the old request must not release this new owner's slot.
	calls[3].open()
	f.hit(calls[3], f.routes[0])
	calls[0].cancel()
	f.occupancy([]int{3, 0, 0}, 0)
	for _, call := range calls[1:] {
		call.release()
	}
	for _, call := range calls[1:] {
		f.finish(call, false)
	}
	f.audit(map[string]bool{calls[0].token: true})
}

// Preview and Process share the same health store. Use the HTTP fixture to
// exercise a real successful exchange through another inbound association.
func TestFailoverCapacityDispatch_PeerSuccessChangesPreviewAndNextDispatch(t *testing.T) {
	f := newCapacityDispatchFixture(t, true, biz.TraceStickyDisabled)
	primary, older, last := f.routes[0], f.routes[1], f.routes[2]
	const peer = "other-inbound"
	f.db.Model.Create().SetModelID(peer).SetName(peer).SetDeveloper("test").SetIcon("test").SetGroup("test").
		SetModelCard(&objects.ModelCard{}).SetStatus("enabled").SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{
		Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: primary.ID, ModelID: primary.DefaultTestModel},
	}}}).SaveX(f.fixture)
	ctx := contexts.WithAPIKey(contexts.WithProjectID(f.fixture, f.project.ID), f.key)
	health := f.o.ChannelService.GroupFailover
	now := time.Now()
	for i, ch := range []*biz.Channel{older, primary, last} {
		health.Observe(capacityDispatchGroup, ch.ID, ch.DefaultTestModel, false, now.Add(time.Duration(i-3)*time.Second))
	}
	preview := func(first, second *biz.Channel, level int) {
		t.Helper()
		count := f.db.RequestExecution.Query().CountX(f.fixture)
		p, err := f.o.PreviewRouting(ctx, RoutingPreviewRequest{InboundModel: capacityDispatchGroup, APIFormat: llm.APIFormatOpenAIChatCompletion, RequestType: llm.RequestTypeChat, Stream: lo.ToPtr(false)})
		require.NoError(t, err)
		require.Equal(t, count, f.db.RequestExecution.Query().CountX(f.fixture))
		require.GreaterOrEqual(t, len(p.Members), 3)
		for i, ch := range []*biz.Channel{first, second, last} {
			m := p.Members[i]
			require.True(t, m.Eligible)
			require.Equal(t, ch.ID, m.ChannelID)
			require.Equal(t, i+1, *m.RankMin)
			require.Equal(t, i+1, *m.RankMax)
			require.Equal(t, ch.OrderingWeight, m.OrderingWeight)
			if ch == primary {
				require.Equal(t, float64(level), routingPart(t, RoutingScore{Parts: m.ScoreParts}, "group-failover").Value)
			}
		}
	}
	preview(older, primary, 2)
	seed := f.start("successful-peer", peer, nil, false)
	f.selected(seed)
	seed.open()
	f.hit(seed, primary)
	preview(older, primary, 2) // No credit at dispatch or on an open socket.
	seed.release()
	f.finish(seed, false)
	preview(primary, older, 1)
	next := f.start("next-original-group", capacityDispatchGroup, nil, false)
	f.selected(next)
	next.open()
	f.hit(next, primary)
	next.release()
	f.finish(next, false)
	preview(primary, older, 0)
	f.audit(nil)
}

func TestFailoverCapacityDispatch_StickyKeepsAvailableLower(t *testing.T) {
	f := newCapacityDispatchFixture(t, false, biz.TraceStickyPreferPreviousChannel)
	lower := f.routes[1]
	const seedModel = "sticky-seed"
	f.db.Model.Create().SetModelID(seedModel).SetName(seedModel).SetDeveloper("test").SetIcon("test").SetGroup("test").
		SetModelCard(&objects.ModelCard{}).SetStatus("enabled").SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{
		Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: lower.ID, ModelID: lower.DefaultTestModel},
	}}}).SaveX(f.fixture)
	thread := f.db.Thread.Create().SetProjectID(f.project.ID).SetThreadID("capacity-thread").SaveX(f.fixture)
	trace := f.db.Trace.Create().SetProjectID(f.project.ID).SetTraceID("capacity-trace").SetThreadID(thread.ID).SaveX(f.fixture)
	seed := f.start("sticky-seed-turn", seedModel, trace, false)
	f.selected(seed)
	seed.open()
	f.hit(seed, lower)
	seed.release()
	f.finish(seed, false)
	requireFailoverAffinity(t, f.fixture, f.o.RequestService, trace, lower.ID)
	call := f.start("sticky-next-turn", capacityDispatchGroup, trace, false)
	f.selected(call)
	call.open()
	f.hit(call, lower)
	f.occupancy([]int{0, 1, 0}, 0)
	call.release()
	f.finish(call, false)
	f.audit(nil)
}

func TestFailoverCapacityDispatch_LegacyGuardedPathQueuesWithIdleLower(t *testing.T) {
	f := newCapacityDispatchFixture(t, false, biz.TraceStickyDisabled)
	var calls []*capacityDispatchCall
	for i := range 5 {
		calls = append(calls, f.start(fmt.Sprintf("legacy-%d", i), capacityDispatchGroup, nil, true))
	}
	f.selected(calls...)
	f.occupancy([]int{0, 0, 0}, 0)
	for _, call := range calls[:3] {
		call.open()
		f.hit(call, f.routes[0])
	}
	for i, call := range calls[3:] {
		call.open()
		f.queue(i + 1)
	}
	// This is an actual Process + HTTP control, not the historical scorer-only
	// harness: guarded probes keep the original queue path. Both lower routes
	// are authorized and idle, yet the same ranked snapshot queues on "1".
	f.occupancy([]int{3, 0, 0}, 2)
	f.mu.Lock()
	hitsBeforeRelease := len(f.history)
	f.mu.Unlock()
	require.Equal(t, 3, hitsBeforeRelease)
	calls[0].release()
	f.finish(calls[0], false)
	f.hit(calls[3], f.routes[0])
	f.queue(1)
	calls[1].release()
	f.finish(calls[1], false)
	f.hit(calls[4], f.routes[0])
	f.queue(0)
	for _, call := range calls[2:] {
		call.release()
	}
	for _, call := range calls[2:] {
		f.finish(call, false)
	}
	f.audit(nil)
}
