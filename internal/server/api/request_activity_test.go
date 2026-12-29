package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestRequestActivityEndpointOwnerAndProject(t *testing.T) {
	const local = 85001
	const foreign = 85002
	start := func(project int) func() {
		ctx := contexts.WithProjectID(contexts.WithAPIKey(t.Context(), &ent.APIKey{ID: 1, Key: "private-fixture-key"}), project)
		_, finish := orchestrator.BeginRequestLifecycle(ctx, "/v1/messages", nil)
		return finish
	}
	defer start(local)()
	defer start(foreign)()
	defer start(foreign)()
	router := gin.New()
	RegisterActiveWaitRoutes(router.Group("/admin", middleware.WithProjectID()))
	fetch := func(user *ent.User, header string, status int) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/admin/system/request-activity", nil)
		request = request.WithContext(contexts.WithUser(request.Context(), user))
		request.Header.Set("X-Project-ID", header)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, request)
		require.Equal(t, status, w.Code)
		require.NotContains(t, w.Body.String(), "private-fixture-key")
		return w
	}
	localHeader := fmt.Sprintf("gid://axonhub/Project/%d", local)
	fetch(nil, localHeader, http.StatusUnauthorized)
	fetch(&ent.User{}, localHeader, http.StatusForbidden)
	owner := &ent.User{IsOwner: true}
	fetch(owner, "", http.StatusBadRequest)
	fetch(owner, "not-a-project", http.StatusBadRequest)
	for project, total := range map[int]int{local: 1, foreign: 2, foreign + 1: 0} {
		w := fetch(owner, fmt.Sprintf("gid://axonhub/Project/%d", project), http.StatusOK)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		var activity orchestrator.RequestActivitySnapshot
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &activity))
		require.Equal(t, total, activity.Total)
		require.Equal(t, total, activity.Other)
		require.Zero(t, activity.Admitted)
		require.NotZero(t, activity.SampledAt)
	}
}

func TestRequestActivityWebSocketCountsTurnsNotUpgrade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const project = 85003
		ctx := contexts.WithProjectID(responsesHoldAPIContext(), project)
		proceed := make(chan struct{})
		release := sync.OnceFunc(func() { close(proceed) })
		defer release()
		started := make(chan struct{}, 2)
		baseline := orchestrator.RequestActivity(project)
		conn, _ := newResponsesHoldPipe(t, ctx, "/v1/responses", responsesHoldService(t, false, 1), 0, func(ctx context.Context, req *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			started <- struct{}{}
			<-proceed
			return responsesHoldSuccess(), nil
		})
		require.Zero(t, orchestrator.RequestActivity(project).Total)
		writeResponsesHoldTurn(t, conn, "same-lane", "first")
		<-started
		writeResponsesHoldTurn(t, conn, "same-lane", "second")
		synctest.Wait()
		queued := orchestrator.RequestActivity(project)
		require.Equal(t, 2, queued.Total)
		require.Equal(t, 2, queued.Other, "waiting for a WS predecessor is not a channel FIFO")
		require.Zero(t, queued.Admitted)
		release()
		readResponsesHoldEvent(t, conn, "response.completed", "same-lane")
		readResponsesHoldEvent(t, conn, "response.completed", "same-lane")
		synctest.Wait()
		after := orchestrator.RequestActivity(project)
		require.Zero(t, after.Total)
		require.Equal(t, 2, after.EnteredLastMinute-baseline.EnteredLastMinute)
		require.Equal(t, 2, after.FinishedLastMinute-baseline.FinishedLastMinute)
	})
}

func TestRequestActivityRetryTimestampOnlyDuringBackoff(t *testing.T) {
	for _, next := range []time.Time{{}, time.Now().UTC()} {
		wire, err := json.Marshal(orchestrator.ActiveWait{NextRetryAt: next, Retrying: next.IsZero()})
		require.NoError(t, err)
		var wait struct {
			NextRetryAt *time.Time `json:"nextRetryAt"`
		}
		require.NoError(t, json.Unmarshal(wire, &wait))
		if next.IsZero() {
			require.Nil(t, wait.NextRetryAt)
		} else {
			require.Equal(t, next, *wait.NextRetryAt)
		}
	}
}
