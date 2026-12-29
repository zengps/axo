package biz

import (
	"context"

	"entgo.io/contrib/entgql"
	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/99designs/gqlgen/graphql"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
)

// QueryChannelsInput represents the input for querying channels with additional filters.
type QueryChannelsInput struct {
	After   *entgql.Cursor[int]
	First   *int
	Before  *entgql.Cursor[int]
	Last    *int
	OrderBy *ent.ChannelOrder
	Where   *ent.ChannelWhereInput
	HasTag  *string
	Model   *string

	SecondaryOrderBy *ent.ChannelOrder
}

// QueryChannels queries channels with the specified input parameters, including model filtering.
func (svc *ChannelService) QueryChannels(ctx context.Context, input QueryChannelsInput) (*ent.ChannelConnection, error) {
	// Build the base query
	var (
		query = svc.entFromContext(ctx).Channel.Query()
		err   error
	)

	// Apply standard filters
	if input.Where != nil {
		query, err = input.Where.Filter(query)
		if err != nil {
			return nil, err
		}
	}

	if input.HasTag != nil && *input.HasTag != "" {
		query = query.Where(func(s *sql.Selector) {
			s.Where(sqljson.ValueContains("tags", *input.HasTag))
		})
	}

	order, err := ent.NewChannelListOrder(input.OrderBy, input.SecondaryOrderBy)
	if err != nil {
		return nil, err
	}

	// A model search intentionally ignores all pagination arguments. Resolve
	// support (including mappings and prefixes) before loading any list nodes.
	var matches map[int]struct{}
	if input.Model != nil && *input.Model != "" {
		matches, err = channelListModelMatches(ctx, query, *input.Model)
		if err != nil {
			return nil, err
		}
	}
	if channelQueryNeedsQuota(ctx) {
		query.WithProviderQuotaStatus()
	}
	if matches != nil {
		return query.MatchingForList(ctx, order, matches)
	}
	return query.PaginateForList(ctx, input.After, input.First, input.Before, input.Last, order)
}

// Keep the batch eager load when requested, including aliases/fragments.
// Direct service callers (no selection set) still receive the full snapshot.
func channelQueryNeedsQuota(ctx context.Context) bool {
	fc := graphql.GetFieldContext(ctx)
	if fc == nil || !graphql.HasOperationContext(ctx) {
		return true
	}
	oc := graphql.GetOperationContext(ctx)
	for _, edge := range graphql.CollectFields(oc, fc.Field.Selections, nil) {
		if edge.Name != "edges" {
			continue
		}
		for _, node := range graphql.CollectFields(oc, edge.Selections, nil) {
			if node.Name != "node" {
				continue
			}
			for _, field := range graphql.CollectFields(oc, node.Selections, nil) {
				if field.Name == "providerQuotaStatus" {
					return true
				}
			}
		}
	}
	return false
}

// IsModelSupported uses supported_models and settings, not credentials, quota,
// or any other channel details. Keep only IDs between batches of that projection.
func channelListModelMatches(ctx context.Context, query *ent.ChannelQuery, model string) (map[int]struct{}, error) {
	const batchSize = 256
	matches := make(map[int]struct{})
	var after int
	for {
		batch := query.Clone().Order(channel.ByID()).Limit(batchSize)
		if after != 0 {
			batch.Where(channel.IDGT(after))
		}
		rows, err := batch.Select(channel.FieldID, channel.FieldSupportedModels, channel.FieldSettings).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			ch := Channel{Channel: row}
			if ch.IsModelSupported(model) {
				matches[row.ID] = struct{}{}
			}
		}
		if len(rows) < batchSize {
			return matches, nil
		}
		after = rows[len(rows)-1].ID
	}
}
