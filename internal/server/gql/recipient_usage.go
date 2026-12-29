package gql

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/pkg/xtime"
)

func recipientUsageProject(ctx context.Context) (int, error) {
	p, ok := authz.GetPrincipal(ctx)
	owner, hasUser := contexts.GetUser(ctx)
	_, hasKey := contexts.GetAPIKey(ctx)
	if !ok || !p.IsUser() || p.UserID == nil || p.APIKeyID != nil || hasKey || !hasUser ||
		owner.ID <= 0 || owner.ID != *p.UserID || !owner.IsOwner || owner.Status != user.StatusActivated || owner.DeletedAt != 0 {
		return 0, ErrNotOwner
	}
	id, ok := contexts.GetProjectID(ctx)
	if !ok || id <= 0 {
		return 0, xerrors.ValidationError("recipient usage requires an explicit project ID")
	}
	if p.ProjectID != nil && *p.ProjectID != id {
		return 0, ErrNotOwner
	}
	return id, nil
}

// Go's time.Parse also accepts a single-digit hour and normalizes invalid zone
// offsets. Validate the wire form as well as the calendar date and chronology.
var recipientUsageTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

type recipientUsageWindow struct{ from, through time.Time }

func (r *queryResolver) recipientUsageWindow(ctx context.Context, window *string) (*recipientUsageWindow, error) {
	if window == nil || *window == "allTime" {
		return nil, nil
	}
	switch *window {
	case "day", "week", "month":
		// Reuse dashboard calendar starts, but do not let its unknown => all
		// fallback apply here. Cap these periods at the same instant for both reads.
		if start, ok := r.parseTimeWindow(ctx, window); ok {
			return &recipientUsageWindow{from: start, through: xtime.UTCNow()}, nil
		}
	}
	value, custom := strings.CutPrefix(*window, "custom:")
	if !custom {
		return nil, xerrors.ValidationError("unsupported recipient usage timeWindow")
	}
	from, through, ok := strings.Cut(value, ",")
	if !ok || !recipientUsageTimestamp.MatchString(from) || !recipientUsageTimestamp.MatchString(through) {
		return nil, xerrors.ValidationError("custom timeWindow requires two RFC3339 timestamps")
	}
	start, err := time.Parse(time.RFC3339Nano, from)
	if err != nil {
		return nil, xerrors.ValidationError("invalid custom timeWindow start")
	}
	end, err := time.Parse(time.RFC3339Nano, through)
	if err != nil || end.Before(start) {
		return nil, xerrors.ValidationError("invalid custom timeWindow end")
	}
	return &recipientUsageWindow{from: start.UTC(), through: end.UTC()}, nil
}

type recipientUsageTotals struct {
	requests int
	tokens   int64
	cost     float64
}

