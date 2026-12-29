package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

func TestRoutingGroupsRegistryNilSafe(t *testing.T) {
	api := newRoutingGroupsAPI(RoutingGroupsParams{OpenAI: &OpenAIHandlers{}, Anthropic: &AnthropicHandlers{}, Gemini: &GeminiHandlers{}, Jina: &JinaHandlers{}, Doubao: &DoubaoHandlers{}})
	require.Empty(t, api.paths)
	live := &orchestrator.ChatCompletionOrchestrator{}
	api = newRoutingGroupsAPI(RoutingGroupsParams{OpenAI: &OpenAIHandlers{ChatCompletionHandlers: &ChatCompletionHandlers{ChatCompletionOrchestrator: live}}})
	require.Len(t, api.paths, 1)
	require.Same(t, live, api.paths["openai_chat"].Orchestrator)
}

func TestRoutingGroupsOwnerGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, test := range []struct{ user *ent.User; status int }{
		{nil, http.StatusUnauthorized},
		{&ent.User{Status: user.StatusActivated}, http.StatusForbidden},
		{&ent.User{IsOwner: true, Status: user.StatusActivated, DeletedAt: 1}, http.StatusForbidden},
		{&ent.User{IsOwner: true, Status: user.StatusActivated}, http.StatusNoContent},
	} {
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Request = c.Request.WithContext(contexts.WithUser(c.Request.Context(), test.user)) })
		router.GET("/", routingGroupsOwner, func(c *gin.Context) { c.Status(http.StatusNoContent) })
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Equal(t, test.status, response.Code)
	}
}

func TestRoutingGroupsHTTPValidationAndProjectScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	project := client.Project.Create().SetName("selected").SaveX(ctx)
	other := client.Project.Create().SetName("other").SaveX(ctx)
	key := client.APIKey.Create().SetProjectID(project.ID).SetName("selected-key").SetKey("selected-private-secret").SaveX(ctx)
	foreignKey := client.APIKey.Create().SetProjectID(other.ID).SetName("foreign-key").SetKey("foreign-private-secret").SaveX(ctx)
	client.Trace.Create().SetProjectID(other.ID).SetTraceID("foreign-trace").SaveX(ctx)
	client.Thread.Create().SetProjectID(other.ID).SetThreadID("foreign-thread").SaveX(ctx)
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: client, CacheConfig: xcache.Config{Mode: xcache.ModeMemory}})
	channels := biz.NewChannelService(biz.ChannelServiceParams{Ent: client, SystemService: system})
	channels.SetEnabledChannelsForTest(nil)
	t.Cleanup(channels.Stop)
	traceService := biz.NewTraceService(biz.TraceServiceParams{Ent: client})
	handler := &ChatCompletionHandlers{
		ChatCompletionOrchestrator: &orchestrator.ChatCompletionOrchestrator{ChannelService: channels, SystemService: system},
	}
	params := RoutingGroupsParams{
		Client:        client,
		TraceService:  traceService,
		ThreadService: biz.NewThreadService(client, traceService),
		OpenAI:        &OpenAIHandlers{ChatCompletionHandlers: handler},
		Anthropic:     &AnthropicHandlers{ChatCompletionHandlers: handler},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		requestCtx := authz.WithTestBypass(c.Request.Context())
		requestCtx = contexts.WithUser(requestCtx, &ent.User{IsOwner: true, Status: user.StatusActivated})
		requestCtx = contexts.WithProjectID(requestCtx, project.ID)
		c.Request = c.Request.WithContext(requestCtx)
	})
	RegisterRoutingGroups(router.Group("/admin"), params)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/axo/groups", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "selected-key")
	require.NotContains(t, response.Body.String(), "foreign-key")
	require.NotContains(t, response.Body.String(), "private-secret")
	var index struct {
		APIPaths json.RawMessage `json:"api_paths"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &index))
	require.JSONEq(t, `[
		{"id":"anthropic_messages","label":"Anthropic Messages","path":"/v1/messages"},
		{"id":"anthropic_messages_native","label":"Anthropic Messages","path":"/anthropic/v1/messages"},
		{"id":"openai_chat","label":"OpenAI Chat Completions","path":"/v1/chat/completions"}
	]`, string(index.APIPaths))
	for _, body := range []string{
		`{"api_path":"missing","inbound_model":"unknown"}`,
		`{"api_path":"openai_chat","inbound_model":"unknown","prompt_tokens":-1}`,
		fmt.Sprintf(`{"api_path":"openai_chat","inbound_model":"unknown","api_key_id":%d}`, foreignKey.ID),
		`{"api_path":"openai_chat","inbound_model":"unknown","trace_id":"foreign-trace"}`,
		`{"api_path":"openai_chat","inbound_model":"unknown","thread_id":"foreign-thread"}`,
		`{"api_path":"openai_chat","inbound_model":"unknown","trace_id":" "}`,
	} {
		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/admin/axo/groups/preview", strings.NewReader(body)))
		require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	body := fmt.Sprintf(`{"api_path":"openai_chat","inbound_model":"unknown","api_key_id":%d}`, key.ID)
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/admin/axo/groups/preview", strings.NewReader(body)))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"known_model":false`)
	require.Contains(t, response.Body.String(), `"api_path":"/v1/chat/completions"`)
	require.Contains(t, response.Body.String(), `"members":[]`)
	require.Zero(t, client.Request.Query().CountX(ctx))
	require.Zero(t, client.RequestExecution.Query().CountX(ctx))
}

func TestRoutingGroupsStrictJSONBodies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	owner := &ent.User{IsOwner: true, Status: user.StatusActivated}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Request = c.Request.WithContext(contexts.WithUser(c.Request.Context(), owner)) })
	RegisterRoutingGroups(router.Group("/admin"), RoutingGroupsParams{})

	// With no services registered, a successfully decoded body reaches the
	// endpoint's own validation. Framing errors must take precedence over that.
	for _, route := range []struct {
		method, path, valid, nextError string
		limit, nextStatus              int
	}{
		{http.MethodPost, "preview", `{"api_path":"missing"}`, "unknown api_path", 64 << 10, http.StatusBadRequest},
		{http.MethodPut, "participation", `{"group":"any","channel_id":1,"enabled":false}`, "routing services are unavailable", 8 << 10, http.StatusServiceUnavailable},
	} {
		atLimit := strings.Repeat(" ", route.limit-len(route.valid)) + route.valid
		for _, tc := range []struct {
			name, body, message string
			status              int
		}{
			{"unknown field", `{"extra":true}`, `invalid JSON body: json: unknown field "extra"`, http.StatusBadRequest},
			{"incomplete object", `{`, "invalid JSON body: unexpected EOF", http.StatusBadRequest},
			{"second value", route.valid + " null", "request must contain exactly one JSON object", http.StatusBadRequest},
			{"trailing garbage", route.valid + "!", "request must contain exactly one JSON object", http.StatusBadRequest},
			{"at byte limit", atLimit, route.nextError, route.nextStatus},
			{"over byte limit", " " + atLimit, "invalid JSON body: http: request body too large", http.StatusBadRequest},
		} {
			t.Run(route.path+"/"+tc.name, func(t *testing.T) {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(route.method, "/admin/axo/groups/"+route.path, strings.NewReader(tc.body)))
				require.Equal(t, tc.status, response.Code, response.Body.String())
				var payload struct {
					Error string `json:"error"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
				require.Equal(t, tc.message, payload.Error)
			})
		}
	}
}
