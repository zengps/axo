package biz_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/api"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func TestChannelExitPresetRoute(t *testing.T) {
	const (
		chatPath      = "/v1/chat/completions"
		proxyMarker   = "X-Exit-Preset-Test-Hop"
		upstreamKey   = "synthetic-upstream-key"
		ordinaryModel = "fixture-ordinary"
		strictModel   = "fixture-strict"
		unboundModel  = "fixture-unbound"
		answer        = "loopback completion"
	)
	start := func(handler http.HandlerFunc) *httptest.Server {
		t.Helper()
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		return server
	}

	var ordinaryHits, strictHits, defaultHits, directHits, originHits atomic.Int32
	origin := start(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		if r.Header.Get(proxyMarker) == "" {
			directHits.Add(1)
			http.Error(w, "unexpected direct request", http.StatusForbidden)
			return
		}
		var payload struct {
			Model string `json:"model"`
		}
		if r.Method != http.MethodPost || r.URL.Path != chatPath || r.Header.Get("Authorization") != "Bearer "+upstreamKey ||
			json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Model == "" {
			http.Error(w, "unexpected upstream request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"chatcmpl-loopback","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, payload.Model, answer)
	})
	originURL, err := url.Parse(origin.URL)
	require.NoError(t, err)
	// The fixture proxies can only forward to this origin. Their forwarding
	// transport does not consult the environment and cannot follow redirects.
	forwardTransport := &http.Transport{}
	t.Cleanup(forwardTransport.CloseIdleConnections)
	startProxy := func(label, username, password string, hits *atomic.Int32) *httptest.Server {
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		forward := &httputil.ReverseProxy{
			Transport: forwardTransport,
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(originURL)
				r.Out.Header.Set(proxyMarker, label)
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				http.Error(w, "loopback forwarding failed", http.StatusBadGateway)
			},
		}
		return start(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1) // Count attempts even when the target or proxy auth is wrong.
			if r.Header.Get("Proxy-Authorization") != wantAuth {
				t.Errorf("proxy %s did not receive its own Basic authentication", label)
				w.Header().Set("Proxy-Authenticate", `Basic realm="loopback fixture"`)
				http.Error(w, "invalid proxy authentication", http.StatusProxyAuthRequired)
				return
			}
			if r.Method != http.MethodPost || r.URL.Scheme != originURL.Scheme || r.URL.Host != originURL.Host || r.URL.Path != chatPath {
				http.Error(w, "invalid proxy target", http.StatusBadRequest)
				return
			}
			forward.ServeHTTP(w, r)
		})
	}

	proxyA := httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, Username: "fixture-channel-user", Password: "fixture-channel:@%/"}
	proxyA.URL = startProxy("A", proxyA.Username, proxyA.Password, &ordinaryHits).URL
	presetB := biz.ProxyPreset{Name: "Fixture account exit", Username: "fixture-account@user", Password: "fixture-account:/%@"}
	presetB.URL = startProxy("B", presetB.Username, presetB.Password, &strictHits).URL
	defaultExit := start(func(w http.ResponseWriter, _ *http.Request) {
		defaultHits.Add(1)
		http.Error(w, "unexpected default exit", http.StatusForbidden)
	})
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(key, defaultExit.URL)
	}
	for _, key := range []string{"NO_PROXY", "no_proxy", "AXO_MANAGED_EXIT_PORTS", "AXO_SCOPED_EXIT_PORTS", "AXO_SHARED_EXIT_ENABLED"} {
		t.Setenv(key, "")
	}
	// Give the host's default client a local trap as well. Go bypasses
	// ProxyFromEnvironment for loopback URLs, so that fallback hits the direct
	// trap even if net/http has already cached the process environment.
	hostClient := httpclient.NewHttpClientWithProxy(&httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: defaultExit.URL})
	t.Cleanup(hostClient.CloseIdleConnections)
	assertHits := func(want [5]int32) {
		t.Helper()
		require.Equal(t, want, [5]int32{ordinaryHits.Load(), strictHits.Load(), defaultHits.Load(), directHits.Load(), originHits.Load()},
			"requests at channel proxy A, account exit B, default exit, direct, and origin (including direct)")
	}

	axo.Shutdown()
	require.NoError(t, axo.Initialize(filepath.Join(t.TempDir(), "egress")))
	t.Cleanup(axo.Shutdown)
	db := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { _ = db.Close() })
	cache := xcache.Config{Mode: xcache.ModeMemory}
	system := biz.NewSystemService(biz.SystemServiceParams{Ent: db, CacheConfig: cache})
	seed := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	require.NoError(t, system.Initialize(seed, &biz.InitializeSystemParams{
		OwnerEmail: "exit-owner@example.invalid", OwnerPassword: "synthetic-owner-password", BrandName: "Loopback fixture",
	}))
	owner := db.User.Query().OnlyX(seed)
	require.True(t, owner.IsOwner && owner.Status == user.StatusActivated)
	ownerCtx := contexts.WithUser(authz.NewUserContext(ent.NewContext(t.Context(), db), owner.ID), owner)
	require.NoError(t, system.SetModelSettings(ownerCtx, biz.SystemModelSettings{FallbackToChannelsOnModelNotFound: true}))
	require.NoError(t, system.SetRetryPolicy(ownerCtx, &biz.RetryPolicy{})) // No retries or hold for the failure case.

	params := biz.ChannelServiceParams{Ent: db, CacheConfig: cache, SystemService: system, HttpClient: hostClient}
	writer := biz.NewChannelService(params)
	t.Cleanup(writer.Stop)
	input := func(model string, strict bool) ent.CreateChannelInput {
		settings := &objects.ChannelSettings{Proxy: lo.ToPtr(proxyA)}
		if strict {
			settings.AxoEgress = &objects.ChannelEgressSettings{
				Config:               objects.ChannelEgressConfig{Isolation: axo.IsolationStrict},
				AccountExitPresetURL: lo.ToPtr(presetB.URL), // The selection itself contains no credentials.
			}
		}
		return ent.CreateChannelInput{
			Name:             model,
			Type:             channel.TypeOpenai,
			BaseURL:          lo.ToPtr(origin.URL + "/v1"),
			Credentials:      objects.ChannelCredentials{APIKey: upstreamKey},
			SupportedModels:  []string{model},
			DefaultTestModel: model,
			Settings:         settings,
		}
	}
	missing, err := writer.CreateChannel(ownerCtx, input(strictModel, true))
	require.True(t, missing == nil, "a missing instance preset must not create a channel")
	require.True(t, err != nil && strings.Contains(err.Error(), "account exit preset does not exist in this instance"),
		"an unknown preset must fail even when settings.proxy is usable")
	assertHits([5]int32{})

	// The credential-bearing upsert saves B in this instance's SystemKeyProxyPresets.
	// Do not print configuration or error values that could contain its password.
	require.True(t, system.SaveProxyPreset(ownerCtx, presetB, nil, false) == nil, "save the instance exit preset")
	createEnabled := func(model string, strict bool) *ent.Channel {
		t.Helper()
		created, err := writer.CreateChannel(ownerCtx, input(model, strict))
		require.True(t, err == nil && created != nil, "create %s", model)
		enabled, err := writer.UpdateChannelStatus(ownerCtx, created.ID, channel.StatusEnabled)
		require.True(t, err == nil && enabled != nil, "enable %s", model)
		require.True(t, enabled.Settings != nil && enabled.Settings.Proxy != nil && *enabled.Settings.Proxy == proxyA,
			"%s must retain the independent channel proxy A", model)
		return enabled
	}
	createEnabled(ordinaryModel, false)
	strict := createEnabled(strictModel, true)
	stored, err := db.Channel.Get(ownerCtx, strict.ID)
	require.True(t, err == nil && stored != nil && stored.Settings != nil && stored.Settings.AxoEgress != nil,
		"reload the saved strict settings")
	require.True(t, stored.Settings.Proxy != nil && *stored.Settings.Proxy == proxyA,
		"the saved strict channel must keep its own proxy A configuration")
	// Simulate an enabled row left with a stale credential binding after an
	// out-of-band key replacement. The actual router must refuse it at dispatch.
	require.True(t, db.Channel.Create().
		SetName(unboundModel).SetType(stored.Type).SetStatus(channel.StatusEnabled).
		SetBaseURL(stored.BaseURL).SetCredentials(objects.ChannelCredentials{APIKey: "synthetic-rotated-upstream-key"}).
		SetSupportedModels([]string{unboundModel}).SetDefaultTestModel(unboundModel).
		SetSettings(stored.Settings).Exec(ownerCtx) == nil, "seed strict channel with a stale credential binding")

	// The biz test runner disables async reloads. Construct the serving service
	// after the writes, so real outbound transformers load from persisted rows.
	channels := biz.NewChannelService(params)
	t.Cleanup(channels.Stop)
	for _, ch := range channels.GetEnabledChannels() {
		t.Cleanup(ch.HTTPClient.CloseIdleConnections)
	}
	projects := biz.NewProjectService(biz.ProjectServiceParams{Ent: db, CacheConfig: cache})
	keys := biz.NewAPIKeyService(biz.APIKeyServiceParams{Ent: db, ProjectService: projects, CacheConfig: cache, KeyPrefix: "ah"})
	t.Cleanup(keys.Stop)
	project := db.Project.Query().OnlyX(seed)
	key, err := keys.CreateAPIKey(ownerCtx, ent.CreateAPIKeyInput{Name: "Fixture caller", ProjectID: project.ID})
	require.True(t, err == nil && key != nil && key.ManagedRecipientID == nil, "issue an ordinary fixture caller key")
	auth := biz.NewAuthService(biz.AuthServiceParams{Ent: db, SystemService: system, APIKeyService: keys})
	models := biz.NewModelService(biz.ModelServiceParams{Ent: db, ChannelService: channels, SystemService: system})
	usage := biz.NewUsageLogService(db, system, channels)
	storage := biz.NewDataStorageService(biz.DataStorageServiceParams{Client: db, CacheConfig: cache, SystemService: system})
	live := biz.NewLiveStreamRegistry()
	rules := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: db, CacheConfig: cache})
	t.Cleanup(rules.Stop)
	handler := api.NewChatCompletionHandlers(orchestrator.NewChatCompletionOrchestrator(
		channels, orchestrator.NewDefaultSelector(channels, models, system),
		biz.NewRequestService(db, cache, system, usage, storage, live), hostClient, openai.NewInboundTransformer(),
		system, usage, biz.NewPromptService(biz.PromptServiceParams{Ent: db}), biz.NewQuotaService(db, system),
		rules, live, orchestrator.NewChannelLimiterManager(), nil,
	))
	router := gin.New()
	router.Use(middleware.WithEntClient(db))
	router.POST(chatPath, middleware.WithIPBlocklist(system), middleware.WithAPIKeyAuth(auth), axo.IngressMiddleware(),
		middleware.WithSource(request.SourceAPI), handler.ChatCompletion)

	call := func(model string) *httptest.ResponseRecorder {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"fixture"}],"stream":false}`, model)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, chatPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key.Key)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	complete := func(model string, want [5]int32) {
		t.Helper()
		response := call(model)
		assertHits(want)
		require.Equal(t, http.StatusOK, response.Code, "%s completion status", model)
		require.True(t, gjson.GetBytes(response.Body.Bytes(), "choices.0.message.content").String() == answer, "%s must return the loopback completion", model)
	}
	complete(ordinaryModel, [5]int32{1, 0, 0, 0, 1})
	complete(strictModel, [5]int32{1, 1, 0, 0, 2})

	refused := call(unboundModel)
	assertHits([5]int32{1, 1, 0, 0, 2})
	require.GreaterOrEqual(t, refused.Code, http.StatusBadRequest)
	require.True(t, strings.Contains(refused.Body.String(), "credential is not bound to an account"),
		"the unbound request must reach the strict executor's local refusal")

	complete(ordinaryModel, [5]int32{2, 1, 0, 0, 3})
}
