package ent

import (
	"context"
	"slices"

	"entgo.io/contrib/entgql"
	"entgo.io/ent/dialect/sql"
	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/looplj/axonhub/internal/ent/channel"
)

const familyCursorVersion = "channel-name-v1/"

// Family order has no portable SQL expression or index. Rank a projection, not
// channel entities: no credentials, settings, eager edges or lookahead nodes.
// For NAME secondary, Bucket is the primary value; it is only compared for
// equality. The database still defines the order of buckets (including enums).
// All other ties are already in the requested SQL order before the stable sort.
type channelListRow struct {
	ID     int
	Name   string
	Bucket string
	key    channelNameKey
}

func (o *ChannelListOrder) rankedRows(ctx context.Context, query *ChannelQuery, matches map[int]struct{}) ([]channelListRow, error) {
	q := query.Clone()
	q.ctx.Fields = nil
	var projection *ChannelSelect
	var nameDirection OrderDirection
	if o.familyName {
		projection = q.Select(channel.FieldID, channel.FieldName)
		for i, term := range o.terms {
			if term.Field.column == channel.FieldName {
				nameDirection = term.Direction
				continue
			}
			q.Order(term.ToOrderOption())
			if i == 0 {
				projection.Modify(func(s *sql.Selector) { s.AppendSelectAs(s.C(term.Field.column), "bucket") })
			}
		}
		q.Order(channel.ByID(o.idDirection.OrderTermOption()))
	} else {
		// The model filter is unpaginated. Preserve its original database
		// order, without fetching nonmatching rows' details or sort columns.
		o.applySQL(q, false)
		projection = q.Select(channel.FieldID)
	}
	var rows []channelListRow
	if err := projection.Scan(ctx, &rows); err != nil {
		return nil, err
	}
	if matches != nil {
		rows = slices.DeleteFunc(rows, func(r channelListRow) bool {
			_, ok := matches[r.ID]
			return !ok
		})
	}
	if o.familyName {
		for bucket := rows; len(bucket) > 0; {
			end := 1
			for end < len(bucket) && bucket[end].Bucket == bucket[0].Bucket {
				end++
			}
			if end == 1 {
				bucket = bucket[1:]
				continue
			}
			for i := range bucket[:end] {
				bucket[i].key = channelListNameKey(bucket[i].Name)
			}
			slices.SortStableFunc(bucket[:end], func(a, b channelListRow) int {
				if nameDirection == entgql.OrderDirectionDesc {
					return b.key.compare(a.key)
				}
				return a.key.compare(b.key)
			})
			bucket = bucket[end:]
		}
	}
	return rows, nil
}

func (o *ChannelListOrder) familyCursor(id int) Cursor {
	// A one-element tuple cannot collide with a legacy scalar NAME (even a
	// label equal to our version tag), or with a legacy compound sort tuple.
	return Cursor{ID: id, Value: []any{o.cursorKey}}
}

// A family cursor anchors a row in this order, not an offset in the old
// lexical order. Never guess a boundary if its row was removed/filtered out
// or the sort changed. The channel UI drops only its page cursors on this code.
func (o *ChannelListOrder) cursorIndex(rows []channelListRow, cursor *Cursor) (int, error) {
	if tuple, ok := cursor.Value.([]any); ok && len(tuple) == 1 && tuple[0] == o.cursorKey {
		for i := range rows {
			if rows[i].ID == cursor.ID {
				return i, nil
			}
		}
	}
	return 0, &gqlerror.Error{
		Message:    "channel name ordering or page boundary changed; refresh the channel list from the first page without a cursor",
		Extensions: map[string]any{"code": "STALE_CHANNEL_NAME_CURSOR"},
	}
}

// MatchingForList returns all matching channels, ignoring pagination as before.
func (query *ChannelQuery) MatchingForList(ctx context.Context, order *ChannelListOrder, matches map[int]struct{}) (*ChannelConnection, error) {
	return query.projectedList(ctx, order, matches, nil, nil, nil, nil)
}

// Use field names to recognize selections, and aliases for their response
// paths when Ent collects nested edges.
type channelListNodeSelection struct {
	field graphql.CollectedField
	path  []string
}

type channelListSelection struct {
	edges, pageInfo, totalCount bool
	nodes                       []channelListNodeSelection
}

