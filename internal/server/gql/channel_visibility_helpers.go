package gql

import (
	"context"
	"slices"

	"github.com/99designs/gqlgen/graphql"
	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

// Channel selectors and alias tabs need a few scalar fields, not credentials or
// model catalogs. Keep tags for the project-profile intersection even when the
// caller does not display them. Computed fields retain the full-row contract.
func channelSummaryQuery(ctx context.Context, query *ent.ChannelQuery) *ent.ChannelQuery {
	if !graphql.HasOperationContext(ctx) || graphql.GetFieldContext(ctx) == nil {
		return query
	}
	fields := []string{channel.FieldID, channel.FieldTags}
	for _, field := range graphql.CollectFieldsCtx(ctx, []string{"Channel", "Node"}) {
		var column string
		switch field.Name {
		case "id", "tags", "__typename":
		case "name":
			column = channel.FieldName
		case "type":
			column = channel.FieldType
		case "status":
			column = channel.FieldStatus
		case "orderingWeight":
			column = channel.FieldOrderingWeight
		case "settings":
			column = channel.FieldSettings
		case "createdAt":
			column = channel.FieldCreatedAt
		case "updatedAt":
			column = channel.FieldUpdatedAt
		default:
			return query
		}
		if column != "" && !slices.Contains(fields, column) {
			fields = append(fields, column)
		}
	}
	query.Select(fields...)
	return query
}

func filterChannelsByProjectProfile(channels []*ent.Channel, projectProfile *objects.ProjectProfile) []*ent.Channel {
	if projectProfile == nil {
		return channels
	}

	filtered := channels
	if len(projectProfile.ChannelIDs) > 0 {
		filtered = lo.Filter(filtered, func(ch *ent.Channel, _ int) bool {
			return lo.Contains(projectProfile.ChannelIDs, ch.ID)
		})
	}

	if len(projectProfile.ChannelTags) > 0 {
		filtered = lo.Filter(filtered, func(ch *ent.Channel, _ int) bool {
			return projectProfile.MatchChannelTags(ch.Tags)
		})
	}

	return filtered
}
