package axomonitor

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

// Use the production constructor and no scheduler goroutine or network-capable tester.
func openMonitorFixture(t *testing.T, dir string, client *ent.Client) *Service {
	t.Helper()
	s, err := New(dir, Dependencies{Client: client, ChannelService: &biz.ChannelService{}, Tester: &orchestrator.TestChannelOrchestrator{}})
	require.NoError(t, err)
	t.Cleanup(s.cancel)
	return s
}

func TestMonitorOwnerRoutesOnPausedInstance(t *testing.T) {
	t.Setenv("AXO_PAUSE_SCHEDULED_TASKS", "1")
	client := enttest.NewEntClient(t, "sqlite3", "file:monitor_owner_routes?mode=memory&_fk=0")
	defer client.Close()
	seed := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ch := client.Channel.Create().SetName("local channel").SetType(channel.TypeOpenai).
		SetBaseURL("https://fixture.invalid").SetCredentials(objects.ChannelCredentials{APIKey: "fixture-key"}).
		SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").SaveX(seed)
	dir := t.TempDir()
	s := openMonitorFixture(t, dir, client)
	const base = "/admin/axo/monitor"
	router := gin.New()
	RegisterRoutes(router.Group(base), s)
	request := func(user *ent.User, method, path string, input any, want int) *httptest.ResponseRecorder {
		t.Helper()
		var body []byte
		if input != nil {
			var err error
			body, err = json.Marshal(input)
			require.NoError(t, err)
		}
		req := httptest.NewRequest(method, base+path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		ctx := ent.NewContext(req.Context(), client)
		if user != nil {
			ctx = contexts.WithUser(ctx, user)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(ctx))
		require.Equal(t, want, w.Code, "%s %s: %s", method, path, w.Body.String())
		return w
	}
	for _, endpoint := range []struct{ method, path string }{
		{"GET", "/targets"}, {"GET", "/tasks"}, {"GET", "/tasks/missing"}, {"GET", "/tasks/missing/history"},
		{"GET", "/channel-health"}, {"POST", "/tasks"}, {"PUT", "/tasks/missing"}, {"POST", "/tasks/missing/run"}, {"DELETE", "/tasks/missing"},
		{"PUT", "/tasks/missing/schedule"},
	} {
		request(nil, endpoint.method, endpoint.path, nil, http.StatusUnauthorized)
		request(&ent.User{}, endpoint.method, endpoint.path, nil, http.StatusForbidden)
	}
	owner := &ent.User{IsOwner: true}
	// The actual page reads host metadata and the independent list. Neither creates a task nor probes.
	for range 2 {
		catalog := request(owner, "GET", "/targets", nil, http.StatusOK).Body.String()
		require.Contains(t, catalog, ch.Name)
		require.NotContains(t, catalog, "fixture-key")
		require.JSONEq(t, `[]`, request(owner, "GET", "/tasks", nil, http.StatusOK).Body.String())
		require.JSONEq(t, `{}`, request(owner, "GET", "/channel-health", nil, http.StatusOK).Body.String())
		require.Empty(t, s.nextScheduled(time.Now()))
	}
	require.NoError(t, s.store.flush(), "a scheduler maintenance tick with no changes is read-only")
	require.NoFileExists(t, filepath.Join(dir, "monitor.json"))
	input := TaskInput{Name: "local task", IntervalMinutes: 10, Mode: ModeBasic, Enabled: true,
		Targets: []Target{{ChannelID: ch.ID, Model: "fixture", CredentialID: axo.CredentialID("fixture-key")}}}
	var view TaskView
	created := request(owner, "POST", "/tasks", input, http.StatusOK)
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &view))
	require.False(t, view.Enabled, "even an enabled create payload starts OFF")
	require.NotEmpty(t, view.ID)
	require.Empty(t, s.nextScheduled(time.Now()))
	item := "/tasks/" + view.ID
	// Dispatch to the real manual handler, failing target validation before any probe. The same
	// lane accepts this owner's disabled task with its configured target; finish it without I/O.
	request(owner, "POST", item+"/run", RunInput{Target: &Target{ChannelID: -1}}, http.StatusBadRequest)
	active, target, index, err := s.begin(view.ID, RunInput{}, "manual")
	require.NoError(t, err)
	require.Equal(t, input.Targets[0], target)
	s.finish(active, index)
	require.Empty(t, s.nextScheduled(time.Now().Add(time.Hour)), "manual work never arms a task")
	require.Empty(t, s.store.snapshot().Samples)
	input.Name = "edited locally"
	updated := request(owner, "PUT", item, input, http.StatusOK)
	require.NoError(t, json.Unmarshal(updated.Body.Bytes(), &view))
	require.Equal(t, input.Name, view.Name)
	require.True(t, view.Enabled)
	require.Equal(t, view.ID, s.nextScheduled(time.Now().Add(time.Hour)))
	// A retained fixture result is visible to the owner and survives a read. No probe was sent.
	require.NoError(t, s.store.appendSample(Sample{ID: "retained", TaskID: view.ID, Target: target, ProbedAt: time.Now().UnixMilli()}))
	before := s.store.snapshot()
	require.Contains(t, request(owner, "GET", item, nil, http.StatusOK).Body.String(), input.Name)
	require.Contains(t, request(owner, "GET", item+"/history", nil, http.StatusOK).Body.String(), "retained")
	require.Contains(t, request(owner, "GET", "/channel-health", nil, http.StatusOK).Body.String(), target.Model)
	require.Equal(t, before, s.store.snapshot())

	// A stale tab must not overwrite an intervening edit or need a valid
	// channel in order to stop the scheduler. Enabling still validates it.
	schedule := item + "/schedule"
	request(owner, "PUT", schedule, gin.H{}, http.StatusBadRequest)
	request(owner, "PUT", schedule, gin.H{"enabled": nil}, http.StatusBadRequest)
	request(owner, "PUT", schedule, gin.H{"enabled": "false"}, http.StatusBadRequest)
	require.Equal(t, view.ID, s.nextScheduled(time.Now().Add(time.Hour)))
	client.Channel.UpdateOneID(ch.ID).SetStatus(channel.StatusArchived).SaveX(seed)
	input.Enabled = false
	request(owner, "PUT", item, input, http.StatusBadRequest)
	paused := request(owner, "PUT", schedule, gin.H{"enabled": false, "name": "stale"}, http.StatusOK)
	var current TaskView
	require.NoError(t, json.Unmarshal(paused.Body.Bytes(), &current))
	require.False(t, current.Enabled)
	require.False(t, current.Rows[0].Available)
	require.Equal(t, view.Name, current.Name)
	require.Equal(t, view.Targets, current.Targets)
	require.Equal(t, before.Samples, s.store.snapshot().Samples)
	request(owner, "PUT", schedule, gin.H{"enabled": true}, http.StatusBadRequest)
	require.Empty(t, s.nextScheduled(time.Now().Add(time.Hour)))
	reopened := openMonitorFixture(t, dir, client)
	require.Empty(t, reopened.nextScheduled(time.Now().Add(time.Hour)))
	client.Channel.UpdateOneID(ch.ID).SetStatus(channel.StatusDisabled).SaveX(seed)
	request(owner, "PUT", schedule, gin.H{"enabled": true}, http.StatusOK)
	require.Equal(t, view.ID, s.nextScheduled(time.Now().Add(time.Hour)))
	request(owner, "DELETE", item, nil, http.StatusOK)
	request(owner, "PUT", schedule, gin.H{"enabled": false}, http.StatusNotFound)
	require.Empty(t, s.store.snapshot().Tasks)

	// HTTP optimistic concurrency for shared question bank: stale revision & missing revision return 409 Conflict.
	q1 := QuestionItem{ID: "q1", Title: "题1", Question: "1+1?", Answer: "2", Enabled: true}
	q2 := QuestionItem{ID: "q2", Title: "题2", Question: "2+2?", Answer: "4", Enabled: true}
	var cat Catalog
	require.NoError(t, json.Unmarshal(request(owner, "GET", "/targets", nil, http.StatusOK).Body.Bytes(), &cat))
	require.Nil(t, cat.Questions)
	require.Equal(t, uninitializedQuestionBankRevision, cat.QuestionsRevision)

	var first TaskView
	firstInput := TaskInput{
		Name: "shared-1", IntervalMinutes: 10, Mode: ModeIQ,
		Targets:           []Target{{ChannelID: ch.ID, Model: "fixture", CredentialID: axo.CredentialID("fixture-key")}},
		Questions:         []QuestionItem{q1},
		QuestionsRevision: cat.QuestionsRevision,
	}
	require.NoError(t, json.Unmarshal(request(owner, "POST", "/tasks", firstInput, http.StatusOK).Body.Bytes(), &first))
	require.Len(t, first.Questions, 1)
	require.NotEqual(t, uninitializedQuestionBankRevision, first.QuestionsRevision)

	// Concurrent stale create carrying "unset" cannot overwrite the newly initialized shared bank.
	staleCreate := firstInput
	staleCreate.Name = "stale-create"
	staleCreate.Questions = []QuestionItem{q2}
	request(owner, "POST", "/tasks", staleCreate, http.StatusConflict)

	// Missing revision on an edited bank payload from an older client is also rejected with 409.
	missingRev := firstInput
	missingRev.Questions = []QuestionItem{q1, q2}
	missingRev.QuestionsRevision = ""
	request(owner, "PUT", "/tasks/"+first.ID, missingRev, http.StatusConflict)

	// Sending current revision succeeds and reflects in /targets.
	missingRev.QuestionsRevision = first.QuestionsRevision
	var updatedShared TaskView
	require.NoError(t, json.Unmarshal(request(owner, "PUT", "/tasks/"+first.ID, missingRev, http.StatusOK).Body.Bytes(), &updatedShared))
	require.Len(t, updatedShared.Questions, 2)
	require.NoError(t, json.Unmarshal(request(owner, "GET", "/targets", nil, http.StatusOK).Body.Bytes(), &cat))
	require.NotNil(t, cat.Questions)
	require.Len(t, *cat.Questions, 2)
	require.Equal(t, updatedShared.QuestionsRevision, cat.QuestionsRevision)
}
