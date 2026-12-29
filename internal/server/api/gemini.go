package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"go.uber.org/fx"

	entprivacy "github.com/looplj/axonhub/internal/ent/privacy"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/gemini"
)

type GeminiHandlersParams struct {
	fx.In

	ChannelService              *biz.ChannelService
	ModelService                *biz.ModelService
	DefaultSelector             *orchestrator.DefaultSelector
	RequestService              *biz.RequestService
	SystemService               *biz.SystemService
	UsageLogService             *biz.UsageLogService
	PromptService               *biz.PromptService
	PromptProtectionRuleService *biz.PromptProtectionRuleService
	QuotaService                *biz.QuotaService
	HttpClient                  *httpclient.HttpClient
	LiveStreamRegistry          *biz.LiveStreamRegistry
	ChannelLimiterManager       *orchestrator.ChannelLimiterManager
	ProviderQuotaStatusProvider orchestrator.ProviderQuotaStatusProvider
}

type GeminiHandlers struct {
	ChannelService         *biz.ChannelService
	ModelService           *biz.ModelService
	ChatCompletionHandlers *ChatCompletionHandlers
}

func NewGeminiHandlers(params GeminiHandlersParams) *GeminiHandlers {
	return &GeminiHandlers{
		ChatCompletionHandlers: NewChatCompletionHandlers(
			orchestrator.NewChatCompletionOrchestrator(
				params.ChannelService,
				params.DefaultSelector,
				params.RequestService,
				params.HttpClient,
				gemini.NewInboundTransformer(),
				params.SystemService,
				params.UsageLogService,
				params.PromptService,
				params.QuotaService,
				params.PromptProtectionRuleService,
				params.LiveStreamRegistry,
				params.ChannelLimiterManager,
				params.ProviderQuotaStatusProvider,
			),
		),
		ChannelService: params.ChannelService,
		ModelService:   params.ModelService,
	}
}

func (handlers *GeminiHandlers) GenerateContent(c *gin.Context) {
	alt := c.Query("alt")
	switch alt {
	case "sse":
		handlers.ChatCompletionHandlers.WithStreamWriter(writeGeminiSSEStream).ChatCompletion(c)
	default:
		handlers.ChatCompletionHandlers.WithStreamWriter(WriteGeminiStream).ChatCompletion(c)
	}
}

func writeGeminiSSEStream(c *gin.Context, stream streams.Stream[*httpclient.StreamEvent]) {
	if !isInterceptedResultStream(stream) {
		WriteSSEStream(c, stream)
		return
	}
	WriteSSEStreamWithErrorFormatter(c, stream, func(ctx context.Context, err error) any {
		failure := gemini.NewInboundTransformer().TransformError(ctx, normalizeStatuslessUpstreamError(err))
		return json.RawMessage(failure.Body)
	})
}

func WriteGeminiStream(c *gin.Context, stream streams.Stream[*httpclient.StreamEvent]) {
	ctx := c.Request.Context()
	clientDisconnected := false

	defer func() {
		if clientDisconnected {
			log.Warn(ctx, "Client disconnected")
		}
	}()

	intercepted := isInterceptedResultStream(stream)
	c.Header("Content-Type", "application/json; charset=UTF-8")
	if !intercepted {
		_, _ = c.Writer.WriteString("[")
	}
	first := true

	for {
		if ctx.Err() != nil {
			clientDisconnected = true
			if intercepted {
				writeClientTransportFailure(c, context.Cause(ctx))
			}
			return
		}
		if !stream.Next() {
			if err := stream.Err(); err != nil {
				log.Error(ctx, "Error in stream", log.Cause(err))
				if errors.Is(err, orchestrator.ErrClientTransportOnly) {
					writeClientTransportFailure(c, err)
					return
				}
				if intercepted {
					// Safety/local refusals stay recognizable native errors, not a
					// synthetic successful array or an operational placeholder.
					failure := gemini.NewInboundTransformer().TransformError(ctx, normalizeStatuslessUpstreamError(err))
					if first {
						c.Data(failure.StatusCode, "application/json; charset=UTF-8", failure.Body)
					} else {
						if _, err := c.Writer.WriteString(","); err != nil {
							return
						}
						if _, err := c.Writer.Write(failure.Body); err != nil {
							return
						}
						_, _ = c.Writer.WriteString("]")
					}
					return
				}
			}
			_, _ = c.Writer.WriteString("]")
			return
		}

		cur := stream.Current()
		prefix := ","
		if first {
			prefix = ""
			if intercepted {
				prefix = "["
			}
		}
		if _, err := c.Writer.WriteString(prefix); err != nil {
			clientDisconnected = true
			return
		}
		if _, err := c.Writer.Write(cur.Data); err != nil {
			clientDisconnected = true
			return
		}
		first = false
		log.Debug(ctx, "write stream event", log.Any("event", cur))
		c.Writer.Flush()
	}
}

// GeminiModel represents a model in the list models response.
type GeminiModel struct {
	Name                       string   `json:"name"`
	BaseModelID                string   `json:"baseModelId"`
	Version                    string   `json:"version"`
	DisplayName                string   `json:"displayName"`
	Description                string   `json:"description"`
	SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
}

// ListModels returns all available Gemini models.
// This endpoint is compatible with Gemini's /v1/models API.
// It uses QueryAllChannelModels setting from system config to determine model source.
func (handlers *GeminiHandlers) ListModels(c *gin.Context) {
	ctx := c.Request.Context()

	models, err := handlers.ModelService.ListEnabledModels(ctx)
	if err != nil {
		status := http.StatusInternalServerError
		errorStatus := "internal_server_error"
		if errors.Is(err, entprivacy.Deny) || errors.Is(err, biz.ErrManagedRouteDenied) {
			status = http.StatusForbidden
			errorStatus = "permission_error"
		}
		_ = c.Error(err)
		c.JSON(status, gemini.GeminiError{
			Error: gemini.ErrorDetail{
				Message: err.Error(),
				Code:    status,
				Status:  errorStatus,
			},
		})

		return
	}

	geminiModels := make([]GeminiModel, 0, len(models))
	for i, model := range models {
		geminiModels = append(geminiModels, GeminiModel{
			Name:                       "models/" + model.ID,
			BaseModelID:                model.ID,
			Version:                    fmt.Sprintf("%s-%d", model.ID, i),
			DisplayName:                model.DisplayName,
			Description:                model.DisplayName,
			SupportedGenerationMethods: []string{"generateContent", "streamGenerateContent"},
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"models": geminiModels,
	})
}
