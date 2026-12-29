package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

const (
	managedCallerAlias = "shared-alias"
	managedChatPath    = "/v1/chat/completions"
)

type managedCallerUpstream struct {
	addr      string
	model     string
	channelID int
	calls     atomic.Int32
	offline   atomic.Bool
}

func newManagedCallerUpstream(t *testing.T, ctx context.Context, db *ent.Client, model string) *managedCallerUpstream {
	t.Helper()
	u := &managedCallerUpstream{model: model}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := u.calls.Add(1) // Count every arrival, even a wrong path or unmapped alias.
		var input struct{ Model string }
		if r.Method != http.MethodPost || r.URL.Path != managedChatPath || json.NewDecoder(r.Body).Decode(&input) != nil || input.Model != model {
			http.Error(w, "unexpected upstream request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if u.offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"type":"server_error","message":"fixture offline"}}`)
			return
		}
		fmt.Fprintf(w, `{"id":"chatcmpl-%s-%d","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, model, n, model, "reply from "+model)
	}))
	t.Cleanup(srv.Close)
	u.addr = srv.Listener.Addr().String()
	u.channelID = db.Channel.Create().SetType(channel.TypeOpenai).SetName(model).SetStatus(channel.StatusEnabled).
		SetBaseURL(srv.URL + "/v1").SetCredentials(objects.ChannelCredentials{APIKey: "fixture-upstream-key"}).
		SetSupportedModels([]string{model}).SetDefaultTestModel(model).
		SetSettings(&objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: managedCallerAlias, To: model}}}).SaveX(ctx).ID
	return u
}

// Mount the management and OpenAI routes under test, not the host startup graph
// (which also opens the on-disk egress store and starts unrelated workers).
func managedCallerRouter(t *testing.T, db *ent.Client, system *biz.SystemService, a, b *managedCallerUpstream) (*gin.Engine, *biz.AuthService) {
	t.Helper()
	var dialer net.Dialer
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != a.addr && addr != b.addr {
			return nil, fmt.Errorf("unexpected outbound dial to %s", addr)
		}
		return dialer.DialContext(ctx, network, addr)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	hc := httpclient.NewHttpClientWithClient(&http.Client{Transport: transport, Timeout: 5 * time.Second})
	cache := system.CacheConfig
	projects := biz.NewProjectService(biz.ProjectServiceParams{Ent: db, CacheConfig: cache})
	keys := biz.NewAPIKeyService(biz.APIKeyServiceParams{Ent: db, ProjectService: projects, CacheConfig: cache, KeyPrefix: "ah"})
	t.Cleanup(keys.Stop)
	auth := biz.NewAuthService(biz.AuthServiceParams{
		Ent: db, SystemService: system, APIKeyService: keys,
		UserService: biz.NewUserService(biz.UserServiceParams{Ent: db, CacheConfig: cache, APIKeyService: keys}),
	})

	// Both enabled rows already exist: use the normal cache load, transformers and selector.
	channels := biz.NewChannelService(biz.ChannelServiceParams{Ent: db, CacheConfig: cache, SystemService: system, HttpClient: hc})
	t.Cleanup(channels.Stop)
	models := biz.NewModelService(biz.ModelServiceParams{Ent: db, ChannelService: channels, SystemService: system})
	usage := biz.NewUsageLogService(db, system, channels)
	storage := biz.NewDataStorageService(biz.DataStorageServiceParams{Client: db, CacheConfig: cache, SystemService: system})
	live := biz.NewLiveStreamRegistry()
	rules := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: db, CacheConfig: cache})
	t.Cleanup(rules.Stop)
	handlers := NewOpenAIHandlers(OpenAIHandlersParams{
		Client: db, HttpClient: hc, ChannelService: channels, SystemService: system, ModelService: models,
		DefaultSelector: orchestrator.NewDefaultSelector(channels, models, system),
		RequestService:  biz.NewRequestService(db, cache, system, usage, storage, live),
		UsageLogService: usage, QuotaService: biz.NewQuotaService(db, system),
		PromptService: biz.NewPromptService(biz.PromptServiceParams{Ent: db}), PromptProtectionRuleService: rules,
		LiveStreamRegistry: live, ChannelLimiterManager: orchestrator.NewChannelLimiterManager(),
	})
	r := gin.New()
	r.Use(middleware.WithEntClient(db))
	RegisterManagedRecipients(r.Group("/admin", middleware.WithJWTAuth(auth), middleware.WithProjectID()), db, keys)
	v1 := r.Group("/v1", middleware.WithIPBlocklist(system), middleware.WithAPIKeyAuth(auth), axo.IngressMiddleware(), middleware.WithSource(request.SourceAPI))
	v1.GET("/models", handlers.ListModels)
	v1.GET("/models/*model", handlers.RetrieveModel)
	v1.GET("/anthropic/models", (&AnthropicHandlers{ModelService: models}).ListModels)
	v1.GET("/gemini/models", (&GeminiHandlers{ModelService: models}).ListModels)
	v1.POST("/chat/completions", handlers.ChatCompletion)
	return r, auth
}

func TestManagedRecipientCallerRoutes(t *testing.T) {
	t.Setenv("AXO_MANAGED_RECIPIENTS", "1")
	db := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { _ = db.Close() })
	seed := authz.WithTestBypass(ent.NewContext(t.Context(), db)) // Never attached to an HTTP request.
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: db, CacheConfig: xcache.Config{Mode: xcache.ModeMemory}})
	require.NoError(t, system.Initialize(seed, &biz.InitializeSystemParams{OwnerEmail: "owner@example.invalid", OwnerPassword: "local-fixture", BrandName: "Fixture"}))
	require.NoError(t, system.SetModelSettings(seed, biz.SystemModelSettings{QueryAllChannelModels: true, FallbackToChannelsOnModelNotFound: true}))
	require.NoError(t, system.SetRetryPolicy(seed, &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 1}))
	owner := db.User.Query().OnlyX(seed)
	project := db.Project.Query().OnlyX(seed)
	a := newManagedCallerUpstream(t, seed, db, "only-a")
	b := newManagedCallerUpstream(t, seed, db, "only-b")
	router, auth := managedCallerRouter(t, db, system, a, b)
	jwt, err := auth.GenerateJWTToken(seed, owner)
	require.NoError(t, err)
	ordinary, err := auth.APIKeyService.CreateAPIKey(contexts.WithUser(seed, owner), ent.CreateAPIKeyInput{
		Name: "Existing key", ProjectID: project.ID, RecipientLabel: lo.ToPtr("Alice"), // Label alone is not a grant.
	})
	require.NoError(t, err)

	call := func(bearer, method, path string, body any, status int) *httptest.ResponseRecorder {
		t.Helper()
		var payload bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&payload).Encode(body))
		}
		req := httptest.NewRequestWithContext(t.Context(), method, path, &payload)
		req.Header.Set("Authorization", "Bearer "+bearer)
		if strings.HasPrefix(path, managedRecipientsPath) {
			req.Header.Set("X-Project-ID", fmt.Sprintf("gid://axonhub/Project/%d", project.ID))
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, status, res.Code, "%s %s", method, path)
		return res
	}
	issue := func(name string, channelID int) (string, biz.IssuedManagedRecipientKey) {
		t.Helper()
		person := decodeManagedRecipientResponse[biz.ManagedRecipientMetadata](t, call(jwt, http.MethodPost, managedRecipientsPath,
			gin.H{"name": name, "channel_ids": []int{channelID}}, http.StatusCreated))
		issued := decodeManagedRecipientResponse[biz.IssuedManagedRecipientKey](t, call(jwt, http.MethodPost, managedRecipientsPath+"/"+person.ID+"/keys",
			gin.H{"name": name + " key"}, http.StatusCreated))
		return person.ID, issued
	}
	list := func(key string, want ...string) {
		t.Helper()
		page := decodeManagedRecipientResponse[struct {
			Object string        `json:"object"`
			Data   []OpenAIModel `json:"data"`
		}](t, call(key, http.MethodGet, "/v1/models", nil, http.StatusOK))
		require.Equal(t, "list", page.Object)
		require.NotNil(t, page.Data)
		require.ElementsMatch(t, want, lo.Map(page.Data, func(m OpenAIModel, _ int) string { return m.ID }))
	}
	hits := func() [2]int32 { return [2]int32{a.calls.Load(), b.calls.Load()} }
	chat := func(key, model string, dest *managedCallerUpstream, status int) *httptest.ResponseRecorder {
		t.Helper()
		want := hits()
		switch dest {
		case a:
			want[0]++
		case b:
			want[1]++
		}
		res := call(key, http.MethodPost, managedChatPath, gin.H{"model": model, "messages": []gin.H{{"role": "user", "content": "hello"}}}, status)
		require.Equal(t, want, hits(), "upstream arrivals [A, B] for %s", model)
		return res
	}
	complete := func(key string, keyID int, model string, dest *managedCallerUpstream) {
		t.Helper()
		reply := decodeManagedRecipientResponse[openai.Response](t, chat(key, model, dest, http.StatusOK))
		require.Len(t, reply.Choices, 1)
		require.NotNil(t, reply.Choices[0].Message)
		require.Equal(t, "reply from "+dest.model, lo.FromPtr(reply.Choices[0].Message.Content.Content))
		// Correlate the caller's response with the authenticated request and actual attempt, not the echoed alias.
		record, err := db.Request.Query().Where(request.APIKeyIDEQ(keyID), request.ExternalIDEQ(reply.ID)).WithExecutions().Only(seed)
		require.NoError(t, err)
		require.Equal(t, model, record.ModelID)
		require.Len(t, record.Edges.Executions, 1)
		require.Equal(t, dest.channelID, record.Edges.Executions[0].ChannelID)
		require.Equal(t, dest.model, record.Edges.Executions[0].ModelID)
	}

	list(ordinary.Key, managedCallerAlias, a.model, b.model)
	aliceID, alice := issue("Alice", a.channelID)
	bobID, bob := issue("Bob", b.channelID)
	for _, c := range []struct{ key, own, other string }{{alice.Key, a.model, b.model}, {bob.Key, b.model, a.model}} {
		list(c.key, managedCallerAlias, c.own)
		visible := decodeManagedRecipientResponse[OpenAIModel](t, call(c.key, http.MethodGet, "/v1/models/"+c.own, nil, http.StatusOK))
		require.Equal(t, c.own, visible.ID)
		hidden := decodeManagedRecipientResponse[openai.OpenAIError](t, call(c.key, http.MethodGet, "/v1/models/"+c.other, nil, http.StatusNotFound))
		require.Equal(t, "model_not_found", hidden.Detail.Code)
		chat(c.key, c.other, nil, http.StatusUnprocessableEntity)
	}
	require.Equal(t, [2]int32{}, hits(), "discovery, issuance and out-of-grant models must stay local")
	complete(alice.Key, alice.ID, managedCallerAlias, a)
	complete(bob.Key, bob.ID, managedCallerAlias, b)

	// B is healthy and serves the same alias; a retryable failure at A must not send Alice there.
	a.offline.Store(true)
	chat(alice.Key, managedCallerAlias, a, http.StatusServiceUnavailable)
	a.offline.Store(false)

	// Issuance advanced both revisions. Edit with the current owner-visible revisions, then reuse the same wire keys.
	directory := decodeManagedRecipientResponse[biz.ManagedRecipientDirectory](t, call(jwt, http.MethodGet, managedRecipientsPath, nil, http.StatusOK))
	update := func(id string, ids []int, enabled bool) {
		t.Helper()
		person, ok := lo.Find(directory.Recipients, func(p biz.ManagedRecipientMetadata) bool { return p.ID == id })
		require.True(t, ok)
		call(jwt, http.MethodPut, managedRecipientsPath+"/"+id, gin.H{"revision": person.Revision, "channel_ids": ids, "enabled": enabled}, http.StatusOK)
	}
	denied := func(key string) {
		t.Helper()
		failure := decodeManagedRecipientResponse[openai.OpenAIError](t, chat(key, managedCallerAlias, nil, http.StatusForbidden))
		require.Equal(t, "channel_access_denied", failure.Detail.Code)
	}
	before := hits()
	update(aliceID, []int{}, true)
	list(alice.Key)
	denied(alice.Key)
	list(bob.Key, managedCallerAlias, b.model)
	update(bobID, []int{b.channelID}, false)
	denied(bob.Key)
	for _, path := range []string{"/v1/models", "/v1/models/" + b.model, "/v1/models/" + b.model + "?include=all"} {
		res := call(bob.Key, http.MethodGet, path, nil, http.StatusForbidden)
		failure := decodeManagedRecipientResponse[openai.OpenAIError](t, res)
		require.Equal(t, "permission_denied", failure.Detail.Code)
		require.Equal(t, "authentication_error", failure.Detail.Type)
		require.Equal(t, "insufficient permissions to access this resource", failure.Detail.Message)
		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
		require.Len(t, body, 1, "denials must not return model metadata")
		require.Contains(t, body, "error")
	}
	for _, path := range []string{"/v1/anthropic/models", "/v1/gemini/models"} {
		res := call(bob.Key, http.MethodGet, path, nil, http.StatusForbidden)
		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
		require.NotContains(t, body, "data")
		require.NotContains(t, body, "models")
		var detail struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		require.NoError(t, json.Unmarshal(body["error"], &detail))
		require.Equal(t, biz.ErrManagedRouteDenied.Error(), detail.Message)
		if path == "/v1/anthropic/models" {
			require.Equal(t, "permission_error", detail.Type)
		} else {
			require.Equal(t, "permission_error", detail.Status)
			require.Equal(t, http.StatusForbidden, detail.Code)
		}
	}
	require.Equal(t, before, hits(), "empty or disabled grants must not dispatch")

	list(ordinary.Key, managedCallerAlias, a.model, b.model)
	complete(ordinary.Key, ordinary.ID, a.model, a)
	complete(ordinary.Key, ordinary.ID, b.model, b)
}
