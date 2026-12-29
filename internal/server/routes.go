package server

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"go.uber.org/fx"

	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/axobench"
	"github.com/looplj/axonhub/internal/axomonitor"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/server/api"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/gql"
	"github.com/looplj/axonhub/internal/server/gql/openapi"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/internal/server/static"
	"github.com/looplj/axonhub/llm/httpclient"
)

type Handlers struct {
	fx.In

	Graphql        *gql.GraphqlHandler
	OpenAPIGraphql *openapi.GraphqlHandler
	OpenAI         *api.OpenAIHandlers
	Doubao         *api.DoubaoHandlers
	Anthropic      *api.AnthropicHandlers
	Gemini         *api.GeminiHandlers
	AiSDK          *api.AiSDKHandlers
	Playground     *api.PlaygroundHandlers
	System         *api.SystemHandlers
	Auth           *api.AuthHandlers
	Invitation     *api.InvitationHandlers
	Jina           *api.JinaHandlers
	Codex          *api.CodexHandlers
	XAI            *api.XAIHandlers
	ClaudeCode     *api.ClaudeCodeHandlers
	Antigravity    *api.AntigravityHandlers
	Copilot        *api.CopilotHandlers
	RequestContent *api.RequestContentHandlers
	OIDC           *api.OIDCHandlers
	RequestPreview *api.RequestPreviewHandlers
}

type Services struct {
	fx.In

	Lifecycle                   fx.Lifecycle
	TraceService                *biz.TraceService
	ThreadService               *biz.ThreadService
	AuthService                 *biz.AuthService
	SystemService               *biz.SystemService
	ChannelService              *biz.ChannelService
	RequestService              *biz.RequestService
	UsageLogService             *biz.UsageLogService
	ReferencePriceService       *biz.ReferencePriceService
	PromptProtectionRuleService *biz.PromptProtectionRuleService
	HTTPClient                  *httpclient.HttpClient
}

