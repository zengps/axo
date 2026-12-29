package api

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// BenchPin belongs to one locally authorized CLI run, including its tool turns.
// The caller owns authentication, the run deadline and cancellation.
type BenchPin struct {
	ChannelName string
	client      *ent.Client
	userID      int
	projectID   int
	sessionID   string
	path        string
	handler     ChatCompletionHandlers
}

// WithoutCancel alone retains both Ent's transactional client and the mutable
// contexts container (including trace, client key and selected upstream key).
// Keep only the run's lifetime and rebuild the authenticated scope per turn.
type benchLifetime struct{ context.Context }

func (benchLifetime) Value(any) any { return nil }

func benchContext(parent context.Context, client *ent.Client) (context.Context, int, int, error) {
	user, ok := contexts.GetUser(parent)
	projectID, scoped := contexts.GetProjectID(parent)
	if !ok || user.ID <= 0 || !scoped || projectID <= 0 {
		return nil, 0, 0, errors.New("channel test requires an authenticated user and project")
	}
	ctx := authz.NewUserContext(benchLifetime{parent}, user.ID)
	ctx = ent.NewContext(ctx, client)
	ctx = contexts.WithUser(ctx, user)
	ctx = contexts.WithProjectID(ctx, projectID)
	return contexts.WithSource(ctx, request.SourceTest), user.ID, projectID, nil
}

func NewBenchPin(ctx context.Context, client *ent.Client, anthropic *AnthropicHandlers, openai *OpenAIHandlers, channels *biz.ChannelService, channelID, model, cli string) (*BenchPin, error) {
	ctx, userID, projectID, err := benchContext(ctx, client)
	if err != nil {
		return nil, err
	}
	id, err := objects.ParseGUID(channelID)
	if err != nil || id.Type != ent.TypeChannel || id.ID <= 0 {
		return nil, errors.New("invalid channel ID")
	}
	var handler *ChatCompletionHandlers
	var path string
	switch cli {
	case "claude":
		path = "/v1/messages"
		if anthropic != nil {
			handler = anthropic.ChatCompletionHandlers
		}
	case "codex":
		path = "/v1/responses"
		if openai != nil {
			handler = openai.ResponseCompletionHandlers
		}
	default:
		return nil, errors.New("unsupported channel test CLI")
	}
	if handler == nil || handler.ChatCompletionOrchestrator == nil || channels == nil {
		return nil, errors.New("channel test service unavailable")
	}
	processor, row, err := handler.ChatCompletionOrchestrator.WithBenchChannel(ctx, channels, id, model)
	if err != nil {
		return nil, err
	}
	p := &BenchPin{
		ChannelName: row.Name, userID: userID, projectID: projectID,
		sessionID: uuid.NewString(), path: path, handler: *handler, client: client,
	}
	p.handler.ChatCompletionOrchestrator = processor
	p.handler.StreamWriter = func(c *gin.Context, events streams.Stream[*httpclient.StreamEvent]) {
		// This private loopback endpoint is not the public cross-origin API.
		c.Writer.Header().Del("Access-Control-Allow-Origin")
		writeSSEStream(c, events, FormatStreamError, handler.sseKeepAlive, handler.sseHeartbeatFormat)
	}
	return p, nil
}

var benchBetaFeatures = regexp.MustCompile(`^[a-z0-9_-]+(, *[a-z0-9_-]+)*$`)

// Serve has no caller-selectable URL, query, proxy or upstream credentials.
func (p *BenchPin) Serve(ctx context.Context, w http.ResponseWriter, headers http.Header, body []byte) {
	// Adapt the real writer without dispatching through public auth/routing or
	// copying the loopback request. The native presenter owns flush and Close.
	c, _ := gin.CreateTestContext(w)
	w.Header().Set("X-Should-Retry", "false")
	ctx, userID, projectID, err := benchContext(ctx, p.client)
	if err != nil || userID != p.userID || projectID != p.projectID {
		c.JSON(http.StatusForbidden, gin.H{"error": gin.H{"type": "permission_error", "message": "channel test scope changed"}})
		return
	}
	ctx = shared.WithSessionScope(ctx, "bench:"+p.sessionID)
	ctx = shared.WithSessionID(ctx, p.sessionID)
	if p.path == "/v1/responses" {
		ctx = shared.WithResponsesAPI(ctx)
	}
	c.Request = (&http.Request{Method: http.MethodPost}).WithContext(ctx)
	if contentType := headers.Get("Content-Type"); contentType != "" {
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil || mediaType != "application/json" {
			p.handler.writeChatCompletionResult(c, orchestrator.ChatCompletionResult{}, &llm.ResponseError{
				StatusCode: http.StatusUnsupportedMediaType,
				Detail:     llm.ErrorDetail{Type: "invalid_request_error", Message: "channel test requires JSON"},
			})
			return
		}
	}
	// Only forward protocol feature negotiation, never identity, session,
	// forwarding, authorization or transport headers from the CLI.
	safe := http.Header{"Content-Type": {"application/json"}}
	if p.path == "/v1/messages" {
		beta := strings.Join(headers.Values("Anthropic-Beta"), ",")
		if len(beta) <= 4096 && benchBetaFeatures.MatchString(beta) {
			safe.Set("Anthropic-Beta", beta)
		}
	}
	p.handler.ChatCompletionWithRequest(c, &httpclient.Request{Method: http.MethodPost, Path: p.path, Headers: safe, Body: body})
	c.Writer.WriteHeaderNow()
}
