package ent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"entgo.io/contrib/entgql"
	"github.com/99designs/gqlgen/graphql"

	"github.com/looplj/axonhub/internal/ent/channel"
)

// ChannelListOrder is shared by the paginated list and the (intentionally
// unpaginated) model filter. Orders without NAME keep their original cursors.
type ChannelListOrder struct {
	single      *ChannelOrder
	terms       []ChannelOrder // non-ID terms for compound and family-name orders
	idDirection OrderDirection
	cursorKey   string // empty for the legacy weight/creation cursor
	familyName  bool
}

func NewChannelListOrder(primary, secondary *ChannelOrder) (*ChannelListOrder, error) {
	createdDesc := ChannelOrder{Field: ChannelOrderFieldCreatedAt, Direction: entgql.OrderDirectionDesc}
	if secondary == nil {
		if primary == nil || primary.Field == nil || (primary.Field.column != channel.FieldOrderingWeight && primary.Field.column != channel.FieldName) {
			return &ChannelListOrder{single: primary}, nil
		}
		if err := primary.Direction.Validate(); err != nil {
			return nil, err
		}
		if primary.Field.column == channel.FieldName {
			// The original single NAME order broke ties by ID in its own direction.
			return &ChannelListOrder{
				terms:       []ChannelOrder{*primary},
				idDirection: primary.Direction,
				familyName:  true,
				cursorKey:   familyCursorVersion + string(primary.Direction),
			}, nil
		}
		// Legacy weight clients sorted all three terms in the primary direction.
		return &ChannelListOrder{
			terms:       []ChannelOrder{*primary, {Field: ChannelOrderFieldCreatedAt, Direction: primary.Direction}},
			idDirection: primary.Direction,
		}, nil
	}
	if primary == nil {
		primary = &createdDesc
	}
	if primary.Field == nil || primary.Field.String() == "" {
		return nil, fmt.Errorf("invalid primary channel order field")
	}
	if secondary.Field == nil || (secondary.Field.column != channel.FieldName && secondary.Field.column != channel.FieldCreatedAt) {
		return nil, fmt.Errorf("secondaryOrderBy field must be NAME or CREATED_AT")
	}
	if secondary.Field.column == primary.Field.column {
		return nil, fmt.Errorf("secondaryOrderBy must differ from orderBy")
	}
	if err := primary.Direction.Validate(); err != nil {
		return nil, err
	}
	if err := secondary.Direction.Validate(); err != nil {
		return nil, err
	}
	terms := []ChannelOrder{*primary, *secondary, createdDesc}
	if primary.Field.column == channel.FieldCreatedAt || secondary.Field.column == channel.FieldCreatedAt {
		terms = terms[:2]
	}
	key := primary.Field.column + ":" + string(primary.Direction) + "/" + secondary.Field.column + ":" + string(secondary.Direction)
	family := primary.Field.column == channel.FieldName || secondary.Field.column == channel.FieldName
	if family {
		key = familyCursorVersion + key
	}
	return &ChannelListOrder{terms: terms, idDirection: entgql.OrderDirectionDesc, cursorKey: key, familyName: family}, nil
}

// sqlEdge builds the original single/compound SQL cursors (orders without NAME).
func (o *ChannelListOrder) sqlEdge(ch *Channel) *ChannelEdge {
	if len(o.terms) == 0 {
		return ch.ToEdge(o.single)
	}
	cursor := Cursor{ID: ch.ID}
	if o.cursorKey == "" {
		cursor.Value = strconv.Itoa(ch.OrderingWeight) + "/" + ch.CreatedAt.UTC().Format(time.RFC3339Nano)
	} else {
		values := make([]any, len(o.terms)+1)
		values[0] = o.cursorKey
		for i, term := range o.terms {
			values[i+1] = term.Field.toCursor(ch).Value
		}
		cursor.Value = values
	}
	return &ChannelEdge{Node: ch, Cursor: cursor}
}

