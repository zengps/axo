package gql

import (
	"context"
	"fmt"
	"testing"
	"time"

	entgo "entgo.io/ent"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/intercept"
	"github.com/looplj/axonhub/internal/ent/privacy"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
)

func recipientTestSession(ctx context.Context, u *ent.User) context.Context {
	return contexts.WithUser(authz.NewUserContext(ctx, u.ID), u)
}

func TestRecipientUsageStats(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:recipient-usage?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	setup := authz.WithTestBypass(t.Context())
	project := db.Project.Create().SetName("recipient-usage").SaveX(setup).ID
	other := db.Project.Create().SetName("other").SaveX(setup).ID
	issuer := db.User.Create().SetEmail("issuer@example.invalid").SetPassword("fixture").SetIsOwner(true).SaveX(setup)
	ctx := contexts.WithProjectID(recipientTestSession(t.Context(), issuer), project)
	r := &queryResolver{&Resolver{client: db, systemService: biz.NewSystemService(biz.SystemServiceParams{
		Ent: db, CacheConfig: xcache.Config{Mode: xcache.ModeMemory},
	})}}

	serial := 0
	key := func(pid int, name, label string) int {
		serial++
		k := db.APIKey.Create().SetProjectID(pid).SetUserID(issuer.ID).SetName(name).SetKey(fmt.Sprintf("fixture-%d", serial))
		if label != "" {
			k.SetRecipientLabel(label)
		}
		return k.SaveX(setup).ID
	}
	start := time.Date(2025, 4, 15, 8, 0, 0, 0, time.UTC)
	middle, end := start.Add(30*time.Minute), start.Add(time.Hour)
	before, after := start.Add(-time.Second), end.Add(time.Second)
	const api, completed = request.SourceAPI, request.StatusCompleted
	type bill struct {
		at     time.Time
		tokens int64
		cost   *float64
	}
	record := func(pid int, keyID *int, source request.Source, status request.Status, at time.Time, bills ...bill) int {
		reqID := db.Request.Create().SetProjectID(pid).SetNillableAPIKeyID(keyID).SetCreatedAt(at).
			SetModelID("fixture").SetRequestBody([]byte(`{}`)).SetSource(source).SetStatus(status).SaveX(setup).ID
		for _, b := range bills {
			db.UsageLog.Create().SetRequestID(reqID).SetProjectID(pid).SetNillableAPIKeyID(keyID).SetCreatedAt(b.at).
				SetModelID("fixture").SetSource(usagelog.Source(source)).SetTotalTokens(b.tokens).SetNillableTotalCost(b.cost).SaveX(setup)
		}
		return reqID
	}

	aliceOld, aliceNew := key(project, "reused-name", "Alice"), key(project, "second-key", "Alice")
	first := record(project, &aliceOld, api, completed, start, bill{start, 10, lo.ToPtr(0.25)}, bill{end, 4, lo.ToPtr(0.5)})
	for _, status := range []requestexecution.Status{requestexecution.StatusFailed, requestexecution.StatusCompleted} {
		db.RequestExecution.Create().SetRequestID(first).SetProjectID(project).SetModelID("fixture").
			SetRequestBody([]byte(`{}`)).SetStatus(status).SaveX(setup)
	}
	record(project, &aliceNew, api, completed, middle, bill{middle, 6, lo.ToPtr(0.25)})
	record(project, &aliceNew, api, request.StatusFailed, end)
	require.NoError(t, db.APIKey.DeleteOneID(aliceOld).Exec(setup)) // Same display name reissued to someone else below.

	bobNew, bobArchived := key(project, "reused-name", "Bob"), key(project, "retired", "Bob")
	record(project, &bobNew, api, completed, middle, bill{middle, 9, nil}) // No price, still has tokens.
	record(project, &bobArchived, api, request.StatusFailed, middle)
	record(project, &bobArchived, api, request.StatusCanceled, middle)
	db.APIKey.UpdateOneID(bobArchived).SetStatus(apikey.StatusArchived).SaveX(setup)

	shared, foreign := key(project, "Alice", ""), key(other, "other-key", "Foreign")
	record(project, &shared, api, completed, middle, bill{middle, 5, lo.ToPtr(0.5)})
	record(project, nil, api, completed, middle, bill{middle, 13, nil})
	record(project, lo.ToPtr(0), api, completed, middle, bill{middle, 1, lo.ToPtr(0.25)})
	record(project, lo.ToPtr(99999), api, completed, middle, bill{middle, 2, lo.ToPtr(0.125)})
	// A local event with an invalid foreign key is unassigned; an event from
	// another project with a local key is not ours to report at all.
	record(project, &foreign, api, completed, middle, bill{middle, 3, lo.ToPtr(0.125)})
	record(other, &aliceNew, api, completed, middle, bill{middle, 1000, lo.ToPtr(100.0)})
	for _, source := range []request.Source{request.SourceMonitor, request.SourcePlayground, request.SourceTest} {
		record(project, &aliceNew, source, completed, middle, bill{middle, 1000, lo.ToPtr(100.0)})
	}

	delayed := key(project, "late-bill", "Delayed")
	record(project, &delayed, api, completed, before, bill{before, 100, nil}, bill{end, 3, lo.ToPtr(0.125)})
	record(project, &delayed, api, completed, after, bill{after, 200, nil})
	key(project, "never-used", "Unused")

	// Observe query operations, not SQL logs containing fixture credentials.
	reads := map[string]int{}
	db.Intercept(intercept.Func(func(ctx context.Context, q intercept.Query) error {
		reads[q.Type()]++
		qc := entgo.QueryFromContext(ctx)
		switch q.Type() {
		case ent.TypeRequest, ent.TypeUsageLog:
			require.Equal(t, entgo.OpQueryGroupBy, qc.Op)
			require.Equal(t, []string{"api_key_id"}, qc.Fields)
		case ent.TypeAPIKey:
			require.Equal(t, entgo.OpQuerySelect, qc.Op)
			require.ElementsMatch(t, []string{apikey.FieldID, apikey.FieldRecipientLabel}, qc.Fields)
		}
		return nil
	}))

	window := "custom:2025-04-15T16:00:00+08:00,2025-04-15T09:00:00Z"
	want := []*RecipientUsageStats{
		{RecipientLabel: nil, RequestCount: 5, TotalTokens: 24, TotalCost: 1},
		{RecipientLabel: lo.ToPtr("Alice"), RequestCount: 3, TotalTokens: 20, TotalCost: 1},
		{RecipientLabel: lo.ToPtr("Bob"), RequestCount: 3, TotalTokens: 9, TotalCost: 0},
		{RecipientLabel: lo.ToPtr("Delayed"), RequestCount: 0, TotalTokens: 3, TotalCost: 0.125},
	}
	for _, readCtx := range []context.Context{ctx, privacy.DecisionContext(ctx, privacy.Allow)} {
		clear(reads)
		got, err := r.recipientUsageStats(readCtx, &window)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, map[string]int{ent.TypeRequest: 1, ent.TypeUsageLog: 1, ent.TypeAPIKey: 1}, reads)
	}

	// A closed window may consist of a single instant. Both tables include it.
	got, err := r.recipientUsageStats(ctx, lo.ToPtr("custom:2025-04-15T09:00:00Z,2025-04-15T09:00:00Z"))
	require.NoError(t, err)
	require.Equal(t, []*RecipientUsageStats{
		{RecipientLabel: lo.ToPtr("Alice"), RequestCount: 1, TotalTokens: 4, TotalCost: 0.5},
		{RecipientLabel: lo.ToPtr("Delayed"), TotalTokens: 3, TotalCost: 0.125},
	}, got)

	got, err = r.recipientUsageStats(ctx, lo.ToPtr("custom:2024-01-01T00:00:00Z,2024-02-01T00:00:00Z"))
	require.NoError(t, err)
	require.Equal(t, []*RecipientUsageStats{}, got)

	all, err := r.recipientUsageStats(ctx, nil)
	require.NoError(t, err)
	require.Contains(t, all, &RecipientUsageStats{RecipientLabel: lo.ToPtr("Delayed"), RequestCount: 2, TotalTokens: 303, TotalCost: 0.125})
	allExplicit, err := r.recipientUsageStats(ctx, lo.ToPtr("allTime"))
	require.NoError(t, err)
	require.Equal(t, all, allExplicit)
	for _, preset := range []string{"day", "week", "month"} {
		w, err := r.recipientUsageWindow(ctx, &preset)
		require.NoError(t, err)
		require.NotNil(t, w)
		require.False(t, w.from.IsZero() || w.through.Before(w.from))
	}
}

