package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/thread"
	"github.com/looplj/axonhub/internal/ent/trace"
)

type routingRecentExecution struct {
	ExecutionID int    `json:"execution_id"`
	ChannelID   int    `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	Model       string `json:"model"`
	Status      string `json:"status"`
}

type routingRecentRequest struct {
	RequestID  int                      `json:"request_id"`
	CreatedAt  time.Time                `json:"created_at"`
	Status     string                   `json:"status"`
	APIKeyID   int                      `json:"api_key_id"`
	APIKeyName string                   `json:"api_key_name"`
	APIPath    string                   `json:"api_path"`
	Stream     bool                     `json:"stream"`
	TraceID    *string                  `json:"trace_id"`
	ThreadID   *string                  `json:"thread_id"`
	Executions []routingRecentExecution `json:"executions"`
}

// recent exposes routing metadata only. Explicit projections on every edge
// keep request bodies, headers, upstream URLs and credentials out of memory as
// well as out of the response. Owner authorization is shared with the group.
func (api *routingGroupsAPI) recent(c *gin.Context) {
	ctx := c.Request.Context()
	projectID, ok := contexts.GetProjectID(ctx)
	if !ok || projectID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid project scope is required"})
		return
	}
	model := c.Query("inbound_model")
	if strings.TrimSpace(model) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "inbound_model is required"})
		return
	}
	if api.client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "routing database is unavailable"})
		return
	}
	ctx = ent.NewContext(ctx, api.client)
	rows, err := api.queryRecentRequests(ctx, projectID, model)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read recent routing metadata"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"requests": api.recentRequestViews(rows)})
}

func (api *routingGroupsAPI) queryRecentRequests(ctx context.Context, projectID int, model string) ([]*ent.Request, error) {
	// A rare/empty group must not retain a shared SQLite connection indefinitely.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	q := api.client.Request.Query()
	if api.client.Driver().Dialect() == dialect.SQLite {
		q.Modify(func(s *sql.Selector) {
			// Ent also adds its own (unhinted) project predicate to requests.
			// Drive from ordered candidate IDs: LIMIT -1 limits no rows and
			// prevents SQLite from flattening the ID scan into a project/date
			// sort. All Ent privacy predicates still apply to the original row
			// before the outer LIMIT 12. No particular index is required.
			s.FromExpr(sql.Expr(`(SELECT id FROM requests WHERE unlikely(model_id = ?) AND source = ? AND likely(project_id = ?)
				ORDER BY id DESC LIMIT -1) AS candidate CROSS JOIN requests ON requests.id = candidate.id`, model, request.SourceAPI, projectID))
			s.OrderBy(sql.Desc("`candidate`.`id`"))
		})
	} else {
		q.Where(request.ProjectIDEQ(projectID), request.ModelIDEQ(model), request.SourceEQ(request.SourceAPI)).Order(ent.Desc(request.FieldID))
	}
	return q.Limit(12).
		WithAPIKey(func(q *ent.APIKeyQuery) {
			q.Where(apikey.ProjectIDEQ(projectID)).Select(apikey.FieldID, apikey.FieldName)
		}).
		WithTrace(func(q *ent.TraceQuery) {
			q.Where(trace.ProjectIDEQ(projectID)).Select(trace.FieldID, trace.FieldTraceID, trace.FieldThreadID)
			q.WithThread(func(q *ent.ThreadQuery) {
				q.Where(thread.ProjectIDEQ(projectID)).Select(thread.FieldID, thread.FieldThreadID)
			})
		}).
		WithExecutions(func(q *ent.RequestExecutionQuery) {
			q.Where(requestexecution.ProjectIDEQ(projectID)).Order(ent.Asc(requestexecution.FieldID)).
				Select(requestexecution.FieldID, requestexecution.FieldRequestID, requestexecution.FieldChannelID, requestexecution.FieldModelID, requestexecution.FieldStatus)
			q.WithChannel(func(q *ent.ChannelQuery) {
				q.Select(channel.FieldID, channel.FieldName)
			})
		}).
		Select(request.FieldID, request.FieldCreatedAt, request.FieldStatus, request.FieldAPIKeyID, request.FieldFormat, request.FieldStream, request.FieldTraceID).
		All(ctx)
}

func (api *routingGroupsAPI) recentRequestViews(rows []*ent.Request) []routingRecentRequest {
	requests := make([]routingRecentRequest, 0, len(rows))
	for _, row := range rows {
		item := routingRecentRequest{
			RequestID: row.ID, CreatedAt: row.CreatedAt, Status: string(row.Status),
			APIKeyID: row.APIKeyID, APIPath: api.canonicalRoutingPath(row.Format), Stream: row.Stream,
			Executions: make([]routingRecentExecution, 0, len(row.Edges.Executions)),
		}
		if key := row.Edges.APIKey; key != nil {
			item.APIKeyName = key.Name
		}
		if trace := row.Edges.Trace; trace != nil {
			item.TraceID = &trace.TraceID
			if thread := trace.Edges.Thread; thread != nil {
				item.ThreadID = &thread.ThreadID
			}
		}
		for _, execution := range row.Edges.Executions {
			attempt := routingRecentExecution{ExecutionID: execution.ID, ChannelID: execution.ChannelID, Model: execution.ModelID, Status: string(execution.Status)}
			if channel := execution.Edges.Channel; channel != nil {
				attempt.ChannelName = channel.Name
			}
			item.Executions = append(item.Executions, attempt)
		}
		requests = append(requests, item)
	}
	return requests
}

// Stored formats identify a protocol, not the original URL alias. Return a live
// registry ID accepted by preview, preferring its shortest non-native path.
// Unknown/unregistered formats stay empty rather than inventing a usable route.
func (api *routingGroupsAPI) canonicalRoutingPath(format string) string {
	selectedID, shortestPath := "", 0
	for _, runtime := range api.paths {
		if string(runtime.APIFormat) != format || strings.Contains(runtime.Path.ID, "native") {
			continue
		}
		pathLength := len(runtime.Path.Path)
		if selectedID == "" || pathLength < shortestPath || (pathLength == shortestPath && runtime.Path.ID < selectedID) {
			selectedID, shortestPath = runtime.Path.ID, pathLength
		}
	}
	return selectedID
}
