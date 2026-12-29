package api

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

const (
	recentHealthBatch         = 32
	recentHealthMaxChannels   = 8 * recentHealthBatch
	recentHealthBudget        = 500 * time.Millisecond
	recentHealthMaxConcurrent = 2
)

type groupHealthTarget struct {
	index, channel int
	models         []string
}

// Read the last terminal attempt per request on this target. A failed retry
// followed by success is one recovered request, not several independent votes.
// The window bounds the terminal update, not creation, so a long request that
// just finished is counted even when it started before the window. Start from
// the (channel_id,updated_at,id) index newest first and stop at the 48th match;
// a same-request later terminal attempt on this target supersedes the row.
func groupHealthQuery(dbDialect string, targets []groupHealthTarget, project int, apiKeyID *int, model string, at time.Time) (string, []any) {
	var q strings.Builder
	args := make([]any, 0, len(targets)*10)
	param := func(v any) string {
		args = append(args, v)
		if dbDialect == dialect.Postgres {
			return "$" + strconv.Itoa(len(args))
		}
		return "?"
	}
	start := at.UTC().Add(-24 * time.Hour)
	end := at.UTC()
	q.WriteString(`SELECT target,updated_at,id,status,stream,metrics_latency_ms,metrics_first_token_latency_ms FROM (`)
	for i, target := range targets {
		if i != 0 {
			q.WriteString(" UNION ALL ")
		}
		q.WriteString(`SELECT * FROM (SELECT ` + strconv.Itoa(target.index) + ` AS target,e.updated_at,e.id,e.status,e.stream,e.metrics_latency_ms,e.metrics_first_token_latency_ms
			FROM request_executions AS e WHERE e.channel_id=` + param(target.channel) + ` AND e.updated_at>=` + param(start) + ` AND e.updated_at<=` + param(end) + `
			AND e.project_id=` + param(project) + ` AND e.status IN ('completed','failed','canceled')`)
		inModels := func(alias string) {
			if len(target.models) == 0 {
				return
			}
			q.WriteString(` AND ` + alias + `.model_id IN (`)
			for j, actual := range target.models {
				if j > 0 {
					q.WriteByte(',')
				}
				q.WriteString(param(actual))
			}
			q.WriteByte(')')
		}
		inModels("e")
		q.WriteString(` AND EXISTS (SELECT 1 FROM requests AS r WHERE r.id=e.request_id AND r.project_id=e.project_id AND r.source='api'`)
		if len(target.models) == 0 {
			q.WriteString(` AND r.model_id=` + param(model))
		}
		if apiKeyID != nil {
			q.WriteString(` AND r.api_key_id=` + param(*apiKeyID))
		}
		q.WriteString(`) AND NOT EXISTS (SELECT 1 FROM request_executions AS later WHERE later.channel_id=e.channel_id AND later.request_id=e.request_id AND later.project_id=e.project_id AND later.status IN ('completed','failed','canceled') AND later.updated_at>=e.updated_at AND later.updated_at<=` + param(end) + `
			AND (later.updated_at>e.updated_at OR later.id>e.id)`)
		inModels("later")
		q.WriteString(`) ORDER BY e.updated_at DESC,e.id DESC LIMIT 48) AS recent`)
	}
	q.WriteString(") AS sample ORDER BY target,updated_at,id")
	return q.String(), args
}

type groupHealthSamples struct {
	orchestrator.RoutingPreviewHealth
	totalMS, firstMS float64
	totalN, firstN   int
	wins, decided    float64
}

func groupHealthCacheKey(project int, apiKeyID *int, model string, targets []groupHealthTarget) string {
	sorted := slices.Clone(targets)
	slices.SortFunc(sorted, func(a, b groupHealthTarget) int {
		return cmp.Or(cmp.Compare(a.channel, b.channel), slices.Compare(a.models, b.models))
	})
	var b strings.Builder
	b.WriteString(strconv.Itoa(project))
	b.WriteByte(':')
	if apiKeyID != nil {
		b.WriteString(strconv.Itoa(*apiKeyID))
	}
	b.WriteByte(':')
	b.WriteString(model)
	b.WriteByte(':')
	for i, target := range sorted {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(target.channel))
		models := slices.Clone(target.models)
		slices.Sort(models)
		for _, actual := range models {
			b.WriteByte('/')
			b.WriteString(strconv.Quote(actual))
		}
	}
	return b.String()
}

func (h *groupHealthSamples) finish(checks map[string]biz.CheckSummary, models []string) {
	if h.totalN > 0 {
		h.AvgResponseMs = new(h.totalMS / float64(h.totalN))
	}
	if h.firstN > 0 {
		h.AvgFirstTokenMs = new(h.firstMS / float64(h.firstN))
	}
	var weight float64
	for _, model := range models {
		sample := checks[model]
		h.CheckSuccesses += sample.Count
		weight += sample.Weight
	}
	if h.decided > 0 {
		credit := min(weight/4, h.decided/4, 1)
		h.WeightedRate = new((h.wins + credit) / (h.decided + credit))
	}
}

