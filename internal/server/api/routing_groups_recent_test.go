package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	entgo "entgo.io/ent"
	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/migrate"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
)

func routingRecentRouter(client *ent.Client, projectID int, owner *ent.User) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		ctx := contexts.WithUser(c.Request.Context(), owner)
		if projectID != 0 {
			ctx = contexts.WithProjectID(ctx, projectID)
		}
		c.Request = c.Request.WithContext(ctx)
	})
	live := &orchestrator.ChatCompletionOrchestrator{}
	handler := &ChatCompletionHandlers{ChatCompletionOrchestrator: live}
	RegisterRoutingGroups(router.Group("/admin"), RoutingGroupsParams{
		Client:    client,
		OpenAI:    &OpenAIHandlers{ChatCompletionHandlers: handler},
		Anthropic: &AnthropicHandlers{ChatCompletionHandlers: handler},
	})
	return router
}

func TestRoutingRecentProjectIsolationMetadataAndRetryOrder(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:routing_recent?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	project := client.Project.Create().SetName("selected-project").SaveX(ctx)
	foreign := client.Project.Create().SetName("foreign-project").SaveX(ctx)
	key := client.APIKey.Create().SetProjectID(project.ID).SetName("Client real name").SetKey("private-api-key").SaveX(ctx)
	foreignKey := client.APIKey.Create().SetProjectID(foreign.ID).SetName("foreign-key-name").SetKey("foreign-api-key").SaveX(ctx)
	thread := client.Thread.Create().SetProjectID(project.ID).SetThreadID("public-thread").SaveX(ctx)
	trace := client.Trace.Create().SetProjectID(project.ID).SetTraceID("public-trace").SetThreadID(thread.ID).SaveX(ctx)
	foreignThread := client.Thread.Create().SetProjectID(foreign.ID).SetThreadID("foreign-public-thread").SaveX(ctx)
	foreignTrace := client.Trace.Create().SetProjectID(foreign.ID).SetTraceID("foreign-public-trace").SetThreadID(foreignThread.ID).SaveX(ctx)
	crossThreadTrace := client.Trace.Create().SetProjectID(project.ID).SetTraceID("local-trace-foreign-thread").SetThreadID(foreignThread.ID).SaveX(ctx)
	newChannel := func(name string) *ent.Channel {
		return client.Channel.Create().SetName(name).SetType(channel.TypeOpenai).
			SetBaseURL("https://private-upstream.invalid/v1").SetCredentials(objects.ChannelCredentials{APIKey: "private-channel-key"}).
			SetSupportedModels([]string{"upstream"}).SetDefaultTestModel("upstream").SaveX(ctx)
	}
	firstChannel, lastChannel := newChannel("First real channel"), newChannel("Retry real channel")
	baseTime := time.Date(2026, time.November, 12, 1, 0, 0, 0, time.UTC)
	newRequest := func(projectID, keyID, traceID int, source request.Source, model string, created time.Time) *ent.Request {
		builder := client.Request.Create().SetProjectID(projectID).SetAPIKeyID(keyID).
			SetSource(source).SetModelID(model).SetFormat(string(llm.APIFormatAnthropicMessage)).
			SetStatus(request.StatusCompleted).SetStream(true).SetCreatedAt(created).
			SetRequestBody([]byte(`{"prompt":"private-request-body"}`)).
			SetRequestHeaders([]byte(`{"Authorization":"private-request-header"}`)).
			SetResponseBody([]byte(`{"text":"private-response-body"}`)).
			SetResponseChunks([]objects.JSONRawMessage{[]byte(`{"text":"private-response-chunk"}`)}).
			SetClientIP("private-client-ip").SetExternalID("private-request-external-id")
		if traceID > 0 {
			builder.SetTraceID(traceID)
		}
		return builder.SaveX(ctx)
	}
	selected := make([]*ent.Request, 0, 14)
	for i := range 14 {
		// Newer IDs intentionally have older timestamps: selection must use ID.
		traceID := trace.ID
		if i == 12 {
			traceID = 0
		}
		selected = append(selected, newRequest(project.ID, key.ID, traceID, request.SourceAPI, "any", baseTime.Add(-time.Duration(i)*time.Minute)))
	}
	latest := selected[len(selected)-1]
	newRequest(foreign.ID, foreignKey.ID, foreignTrace.ID, request.SourceAPI, "any", baseTime.Add(time.Hour))
	newRequest(project.ID, key.ID, trace.ID, request.SourceTest, "any", baseTime.Add(time.Hour))
	newRequest(project.ID, key.ID, trace.ID, request.SourcePlayground, "any", baseTime.Add(time.Hour))
	newRequest(project.ID, key.ID, trace.ID, request.SourceAPI, "other-model", baseTime.Add(time.Hour))
	// Corrupt cross-project edges must not expose the foreign names or scopes.
	newRequest(project.ID, foreignKey.ID, foreignTrace.ID, request.SourceAPI, "cross-scope", baseTime)
	newRequest(project.ID, key.ID, crossThreadTrace.ID, request.SourceAPI, "cross-thread", baseTime)
	newExecution := func(projectID int, ch *ent.Channel, status requestexecution.Status, model string, created time.Time) *ent.RequestExecution {
		return client.RequestExecution.Create().SetProjectID(projectID).SetRequestID(latest.ID).SetChannelID(ch.ID).
			SetModelID(model).SetStatus(status).SetCreatedAt(created).
			SetRequestBody([]byte(`{"prompt":"private-execution-body"}`)).
			SetRequestHeaders([]byte(`{"Authorization":"private-execution-header"}`)).
			SetResponseBody([]byte(`{"text":"private-execution-response"}`)).
			SetResponseChunks([]objects.JSONRawMessage{[]byte(`{"text":"private-execution-chunk"}`)}).
			SetErrorMessage("private-upstream-error").SetRequestURL("https://private-execution-url.invalid").
			SetExternalID("private-execution-external-id").SaveX(ctx)
	}
	first := newExecution(project.ID, firstChannel, requestexecution.StatusFailed, "upstream-first", baseTime.Add(time.Minute))
	retry := newExecution(project.ID, firstChannel, requestexecution.StatusFailed, "upstream-first-retry", baseTime)
	last := newExecution(project.ID, lastChannel, requestexecution.StatusCompleted, "upstream-last", baseTime.Add(-time.Minute))
	newExecution(foreign.ID, lastChannel, requestexecution.StatusFailed, "foreign-execution-model", baseTime)

	requestQueries := 0
	client.Request.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			requestQueries++
			queryContext := entgo.QueryFromContext(ctx)
			require.NotNil(t, queryContext)
			require.NotNil(t, queryContext.Limit)
			require.Equal(t, 12, *queryContext.Limit)
			require.ElementsMatch(t, []string{request.FieldID, request.FieldCreatedAt, request.FieldStatus, request.FieldAPIKeyID, request.FieldFormat, request.FieldStream, request.FieldTraceID}, queryContext.Fields)
			value, err := next.Query(ctx, query)
			if err != nil {
				return value, err
			}
			for _, row := range value.([]*ent.Request) {
				require.Empty(t, row.RequestBody)
				require.Empty(t, row.RequestHeaders)
				require.Empty(t, row.ResponseBody)
				require.Empty(t, row.ResponseChunks)
				require.Empty(t, row.ClientIP)
				require.Empty(t, row.ExternalID)
				if key := row.Edges.APIKey; key != nil {
					require.Empty(t, key.Key)
				}
				for _, execution := range row.Edges.Executions {
					require.Empty(t, execution.RequestBody)
					require.Empty(t, execution.RequestHeaders)
					require.Empty(t, execution.ResponseBody)
					require.Empty(t, execution.ResponseChunks)
					require.Empty(t, execution.RequestURL)
					require.Empty(t, execution.ErrorMessage)
					require.Empty(t, execution.ExternalID)
					if channel := execution.Edges.Channel; channel != nil {
						require.Empty(t, channel.Credentials)
						require.Empty(t, channel.BaseURL)
					}
				}
			}
			return value, nil
		})
	}))
	owner := &ent.User{IsOwner: true, Status: user.StatusActivated}
	router := routingRecentRouter(client, project.ID, owner)
	get := func(model string) []routingRecentRequest {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/axo/groups/recent?inbound_model="+model, nil))
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		for _, secret := range []string{"private-", "foreign-key-name", "foreign-public-", "foreign-execution-model", "request_body", "request_headers", "credentials", "response_body", "error_message", "request_url"} {
			require.NotContains(t, response.Body.String(), secret)
		}
		var payload struct {
			Requests []routingRecentRequest `json:"requests"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
		require.NotNil(t, payload.Requests)
		return payload.Requests
	}
	rows := get("any")
	require.Len(t, rows, 12)
	for i, row := range rows {
		require.Equal(t, selected[13-i].ID, row.RequestID)
		require.True(t, selected[13-i].CreatedAt.Equal(row.CreatedAt))
		require.Equal(t, key.ID, row.APIKeyID)
		require.Equal(t, key.Name, row.APIKeyName)
		require.Equal(t, "anthropic_messages", row.APIPath)
		require.True(t, row.Stream)
		require.Equal(t, "completed", row.Status)
		if i > 0 {
			require.NotNil(t, row.Executions)
			require.Empty(t, row.Executions)
		}
	}
	require.Equal(t, "public-trace", *rows[0].TraceID)
	require.Equal(t, "public-thread", *rows[0].ThreadID)
	require.Nil(t, rows[1].TraceID)
	require.Nil(t, rows[1].ThreadID)
	require.Equal(t, []routingRecentExecution{
		{ExecutionID: first.ID, ChannelID: firstChannel.ID, ChannelName: firstChannel.Name, Model: "upstream-first", Status: "failed"},
		{ExecutionID: retry.ID, ChannelID: firstChannel.ID, ChannelName: firstChannel.Name, Model: "upstream-first-retry", Status: "failed"},
		{ExecutionID: last.ID, ChannelID: lastChannel.ID, ChannelName: lastChannel.Name, Model: "upstream-last", Status: "completed"},
	}, rows[0].Executions)
	crossScope := get("cross-scope")
	require.Len(t, crossScope, 1)
	require.Empty(t, crossScope[0].APIKeyName)
	require.Nil(t, crossScope[0].TraceID)
	require.Nil(t, crossScope[0].ThreadID)
	crossThread := get("cross-thread")
	require.Len(t, crossThread, 1)
	require.Equal(t, "local-trace-foreign-thread", *crossThread[0].TraceID)
	require.Nil(t, crossThread[0].ThreadID)
	require.Empty(t, get("no-history"))
	require.Equal(t, 4, requestQueries)
}

func TestRoutingRecentRequiresOwnerProjectAndModel(t *testing.T) {
	owner := &ent.User{IsOwner: true, Status: user.StatusActivated}
	for _, test := range []struct {
		name      string
		owner     *ent.User
		projectID int
		query     string
		status    int
	}{
		{"anonymous", nil, 1, "?inbound_model=any", http.StatusUnauthorized},
		{"member", &ent.User{Status: user.StatusActivated}, 1, "?inbound_model=any", http.StatusForbidden},
		{"deleted-owner", &ent.User{IsOwner: true, Status: user.StatusActivated, DeletedAt: 1}, 1, "?inbound_model=any", http.StatusForbidden},
		{"inactive-owner", &ent.User{IsOwner: true}, 1, "?inbound_model=any", http.StatusForbidden},
		{"no-project", owner, 0, "?inbound_model=any", http.StatusBadRequest},
		{"invalid-project", owner, -1, "?inbound_model=any", http.StatusBadRequest},
		{"no-model", owner, 1, "", http.StatusBadRequest},
		{"blank-model", owner, 1, "?inbound_model=%20", http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			routingRecentRouter(nil, test.projectID, test.owner).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/axo/groups/recent"+test.query, nil))
			require.Equal(t, test.status, response.Code, response.Body.String())
		})
	}
}

func TestRoutingRecentCanonicalRegistryPath(t *testing.T) {
	live := &orchestrator.ChatCompletionOrchestrator{}
	handler := &ChatCompletionHandlers{ChatCompletionOrchestrator: live}
	api := newRoutingGroupsAPI(RoutingGroupsParams{
		Anthropic: &AnthropicHandlers{ChatCompletionHandlers: handler},
		Gemini:    &GeminiHandlers{ChatCompletionHandlers: handler},
		Jina:      &JinaHandlers{RerankHandlers: handler},
	})
	for _, test := range []struct {
		format llm.APIFormat
		want   string
	}{
		{llm.APIFormatAnthropicMessage, "anthropic_messages"},
		{llm.APIFormatGeminiContents, "gemini_models_v1beta"},
		{llm.APIFormatJinaRerank, "jina_rerank"},
		{llm.APIFormatOpenAIChatCompletion, ""},
	} {
		t.Run(fmt.Sprint(test.format), func(t *testing.T) {
			require.Equal(t, test.want, api.canonicalRoutingPath(string(test.format)))
		})
	}
	api.paths["short_native"] = routingPathRuntime{Path: orchestrator.RoutingAPIPath{ID: "short_native", Path: "/x"}, APIFormat: llm.APIFormatAnthropicMessage}
	require.Equal(t, "anthropic_messages", api.canonicalRoutingPath(string(llm.APIFormatAnthropicMessage)))
}

func TestRoutingRecentEmptyEdgesJSON(t *testing.T) {
	api := &routingGroupsAPI{}
	rows := []*ent.Request{{ID: 7, Status: request.StatusCompleted, CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}
	wire, err := json.Marshal(api.recentRequestViews(rows))
	require.NoError(t, err)
	require.JSONEq(t, `[{
		"request_id":7, "created_at":"2026-01-02T03:04:05Z", "status":"completed",
		"api_key_id":0, "api_key_name":"", "api_path":"", "stream":false,
		"trace_id":null, "thread_id":null, "executions":[]
	}]`, string(wire))
}

type routingRecentRecorder struct {
	dialect.Driver
	query string
	args  []any
}

func (d *routingRecentRecorder) Query(ctx context.Context, query string, args, v any) error {
	if strings.HasPrefix(query, "SELECT ") && strings.Contains(query, "`requests`.`created_at`") {
		d.query = query
		d.args = args.([]any)
	}
	return d.Driver.Query(ctx, query, args, v)
}

func TestRoutingRecentSparseAndHotHistory(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	drv := &routingRecentRecorder{Driver: entsql.OpenDB("sqlite3", db)}
	client := enttest.NewClient(t, enttest.WithOptions(ent.Driver(drv)), enttest.WithMigrateOptions(migrate.WithForeignKeys(false)))
	t.Cleanup(func() { _ = client.Close() })
	ctx := contexts.WithUser(ent.NewContext(t.Context(), client), &ent.User{ID: 42, IsOwner: true, Status: user.StatusActivated})
	// Four interleaved projects, old sparse matches, newer non-API distractors,
	// all request states and timestamps deliberately opposing the ID order.
	_, err = db.ExecContext(ctx, `WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n < 4096)
		INSERT INTO requests(id, project_id, model_id, source, status, created_at, request_body)
		SELECT n, 1+n%4,
			CASE WHEN n <= 8 THEN 'sparse' WHEN n > 3968 THEN 'hot'
				WHEN n BETWEEN 2048 AND 2076 AND n%4=2 THEN 'foreign-only' ELSE 'noise' END,
			CASE WHEN n > 4064 AND n%4=1 THEN CASE n%3 WHEN 0 THEN 'test' WHEN 1 THEN 'monitor' ELSE 'playground' END ELSE 'api' END,
			CASE n%5 WHEN 0 THEN 'pending' WHEN 1 THEN 'processing' WHEN 2 THEN 'completed' WHEN 3 THEN 'failed' ELSE 'canceled' END,
			strftime('%Y-%m-%d %H:%M:%S', '2026-01-02', '-' || n || ' seconds'),
			printf('{"private":"%02048d"}', 0) FROM nums`)
	require.NoError(t, err)
	plan := func(query string, args ...any) string {
		t.Helper()
		rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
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
		return strings.Join(details, "; ")
	}
	measure := func(query string, args []any) time.Duration {
		t.Helper()
		started := time.Now()
		for range 32 {
			rows, err := db.QueryContext(ctx, query, args...)
			require.NoError(t, err)
			for rows.Next() {
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
		}
		return time.Since(started)
	}
	api := &routingGroupsAPI{client: client}
	for _, layout := range []struct {
		name  string
		index string
	}{
		{"schema", ""},
		{"model", "model_id"},
		{"project-model", "project_id, model_id"},
		{"model-project-source", "model_id, project_id, source"},
	} {
		t.Run(layout.name, func(t *testing.T) {
			if layout.index != "" {
				_, err := db.ExecContext(ctx, "CREATE INDEX recent_fixture_model ON requests ("+layout.index+")")
				require.NoError(t, err)
				t.Cleanup(func() {
					_, err := db.ExecContext(ctx, "DROP INDEX recent_fixture_model")
					require.NoError(t, err)
				})
			}
			for _, analyzed := range []bool{false, true} {
				if analyzed {
					_, err := db.ExecContext(ctx, "ANALYZE")
					require.NoError(t, err)
				}
				for _, projectID := range []int{1, 2, 4} {
					ctx := contexts.WithProjectID(ctx, projectID) // keep Ent's additional privacy predicate in the plan
					for _, model := range []string{"hot", "sparse", "empty", "foreign-only"} {
						started := time.Now()
						got, err := api.queryRecentRequests(ctx, projectID, model)
						require.NoError(t, err)
						elapsed := time.Since(started)
						query, args := drv.query, drv.args
						gotPlan := plan(query, args...)
						require.NotContains(t, gotPlan, "TEMP B-TREE", "analyzed=%t: %s", analyzed, gotPlan)
						if layout.index != "" {
							require.Contains(t, gotPlan, "INDEX recent_fixture_model", "analyzed=%t: %s", analyzed, gotPlan)
						}
						// The reference retains the exact project/model/source predicate
						// without hints; comparing all metadata catches ordering and scope errors.
						reference := client.Request.Query().Where(request.ProjectIDEQ(projectID), request.ModelIDEQ(model), request.SourceEQ(request.SourceAPI)).
							Order(ent.Desc(request.FieldID)).Limit(12).
							Select(request.FieldID, request.FieldCreatedAt, request.FieldStatus, request.FieldAPIKeyID, request.FieldFormat, request.FieldStream, request.FieldTraceID)
						want, err := reference.All(ctx)
						require.NoError(t, err)
						require.Equal(t, api.recentRequestViews(want), api.recentRequestViews(got))
						if !analyzed && projectID == 2 {
							regularPlan := plan(drv.query, drv.args...)
							before, err := reference.Clone().Modify(func(s *entsql.Selector) {
								s.FromExpr(entsql.Expr("`requests` NOT INDEXED"))
							}).All(ctx)
							require.NoError(t, err)
							require.Equal(t, api.recentRequestViews(before), api.recentRequestViews(got))
							beforePlan := plan(drv.query, drv.args...)
							beforeTime, afterTime := measure(drv.query, drv.args), measure(query, args)
							t.Logf("model=%s 32 projected SELECTs: NOT INDEXED=%s candidate=%s; regular=%s; before=%s; candidate=%s",
								model, beforeTime, afterTime, regularPlan, beforePlan, gotPlan)
						}
						switch model {
						case "hot":
							require.Len(t, got, 12)
						case "sparse":
							require.Len(t, got, 2)
						default:
							require.Empty(t, got)
						}
						for _, row := range got {
							require.Empty(t, row.RequestBody)
						}
						if projectID == 2 {
							t.Logf("analyzed=%t model=%s rows=%d elapsed=%s plan=%s", analyzed, model, len(got), elapsed, gotPlan)
						}
					}
				}
			}
			// Each next layout starts without statistics, then repeats with ANALYZE.
			_, err := db.ExecContext(ctx, "DELETE FROM sqlite_stat1; ANALYZE sqlite_schema")
			require.NoError(t, err)
		})
	}
	canceled, stop := context.WithCancel(contexts.WithProjectID(ctx, 2))
	stop()
	_, err = api.queryRecentRequests(canceled, 2, "hot")
	require.ErrorIs(t, err, context.Canceled)
}

func TestRoutingRecentVisibilityAppliedBeforeLimit(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:recent_visible_limit?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	seed := authz.WithTestBypass(t.Context())
	project := client.Project.Create().SetName("selected").SaveX(seed).ID
	foreign := client.Project.Create().SetName("foreign").SaveX(seed).ID
	member := &ent.User{ID: 17, Scopes: []string{"read_requests", "read_api_keys"}, Status: user.StatusActivated}
	public := client.APIKey.Create().SetName("project key").SetKey("fixture-public").SetProjectID(project).SaveX(seed).ID
	private := client.APIKey.Create().SetName("other user's personal key").SetKey("fixture-personal").SetProjectID(project).
		SetType("personal").SetUserID(member.ID + 1).SaveX(seed).ID
	when := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	add := func(project, key int) int {
		return client.Request.Create().SetProjectID(project).SetAPIKeyID(key).SetCreatedAt(when).SetModelID("any").SetSource(request.SourceAPI).
			SetStatus(request.StatusCompleted).SetRequestBody([]byte(`{}`)).SaveX(seed).ID
	}
	want := make([]int, 12)
	for i := range want {
		want[len(want)-1-i] = add(project, public)
	}
	for range 18 {
		add(project, private)
		add(foreign, public) // malformed cross-project Key, otherwise identical data
	}
	// The HTTP route remains owner-only. Exercise its Ent read independently
	// with a restrictive principal so an early inner LIMIT cannot pass unnoticed.
	ctx := contexts.WithProjectID(contexts.WithUser(ent.NewContext(t.Context(), client), member), project)
	api := &routingGroupsAPI{client: client}
	rows, err := api.queryRecentRequests(ctx, project, "any")
	require.NoError(t, err)
	var ids []int
	for _, row := range rows {
		ids = append(ids, row.ID)
		require.Equal(t, public, row.APIKeyID)
	}
	require.Equal(t, want, ids, "whole visibility predicate precedes the limit even for equal timestamps")
	rows, err = api.queryRecentRequests(ctx, foreign, "any")
	require.NoError(t, err)
	require.Empty(t, rows, "explicit project must intersect the independent Ent project scope")
}
