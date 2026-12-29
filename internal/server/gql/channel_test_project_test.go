package gql

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/99designs/gqlgen/client"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestChannelTestContextResolvesLoggingProject(t *testing.T) {
	tests := []struct {
		name     string
		projects []string
		selected string
		want     string
		wantErr  bool
		archived bool
		denied   bool
	}{
		{name: "explicit selection wins", projects: []string{"Default", "Selected"}, selected: "Selected", want: "Selected"},
		{name: "named default is not the first project", projects: []string{"Other", "Default"}, want: "Default"},
		{name: "single project without default name", projects: []string{"Only"}, want: "Only"},
		{name: "ambiguous project requires header", projects: []string{"One", "Two"}, wantErr: true},
		{name: "no initialized project", wantErr: true},
		{name: "invalid selected project never falls back", projects: []string{"Default"}, selected: "Missing", wantErr: true},
		{name: "archived project rejected", projects: []string{"Default"}, selected: "Default", archived: true, wantErr: true},
		{name: "project access is enforced", projects: []string{"Default"}, selected: "Default", denied: true, wantErr: true},
		{name: "fallback preserves project access", projects: []string{"Default"}, denied: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
			defer db.Close()
			setupCtx := authz.WithTestBypass(context.Background())
			ids := make(map[string]int, len(tt.projects))
			for _, name := range tt.projects {
				create := db.Project.Create().SetName(name)
				if tt.archived {
					create.SetStatus(project.StatusArchived)
				}
				entity, err := create.Save(setupCtx)
				require.NoError(t, err)
				ids[name] = entity.ID
			}

			user := &ent.User{ID: 1, IsOwner: !tt.denied}
			ctx := contexts.WithUser(authz.NewUserContext(context.Background(), user.ID), user)
			if tt.selected != "" {
				id, exists := ids[tt.selected]
				if !exists {
					id = 999
				}
				ctx = contexts.WithProjectID(ctx, id)
			}
			resolved, err := channelTestContext(ctx, db)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			id, ok := contexts.GetProjectID(resolved)
			require.True(t, ok)
			require.Equal(t, ids[tt.want], id)
			require.Equal(t, request.SourceTest, contexts.GetSourceOrDefault(resolved, request.SourceAPI))
		})
	}
}

