package gql

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/99designs/gqlgen/client"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/migrate"
	"github.com/looplj/axonhub/internal/ent/request"
)

func TestSavedRequestUserAgent(t *testing.T) {
	full := "cli/1.0 " + strings.Repeat("client-detail/", 40)
	for _, tc := range []struct{ name, headers, want string }{
		{"mixed case scalar", `{"uSeR-AgEnT":"` + full + `","X-Secret":"not the UA"}`, full},
		{"header array", `{"user-agent":["  ","desktop/2.4","ignored second agent"]}`, "desktop/2.4"},
		{"missing", `{}`, ""},
		{"nil", "", ""},
		{"blank", `{"User-Agent":" \t"}`, ""},
		{"empty array", `{"User-Agent":[]}`, ""},
		{"wrong type", `{"User-Agent":{"token":"private"}}`, ""},
		{"unrelated header", `{"X-User-Agent":"private","Cookie":"private"}`, ""},
		{"invalid JSON", `{`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := savedRequestUserAgent([]byte(tc.headers))
			if tc.want == "" {
				require.Nil(t, got)
			} else {
				require.Equal(t, &tc.want, got)
			}
		})
	}
}

func TestRequestUserAgentProjectScopedProjection(t *testing.T) {
	sqlDB, err := sql.Open("sqlite3", "file:request_user_agent?mode=memory&_fk=0")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	var mu sync.Mutex
	var rowSelects []string
	db := enttest.NewClient(t, enttest.WithOptions(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)), ent.Debug(), ent.Log(func(v ...any) {
		q := strings.ToLower(strings.NewReplacer("`", "", `"`, "").Replace(fmt.Sprint(v...)))
		if strings.Contains(q, "select ") && strings.Contains(q, " from requests ") && !strings.Contains(q, "count(") {
			mu.Lock()
			rowSelects = append(rowSelects, q)
			mu.Unlock()
		}
	})), enttest.WithMigrateOptions(migrate.WithForeignKeys(false)))
	t.Cleanup(func() { _ = db.Close() })

	setup := authz.WithTestBypass(t.Context()) // Seed only. All GraphQL reads below use a normal viewer.
	here := db.Project.Create().SetName("UA project").SaveX(setup)
	other := db.Project.Create().SetName("other project").SaveX(setup)
	for _, fixture := range []struct {
		project int
		model   string
		headers string
	}{
		{here.ID, "one", `{"uSeR-AgEnT":["inbound/1"],"X-Custom-Secret":"private-header"}`},
		{here.ID, "two", `{"Authorization":"private-token"}`},
		{other.ID, "outside", `{"User-Agent":"private-other-project"}`},
	} {
		db.Request.Create().SetProjectID(fixture.project).SetModelID(fixture.model).SetStatus(request.StatusCompleted).
			SetRequestHeaders([]byte(fixture.headers)).SetRequestBody([]byte(`{"User-Agent":"private-body"}`)).SaveX(setup)
	}
	viewer := &ent.User{ID: 99, Scopes: []string{"read_requests"}}
	gqlClient := client.New(NewGraphqlHandlers(Dependencies{Ent: db}).Graphql, func(req *client.Request) {
		ctx := ent.NewContext(req.HTTP.Context(), db)
		ctx = contexts.WithProjectID(contexts.WithUser(authz.NewUserContext(ctx, viewer.ID), viewer), here.ID)
		req.HTTP = req.HTTP.WithContext(ctx)
	})
	const query = `query($show: Boolean!) { requests(first: 10) { edges { node { modelID recorded: userAgent @include(if: $show) } } } }`
	for _, show := range []bool{false, true, false} {
		mu.Lock()
		rowSelects = nil
		mu.Unlock()
		var result struct{ Requests struct{ Edges []struct{ Node map[string]any } } }
		require.NoError(t, gqlClient.Post(query, &result, client.Var("show", show)))
		one, two := map[string]any{"modelID": "one"}, map[string]any{"modelID": "two"}
		if show {
			one["recorded"], two["recorded"] = "inbound/1", nil
		}
		var nodes []map[string]any
		for _, edge := range result.Requests.Edges {
			nodes = append(nodes, edge.Node)
		}
		require.ElementsMatch(t, []map[string]any{one, two}, nodes) // Exact response keys and values; no foreign row or header map.
		mu.Lock()
		reads := append([]string(nil), rowSelects...)
		mu.Unlock()
		require.Len(t, reads, 1, "UA should ride the existing page query, not trigger row-by-row reads")
		require.Equal(t, show, strings.Contains(reads[0], "request_headers"))
		for _, heavy := range []string{"request_body", "response_body", "response_chunks"} {
			require.NotContains(t, reads[0], heavy)
		}
	}
}