func legacyChannelWeightValues(cursor *Cursor) ([]any, error) {
	value, ok := cursor.Value.(string)
	if !ok {
		return nil, fmt.Errorf("channel ordering changed; refresh the channel list")
	}
	weightText, createdText, ok := strings.Cut(value, "/")
	if !ok {
		return nil, fmt.Errorf("invalid channel sort cursor")
	}
	weight, err := strconv.Atoi(weightText)
	if err != nil {
		return nil, fmt.Errorf("invalid channel cursor weight: %w", err)
	}
	created, err := time.Parse(time.RFC3339Nano, createdText)
	if err != nil {
		return nil, fmt.Errorf("invalid channel cursor creation time: %w", err)
	}
	return []any{weight, created.UTC()}, nil
}

func channelListDirection(direction OrderDirection, reverse bool) OrderDirection {
	if reverse {
		return direction.Reverse()
	}
	return direction
}

// applySQL orders queries without NAME, including their hidden cursor columns.
func (o *ChannelListOrder) applySQL(query *ChannelQuery, reverse bool) *ChannelQuery {
	if len(o.terms) == 0 {
		if o.single != nil {
			direction := channelListDirection(o.single.Direction, reverse)
			query.Order(o.single.Field.toTerm(direction.OrderTermOption()))
		}
		return query
	}
	for _, term := range o.terms {
		term.Direction = channelListDirection(term.Direction, reverse)
		query.Order(term.ToOrderOption())
		if len(query.ctx.Fields) > 0 {
			query.ctx.AppendFieldOnce(term.Field.column)
		}
	}
	return query.Order(channel.ByID(channelListDirection(o.idDirection, reverse).OrderTermOption()))
}

func (o *ChannelListOrder) applyBoundary(query *ChannelQuery, cursor *Cursor, before bool) error {
	if cursor == nil {
		return nil
	}
	n := len(o.terms)
	var values []any
	if o.cursorKey == "" {
		var err error
		if values, err = legacyChannelWeightValues(cursor); err != nil {
			return err
		}
	} else {
		tuple, ok := cursor.Value.([]any)
		if !ok || len(tuple) != n+1 || tuple[0] != o.cursorKey {
			return fmt.Errorf("channel ordering changed; refresh the channel list")
		}
		values = make([]any, n, n+1)
		for i, value := range tuple[1:] {
			// Like the scalar's single time value, restore msgpack timestamps to UTC.
			if ts, ok := value.(time.Time); ok {
				value = ts.UTC()
			}
			values[i] = value
		}
	}
	// entgql adds ID as the last comparison. A before bound reverses every
	// comparison, independently of whether first or last limits the page.
	opts := entgql.MultiCursorsOptions{
		FieldID: channel.FieldID, DirectionID: channelListDirection(o.idDirection, before),
		Fields: make([]string, n, n+1), Directions: make([]OrderDirection, n, n+1),
	}
	for i, term := range o.terms {
		opts.Fields[i] = term.Field.column
		opts.Directions[i] = channelListDirection(term.Direction, before)
	}
	predicates, err := entgql.MultiCursorsPredicate(&Cursor{ID: cursor.ID, Value: values}, nil, &opts)
	if err != nil {
		return err
	}
	for _, p := range predicates {
		query.Where(p)
	}
	return nil
}