// Attach only after all batches succeed. Missing/partial data must not look like
// a complete (possibly empty) sample or change a member's rank or eligibility.
func (api *routingGroupsAPI) attachGroupHealth(ctx context.Context, project int, preview *orchestrator.RoutingPreview) error {
	if project <= 0 || len(preview.Members) == 0 || preview.MappedModel == "" {
		return nil
	}
	if api.client == nil {
		return fmt.Errorf("routing history database unavailable")
	}
	var apiKeyID *int
	if key, ok := contexts.GetAPIKey(ctx); ok {
		if key.ProjectID != project || key.ID <= 0 {
			return fmt.Errorf("recent channel history key is outside project scope")
		}
		apiKeyID = &key.ID
	}
	capacity := min(len(preview.Members), recentHealthMaxChannels)
	seen := make(map[int]int, capacity)
	targets := make([]groupHealthTarget, 0, capacity)
	rowsByTarget := make([]int, len(preview.Members))
	for i, row := range preview.Members {
		if row.ChannelID <= 0 {
			continue
		}
		index, ok := seen[row.ChannelID]
		if !ok || !slices.Equal(targets[index].models, row.ActualModels) {
			if len(targets) == recentHealthMaxChannels {
				return fmt.Errorf("recent channel history exceeds the preview read budget")
			}
			index = len(targets)
			seen[row.ChannelID] = index
			targets = append(targets, groupHealthTarget{index, row.ChannelID, slices.Clone(row.ActualModels)})
		}
		rowsByTarget[i] = index
	}
	if len(targets) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := groupHealthCacheKey(project, apiKeyID, preview.MappedModel, targets)

	api.healthMu.Lock()
	if _, dup := api.healthInFlight[key]; dup || api.healthActive >= recentHealthMaxConcurrent {
		api.healthMu.Unlock()
		return fmt.Errorf("recent channel history reader is busy")
	}
	api.healthActive++
	if api.healthInFlight == nil {
		api.healthInFlight = make(map[string]struct{})
	}
	api.healthInFlight[key] = struct{}{}
	api.healthMu.Unlock()
	defer func() {
		api.healthMu.Lock()
		delete(api.healthInFlight, key)
		api.healthActive--
		api.healthMu.Unlock()
	}()

	db := api.client.Driver()
	samples := make([]groupHealthSamples, len(targets))
	for i := range samples {
		samples[i].Results = []string{}
	}
	queryCtx, cancel := context.WithTimeout(ctx, recentHealthBudget)
	defer cancel()
	remaining := targets
	for len(remaining) != 0 {
		n := min(len(remaining), recentHealthBatch)
		query, args := groupHealthQuery(db.Dialect(), remaining[:n], project, apiKeyID, preview.MappedModel, preview.CapturedAt)
		var rows entsql.Rows
		if err := db.Query(queryCtx, query, args, &rows); err != nil {
			return err
		}
		err := readGroupHealth(&rows, samples, preview.CapturedAt)
		closeErr := rows.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		remaining = remaining[n:]
	}
	var checks map[int]map[string]biz.CheckSummary
	if apiKeyID == nil && api.channelService != nil {
		checks = api.channelService.GroupFailover.RecentChecks(project, preview.CapturedAt)
	}
	for i, target := range targets {
		samples[i].finish(checks[target.channel], target.models)
	}
	for i := range preview.Members {
		row := &preview.Members[i]
		if row.ChannelID > 0 {
			row.RecentHealth = &samples[rowsByTarget[i]].RoutingPreviewHealth
		}
	}
	return nil
}

func readGroupHealth(rows *entsql.Rows, samples []groupHealthSamples, at time.Time) error {
	for rows.Next() {
		var index, executionID int
		var ended time.Time
		var status string
		var stream bool
		var latency, first sql.NullInt64
		if err := rows.Scan(&index, &ended, &executionID, &status, &stream, &latency, &first); err != nil {
			return err
		}
		h := &samples[index]
		weight := biz.RecentHealthWeight(at.Sub(ended))
		switch status {
		case "completed":
			h.wins += weight
			h.decided += weight
			h.Results = append(h.Results, "success")
			if latency.Valid && latency.Int64 >= 0 {
				h.totalMS += float64(latency.Int64)
				h.totalN++
			}
			if stream && first.Valid && first.Int64 >= 0 {
				h.firstMS += float64(first.Int64)
				h.firstN++
			}
		case "failed":
			h.decided += weight
			h.Results = append(h.Results, "failure")
		case "canceled":
			h.Results = append(h.Results, "canceled")
		}
	}
	return rows.Err()
}
