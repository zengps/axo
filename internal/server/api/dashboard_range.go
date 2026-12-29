package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/xtime"
	"github.com/looplj/axonhub/internal/scopes"
)

type dashboardPoint struct {
	Date   string  `json:"date"`
	Count  int     `json:"count"`
	Tokens int64   `json:"tokens"`
	Cost   float64 `json:"cost"`
}

type dashboardSummary struct {
	TotalRequests      int              `json:"totalRequests"`
	SuccessfulRequests int              `json:"successfulRequests"`
	FailedRequests     int              `json:"failedRequests"`
	InputTokens        int64            `json:"inputTokens"`
	OutputTokens       int64            `json:"outputTokens"`
	CachedTokens       int64            `json:"cachedTokens"`
	TotalTokens        int64            `json:"totalTokens"`
	Trend              []dashboardPoint `json:"trend"`
}

// DashboardRange is system-wide like the dashboard resolvers. A project role
// alone must not grant this view, even when a project header is present.
func DashboardRange(client *ent.Client, location func(context.Context) *time.Location) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !requireSystemReader(c, scopes.ScopeReadDashboard) {
			return
		}
		ctx := c.Request.Context()
		loc := location(ctx)
		scope := c.Query("scope")
		period := xtime.GetCalendarPeriods(loc)
		var since time.Time
		switch scope {
		case "day":
			since = period.Today.Start
		case "week":
			since = period.ThisWeek.Start
		case "month":
			since = period.ThisMonth.Start
		case "allTime":
		default:
			JSONError(c, http.StatusBadRequest, errors.New("invalid dashboard scope"))
			return
		}
		result, err := authz.RunWithScopeDecision(ctx, scopes.ScopeReadDashboard, func(ctx context.Context) (dashboardSummary, error) {
			return readDashboardRange(ctx, client, loc, since, scope == "day")
		})
		if err != nil {
			log.Warn(ctx, "failed to read dashboard range", log.Cause(err))
			JSONError(c, http.StatusInternalServerError, errors.New("failed to load dashboard statistics"))
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, result)
	}
}

// UTC quarter hours align with local hour boundaries even for fractional UTC
// offsets. Convert the grouped instants in Go: applying today's offset to all
// rows misclassifies historical dates across DST, notably on SQLite.
func dashboardBucket(s *sql.Selector, field string) string {
	col := s.C(field)
	switch s.Dialect() {
	case dialect.SQLite:
		return fmt.Sprintf("CAST(strftime('%%s', substr(%s, 1, 19)) AS INTEGER) / 900", col)
	case dialect.MySQL:
		return fmt.Sprintf("TIMESTAMPDIFF(SECOND, '1970-01-01', %s) DIV 900", col)
	default:
		return fmt.Sprintf("CAST(FLOOR(EXTRACT(EPOCH FROM %s) / 900) AS BIGINT)", col)
	}
}

func readDashboardRange(ctx context.Context, client *ent.Client, loc *time.Location, since time.Time, hourly bool) (dashboardSummary, error) {
	var result dashboardSummary
	// Count logical requests independently of usage. Failed requests may have
	// no usage at all, and joining multiple charges would multiply requests.
	rq, uq := client.Request.Query(), client.UsageLog.Query()
	if !since.IsZero() {
		rq.Where(request.CreatedAtGTE(since))
		uq.Where(usagelog.CreatedAtGTE(since))
	}
	var requests []struct {
		Bucket  int64 `json:"bucket"`
		Total   int   `json:"total"`
		Success int   `json:"success"`
		Failed  int   `json:"failed"`
	}
	err := rq.Modify(func(s *sql.Selector) {
		s.Select(sql.As(dashboardBucket(s, request.FieldCreatedAt), "bucket"),
			sql.As("COUNT(*)", "total"),
			sql.As("SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END)", "success"),
			sql.As("SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END)", "failed")).GroupBy("bucket")
	}).Scan(ctx, &requests)
	if err != nil {
		return result, err
	}
	var usage []struct {
		Bucket int64   `json:"bucket"`
		Input  int64   `json:"input_tokens"`
		Output int64   `json:"output_tokens"`
		Cached int64   `json:"cached_tokens"`
		Tokens int64   `json:"tokens"`
		Cost   float64 `json:"cost"`
	}
	err = uq.Modify(func(s *sql.Selector) {
		s.Select(sql.As(dashboardBucket(s, usagelog.FieldCreatedAt), "bucket"),
			sql.As(sql.Sum(usagelog.FieldPromptTokens), "input_tokens"),
			sql.As(sql.Sum(usagelog.FieldCompletionTokens), "output_tokens"),
			sql.As("COALESCE(SUM(prompt_cached_tokens), 0)", "cached_tokens"),
			sql.As(sql.Sum(usagelog.FieldTotalTokens), "tokens"),
			sql.As("COALESCE(SUM(total_cost), 0)", "cost")).GroupBy("bucket")
	}).Scan(ctx, &usage)
	if err != nil {
		return result, err
	}
	layout := time.DateOnly
	if hourly {
		layout = "15"
	}
	result.Trend = make([]dashboardPoint, 0)
	index := make(map[string]int)
	point := func(bucket int64) *dashboardPoint {
		date := time.Unix(bucket*900, 0).In(loc).Format(layout)
		i, ok := index[date]
		if !ok {
			i = len(result.Trend)
			index[date] = i
			result.Trend = append(result.Trend, dashboardPoint{Date: date})
		}
		return &result.Trend[i]
	}
	for _, r := range requests {
		result.TotalRequests += r.Total
		result.SuccessfulRequests += r.Success
		result.FailedRequests += r.Failed
		point(r.Bucket).Count += r.Total
	}
	for _, u := range usage {
		result.InputTokens += u.Input
		result.OutputTokens += u.Output
		result.CachedTokens += u.Cached
		result.TotalTokens += u.Tokens
		p := point(u.Bucket)
		p.Tokens += u.Tokens
		p.Cost += u.Cost
	}
	slices.SortFunc(result.Trend, func(a, b dashboardPoint) int { return strings.Compare(a.Date, b.Date) })
	return result, nil
}