func TestTestChannelPersistsProjectRequestsAndExecutions(t *testing.T) {
	for _, withHeader := range []bool{true, false} {
		for _, success := range []bool{true, false} {
			t.Run(fmt.Sprintf("project_header=%t/success=%t", withHeader, success), func(t *testing.T) {
				var calls atomic.Int32
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if !success {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = w.Write([]byte(`{"error":{"message":"channel test upstream unavailable","type":"server_error"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"id":"local-channel-test","object":"chat.completion","model":"fixture","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))
				}))
				defer upstream.Close()

				db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
				defer db.Close()
				setupCtx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
				defaultProject, err := db.Project.Create().SetName("Default").Save(setupCtx)
				require.NoError(t, err)
				selectedProject, err := db.Project.Create().SetName("Selected").Save(setupCtx)
				require.NoError(t, err)
				ch, err := db.Channel.Create().SetType(channel.TypeOpenai).SetName("Local channel test").
					SetBaseURL(upstream.URL).SetCredentials(objects.ChannelCredentials{APIKey: "fixture-key"}).
					SetSupportedModels([]string{"fixture", "selected"}).SetDefaultTestModel("fixture").Save(setupCtx)
				require.NoError(t, err)

				graphqlClient := newChannelTestGraphQL(t, db, setupCtx)

				loggingProject := defaultProject
				if withHeader {
					loggingProject = selectedProject
				}
				input := map[string]any{"channelID": fmt.Sprintf("gid://axonhub/Channel/%d", ch.ID)}
				wantModel := "fixture"
				if withHeader {
					wantModel = "selected"
					input["modelID"] = wantModel
				}
				var result struct {
					TestChannel struct {
						Success bool
						Message *string
						Error   *string
					}
				}
				err = graphqlClient.Post(`mutation TestChannel($input: TestChannelInput!) {
					testChannel(input: $input) { success message error }
				}`, &result, client.Var("input", input), func(req *client.Request) {
					if withHeader {
						req.HTTP.Header.Set("X-Project-ID", fmt.Sprintf("gid://axonhub/Project/%d", selectedProject.ID))
					}
				})
				require.NoError(t, err)
				require.Equal(t, success, result.TestChannel.Success)
				require.EqualValues(t, 1, calls.Load(), "logging must not send another upstream request")

				persisted, err := db.Request.Query().Only(setupCtx)
				require.NoError(t, err)
				require.Equal(t, loggingProject.ID, persisted.ProjectID)
				require.Equal(t, request.SourceTest, persisted.Source)
				require.Equal(t, ch.ID, persisted.ChannelID)
				execution, err := db.RequestExecution.Query().Only(setupCtx)
				require.NoError(t, err)
				require.Equal(t, persisted.ID, execution.RequestID)
				require.Equal(t, loggingProject.ID, execution.ProjectID)
				require.Equal(t, ch.ID, execution.ChannelID)
				require.Equal(t, wantModel, execution.ModelID)
				if success {
					require.Equal(t, request.StatusCompleted, persisted.Status)
					require.Equal(t, requestexecution.StatusCompleted, execution.Status)
					require.NotNil(t, result.TestChannel.Message)
					require.Equal(t, "ok", *result.TestChannel.Message)
					require.Nil(t, result.TestChannel.Error)
				} else {
					require.Equal(t, request.StatusFailed, persisted.Status)
					require.Equal(t, requestexecution.StatusFailed, execution.Status)
					require.NotNil(t, execution.ResponseStatusCode)
					require.Equal(t, http.StatusBadGateway, *execution.ResponseStatusCode)
					require.Contains(t, execution.ErrorMessage, "channel test upstream unavailable")
					require.NotNil(t, result.TestChannel.Error)
					require.Contains(t, *result.TestChannel.Error, "channel test upstream unavailable")
				}

				var logs struct {
					Requests struct {
						TotalCount int
						Edges      []struct {
							Node struct {
								Source     string
								ProjectID  string
								Status     string
								Executions struct {
									TotalCount int
								}
							}
						}
					}
				}
				projectGUID := fmt.Sprintf("gid://axonhub/Project/%d", loggingProject.ID)
				err = graphqlClient.Post(`query TestRequestLogs($where: RequestWhereInput!) {
					requests(first: 20, where: $where) {
						totalCount edges { node { source projectID status executions(first: 10) { totalCount } } }
					}
				}`, &logs, client.Var("where", map[string]any{"projectID": projectGUID, "sourceIn": []string{"test"}}),
					func(req *client.Request) { req.HTTP.Header.Set("X-Project-ID", projectGUID) })
				require.NoError(t, err)
				require.Equal(t, 1, logs.Requests.TotalCount)
				require.Len(t, logs.Requests.Edges, 1)
				node := logs.Requests.Edges[0].Node
				require.Equal(t, "test", node.Source)
				require.Equal(t, projectGUID, node.ProjectID)
				require.Equal(t, string(persisted.Status), node.Status)
				require.Equal(t, 1, node.Executions.TotalCount)
				require.EqualValues(t, 1, calls.Load())
			})
		}
	}
}

func newChannelTestGraphQL(t *testing.T, db *ent.Client, setupCtx context.Context) *client.Client {
	t.Helper()
	cache := xcache.Config{Mode: xcache.ModeMemory}
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: db, CacheConfig: cache})
	require.NoError(t, system.SetRetryPolicy(setupCtx, &biz.RetryPolicy{
		Enabled: true, MaxChannelRetries: 3, MaxSingleChannelRetries: 2, EmptyResponseDetection: true,
	}))
	channels := biz.NewChannelServiceForTest(db)
	t.Cleanup(channels.Stop)
	storage := biz.NewDataStorageService(biz.DataStorageServiceParams{Client: db, SystemService: system, CacheConfig: cache})
	usage := biz.NewUsageLogService(db, system, channels)
	requests := biz.NewRequestService(db, cache, system, usage, storage, biz.NewLiveStreamRegistry())
	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: db})
	t.Cleanup(protection.Stop)
	handler := NewGraphqlHandlers(Dependencies{
		Ent: db, SystemService: system, ChannelService: channels, RequestService: requests,
		DataStorageService: storage, UsageLogService: usage, PromptProtectionRuleService: protection, HttpClient: httpclient.NewHttpClient(),
	})
	router := gin.New()
	router.Use(middleware.WithEntClient(db), func(c *gin.Context) {
		owner := &ent.User{ID: 1, IsOwner: true}
		ctx := contexts.WithUser(authz.NewUserContext(c.Request.Context(), owner.ID), owner)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}, middleware.WithProjectID())
	router.POST("/", gin.WrapH(handler.Graphql))
	return client.New(router)
}

func TestPanelSingleDispatchKeyMutations(t *testing.T) {
	const badKey, goodKey = "local-fixture-key-A", "local-fixture-key-B"
	var bad, good atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer " + badKey:
			bad.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, `{"error":{"message":"fixture gateway unavailable","type":"server_error"}}`)
		case "Bearer " + goodKey:
			good.Add(1)
			fmt.Fprint(w, `{"id":"chat_local","model":"fixture","choices":[{"message":{"role":"assistant","content":"local answer"},"finish_reason":"stop"}]}`)
		default:
			t.Error("unexpected outgoing credential")
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(server.Close)
	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { db.Close() })
	seed := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	db.Project.Create().SetName("Default").SaveX(seed)
	row := db.Channel.Create().SetType(channel.TypeOpenai).SetName("Local key test").SetBaseURL(server.URL).
		SetCredentials(objects.ChannelCredentials{APIKey: badKey, APIKeys: []string{badKey, goodKey}}).
		SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").SaveX(seed)
	cli := newChannelTestGraphQL(t, db, seed)
	id := client.Var("id", fmt.Sprintf("gid://axonhub/Channel/%d", row.ID))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	bound := func(req *client.Request) { req.HTTP = req.HTTP.WithContext(ctx) }
	var one struct{ TestChannelAPIKey TestAPIKeyResult }
	require.NoError(t, cli.Post(`mutation TestChannelAPIKey($id: ID!, $key: String!) {
		testChannelAPIKey(channelID: $id, key: $key, modelID: "fixture") { success error }
	}`, &one, id, client.Var("key", badKey), bound))
	require.False(t, one.TestChannelAPIKey.Success)
	require.NotNil(t, one.TestChannelAPIKey.Error)
	require.Contains(t, *one.TestChannelAPIKey.Error, "fixture gateway unavailable")
	require.EqualValues(t, 1, bad.Load())
	require.Zero(t, good.Load())

	// The legacy credential and first list entry overlap. Count actual keys.
	var all struct{ TestChannelAPIKeys TestChannelAPIKeysPayload }
	require.NoError(t, cli.Post(`mutation TestChannelAPIKeys($id: ID!) {
		testChannelAPIKeys(channelID: $id) { total successCount failedCount results { success error } }
	}`, &all, id, bound))
	batch := all.TestChannelAPIKeys
	require.Equal(t, 2, batch.Total)
	require.Equal(t, 1, batch.SuccessCount)
	require.Equal(t, 1, batch.FailedCount)
	require.Len(t, batch.Results, 2)
	require.False(t, batch.Results[0].Success)
	require.True(t, batch.Results[1].Success)
	require.EqualValues(t, 2, bad.Load(), "one failed call per explicit test")
	require.EqualValues(t, 1, good.Load())
	parents := db.Request.Query().Where(request.SourceEQ(request.SourceTest)).AllX(seed)
	require.Len(t, parents, 3)
	for _, parent := range parents {
		exec := db.RequestExecution.Query().Where(requestexecution.RequestIDEQ(parent.ID)).OnlyX(seed)
		require.Equal(t, string(parent.Status), string(exec.Status))
	}
}