func (r *queryResolver) recipientUsageStats(ctx context.Context, timeWindow *string) ([]*RecipientUsageStats, error) {
	projectID, err := recipientUsageProject(ctx)
	if err != nil {
		return nil, err
	}
	window, err := r.recipientUsageWindow(ctx, timeWindow)
	if err != nil {
		return nil, err
	}
	client := ent.FromContext(ctx)
	if client == nil {
		client = r.client
	}
	requests := client.Request.Query().Where(request.ProjectIDEQ(projectID), request.SourceEQ(request.SourceAPI))
	usage := client.UsageLog.Query().Where(usagelog.ProjectIDEQ(projectID), usagelog.SourceEQ(usagelog.SourceAPI))
	if window != nil {
		requests.Where(request.CreatedAtGTE(window.from), request.CreatedAtLTE(window.through))
		usage.Where(usagelog.CreatedAtGTE(window.from), usagelog.CreatedAtLTE(window.through))
	}

	// A failed request may have no usage. Conversely several bills can refer to
	// one logical request, or arrive in a different time window. Never join the
	// two fact tables or use executions to count requests.
	var counts []struct {
		KeyID *int `sql:"api_key_id"`
		Count int  `sql:"request_count"`
	}
	if err := requests.GroupBy(request.FieldAPIKeyID).
		Aggregate(ent.As(ent.Count(), "request_count")).Scan(ctx, &counts); err != nil {
		return nil, fmt.Errorf("count recipient requests: %w", err)
	}
	var bills []struct {
		KeyID  *int     `sql:"api_key_id"`
		Tokens int64    `sql:"total_tokens"`
		Cost   *float64 `sql:"total_cost"` // SUM is NULL if no usage row has a price.
	}
	if err := usage.GroupBy(usagelog.FieldAPIKeyID).
		Aggregate(ent.As(ent.Sum(usagelog.FieldTotalTokens), usagelog.FieldTotalTokens),
			ent.As(ent.Sum(usagelog.FieldTotalCost), usagelog.FieldTotalCost)).Scan(ctx, &bills); err != nil {
		return nil, fmt.Errorf("sum recipient usage: %w", err)
	}

	if len(counts) == 0 && len(bills) == 0 {
		return []*RecipientUsageStats{}, nil
	}
	byKey := make(map[int]recipientUsageTotals, max(len(counts), len(bills)))
	for _, c := range counts {
		id := lo.FromPtr(c.KeyID) // Both SQL NULL and legacy zero mean no key.
		t := byKey[id]
		t.requests += c.Count
		byKey[id] = t
	}
	for _, b := range bills {
		id := lo.FromPtr(b.KeyID)
		t := byKey[id]
		t.tokens += b.Tokens
		t.cost += lo.FromPtr(b.Cost)
		byKey[id] = t
	}
	return groupUsageByRecipient(ctx, client, projectID, byKey)
}

func groupUsageByRecipient(ctx context.Context, client *ent.Client, projectID int, byKey map[int]recipientUsageTotals) ([]*RecipientUsageStats, error) {
	ids := slices.Sorted(maps.Keys(byKey)) // Also fixes the order of floating-point additions across keys.
	labels := make(map[int]string, len(ids))
	// Group historical usage by the current note, including archived/soft-deleted keys.
	// Never resolve a missing key via its creator, display name, or a different
	// project. Batch only the IDs observed in this window, within SQL bind limits.
	const batchSize = 500
	keyCtx := schematype.SkipSoftDelete(ctx)
	firstPositive, _ := slices.BinarySearch(ids, 1)
	for batch := range slices.Chunk(ids[firstPositive:], batchSize) {
		var keys []struct {
			ID    int    `sql:"id"`
			Label string `sql:"recipient_label"`
		}
		err := client.APIKey.Query().
			Where(apikey.ProjectIDEQ(projectID), apikey.IDIn(batch...), apikey.RecipientLabelNotNil()).
			Select(apikey.FieldID, apikey.FieldRecipientLabel).Scan(keyCtx, &keys)
		if err != nil {
			return nil, fmt.Errorf("read recipient labels: %w", err)
		}
		for _, k := range keys {
			labels[k.ID] = k.Label
		}
	}

	byLabel := make(map[string]recipientUsageTotals)
	for _, id := range ids {
		label := labels[id] // Empty is reserved for unassigned; stored labels are nonempty.
		src, dst := byKey[id], byLabel[label]
		dst.requests += src.requests
		dst.tokens += src.tokens
		dst.cost += src.cost
		byLabel[label] = dst
	}
	rows := make([]*RecipientUsageStats, 0, len(byLabel))
	for label, t := range byLabel {
		row := &RecipientUsageStats{RequestCount: t.requests, TotalTokens: safeIntFromInt64(t.tokens), TotalCost: t.cost}
		if label != "" {
			row.RecipientLabel = lo.ToPtr(label)
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.RequestCount != b.RequestCount {
			return a.RequestCount > b.RequestCount
		}
		// Break ties by the exact label; place the single NULL bucket last on a tie.
		return a.RecipientLabel != nil && (b.RecipientLabel == nil || *a.RecipientLabel < *b.RecipientLabel)
	})
	return rows, nil
}
