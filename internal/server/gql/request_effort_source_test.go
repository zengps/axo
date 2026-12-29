package gql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/99designs/gqlgen/client"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/migrate"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
)

func TestRequestExecutionReasoningEffortSourceGraphQL(t *testing.T) {
	sqlDB, err := sql.Open("sqlite3", "file:reasoning_source_gql?mode=memory&_fk=0")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	var queries []string
	db := enttest.NewClient(t,
		enttest.WithOptions(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)), ent.Debug(),
			ent.Log(func(v ...any) { queries = append(queries, fmt.Sprint(v...)) })),
		enttest.WithMigrateOptions(migrate.WithForeignKeys(false)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(context.Background())
	req := db.Request.Create().SetModelID("list-fixture").SetRequestBody([]byte(`{"opaque":"fixture"}`)).
		SetStatus(request.StatusCompleted).SaveX(ctx)
	for _, source := range []*string{nil, lo.ToPtr("fixed"), lo.ToPtr("passthrough")} {
		db.RequestExecution.Create().SetRequestID(req.ID).SetModelID("gpt-5").
			SetRequestBody([]byte(`{"opaque":"fixture"}`)).SetReasoningEffort("high").
			SetNillableReasoningEffortSource(source).SetStatus(requestexecution.StatusCompleted).SaveX(ctx)
	}
	queries = nil

	handler := NewGraphqlHandlers(Dependencies{Ent: db})
	graphql := client.New(handler.Graphql, func(req *client.Request) {
		req.HTTP = req.HTTP.WithContext(authz.WithTestBypass(req.HTTP.Context()))
	})
	var result struct {
		Requests struct {
			Edges []struct {
				Node struct {
					Executions struct {
						Edges []struct {
							Node struct {
								ReasoningEffort       *string
								ReasoningEffortSource *string
							}
						}
					}
				}
			}
		}
	}
	const query = `{ requests(first: 1) { edges { node { executions(first: 10) {
	  edges { node { reasoningEffort reasoningEffortSource } }
	} } } } }`
	require.NoError(t, graphql.Post(query, &result))
	require.Len(t, result.Requests.Edges, 1)
	edges := result.Requests.Edges[0].Node.Executions.Edges
	require.Len(t, edges, 3)
	var actual []*string
	for _, edge := range edges {
		require.Equal(t, lo.ToPtr("high"), edge.Node.ReasoningEffort)
		actual = append(actual, edge.Node.ReasoningEffortSource)
	}
	require.ElementsMatch(t, []*string{nil, lo.ToPtr("fixed"), lo.ToPtr("passthrough")}, actual)

	var selected bool
	for _, query := range queries {
		if !strings.Contains(query, "SELECT") || !strings.Contains(query, "request_executions") {
			continue
		}
		selected = selected || strings.Contains(query, "reasoning_effort_source")
		for _, payload := range []string{"request_headers", "request_body", "response_body", "response_chunks"} {
			require.NotContains(t, query, payload)
		}
	}
	require.True(t, selected, "execution query should project the provenance column")
}
