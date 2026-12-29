package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/pkg/xtime"
	"github.com/looplj/axonhub/internal/scopes"
)

func TestDashboardRange(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:dashboard_range?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	project := client.Project.Create().SetName("dashboard").SaveX(ctx)
	loc := time.FixedZone("UTC+05:45", 5*3600+45*60)
	periods := xtime.GetCalendarPeriods(loc)
	router := gin.New()
	router.GET("/range", DashboardRange(client, func(context.Context) *time.Location { return loc }))
	fetch := func(scope string, u *ent.User, status int) dashboardSummary {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/range?scope="+scope, nil)
		if u != nil {
			c := contexts.WithProjectID(contexts.WithUser(r.Context(), u), project.ID)
			c, err := authz.WithPrincipal(c, authz.Principal{Type: authz.PrincipalTypeUser, UserID: &u.ID})
			require.NoError(t, err)
			r = r.WithContext(c)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, w.Body.String())
		var result dashboardSummary
		if status == http.StatusOK {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		}
		return result
	}
	viewer := &ent.User{ID: 10, Status: user.StatusActivated, Scopes: []string{string(scopes.ScopeReadDashboard)}}
	fetch("day", nil, 401)
	fetch("day", &ent.User{ID: 11, Status: user.StatusActivated}, 403)
	fetch("yesterday", viewer, 400)
	require.Equal(t, []dashboardPoint{}, fetch("allTime", viewer, 200).Trend)

	create := func(when time.Time, status request.Status) int {
		return client.Request.Create().SetProjectID(project.ID).SetModelID("any").SetStatus(status).
			SetCreatedAt(when).SetRequestBody([]byte(`{}`)).SaveX(ctx).ID
	}
	start := periods.Today.Start
	id := create(start, request.StatusCompleted)
	client.UsageLog.Create().SetRequestID(id).SetProjectID(project.ID).SetCreatedAt(start).
		SetModelID("any").SetPromptTokens(100).SetPromptCachedTokens(40).SetCompletionTokens(50).
		SetTotalTokens(150).SetTotalCost(0.125).SaveX(ctx)
	create(start.Add(5*time.Minute), request.StatusProcessing)
	create(start.Add(65*time.Minute), request.StatusFailed)
	past := []time.Time{start.Add(-time.Second), periods.ThisWeek.Start.Add(-time.Second), periods.ThisMonth.Start.Add(-time.Second), start.AddDate(0, 0, -61)}
	for _, when := range past {
		create(when, request.StatusFailed)
	}
	day := fetch("day", viewer, 200)
	require.Equal(t, dashboardSummary{
		TotalRequests: 3, SuccessfulRequests: 1, FailedRequests: 1,
		InputTokens: 100, CachedTokens: 40, OutputTokens: 50, TotalTokens: 150,
		Trend: []dashboardPoint{{Date: "00", Count: 2, Tokens: 150, Cost: 0.125}, {Date: "01", Count: 1}},
	}, day)
	for scope, since := range map[string]time.Time{"week": periods.ThisWeek.Start, "month": periods.ThisMonth.Start, "allTime": {}} {
		summary := fetch(scope, viewer, 200)
		want := 3
		for _, when := range past {
			if !when.Before(since) {
				want++
			}
		}
		require.Equal(t, want, summary.TotalRequests, scope)
		require.Equal(t, want-2, summary.FailedRequests, scope)
		require.Equal(t, 1, summary.SuccessfulRequests, scope)
		var count int
		for i, point := range summary.Trend {
			count += point.Count
			if i > 0 {
				require.Less(t, summary.Trend[i-1].Date, point.Date)
			}
		}
		require.Equal(t, want, count, scope)
		require.Equal(t, start.In(loc).Format(time.DateOnly), summary.Trend[len(summary.Trend)-1].Date)
	}
}