func collectChannelListSelection(ctx context.Context) (selection channelListSelection) {
	fc := graphql.GetFieldContext(ctx)
	if fc == nil { // direct service caller
		return channelListSelection{edges: true, pageInfo: true, totalCount: true}
	}
	op := graphql.GetOperationContext(ctx)
	for _, field := range graphql.CollectFields(op, fc.Field.Selections, nil) {
		switch field.Name {
		case totalCountField:
			selection.totalCount = true
		case pageInfoField:
			selection.pageInfo = true
		case edgesField:
			selection.edges = true
			for _, node := range graphql.CollectFields(op, field.Selections, nil) {
				if node.Name == nodeField {
					selection.nodes = append(selection.nodes, channelListNodeSelection{node, []string{field.Alias, node.Alias}})
				}
			}
		}
	}
	return selection
}

func (query *ChannelQuery) projectedList(ctx context.Context, o *ChannelListOrder, matches map[int]struct{}, after *Cursor, first *int, before *Cursor, last *int) (*ChannelConnection, error) {
	conn := &ChannelConnection{Edges: []*ChannelEdge{}}
	if matches != nil && len(matches) == 0 {
		return conn, nil
	}
	selection := collectChannelListSelection(ctx)
	zero := first != nil && *first == 0 || last != nil && *last == 0
	if (!selection.edges && !selection.pageInfo) || (zero && after == nil && before == nil) {
		// The common count-only/zero-size query needs no ranking or hydration.
		if matches != nil {
			conn.TotalCount = len(matches)
		} else if selection.pageInfo || selection.totalCount {
			count, err := query.Count(ctx)
			if err != nil {
				return nil, err
			}
			conn.TotalCount = count
		}
		conn.PageInfo.HasNextPage = first != nil && conn.TotalCount > 0
		conn.PageInfo.HasPreviousPage = last != nil && conn.TotalCount > 0
		return conn, nil
	}

	rows, err := o.rankedRows(ctx, query, matches)
	if err != nil {
		return nil, err
	}
	conn.TotalCount = len(rows)
	start, end := 0, len(rows)
	if after != nil {
		index, err := o.cursorIndex(rows, after)
		if err != nil {
			return nil, err
		}
		start = index + 1
	}
	if before != nil {
		index, err := o.cursorIndex(rows, before)
		if err != nil {
			return nil, err
		}
		end = index
	}
	rows = rows[min(start, end):end]
	conn.PageInfo.HasPreviousPage = after != nil
	conn.PageInfo.HasNextPage = before != nil
	if first != nil && len(rows) > *first {
		conn.PageInfo.HasNextPage = true
		rows = rows[:*first]
	} else if last != nil && len(rows) > *last {
		conn.PageInfo.HasPreviousPage = true
		rows = rows[len(rows)-*last:]
	}
	if len(rows) == 0 {
		return conn, nil
	}
	if !selection.edges && o.familyName {
		start, end := o.familyCursor(rows[0].ID), o.familyCursor(rows[len(rows)-1].ID)
		conn.PageInfo.StartCursor, conn.PageInfo.EndCursor = &start, &end
		return conn, nil
	}
	conn.Edges, err = query.listEdges(ctx, o, rows, selection.nodes)
	if err != nil {
		return nil, err
	}
	if n := len(conn.Edges); n > 0 {
		conn.PageInfo.StartCursor = &conn.Edges[0].Cursor
		conn.PageInfo.EndCursor = &conn.Edges[n-1].Cursor
	}
	return conn, nil
}

// Hydrate only the returned rows. Batch the ID predicate as an unlimited page
// or an unpaginated model search can exceed a dialect's bind parameter limit.
func (query *ChannelQuery) listEdges(ctx context.Context, o *ChannelListOrder, rows []channelListRow, selections []channelListNodeSelection) ([]*ChannelEdge, error) {
	const batchSize = 256
	edges := make([]*ChannelEdge, 0, len(rows))
	for batch := range slices.Chunk(rows, batchSize) {
		ids := make([]int, len(batch))
		for i := range batch {
			ids[i] = batch[i].ID
		}
		q := query.Clone().Where(channel.IDIn(ids...))
		if graphql.GetFieldContext(ctx) != nil && len(selections) == 0 {
			q.Select(channel.FieldID) // cursor-only edges have no node fields
		}
		for _, node := range selections {
			if err := q.collectListNodeField(ctx, len(batch) == 1, graphql.GetOperationContext(ctx), node.field, node.path); err != nil {
				return nil, err
			}
		}
		// Multiple node aliases may mix stored and computed fields. Ent's
		// collector sees one selection tree at a time; fetch full page nodes
		// in this rare case so all aliases can resolve their dependencies.
		if len(selections) > 1 {
			q.ctx.Fields = nil
		}
		if !o.familyName && len(q.ctx.Fields) > 0 {
			// Original non-NAME cursors include their actual sort values.
			if o.single != nil {
				q.ctx.AppendFieldOnce(o.single.Field.column)
			}
			for _, term := range o.terms {
				q.ctx.AppendFieldOnce(term.Field.column)
			}
		}
		nodes, err := q.All(ctx)
		if err != nil {
			return nil, err
		}
		byID := make(map[int]*Channel, len(nodes))
		for _, node := range nodes {
			byID[node.ID] = node
		}
		for _, id := range ids {
			if node := byID[id]; node != nil { // may have been concurrently deleted
				if o.familyName {
					edges = append(edges, &ChannelEdge{Node: node, Cursor: o.familyCursor(id)})
				} else {
					edges = append(edges, o.sqlEdge(node))
				}
			}
		}
	}
	return edges, nil
}