func TestRecipientUsageStatsRejectsInvalidWindows(t *testing.T) {
	const start, end = "2025-02-01T00:00:00Z", "2025-02-02T00:00:00Z"
	r := &queryResolver{&Resolver{}}
	for _, v := range []string{
		"", " ", "lastWeek", "custom:", "custom:" + start, "custom:," + end, "custom:" + start + ",",
		"custom:nope," + end, "custom:" + start + ",nope", "custom:" + start + "," + end + "," + end,
		"custom:" + end + "," + start, "custom:2025-02-30T00:00:00Z," + end,
		"custom:2025-02-01T0:00:00Z," + end, "custom:" + start + ",2025-02-02T00:00:00+24:60",
	} {
		w, err := r.recipientUsageWindow(t.Context(), &v)
		require.Error(t, err, "window %q", v)
		require.Nil(t, w)
	}
}

func TestRecipientUsageStatsRequiresAuthenticatedOwnerAndProject(t *testing.T) {
	r := &queryResolver{&Resolver{}} // Every case must be rejected before any query.
	owner := &ent.User{ID: 7, IsOwner: true, Status: user.StatusActivated}
	member := &ent.User{ID: 8, Status: user.StatusActivated, Scopes: []string{"read_dashboard", "read_requests", "read_api_keys"},
		Edges: ent.UserEdges{ProjectUsers: []*ent.UserProject{{ProjectID: 4, IsOwner: true}}}}
	session := func(u *ent.User) context.Context { return recipientTestSession(t.Context(), u) }
	scoped := func(ctx context.Context) context.Context { return contexts.WithProjectID(ctx, 4) }
	for name, ctx := range map[string]context.Context{
		"anonymous":            scoped(t.Context()),
		"no principal":         scoped(contexts.WithUser(t.Context(), owner)),
		"no user":              scoped(authz.NewUserContext(t.Context(), owner.ID)),
		"different user":       scoped(contexts.WithUser(authz.NewUserContext(t.Context(), member.ID), owner)),
		"scoped project owner": scoped(session(member)),
		"disabled owner":       scoped(session(&ent.User{ID: 7, IsOwner: true, Status: user.StatusDeactivated})),
		"deleted owner":        scoped(session(&ent.User{ID: 7, IsOwner: true, Status: user.StatusActivated, DeletedAt: 1})),
		"system principal":     scoped(contexts.WithUser(authz.NewSystemContext(t.Context()), owner)),
		"API key principal":    scoped(contexts.WithUser(authz.NewAPIKeyContext(t.Context(), 11, 4), owner)),
		"mixed user and key":   scoped(contexts.WithAPIKey(session(owner), &ent.APIKey{ID: 11})),
		"no project":           session(owner),
		"zero project":         contexts.WithProjectID(session(owner), 0),
		"negative project":     contexts.WithProjectID(session(owner), -1),
	} {
		t.Run(name, func(t *testing.T) {
			rows, err := r.recipientUsageStats(privacy.DecisionContext(ctx, privacy.Allow), nil)
			require.Error(t, err)
			require.Nil(t, rows)
		})
	}
}
