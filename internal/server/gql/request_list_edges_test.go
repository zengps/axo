package gql

import (
	"context"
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
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/migrate"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
)

func TestRequestListEagerLabels(t *testing.T) {
	sqlDB, err := sql.Open("sqlite3", "file:request_list_labels?mode=memory&_fk=0")
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	var mu sync.Mutex
	var queries []string
	db := enttest.NewClient(t, enttest.WithOptions(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)), ent.Debug(), ent.Log(func(v ...any) {
		mu.Lock()
		defer mu.Unlock()
		queries = append(queries, fmt.Sprint(v...))
	})), enttest.WithMigrateOptions(migrate.WithForeignKeys(false)))
	t.Cleanup(func() { _ = db.Close() })
	setup := authz.WithTestBypass(t.Context()) // Fixtures only. All reads below use a user principal.
	project := db.Project.Create().SetName("request-list").SaveX(setup)
	other := db.Project.Create().SetName("other").SaveX(setup)
	addChannel := func(name string, deleted int) *ent.Channel {
		return db.Channel.Create().SetName(name).SetType(channel.TypeOpenai).SetStatus(channel.StatusEnabled).
			SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetBaseURL("https://example.invalid").
			SetSupportedModels([]string{"example"}).SetDefaultTestModel("example").SetDeletedAt(deleted).SaveX(setup)
	}
	ch, removed := addChannel("active", 0), addChannel("removed", 1)
	addKey := func(first string, deleted int) *ent.APIKey {
		u := db.User.Create().SetEmail(first + "@example.invalid").SetFirstName(first).SetLastName("Caller").
			SetPassword("fixture").SetDeletedAt(deleted).SaveX(setup)
		return db.APIKey.Create().SetProjectID(project.ID).SetUserID(u.ID).SetKey(first).SetName(first).SaveX(setup)
	}
	activeKey, removedKey := addKey("Alice", 0), addKey("Removed", 1)
	addRequest := func(pid, channelID, keyID int, model string) {
		r := db.Request.Create().SetProjectID(pid).SetChannelID(channelID).SetAPIKeyID(keyID).SetModelID(model).
			SetRequestBody([]byte(`{}`)).SetStatus(request.StatusCompleted).SaveX(setup)
		for range 2 {
			db.RequestExecution.Create().SetProjectID(pid).SetRequestID(r.ID).SetChannelID(channelID).SetModelID(model).
				SetRequestBody([]byte(`{}`)).SetStatus(requestexecution.StatusCompleted).SaveX(setup)
		}
	}
	addRequest(project.ID, ch.ID, activeKey.ID, "first")
	addRequest(project.ID, ch.ID, activeKey.ID, "retry")
	addRequest(project.ID, removed.ID, removedKey.ID, "removed")
	addRequest(other.ID, ch.ID, activeKey.ID, "other-project")

	viewer := &ent.User{ID: 99, Scopes: []string{"read_requests", "read_api_keys", "read_channels", "read_users"}}
	userContext := func(ctx context.Context, u *ent.User) context.Context {
		ctx = ent.NewContext(ctx, db)
		return contexts.WithProjectID(contexts.WithUser(authz.NewUserContext(ctx, u.ID), u), project.ID)
	}
	handler := NewGraphqlHandlers(Dependencies{Ent: db})
	as := func(u *ent.User) *client.Client {
		return client.New(handler.Graphql, func(req *client.Request) { req.HTTP = req.HTTP.WithContext(userContext(req.HTTP.Context(), u)) })
	}
	const selection = `{ requests(first: 20) { edges { node { modelID channel { id name } apiKey { user { email firstName lastName } }
		executions(first: 10, orderBy: {field: CREATED_AT, direction: DESC}) { edges { node { channel { id name } } } } } } } }`
	type label struct{ ID, Name, BaseURL, Email, FirstName, LastName string }
	type row struct {
		ModelID    string
		Channel    *label
		AltChannel *label
		APIKey     struct{ User, AltUser *label }
		Executions struct{ Edges []struct{ Node struct{ Channel, AltChannel *label } } }
	}
	type result struct{ Requests struct{ Edges []struct{ Node row } } }

	t.Run("batch reads and deleted history", func(t *testing.T) {
		queries = nil
		var data result
		require.NoError(t, as(viewer).Post(selection, &data))
		require.Len(t, data.Requests.Edges, 3)
		for _, edge := range data.Requests.Edges {
			n := edge.Node
			require.NotEqual(t, "other-project", n.ModelID)
			require.Len(t, n.Executions.Edges, 2)
			if n.ModelID == "removed" {
				require.Nil(t, n.Channel)
				require.Nil(t, n.APIKey.User)
			} else {
				require.NotNil(t, n.Channel)
				require.Equal(t, "active", n.Channel.Name)
				require.Equal(t, &label{Email: "Alice@example.invalid", FirstName: "Alice", LastName: "Caller"}, n.APIKey.User)
			}
			for _, attempt := range n.Executions.Edges {
				require.Equal(t, n.Channel, attempt.Node.Channel)
			}
		}
		counts := map[string]int{}
		for _, q := range queries {
			q = strings.ToLower(strings.NewReplacer("`", "", `"`, "").Replace(q))
			for _, table := range []string{"channels", "users"} {
				if strings.Contains(q, "select ") && strings.Contains(q, " from "+table+" ") {
					counts[table]++
					require.NotContains(t, q, "credentials")
					require.NotContains(t, q, "password")
				}
			}
		}
		require.Equal(t, map[string]int{"channels": 2, "users": 1}, counts)
	})

	t.Run("different aliases keep their complete selection", func(t *testing.T) {
		aliased := strings.ReplaceAll(selection, "channel { id name }", "channel { id name } altChannel: channel { baseURL }")
		aliased = strings.ReplaceAll(aliased, "user { email firstName lastName }", "user { email firstName } altUser: user { lastName }")
		var data result
		require.NoError(t, as(viewer).Post(aliased, &data))
		require.Len(t, data.Requests.Edges, 3)
		for _, edge := range data.Requests.Edges {
			n := edge.Node
			if n.ModelID == "removed" {
				require.Nil(t, n.AltChannel)
				require.Nil(t, n.APIKey.AltUser)
				continue
			}
			require.NotNil(t, n.Channel)
			require.Equal(t, "active", n.Channel.Name)
			require.Equal(t, &label{BaseURL: "https://example.invalid"}, n.AltChannel)
			require.Equal(t, &label{Email: "Alice@example.invalid", FirstName: "Alice"}, n.APIKey.User)
			require.Equal(t, &label{LastName: "Caller"}, n.APIKey.AltUser)
			for _, attempt := range n.Executions.Edges {
				require.Equal(t, n.Channel, attempt.Node.Channel)
				require.Equal(t, n.AltChannel, attempt.Node.AltChannel)
			}
		}
	})

	t.Run("no eager or fallback authorization bypass", func(t *testing.T) {
		limited := &ent.User{ID: 100, Scopes: []string{"read_requests", "read_api_keys"}}
		// Explicitly selecting a forbidden relation still fails the Ent eager query.
		for _, fields := range []string{"channel { name }", "executions(first: 10) { edges { node { channel { name } } } }", "apiKey { user { email } }"} {
			var data result
			require.ErrorContains(t, as(limited).Post(`{ requests(first: 20) { edges { node { `+fields+` } } } }`, &data), "permission denied")
		}
		// Other call sites, including objects supplied by a privileged resolver,
		// must not trust the presence of an edge. Preserve the nullable fallback.
		r := &Resolver{client: db}
		ctx := userContext(t.Context(), limited)
		c, err := r.Request().Channel(ctx, &ent.Request{ChannelID: ch.ID, Edges: ent.RequestEdges{Channel: ch}})
		require.NoError(t, err)
		require.Nil(t, c)
		c, err = r.RequestExecution().Channel(ctx, &ent.RequestExecution{ChannelID: ch.ID, Edges: ent.RequestExecutionEdges{Channel: ch}})
		require.NoError(t, err)
		require.Nil(t, c)
		u, err := r.APIKey().User(ctx, &ent.APIKey{UserID: activeKey.UserID, Edges: ent.APIKeyEdges{User: &ent.User{ID: activeKey.UserID}}})
		require.NoError(t, err)
		require.Nil(t, u)
	})

	t.Run("50-row owner GetRequests selection", func(t *testing.T) {
		for i := range 47 {
			addRequest(project.ID, ch.ID, activeKey.ID, fmt.Sprintf("fixture-%d", i))
		}
		// The request table when caller and channel labels are visible. In
		// particular, including email used to cause an extra full User per row.
		query := fmt.Sprintf(`query GetRequests { requests(first:50, orderBy:{field:CREATED_AT, direction:DESC}, where:{projectID:"gid://axonhub/Project/%d"}) {
			edges { node { id createdAt updatedAt apiKey { id name recipientLabel user { email firstName lastName } } channel { id name }
				source modelID format reasoningEffort stream status clientIP metricsLatencyMs metricsFirstTokenLatencyMs metricsReasoningDurationMs
				executions(first:10, orderBy:{field:CREATED_AT, direction:DESC}) {
					edges { node { id createdAt modelID format status reasoningEffort reasoningEffortSource passThroughApplied channel { id name } } cursor }
					pageInfo { hasNextPage hasPreviousPage startCursor endCursor } totalCount }
				usageLogs(first:1) { edges { node { id promptTokens completionTokens completionReasoningTokens totalTokens promptCachedTokens promptWriteCachedTokens totalCost } } }
			} cursor } pageInfo { hasNextPage hasPreviousPage startCursor endCursor } totalCount } }`, project.ID)
		queries = nil
		var data struct {
			Requests struct {
				TotalCount int
				PageInfo   map[string]any
				Edges      []struct {
					Node   map[string]any
					Cursor string
				}
			}
		}
		require.NoError(t, as(&ent.User{ID: 99, IsOwner: true}).Post(query, &data))
		require.Equal(t, 50, data.Requests.TotalCount)
		require.Len(t, data.Requests.Edges, 50)
		for _, edge := range data.Requests.Edges {
			caller := edge.Node["apiKey"].(map[string]any)["user"]
			if edge.Node["modelID"] == "removed" {
				require.Nil(t, caller)
			} else {
				require.Equal(t, map[string]any{"email": "Alice@example.invalid", "firstName": "Alice", "lastName": "Caller"}, caller)
			}
		}
		var userReads int
		for _, stmt := range queries {
			if strings.Contains(stmt, "FROM `users`") {
				userReads++
			}
		}
		require.Equal(t, 1, userReads, "honour the same authorized eager lookup for all 50 rows")
		for _, stmt := range queries {
			for _, unused := range []string{"request_headers", "request_body", "response_body", "response_chunks", "credentials", "password"} {
				require.NotContains(t, stmt, unused)
			}
		}
	})
}