func (query *ChannelQuery) paginateSingleOrder(ctx context.Context, after *Cursor, first *int, before *Cursor, last *int, order *ChannelOrder) (*ChannelConnection, error) {
	if err := validateFirstLast(first, last); err != nil {
		return nil, err
	}
	pager, err := newChannelPager([]ChannelPaginateOption{WithChannelOrder(order)}, last != nil)
	if err != nil {
		return nil, err
	}
	conn := &ChannelConnection{Edges: []*ChannelEdge{}}
	ignoredEdges := !hasCollectedField(ctx, edgesField)
	if hasCollectedField(ctx, totalCountField) || hasCollectedField(ctx, pageInfoField) {
		hasPagination := after != nil || first != nil || before != nil || last != nil
		if hasPagination || ignoredEdges {
			c := query.Clone()
			c.ctx.Fields = nil
			if conn.TotalCount, err = c.Count(ctx); err != nil {
				return nil, err
			}
			conn.PageInfo.HasNextPage = first != nil && conn.TotalCount > 0
			conn.PageInfo.HasPreviousPage = last != nil && conn.TotalCount > 0
		}
	}
	if ignoredEdges || (first != nil && *first == 0) || (last != nil && *last == 0) {
		return conn, nil
	}
	if query, err = pager.applyCursors(query, after, before); err != nil {
		return nil, err
	}
	limit := paginateLimit(first, last)
	if limit != 0 {
		query.Limit(limit)
	}
	if field := collectedField(ctx, edgesField, nodeField); field != nil {
		if err := query.collectListNodeField(ctx, limit == 1, graphql.GetOperationContext(ctx), *field, []string{edgesField, nodeField}); err != nil {
			return nil, err
		}
	}
	query = pager.applyOrder(query)
	nodes, err := query.All(ctx)
	if err != nil {
		return nil, err
	}
	conn.build(nodes, pager, after, first, before, last)
	return conn, nil
}

func (query *ChannelQuery) PaginateForList(ctx context.Context, after *Cursor, first *int, before *Cursor, last *int, order *ChannelListOrder) (*ChannelConnection, error) {
	if len(order.terms) == 0 {
		return query.paginateSingleOrder(ctx, after, first, before, last, order.single)
	}
	if err := validateFirstLast(first, last); err != nil {
		return nil, err
	}
	if order.familyName {
		return query.projectedList(ctx, order, nil, after, first, before, last)
	}
	conn := &ChannelConnection{Edges: []*ChannelEdge{}}
	ignoredEdges := !hasCollectedField(ctx, edgesField)
	if hasCollectedField(ctx, totalCountField) || hasCollectedField(ctx, pageInfoField) {
		countQuery := query.Clone()
		countQuery.ctx.Fields = nil
		count, err := countQuery.Count(ctx)
		if err != nil {
			return nil, err
		}
		conn.TotalCount = count
		conn.PageInfo.HasNextPage = first != nil && count > 0
		conn.PageInfo.HasPreviousPage = last != nil && count > 0
	}
	if ignoredEdges || (first != nil && *first == 0) || (last != nil && *last == 0) {
		return conn, nil
	}
	if err := order.applyBoundary(query, after, false); err != nil {
		return nil, err
	}
	if err := order.applyBoundary(query, before, true); err != nil {
		return nil, err
	}
	limit := paginateLimit(first, last)
	if limit != 0 {
		query.Limit(limit)
	}
	if field := collectedField(ctx, edgesField, nodeField); field != nil {
		if err := query.collectListNodeField(ctx, limit == 1, graphql.GetOperationContext(ctx), *field, []string{edgesField, nodeField}); err != nil {
			return nil, err
		}
	}
	nodes, err := order.applySQL(query, last != nil).All(ctx)
	if err != nil {
		return nil, err
	}
	conn.PageInfo.HasPreviousPage = after != nil
	conn.PageInfo.HasNextPage = before != nil
	if first != nil && len(nodes) > *first {
		conn.PageInfo.HasNextPage = true
		nodes = nodes[:*first]
	} else if last != nil && len(nodes) > *last {
		conn.PageInfo.HasPreviousPage = true
		nodes = nodes[:*last]
	}
	conn.Edges = make([]*ChannelEdge, len(nodes))
	for i := range nodes {
		index := i
		if last != nil {
			index = len(nodes) - 1 - i
		}
		conn.Edges[i] = order.sqlEdge(nodes[index])
	}
	if len(conn.Edges) > 0 {
		conn.PageInfo.StartCursor = &conn.Edges[0].Cursor
		conn.PageInfo.EndCursor = &conn.Edges[len(conn.Edges)-1].Cursor
	}
	return conn, nil
}
