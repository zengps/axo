package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
)

type routingPathRuntime struct {
	Path         orchestrator.RoutingAPIPath
	Orchestrator *orchestrator.ChatCompletionOrchestrator
	APIFormat    llm.APIFormat
	RequestType  llm.RequestType
}

type RoutingGroupsParams struct {
	Client         *ent.Client
	ChannelService *biz.ChannelService
	SystemService  *biz.SystemService
	TraceService   *biz.TraceService
	ThreadService  *biz.ThreadService
	OpenAI         *OpenAIHandlers
	Anthropic      *AnthropicHandlers
	Gemini         *GeminiHandlers
	Doubao         *DoubaoHandlers
	Jina           *JinaHandlers
}

type routingGroupsAPI struct {
	client         *ent.Client
	channelService *biz.ChannelService
	traceService   *biz.TraceService
	threadService  *biz.ThreadService
	paths          map[string]routingPathRuntime
	fallback       *orchestrator.ChatCompletionOrchestrator
	healthMu       sync.Mutex
	healthActive   int
	healthInFlight map[string]struct{}
}
func RegisterRoutingGroups(group *gin.RouterGroup, params RoutingGroupsParams) {
	api := newRoutingGroupsAPI(params)
	scoped := group.Group("/axo/groups")
	scoped.Use(routingGroupsOwner)
	scoped.GET("", api.index)
	scoped.GET("/recent", api.recent)
	scoped.POST("/preview", api.preview)
	scoped.PUT("/participation", api.participation)
}

