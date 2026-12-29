package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

var ErrRoutingParticipationConflict = errors.New("channel was updated concurrently; reload and retry")

// SetRoutingGroupParticipation changes one settings key without round-tripping
// unrelated or unknown JSON fields. The caller validates the configured pair and
// owner authorization. Automatic selectors consume the refreshed native cache.
func (svc *ChannelService) SetRoutingGroupParticipation(ctx context.Context, id int, group string, enabled bool) error {
	return svc.RunInTransaction(ctx, func(ctx context.Context) error {
		// A bare tx.Client() has no usable commit hook. Never publish private
		// settings on that path (or wait for its occupied primary connection).
		if ent.TxFromContext(ctx) == nil {
			return errors.New("routing participation requires a transaction with a commit hook")
		}
		return svc.setRoutingGroupParticipation(ctx, id, group, enabled)
	})
}

type routingParticipationRow struct {
	UpdatedAt time.Time      `sql:"updated_at"`
	Status    channel.Status `sql:"status"`
	Excluded  []byte         `sql:"excluded"`
}

// Do not read credentials, provider cookies, proxies or override bodies just
// to reconcile one array. Ent still applies the caller's query policy.
func participationRow(ctx context.Context, db *ent.Client, id int) (*routingParticipationRow, error) {
	var rows []routingParticipationRow
	err := db.Channel.Query().Where(channel.IDEQ(id), channel.DeletedAtEQ(0)).
		Select(channel.FieldUpdatedAt, channel.FieldStatus).Modify(func(s *sql.Selector) {
			col := s.C(channel.FieldSettings)
			if s.Dialect() == dialect.SQLite {
				// Keep the JSON type: a malformed string containing an array is not an array.
				s.AppendSelectExprAs(sql.ExprFunc(func(b *sql.Builder) {
					b.Ident(col).WriteString(" -> '$.axoExcludedRoutingGroups'")
				}), "excluded")
			} else {
				s.AppendSelectExprAs(sqljson.ValuePath(col, sqljson.Path("axoExcludedRoutingGroups")), "excluded")
			}
		}).Scan(ctx, &rows)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

func (r *routingParticipationRow) exclusions() ([]string, error) {
	var names []string
	if len(r.Excluded) != 0 {
		if err := json.Unmarshal(r.Excluded, &names); err != nil {
			return nil, fmt.Errorf("invalid routing group exclusions: %w", err)
		}
	}
	return names, nil
}

func (svc *ChannelService) setRoutingGroupParticipation(ctx context.Context, id int, group string, enabled bool) error {
	db := svc.entFromContext(ctx)
	ch, err := participationRow(ctx, db, id)
	if err != nil {
		return fmt.Errorf("load channel participation settings: %w", err)
	}
	if ch == nil {
		return ErrRoutingParticipationConflict
	}
	excluded, err := ch.exclusions()
	if err != nil {
		return err
	}
	if slices.Contains(excluded, group) == !enabled {
		return svc.refreshRoutingParticipation(ctx, id, ch.UpdatedAt, ch.UpdatedAt)
	}
	next := make([]string, 0, len(excluded)+1)
	for _, name := range excluded {
		if name != group {
			next = append(next, name)
		}
	}
	if !enabled {
		next = append(next, group)
	}
	payload, err := json.Marshal(next)
	if err != nil {
		return err
	}
	update := db.Channel.Update().Where(channel.IDEQ(id), channel.UpdatedAtEQ(ch.UpdatedAt)).Modify(func(u *sql.UpdateBuilder) {
		u.Set(channel.FieldSettings, sql.ExprFunc(func(b *sql.Builder) {
			switch b.Dialect() {
			case dialect.SQLite:
				b.WriteString("json_set(CASE WHEN ").Ident(channel.FieldSettings).
					WriteString(" IS NULL OR json_type(").Ident(channel.FieldSettings).
					WriteString(") = 'null' THEN '{}' ELSE ").Ident(channel.FieldSettings).
					WriteString(" END, '$.axoExcludedRoutingGroups', json(").Arg(string(payload)).WriteString("))")
			case dialect.Postgres:
				b.WriteString("jsonb_set(COALESCE(NULLIF(").Ident(channel.FieldSettings).
					WriteString(", 'null'::jsonb), '{}'::jsonb), '{axoExcludedRoutingGroups}', ").Arg(string(payload)).WriteString("::jsonb, true)")
			case dialect.MySQL:
				b.WriteString("JSON_SET(CASE WHEN ").Ident(channel.FieldSettings).
					WriteString(" IS NULL OR JSON_TYPE(").Ident(channel.FieldSettings).
					WriteString(") = 'NULL' THEN JSON_OBJECT() ELSE ").Ident(channel.FieldSettings).
					WriteString(" END, '$.axoExcludedRoutingGroups', CAST(").Arg(string(payload)).WriteString(" AS JSON))")
			default:
				b.AddError(fmt.Errorf("unsupported channel settings dialect %q", b.Dialect()))
			}
		}))
	})
	affected, err := update.Save(ctx)
	if err != nil {
		return fmt.Errorf("save channel participation settings: %w", err)
	}
	if affected != 1 {
		return ErrRoutingParticipationConflict
	}
	written, _ := update.Mutation().UpdatedAt() // Ent update default; a DB with lower precision may require a full refresh.
	return svc.refreshRoutingParticipation(ctx, id, ch.UpdatedAt, written)
}

// Re-read the committed primary *under* the reload lock. Passing the saved
// boolean to a watcher (or joining an older in-flight refresh) can resurrect
// a withdrawn member when two saves/reloads finish in the opposite order.
func (svc *ChannelService) refreshRoutingParticipation(ctx context.Context, id int, baseline, written time.Time) error {
	return svc.afterChannelCommit(ctx, func(ctx context.Context) error {
		if svc.distributedChannelWatcher {
			// Preserve the existing Redis full-refresh wire event for older peers.
			// A memory watcher has no peers and would only repeat this local work.
			defer svc.asyncReloadChannels()
		}
		if svc.enabledChannelsCache == nil {
			return fmt.Errorf("participation was saved, but the enabled channels cache is unavailable")
		}
		err := svc.enabledChannelsCache.PatchMetadata(ctx, func(current []*Channel) ([]*Channel, bool, bool, error) {
			var row *routingParticipationRow
			err := svc.RunInTransaction(ctx, func(primary context.Context) (err error) {
				row, err = participationRow(primary, svc.entFromContext(primary), id)
				return err
			})
			if err != nil {
				return nil, false, false, err
			}
			live := row != nil && row.Status == channel.StatusEnabled
			for i, ch := range current {
				if ch.ID != id {
					continue
				}
				if !live {
					return nil, false, false, nil // resource removal needs normal lifecycle
				}
				excluded, err := row.exclusions()
				if err != nil {
					return nil, false, false, err
				}
				var settings objects.ChannelSettings
				if ch.Settings != nil {
					settings = *ch.Settings
				}
				if ch.UpdatedAt.Equal(row.UpdatedAt) && slices.Equal(settings.AxoExcludedRoutingGroups, excluded) {
					return current, false, true, nil
				}
				if !ch.UpdatedAt.Equal(baseline) || !row.UpdatedAt.Equal(written) {
					return nil, false, false, nil // unrelated config not yet reconciled
				}
				settings.AxoExcludedRoutingGroups = excluded
				entity, wrapper := *ch.Channel, *ch
				entity.UpdatedAt = row.UpdatedAt
				entity.Settings = &settings
				wrapper.Channel = &entity
				next := slices.Clone(current)
				next[i] = &wrapper
				return next, true, true, nil
			}
			return current, false, !live, nil // never synthesize an enabled runtime channel
		}, func() { svc.cacheVersion.Add(1) })
		if err != nil {
			if !svc.distributedChannelWatcher {
				svc.asyncReloadChannels() // schedule repair; never acknowledge a failed publication
			}
			return fmt.Errorf("participation was saved, but the enabled channels cache could not be refreshed: %w", err)
		}
		return nil
	})
}