func SetupRoutes(server *Server, handlers Handlers, client *ent.Client, services Services, ipAccessControl *middleware.IPAccessControlConfig) error {
	managedRecipients := biz.ManagedRecipientAccessEnabled()
	if managedRecipients && services.AuthService.AllowNoAuth {
		return fmt.Errorf("managed recipient access requires API key authentication; disable allow_no_auth")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if err := axo.Initialize(filepath.Join(filepath.Dir(executable), "data", "egress")); err != nil {
		return err
	}
	if err := axo.MigrateLegacyChannels(context.Background(), client); err != nil {
		axo.Shutdown()
		return fmt.Errorf("migrate axo channel settings: %w", err)
	}
	if err := services.ChannelService.ReloadEnabledChannelsCache(context.Background()); err != nil {
		axo.Shutdown()
		return fmt.Errorf("refresh migrated axo channel settings: %w", err)
	}
	services.Lifecycle.Append(fx.Hook{OnStop: func(context.Context) error {
		axo.Shutdown()
		return nil
	}})
	if err := services.ChannelService.GroupFailover.OpenCheckHistory(filepath.Join(filepath.Dir(executable), "data", "channel-checks.json")); err != nil {
		slog.Warn("channel check history unavailable; using memory only", "error", err)
	}
	tester := orchestrator.NewTestChannelOrchestrator(services.ChannelService, services.RequestService,
		services.SystemService, services.UsageLogService, services.PromptProtectionRuleService, services.HTTPClient)
	monitor, err := axomonitor.New(filepath.Join(filepath.Dir(executable), "data"), axomonitor.Dependencies{
		Client: client, ChannelService: services.ChannelService, Tester: tester,
	})
	if err != nil {
		axo.Shutdown()
		return err
	}
	// The local monitor is available on every instance. Native jobs still use the host scheduler's pause.
	handlers.System.Capabilities.Monitor = true
	handlers.System.Capabilities.ManagedRecipients = managedRecipients
	handlers.System.Capabilities.PriceRefreshPaused = os.Getenv("AXO_PAUSE_SCHEDULED_TASKS") == "1"
	services.Lifecycle.Append(fx.Hook{
		OnStart: monitor.Start,
		OnStop:  func(context.Context) error { return monitor.Close() },
	})
	// IP 访问控制 - 全局最优先，拦截所有请求包括静态文件
	server.Use(middleware.WithIPAccessControl(ipAccessControl))

	// Serve static frontend files
	server.NoRoute(static.Handler())

	server.Use(middleware.AccessLog())
	server.Use(middleware.WithEntClient(client))
	server.Use(middleware.WithLoggingTracing(server.Config.Trace))
	server.Use(middleware.WithMetrics())

	// Setup CORS middleware at server level if enabled
	if server.Config.CORS.Enabled {
		corsConfig := cors.DefaultConfig()
		corsConfig.AllowOrigins = server.Config.CORS.AllowedOrigins
		corsConfig.AllowMethods = server.Config.CORS.AllowedMethods
		corsConfig.AllowHeaders = server.Config.CORS.AllowedHeaders
		corsConfig.ExposeHeaders = server.Config.CORS.ExposedHeaders
		corsConfig.AllowCredentials = server.Config.CORS.AllowCredentials
		corsConfig.MaxAge = server.Config.CORS.MaxAge

		corsHandler := cors.New(corsConfig)
		server.Use(corsHandler)
		server.OPTIONS("*any", corsHandler)
	}

	publicGroup := server.Group("", middleware.WithTimeout(server.Config.RequestTimeout))
	{
		// Favicon API - DO NOT AUTH
		publicGroup.GET("/favicon", handlers.System.GetFavicon)
		// Health check endpoint - no authentication required
		publicGroup.GET("/health", handlers.System.Health)
		publicGroup.GET("/auth/invitations/:token", handlers.Invitation.Get)
		publicGroup.POST("/auth/invitations/:token/register", handlers.Invitation.Register)
	}

	unSecureAdminGroup := server.Group("/admin", middleware.WithTimeout(server.Config.RequestTimeout))
	{
		// System Status and Initialize - DO NOT AUTH
		unSecureAdminGroup.GET("/system/status", handlers.System.GetSystemStatus)
		unSecureAdminGroup.POST("/system/initialize", handlers.System.InitializeSystem)
		// User Login - DO NOT AUTH
		unSecureAdminGroup.POST("/auth/signin", handlers.Auth.SignIn)
	}

	oauthGroup := server.Group("/oauth", middleware.WithTimeout(server.Config.RequestTimeout))
	{
		handlers.OIDC.RegisterRoutes(oauthGroup)
	}

	adminGroup := server.Group("/admin", middleware.WithJWTAuth(services.AuthService), middleware.WithProjectID())
	api.RegisterRoutingGroups(adminGroup, api.RoutingGroupsParams{
		Client:         client,
		ChannelService: services.ChannelService,
		SystemService:  services.SystemService,
		TraceService:   services.TraceService,
		ThreadService:  services.ThreadService,
		OpenAI:         handlers.OpenAI,
		Anthropic:      handlers.Anthropic,
		Gemini:         handlers.Gemini,
		Doubao:         handlers.Doubao,
		Jina:           handlers.Jina,
	})
	api.RegisterActiveWaitRoutes(adminGroup)
	api.RegisterModelAssociationRaw(adminGroup, client)
	api.RegisterReferencePrices(adminGroup, services.ReferencePriceService)
	axoAdminGroup := adminGroup.Group("/axo", middleware.WithGzip())
	axoAdminGroup.GET("/dashboard-range", middleware.WithTimeout(server.Config.RequestTimeout), api.DashboardRange(client, services.SystemService.TimeLocation))
	axo.RegisterRoutes(axoAdminGroup, client, services.ChannelService.UpdateChannelEgress, biz.EndpointDisplayFormats)
	if services.ChannelService != nil {
		axo.SetEnabledChannelProvider(func() []*ent.Channel {
			enabled := services.ChannelService.GetEnabledChannels()
			out := make([]*ent.Channel, 0, len(enabled))
			for _, ch := range enabled {
				if ch != nil && ch.Channel != nil {
					out = append(out, ch.Channel)
				}
			}
			return out
		})
	}
	axomonitor.RegisterRoutes(axoAdminGroup.Group("/monitor"), monitor)
	if !services.AuthService.AllowNoAuth {
		bench := axobench.New(filepath.Join(filepath.Dir(executable), "data", "bench"))
		api.RegisterBench(axoAdminGroup.Group("/bench"), client, services.ChannelService, handlers.Anthropic, handlers.OpenAI, bench)
		services.Lifecycle.Append(fx.Hook{OnStop: func(context.Context) error {
			bench.Close()
			return nil
		}})
	}
	if managedRecipients {
		api.RegisterManagedRecipients(adminGroup, client, services.AuthService.APIKeyService)
	}
	// 管理员路由 - 使用 JWT 认证
	{
		adminGroup.GET("/playground", middleware.WithTimeout(server.Config.RequestTimeout), func(c *gin.Context) {
			handlers.Graphql.Playground.ServeHTTP(c.Writer, c.Request)
		})
		adminGroup.POST("/graphql", middleware.WithTimeout(server.Config.RequestTimeout), middleware.WithGzip(), func(c *gin.Context) {
			handlers.Graphql.Graphql.ServeHTTP(c.Writer, c.Request)
		})
		adminGroup.POST("/invitations", handlers.Invitation.Create)

		adminGroup.POST("/codex/oauth/start", handlers.Codex.StartOAuth)
		adminGroup.POST("/codex/oauth/exchange", handlers.Codex.Exchange)
		adminGroup.POST("/codex/auth/decode", handlers.Codex.DecodeAuthJSON)
		adminGroup.POST("/xai/oauth/start", handlers.XAI.StartOAuth)
		adminGroup.POST("/xai/oauth/exchange", handlers.XAI.Exchange)
		adminGroup.POST("/xai/oauth/sso", handlers.XAI.DecodeSSO)

		adminGroup.POST("/claudecode/oauth/start", handlers.ClaudeCode.StartOAuth)
		adminGroup.POST("/claudecode/oauth/exchange", handlers.ClaudeCode.Exchange)

		adminGroup.POST("/antigravity/oauth/start", handlers.Antigravity.StartOAuth)
		adminGroup.POST("/antigravity/oauth/exchange", handlers.Antigravity.Exchange)

		adminGroup.POST("/copilot/oauth/start", handlers.Copilot.StartOAuth)
		adminGroup.POST("/copilot/oauth/poll", handlers.Copilot.PollOAuth)

		// OIDC Manual Linking
		adminGroup.GET("/oidc/link/:provider", handlers.OIDC.GetLinkAuthorizeURL)

		// Playground API with channel specification support
		adminGroup.POST(
			"/playground/chat",
			middleware.WithTimeout(server.Config.LLMRequestTimeout),
			middleware.WithSource(request.SourcePlayground),
			handlers.Playground.ChatCompletion,
		)

		adminGroup.GET(
			"/requests/:request_id/content",
			middleware.WithTimeout(server.Config.RequestTimeout),
			handlers.RequestContent.DownloadRequestContent,
		)
		adminGroup.GET(
			"/requests/:request_id/preview",
			handlers.RequestPreview.PreviewRequest,
		)
	}

	openAPIGroup := server.Group(
		"/openapi",
		middleware.WithIPBlocklist(services.SystemService),
		middleware.WithOpenAPIAuth(services.AuthService),
		middleware.WithTimeout(server.Config.RequestTimeout),
	)
	{
		openAPIGroup.POST("/v1/graphql", func(c *gin.Context) {
			handlers.OpenAPIGraphql.Graphql.ServeHTTP(c.Writer, c.Request)
		})
		openAPIGroup.GET("/v1/playground", func(c *gin.Context) {
			handlers.OpenAPIGraphql.Playground.ServeHTTP(c.Writer, c.Request)
		})

		openAPIGroup.POST("/webhook/echo", handlers.System.WebhookEcho)
	}

	apiAuthMiddlewares := []gin.HandlerFunc{
		middleware.WithIPBlocklist(services.SystemService),
		middleware.WithAPIKeyConfig(services.AuthService, nil),
	}
	apiMiddlewares := []gin.HandlerFunc{
		axo.IngressMiddleware(),
		middleware.WithSource(request.SourceAPI),
		middleware.WithThread(server.Config.Trace, services.ThreadService),
		middleware.WithTrace(server.Config.Trace, services.TraceService),
	}
	requestHold := middleware.WithRequestHold(func(ctx context.Context, path string) (context.Context, func()) {
		return orchestrator.BeginRequestLifecycle(ctx, path, services.SystemService)
	}, orchestrator.HasRequestHold)
	llmTimeout := middleware.WithConditionalTimeout(server.Config.LLMRequestTimeout, func(ctx context.Context, _ string) bool {
		return orchestrator.HasRequestHold(ctx)
	})
	apiGroup := server.Group("/", apiAuthMiddlewares...)
	apiGroup.Use(requestHold)
	apiGroup.Use(apiMiddlewares...)
	apiGroup.Use(llmTimeout)

	// WebSocket mode owns a long-lived connection and applies its processing
	// timeout per response.create event, so it must not inherit either the ordinary
	// single-request timeout or the HTTP pre-output window from apiGroup.
	responsesWebSocketGroup := server.Group("/", apiAuthMiddlewares...)
	responsesWebSocketGroup.Use(apiMiddlewares...)
	responsesWebSocketGroup.GET("/v1/responses", handlers.OpenAI.CreateResponseWebSocket(server.Config.LLMRequestTimeout))

	{
		openaiGroup := apiGroup.Group("/v1")
		openaiGroup.POST("/chat/completions", handlers.OpenAI.ChatCompletion)
		openaiGroup.POST("/completions", handlers.OpenAI.Completion)
		openaiGroup.POST("/responses/compact", handlers.OpenAI.CompactResponse)
		openaiGroup.POST("/responses", handlers.OpenAI.CreateResponse)
		openaiGroup.GET("/models", handlers.OpenAI.ListModels)
		openaiGroup.GET("/models/*model", handlers.OpenAI.RetrieveModel)
		openaiGroup.POST("/embeddings", handlers.OpenAI.CreateEmbedding)
		openaiGroup.POST("/moderations", handlers.OpenAI.CreateModeration)
		openaiGroup.POST("/alpha/search", handlers.OpenAI.CreateAlphaSearch)
		openaiGroup.POST("/images/generations", handlers.OpenAI.CreateImage)
		openaiGroup.POST("/images/edits", handlers.OpenAI.CreateImageEdit)
		openaiGroup.POST("/videos", handlers.OpenAI.CreateVideo)
		openaiGroup.GET("/videos/:id", handlers.OpenAI.GetVideo)
		openaiGroup.DELETE("/videos/:id", handlers.OpenAI.DeleteVideo)
		openaiGroup.POST("/audio/speech", handlers.OpenAI.CreateSpeech)
		openaiGroup.POST("/audio/transcriptions", handlers.OpenAI.CreateTranscription)
		openaiGroup.POST("/audio/translations", handlers.OpenAI.CreateTranslation)
		// DO NOT SUPPORT IMAGE VARIATION
		// openaiGroup.POST("/images/variations", handlers.OpenAI.CreateImageVariation)

		// OpenAI-compatible Anthropic endpoint
		openaiGroup.POST("/messages", handlers.Anthropic.CreateMessage)

		// Compatible with OpenAI API
		openaiGroup.POST("/rerank", handlers.Jina.Rerank)
	}

	{
		jinaGroup := apiGroup.Group("/jina/v1")
		jinaGroup.POST("/embeddings", handlers.Jina.CreateEmbedding)
		jinaGroup.POST("/rerank", handlers.Jina.Rerank)
	}

	{
		anthropicGroup := apiGroup.Group("/anthropic/v1")
		anthropicGroup.POST("/messages", handlers.Anthropic.CreateMessage)
		anthropicGroup.GET("/models", handlers.Anthropic.ListModels)
	}

	{
		doubaoGroup := apiGroup.Group("/doubao/v3")
		doubaoGroup.POST("/contents/generations/tasks", handlers.Doubao.CreateTask)
		doubaoGroup.GET("/contents/generations/tasks/:id", handlers.Doubao.GetTask)
		doubaoGroup.DELETE("/contents/generations/tasks/:id", handlers.Doubao.DeleteTask)
	}

	{
		registerGeminiRoutes := func(prefix string) {
			// Use Gemini's own key/IP gates. Only generateContent and
			// streamGenerateContent get B, after auth and before any body read.
			group := server.Group(prefix,
				middleware.WithIPBlocklist(services.SystemService),
				middleware.WithGeminiKeyAuth(services.AuthService),
				requestHold, llmTimeout,
				middleware.WithSource(request.SourceAPI),
				middleware.WithThread(server.Config.Trace, services.ThreadService),
				middleware.WithTrace(server.Config.Trace, services.TraceService),
			)
			group.POST("/models/*action", handlers.Gemini.GenerateContent)
			group.GET("/models", handlers.Gemini.ListModels)
		}
		registerGeminiRoutes("/gemini/:gemini-api-version")
		registerGeminiRoutes("/v1beta")
	}
	return nil
}
