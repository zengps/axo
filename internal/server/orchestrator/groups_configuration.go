package orchestrator

import (
	"context"
	"fmt"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	entmodel "github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/server/biz"
)

// IsRoutingGroupMemberConfigured checks the persisted configuration for one pair,
// not whether that channel could serve a request right now. Disabled channels and
// members whose participation is off must remain editable. The PUT caller supplies
// the primary transaction that will also save the change.
func (o *ChatCompletionOrchestrator) IsRoutingGroupMemberConfigured(ctx context.Context, channelID int, group string) (bool, error) {
	client := ent.FromContext(ctx)
	if client == nil || o.SystemService == nil {
		return false, fmt.Errorf("routing database/system service is unavailable")
	}
	row, err := routingGroupChannelConfig(client.Channel.Query().Where(channel.IDEQ(channelID)), false).Only(ctx)
	if ent.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ch := &biz.Channel{Channel: row}
	model, err := routingGroupModelConfig(client.Model.Query().Where(entmodel.ModelIDEQ(group))).Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return false, err
	}
	// The index uses exact Go map keys, even on a case-insensitive DB collation.
	// A legacy group is configuration regardless of the runtime fallback flag.
	if model == nil || model.ModelID != group {
		_, ok := ch.GetModelEntries()[group]
		return ok, nil
	}
	var settings *biz.SystemModelSettings
	if model.Developer != "" && (model.Settings == nil || !model.Settings.DisableDeveloperSettingsInheritance) {
		settings = o.SystemService.ModelSettingsOrDefault(ctx)
	}
	// An enabled Model always shadows the legacy group, even with zero matches.
	matches := biz.MatchAssociations(biz.EffectiveModelAssociations(settings, model), []*biz.Channel{ch})
	return len(matches) != 0, nil
}

// These projections describe configured groups only. Request eligibility uses
// configuredRoutingChannels, which also needs protocol, endpoint and policy data.
func routingGroupChannelConfig(q *ent.ChannelQuery, forIndex bool) *ent.ChannelSelect {
	fields := []string{channel.FieldName, channel.FieldTags, channel.FieldSupportedModels}
	keys := []string{"extraModelPrefix", "autoTrimedModelPrefixes", "modelMappings", "hideOriginalModels", "hideMappedModels", "lowercaseModelId"}
	if forIndex {
		fields = append(fields, channel.FieldStatus, channel.FieldOrderingWeight)
		keys = append(keys, "axoExcludedRoutingGroups")
	}
	return q.Where(channel.DeletedAtEQ(0)).Select(fields...).Modify(routingConfigJSONKeys(channel.FieldSettings, keys...))
}

func routingGroupModelConfig(q *ent.ModelQuery) *ent.ModelSelect {
	return q.Where(entmodel.DeletedAtEQ(0), entmodel.StatusEQ(entmodel.StatusEnabled)).
		Select(entmodel.FieldModelID, entmodel.FieldDeveloper).
		Modify(routingConfigJSONKeys(entmodel.FieldSettings, "associations", "disableDeveloperSettingsInheritance"))
}

// Project a JSON object as the original Ent field, so Ent handles its normal
// decoding without fetching unrelated settings. Keys are fixed schema literals,
// never request input. SQLite's -> retains JSON types (notably true vs 1).
func routingConfigJSONKeys(field string, keys ...string) func(*sql.Selector) {
	return func(s *sql.Selector) {
		column := s.C(field)
		s.AppendSelectExprAs(sql.ExprFunc(func(b *sql.Builder) {
			if b.Dialect() == dialect.Postgres {
				b.WriteString("jsonb_build_object(")
			} else {
				b.WriteString("JSON_OBJECT(")
			}
			for i, key := range keys {
				if i != 0 {
					b.Comma()
				}
				b.WriteByte('\'').WriteString(key).WriteString("', ")
				switch b.Dialect() {
				case dialect.Postgres:
					b.Ident(column).WriteString("::jsonb -> '").WriteString(key).WriteByte('\'')
				case dialect.SQLite:
					b.Ident(column).WriteString(" -> '$.").WriteString(key).WriteByte('\'')
				default: // MySQL
					b.Join(sqljson.ValuePath(column, sqljson.Path(key)))
				}
			}
			b.WriteByte(')')
		}), field)
	}
}
