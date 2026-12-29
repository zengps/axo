package gql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/99designs/gqlgen/client"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/migrate"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
)

type requestPageStmt struct {
	query string
	args  []any
}

type requestPageRecorder struct {
	dialect.Driver
	mu    sync.Mutex
	stmts []requestPageStmt
}

func (d *requestPageRecorder) Query(ctx context.Context, query string, args, v any) error {
	if strings.HasPrefix(query, "SELECT ") || strings.HasPrefix(query, "WITH ") {
		d.mu.Lock()
		values, _ := args.([]any)
		d.stmts = append(d.stmts, requestPageStmt{query, values})
		d.mu.Unlock()
	}
	return d.Driver.Query(ctx, query, args, v)
}

func (d *requestPageRecorder) take() []requestPageStmt {
	d.mu.Lock()
	defer d.mu.Unlock()
	stmts := d.stmts
	d.stmts = nil
	return stmts
}

func requestPageFixture(t *testing.T) (*sql.DB, *ent.Client, *requestPageRecorder) {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	drv := &requestPageRecorder{Driver: entsql.OpenDB("sqlite3", db)}
	c := enttest.NewClient(t, enttest.WithOptions(ent.Driver(drv)), enttest.WithMigrateOptions(migrate.WithForeignKeys(false)))
	t.Cleanup(func() { _ = c.Close() })
	drv.take()
	return db, c, drv
}

func requestPageUser(ctx context.Context, db *ent.Client, viewer *ent.User) context.Context {
	ctx = ent.NewContext(ctx, db)
	return contexts.WithProjectID(contexts.WithUser(authz.NewUserContext(ctx, viewer.ID), viewer), 1)
}

func TestRequestListSQLitePagePlan(t *testing.T) {
	db, c, drv := requestPageFixture(t)
	ctx := t.Context()
	_, err := db.ExecContext(ctx, `WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n < 320)
		INSERT INTO requests(id, project_id, model_id, request_body, status)
		SELECT n, 1+(n%4=0), 'test', printf('{"pad":"%02048d"}',0), 'completed' FROM nums`)
	require.NoError(t, err)
	plan := func(stmt requestPageStmt) string {
		t.Helper()
		rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+stmt.query, stmt.args...)
		require.NoError(t, err)
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			details = append(details, detail)
		}
		require.NoError(t, rows.Err())
		result := strings.Join(details, "; ")
		t.Logf("%s -> %s", stmt.query, result)
		return result
	}
	viewer := &ent.User{ID: 50, IsOwner: true}
	// Same projected Ent query and caller as the old page, without deferred lookup.
	q := c.Request.Query().Where(request.ProjectID(1)).Order(request.ByID(entsql.OrderDesc())).Limit(21)
	q.Select(request.FieldID, request.FieldStatus)
	before := q.AllX(requestPageUser(ctx, c, viewer))
	reads := drv.take()
	require.Len(t, reads, 1)
	require.Contains(t, plan(reads[0]), "USING INDEX requests_by_project_id_created_at")

	cli := client.New(NewGraphqlHandlers(Dependencies{Ent: c}).Graphql, func(req *client.Request) {
		req.HTTP = req.HTTP.WithContext(requestPageUser(req.HTTP.Context(), c, viewer))
	})
	const page = `requests(first:20, orderBy:{field:CREATED_AT, direction:DESC}, where:{projectID:"gid://axonhub/Project/1"})`
	var data struct {
		Requests struct {
			Edges      []struct{ Node struct{ ID, Status string } }
			TotalCount int
		}
	}
	require.NoError(t, cli.Post(`{ `+page+` { totalCount edges { node { id status } } } }`, &data))
	require.Equal(t, 240, data.Requests.TotalCount)
	require.Len(t, data.Requests.Edges, 20)
	for i, edge := range data.Requests.Edges {
		require.Equal(t, fmt.Sprintf("gid://axonhub/Request/%d", before[i].ID), edge.Node.ID)
		require.Equal(t, before[i].Status.String(), edge.Node.Status)
	}
	reads = drv.take()
	require.Len(t, reads, 2)
	countPlan, pagePlan := plan(reads[0]), plan(reads[1])
	require.Contains(t, countPlan, "COVERING INDEX requests_by_project_id_created_at")
	require.NotContains(t, countPlan, "TEMP B-TREE")
	require.NotContains(t, reads[0].query, "ORDER BY")
	require.Contains(t, pagePlan, "COVERING INDEX requests_by_project_id_created_at")
	require.Contains(t, pagePlan, "INTEGER PRIMARY KEY")

	// Cursor-only clients must not fall back to full entities when there is no edges.node.
	var cursors struct {
		Requests struct{ Edges []struct{ Cursor string } }
	}
	require.NoError(t, cli.Post(`{ `+page+` { edges { cursor } } }`, &cursors))
	require.Len(t, cursors.Requests.Edges, 20)
	reads = drv.take()
	require.Len(t, reads, 1)
	require.NotContains(t, reads[0].query, "request_body")
	require.Contains(t, plan(reads[0]), "COVERING INDEX requests_by_project_id_created_at")
}