func newRoutingGroupsAPI(params RoutingGroupsParams) *routingGroupsAPI {
	api := &routingGroupsAPI{
		client:         params.Client,
		channelService: params.ChannelService,
		traceService:   params.TraceService,
		threadService:  params.ThreadService,
		paths:          make(map[string]routingPathRuntime),
	}
	add := func(id, label, path string, o *orchestrator.ChatCompletionOrchestrator, format llm.APIFormat, typ llm.RequestType) {
		if o == nil {
			return
		}
		api.paths[id] = routingPathRuntime{Path: orchestrator.RoutingAPIPath{ID: id, Label: label, Path: path}, Orchestrator: o, APIFormat: format, RequestType: typ}
		if api.fallback == nil {
			api.fallback = o
		}
	}
	if params.OpenAI != nil {
		add("openai_chat", "OpenAI Chat Completions", "/v1/chat/completions", routingOrchestrator(params.OpenAI.ChatCompletionHandlers), llm.APIFormatOpenAIChatCompletion, llm.RequestTypeChat)
		add("openai_completions", "OpenAI Completions", "/v1/completions", routingOrchestrator(params.OpenAI.CompletionHandlers), llm.APIFormatOpenAICompletion, llm.RequestTypeCompletion)
		add("openai_responses", "OpenAI Responses", "/v1/responses", routingOrchestrator(params.OpenAI.ResponseCompletionHandlers), llm.APIFormatOpenAIResponse, llm.RequestTypeChat)
		add("openai_responses_compact", "OpenAI Compact Responses", "/v1/responses/compact", routingOrchestrator(params.OpenAI.CompactHandlers), llm.APIFormatOpenAIResponseCompact, llm.RequestTypeCompact)
		add("openai_embeddings", "OpenAI Embeddings", "/v1/embeddings", routingOrchestrator(params.OpenAI.EmbeddingHandlers), llm.APIFormatOpenAIEmbedding, llm.RequestTypeEmbedding)
		add("openai_moderations", "OpenAI Moderations", "/v1/moderations", routingOrchestrator(params.OpenAI.ModerationHandlers), llm.APIFormatOpenAIModeration, llm.RequestTypeModeration)
		add("openai_alpha_search", "OpenAI Alpha Search", "/v1/alpha/search", routingOrchestrator(params.OpenAI.AlphaSearchHandlers), llm.APIFormatOpenAIAlphaSearch, llm.RequestTypeAlphaSearch)
		add("openai_images", "OpenAI Image Generations", "/v1/images/generations", routingOrchestrator(params.OpenAI.ImageGenerationHandlers), llm.APIFormatOpenAIImageGeneration, llm.RequestTypeImage)
		add("openai_image_edits", "OpenAI Image Edits", "/v1/images/edits", routingOrchestrator(params.OpenAI.ImageEditHandlers), llm.APIFormatOpenAIImageEdit, llm.RequestTypeImage)
		add("openai_videos", "OpenAI Videos", "/v1/videos", routingOrchestrator(params.OpenAI.VideoHandlers), llm.APIFormatOpenAIVideo, llm.RequestTypeVideo)
		add("openai_speech", "OpenAI Speech", "/v1/audio/speech", routingOrchestrator(params.OpenAI.SpeechHandlers), llm.APIFormatOpenAISpeech, llm.RequestTypeSpeech)
		add("openai_transcriptions", "OpenAI Transcriptions", "/v1/audio/transcriptions", routingOrchestrator(params.OpenAI.TranscriptionHandlers), llm.APIFormatOpenAITranscription, llm.RequestTypeTranscription)
		add("openai_translations", "OpenAI Translations", "/v1/audio/translations", routingOrchestrator(params.OpenAI.TranslationHandlers), llm.APIFormatOpenAITranslation, llm.RequestTypeTranslation)
	}
	if params.Anthropic != nil {
		add("anthropic_messages", "Anthropic Messages", "/v1/messages", routingOrchestrator(params.Anthropic.ChatCompletionHandlers), llm.APIFormatAnthropicMessage, llm.RequestTypeChat)
		add("anthropic_messages_native", "Anthropic Messages", "/anthropic/v1/messages", routingOrchestrator(params.Anthropic.ChatCompletionHandlers), llm.APIFormatAnthropicMessage, llm.RequestTypeChat)
	}
	if params.Jina != nil {
		add("jina_rerank", "Jina Rerank", "/v1/rerank", routingOrchestrator(params.Jina.RerankHandlers), llm.APIFormatJinaRerank, llm.RequestTypeRerank)
		add("jina_embeddings", "Jina Embeddings", "/jina/v1/embeddings", routingOrchestrator(params.Jina.EmbeddingHandlers), llm.APIFormatJinaEmbedding, llm.RequestTypeEmbedding)
		add("jina_rerank_native", "Jina Rerank", "/jina/v1/rerank", routingOrchestrator(params.Jina.RerankHandlers), llm.APIFormatJinaRerank, llm.RequestTypeRerank)
	}
	if params.Doubao != nil {
		add("doubao_video", "Doubao Video", "/doubao/v3/contents/generations/tasks", params.Doubao.CreateOrchestrator, llm.APIFormatSeedanceVideo, llm.RequestTypeVideo)
	}
	if params.Gemini != nil {
		add("gemini_models", "Gemini Models", "/gemini/:gemini-api-version/models/*action", routingOrchestrator(params.Gemini.ChatCompletionHandlers), llm.APIFormatGeminiContents, llm.RequestTypeChat)
		add("gemini_models_v1beta", "Gemini Models", "/v1beta/models/*action", routingOrchestrator(params.Gemini.ChatCompletionHandlers), llm.APIFormatGeminiContents, llm.RequestTypeChat)
	}
	return api
}

func routingOrchestrator(handler *ChatCompletionHandlers) *orchestrator.ChatCompletionOrchestrator {
	if handler == nil {
		return nil
	}
	return handler.ChatCompletionOrchestrator
}

func routingGroupsOwner(c *gin.Context) {
	owner, ok := contexts.GetUser(c.Request.Context())
	if !ok || owner == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	if !owner.IsOwner || owner.Status != user.StatusActivated || owner.DeletedAt != 0 {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "an activated system owner is required"})
		return
	}
	c.Next()
}

func (api *routingGroupsAPI) requestContext(c *gin.Context) context.Context {
	ctx := c.Request.Context()
	if api.client != nil {
		return ent.NewContext(ctx, api.client)
	}
	return ctx
}

func decodeRoutingGroupBody(c *gin.Context, maxBytes int64, dst any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body: " + err.Error()})
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "request must contain exactly one JSON object"})
		return false
	}
	return true
}