// collectListNodeField wraps Ent's generated collectField so custom GraphQL
// resolvers on Channel (disabledAPIKeys, liveLimiterStats, defaultEndpoints,
// credentials, nativeTurnRecoveryAvailable, allModelEntries) and
// providerQuotaStatus still project only their required SQL columns instead of
// falling back to SELECT * on every channels list poll.
func (_q *ChannelQuery) collectListNodeField(ctx context.Context, oneNode bool, opCtx *graphql.OperationContext, collected graphql.CollectedField, path []string, satisfies ...string) error {
	if err := _q.collectField(ctx, oneNode, opCtx, collected, path, satisfies...); err != nil {
		return err
	}
	if opCtx == nil {
		return nil
	}
	var selected []string
	seen := make(map[string]struct{}, 16)
	add := func(cols ...string) {
		for _, col := range cols {
			if _, ok := seen[col]; !ok {
				seen[col] = struct{}{}
				selected = append(selected, col)
			}
		}
	}
	hasQuota := false
	for _, field := range graphql.CollectFields(opCtx, collected.Selections, satisfies) {
		switch field.Name {
		case "id", "__typename", "requests", "executions", "usageLogs", "channelProbes", "channelModelPrices":
		case "providerQuotaStatus":
			hasQuota = true
			add(channel.FieldType, channel.FieldBaseURL, channel.FieldEndpoints)
		case "createdAt":
			add(channel.FieldCreatedAt)
		case "updatedAt":
			add(channel.FieldUpdatedAt)
		case "type":
			add(channel.FieldType)
		case "baseURL":
			add(channel.FieldBaseURL)
		case "name":
			add(channel.FieldName)
		case "status":
			add(channel.FieldStatus)
		case "supportedModels":
			add(channel.FieldSupportedModels)
		case "manualModels":
			add(channel.FieldManualModels)
		case "autoSyncSupportedModels":
			add(channel.FieldAutoSyncSupportedModels)
		case "autoSyncModelPattern":
			add(channel.FieldAutoSyncModelPattern)
		case "tags":
			add(channel.FieldTags)
		case "defaultTestModel":
			add(channel.FieldDefaultTestModel)
		case "policies":
			add(channel.FieldPolicies)
		case "settings":
			add(channel.FieldSettings)
		case "orderingWeight":
			add(channel.FieldOrderingWeight)
		case "errorMessage":
			add(channel.FieldErrorMessage)
		case "autoDisabledAt":
			add(channel.FieldAutoDisabledAt)
		case "remark":
			add(channel.FieldRemark)
		case "endpoints":
			add(channel.FieldEndpoints)
		case "disabledAPIKeys":
			add(channel.FieldDisabledAPIKeys)
		case "liveLimiterStats":
			add(channel.FieldSettings)
		case "defaultEndpoints":
			add(channel.FieldType)
		case "credentials":
			add(channel.FieldType, channel.FieldCredentials)
		case "nativeTurnRecoveryAvailable":
			add(channel.FieldType, channel.FieldBaseURL, channel.FieldEndpoints, channel.FieldCredentials, channel.FieldTags)
		case "allModelEntries":
			add(channel.FieldType, channel.FieldSupportedModels, channel.FieldSettings)
		default:
			return nil
		}
	}
	if len(_q.ctx.Fields) == 0 {
		if len(selected) == 0 {
			_q.Select(channel.FieldID)
		} else {
			_q.Select(selected...)
		}
		return nil
	}
	if hasQuota {
		_q.ctx.AppendFieldOnce(channel.FieldType)
		_q.ctx.AppendFieldOnce(channel.FieldBaseURL)
		_q.ctx.AppendFieldOnce(channel.FieldEndpoints)
	}
	return nil
}