func TestRequestListScopedPagesAndAttempts(t *testing.T) {
	_, c, drv := requestPageFixture(t)
	setup := authz.WithTestBypass(t.Context()) // Fixtures only; every page uses the non-owner below.
	viewer := &ent.User{ID: 51, Scopes: []string{"read_requests"}}
	key := func(user int) int {
		return c.APIKey.Create().SetProjectID(1).SetUserID(user).SetName("test").SetType(apikey.TypePersonal).
			SetKey(fmt.Sprintf("fixture-%d", user)).SaveX(setup).ID
	}
	mine, theirs := key(viewer.ID), key(viewer.ID+1)
	epoch := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ids, attempts := map[string]int{}, map[string]int{}
	add := func(name string, project, key, hours, completed int, source request.Source, status request.Status) {
		q := c.Request.Create().SetModelID(name).SetProjectID(project).SetStatus(status).SetSource(source).
			SetCreatedAt(epoch.Add(time.Duration(hours) * time.Hour)).SetUpdatedAt(epoch.Add(time.Duration(hours) * time.Hour)).SetRequestBody([]byte(`{}`))
		if key != 0 {
			q.SetAPIKeyID(key)
		}
		r := q.SaveX(setup)
		ids[name], attempts[name] = r.ID, completed
		for j := 0; j <= completed; j++ {
			status := requestexecution.StatusCompleted
			if j == 0 {
				status = requestexecution.StatusFailed
			}
			c.RequestExecution.Create().SetProjectID(project).SetRequestID(r.ID).SetModelID(fmt.Sprintf("%s-%d", name, j)).
				SetCreatedAt(epoch).SetRequestBody([]byte(`{}`)).SetStatus(status).SaveX(setup)
		}
		for j := range 2 {
			c.UsageLog.Create().SetProjectID(project).SetRequestID(r.ID).SetModelID(name).SetTotalTokens(int64(r.ID*10 + j)).SaveX(setup)
		}
	}
	add("A", 1, mine, 3, 3, request.SourceAPI, request.StatusCompleted)
	add("B", 1, 0, 1, 1, request.SourceTest, request.StatusCompleted)
	add("C", 1, mine, 2, 3, request.SourceAPI, request.StatusCompleted)
	add("D", 1, 0, 1, 4, request.SourceTest, request.StatusCompleted)
	add("wrong-project", 2, 0, 5, 2, request.SourceAPI, request.StatusCompleted)
	add("private", 1, theirs, 5, 2, request.SourceAPI, request.StatusCompleted)
	add("wrong-status", 1, 0, 5, 2, request.SourceAPI, request.StatusFailed)
	add("wrong-source", 1, 0, 5, 2, request.SourceMonitor, request.StatusCompleted)
	add("no-completion", 1, 0, 5, 0, request.SourceAPI, request.StatusCompleted)
	drv.take()
	cli := client.New(NewGraphqlHandlers(Dependencies{Ent: c}).Graphql, func(req *client.Request) {
		req.HTTP = req.HTTP.WithContext(requestPageUser(req.HTTP.Context(), c, viewer))
	})
	const where = `where: { status:completed, or:[{source:api},{source:test}], hasExecutionsWith:[{status:completed}] }`
	const selection = `totalCount pageInfo { hasNextPage hasPreviousPage } edges { cursor node { modelID
		attempts: executions(first:2, where:{status:completed}, orderBy:{field:CREATED_AT, direction:DESC}) {
			totalCount pageInfo { hasNextPage } edges { node { modelID } } }
		usageLogs(first:1) { edges { node { totalTokens } } } } }`
	type pageInfo struct{ HasNextPage, HasPreviousPage bool }
	page := func(args string, want []string, previous, next bool) []string {
		t.Helper()
		var result struct {
			History struct {
				TotalCount int
				PageInfo   pageInfo
				Edges      []struct {
					Cursor string
					Node   struct {
						ModelID  string
						Attempts struct {
							TotalCount int
							PageInfo   pageInfo
							Edges      []struct{ Node struct{ ModelID string } }
						}
						UsageLogs struct {
							Edges []struct{ Node struct{ TotalTokens int } }
						}
					}
				}
			}
		}
		require.NoError(t, cli.Post(`{ history: requests(`+args+`, `+where+`) { `+selection+` } }`, &result))
		history := result.History
		require.Equal(t, 4, history.TotalCount)
		require.Equal(t, pageInfo{HasPreviousPage: previous, HasNextPage: next}, history.PageInfo)
		require.Len(t, history.Edges, len(want))
		var cursors []string
		for i, e := range history.Edges {
			name := want[i]
			require.Equal(t, name, e.Node.ModelID)
			a := e.Node.Attempts
			require.Equal(t, attempts[name], a.TotalCount)
			require.Equal(t, attempts[name] > 2, a.PageInfo.HasNextPage)
			require.Len(t, a.Edges, min(2, attempts[name]))
			for j, attempt := range a.Edges {
				require.Equal(t, fmt.Sprintf("%s-%d", name, attempts[name]-j), attempt.Node.ModelID)
			}
			require.Len(t, e.Node.UsageLogs.Edges, 1)
			require.Equal(t, ids[name]*10, e.Node.UsageLogs.Edges[0].Node.TotalTokens)
			cursors = append(cursors, e.Cursor)
		}
		reads := drv.take()
		require.Len(t, reads, 5, "parent count/page, batched attempts/usage, grouped attempt count")
		for _, stmt := range reads {
			for _, payload := range []string{"request_headers", "request_body", "response_body", "response_chunks", "cost_items"} {
				require.NotContains(t, stmt.query, payload)
			}
		}
		return cursors
	}
	const byID = `orderBy:{field:CREATED_AT, direction:DESC}`
	first := page(byID+`, first:2`, []string{"D", "C"}, false, true)
	var legacy strings.Builder
	ent.Cursor{ID: ids["C"]}.MarshalGQL(&legacy) // Actual pre-change cursor, without a timestamp.
	require.Equal(t, fmt.Sprintf("%q", first[1]), legacy.String())
	older := page(byID+`, first:2, after:`+legacy.String(), []string{"B", "A"}, true, false)
	page(fmt.Sprintf("%s, last:2, before:%q", byID, older[0]), []string{"D", "C"}, false, true)
	page(`first:2`, []string{"A", "B"}, false, true) // default ascending IDs
	const byTime = `orderBy:{field:UPDATED_AT, direction:DESC}`
	timed := page(byTime+`, first:2`, []string{"A", "C"}, false, true)
	page(fmt.Sprintf("%s, first:2, after:%q", byTime, timed[1]), []string{"D", "B"}, true, false)
}
