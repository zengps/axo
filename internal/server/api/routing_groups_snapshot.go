package api

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

func (api *routingGroupsAPI) index(c *gin.Context) {
	if api.fallback == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no live routing orchestrator is registered"})
		return
	}
	index, err := api.fallback.RoutingGroupsIndex(api.requestContext(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	paths := make([]orchestrator.RoutingAPIPath, 0, len(api.paths))
	for _, runtime := range api.paths {
		paths = append(paths, runtime.Path)
	}
	sort.Slice(paths, func(i, j int) bool { return paths[i].ID < paths[j].ID })
	index.APIPaths = paths
	c.JSON(http.StatusOK, index)
}

func (api *routingGroupsAPI) preview(c *gin.Context) {
	var input orchestrator.RoutingPreviewRequest
	if !decodeRoutingGroupBody(c, 64<<10, &input) {
		return
	}
	if input.PromptTokens != nil && *input.PromptTokens < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "prompt_tokens must be nonnegative"})
		return
	}
	runtime, ok := api.paths[input.APIPath]
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown api_path"})
		return
	}
	ctx := api.requestContext(c)
	projectID, hasProject := contexts.GetProjectID(ctx)
	if input.APIKeyID != nil {
		if !hasProject || projectID <= 0 || api.client == nil || *input.APIKeyID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "valid project and api_key_id are required"})
			return
		}
		key, err := api.client.APIKey.Query().Where(apikey.IDEQ(*input.APIKeyID), apikey.ProjectIDEQ(projectID), apikey.StatusEQ(apikey.StatusEnabled)).WithProject().Only(ctx)
		if err != nil || key.DeletedAt != 0 || key.Edges.Project == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "api key is not in the current project scope"})
			return
		}
		ctx = contexts.WithAPIKey(ctx, key)
	}
	if input.TraceID != nil {
		if !hasProject || projectID <= 0 || api.traceService == nil || strings.TrimSpace(*input.TraceID) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "trace validation requires project scope and a nonempty trace_id"})
			return
		}
		trace, err := api.traceService.GetTraceByID(ctx, strings.TrimSpace(*input.TraceID), projectID)
		if err != nil || trace == nil || trace.ProjectID != projectID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "trace is not in the current project scope"})
			return
		}
		ctx = contexts.WithTrace(ctx, trace)
	}
	if input.ThreadID != nil {
		if !hasProject || projectID <= 0 || api.threadService == nil || strings.TrimSpace(*input.ThreadID) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "thread validation requires project scope and a nonempty thread_id"})
			return
		}
		thread, err := api.threadService.GetThreadByID(ctx, strings.TrimSpace(*input.ThreadID), projectID)
		if err != nil || thread == nil || thread.ProjectID != projectID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "thread is not in the current project scope"})
			return
		}
		if trace, ok := contexts.GetTrace(ctx); ok && trace != nil && trace.ThreadID != 0 && trace.ThreadID != thread.ID {
			c.JSON(http.StatusBadRequest, gin.H{"error": "trace and thread do not belong to the same routing scope"})
			return
		}
		ctx = contexts.WithThread(ctx, thread)
	}
	input.APIFormat, input.RequestType = runtime.APIFormat, runtime.RequestType
	result, err := runtime.Orchestrator.PreviewRouting(ctx, input)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if hasProject {
		start := time.Now()
		if err := api.attachGroupHealth(ctx, projectID, result); err != nil {
			// The native preview succeeded. Only its optional history is unavailable.
			result.RecentHealthUnavailable = true
			log.Warn(ctx, "Routing preview recent history unavailable", log.Duration("elapsed", time.Since(start)), log.Cause(err))
		}
	}
	result.APIPath = runtime.Path.Path
	c.JSON(http.StatusOK, result)
}
