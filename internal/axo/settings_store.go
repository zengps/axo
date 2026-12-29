package axo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

// SaveChannelEgress validates before performing one path-scoped settings update.
// No typed ChannelSettings round trip occurs: unknown keys and explicit empty
// override arrays retain their meaning. The caller publishes the cache refresh.
func SaveChannelEgress(ctx context.Context, db *ent.Client, ch *ent.Channel, input objects.ChannelEgressSettings, headers *[]objects.OverrideOperation) (*ent.Channel, error) {
	if db == nil || ch == nil { return nil, errors.New("channel database snapshot is required") }
	// Resolve an omitted field against the same snapshot used by the optimistic
	// SQL predicate below. An old PUT must not turn off a newer opt-in.
	if err := ResolveNativeTurnRecovery(&input.Config, ChannelConfigFor(ch).NativeTurnRecovery, ch); err != nil {
		return nil, err
	}
	var prior []objects.ChannelEgressBinding
	if ch.Settings != nil && ch.Settings.AxoEgress != nil { prior = ch.Settings.AxoEgress.Bindings }
	normalized, err := NormalizeEgressSettings(ch.ID, ch.Credentials, prior, input)
	if err != nil { return nil, err }
	if ch.Status == channel.StatusEnabled {
		prospective := *ch
		settings := objects.ChannelSettings{}
		if ch.Settings != nil {
			settings = *ch.Settings
		}
		settings.AxoEgress = &normalized
		if headers != nil {
			settings.HeaderOverrideOperations = append([]objects.OverrideOperation{}, (*headers)...)
		}
		prospective.Settings = &settings
		if err := CheckEgressRuntime(&prospective); err != nil {
			return nil, err
		}
	}
	if ent.TxFromContext(ctx) != nil {
		if err := patchChannelEgress(ctx, db, ch, normalized, headers); err != nil { return nil, err }
		return db.Channel.Get(ctx, ch.ID)
	}
	tx, err := db.Tx(ctx)
	if err != nil { return nil, err }
	defer tx.Rollback()
	if err := patchChannelEgress(ctx, tx.Client(), ch, normalized, headers); err != nil { return nil, err }
	updated, err := tx.Client().Channel.Get(ctx, ch.ID)
	if err != nil { return nil, err }
	if err := tx.Commit(); err != nil { return nil, err }
	return updated.Unwrap(), nil
}

func patchChannelEgress(ctx context.Context, db *ent.Client, ch *ent.Channel, egress objects.ChannelEgressSettings, headers *[]objects.OverrideOperation) error {
	payload, err := json.Marshal(egress)
	if err != nil { return err }
	var headerJSON []byte
	if headers != nil {
		ops := *headers
		if ops == nil { ops = []objects.OverrideOperation{} }
		headerJSON, err = json.Marshal(ops)
		if err != nil { return err }
	}
	affected, err := db.Channel.Update().Where(channel.IDEQ(ch.ID), channel.UpdatedAtEQ(ch.UpdatedAt)).Modify(func(u *sql.UpdateBuilder) {
		u.Set(channel.FieldSettings, sql.ExprFunc(func(b *sql.Builder) {
			root := func() {
				switch b.Dialect() {
				case dialect.Postgres:
					b.WriteString("COALESCE(NULLIF(").Ident(channel.FieldSettings).WriteString(", 'null'::jsonb), '{}'::jsonb)")
				case dialect.SQLite:
					b.WriteString("CASE WHEN ").Ident(channel.FieldSettings).WriteString(" IS NULL OR json_type(").Ident(channel.FieldSettings).WriteString(") = 'null' THEN '{}' ELSE ").Ident(channel.FieldSettings).WriteString(" END")
				case dialect.MySQL:
					b.WriteString("CASE WHEN ").Ident(channel.FieldSettings).WriteString(" IS NULL OR JSON_TYPE(").Ident(channel.FieldSettings).WriteString(") = 'NULL' THEN JSON_OBJECT() ELSE ").Ident(channel.FieldSettings).WriteString(" END")
				default:
					b.AddError(fmt.Errorf("unsupported channel settings dialect %q", b.Dialect()))
				}
			}
			setEgress := func() { writeSettingsJSONKey(b, root, "axoEgress", string(payload)) }
			if headers != nil { writeSettingsJSONKey(b, setEgress, "headerOverrideOperations", string(headerJSON)) } else { setEgress() }
		}))
	}).Save(ctx)
	if err != nil { return fmt.Errorf("save channel egress settings: %w", err) }
	if affected != 1 { return errors.New("channel was updated concurrently; reload and retry") }
	return nil
}

// Keys are fixed implementation constants; only payloads are SQL parameters.
func writeSettingsJSONKey(b *sql.Builder, inner func(), key, payload string) {
	switch b.Dialect() {
	case dialect.SQLite:
		b.WriteString("json_set("); inner()
		b.WriteString(", '$.").WriteString(key).WriteString("', json(").Arg(payload).WriteString("))")
	case dialect.Postgres:
		b.WriteString("jsonb_set("); inner()
		b.WriteString(", '{").WriteString(key).WriteString("}', ").Arg(payload).WriteString("::jsonb, true)")
	case dialect.MySQL:
		b.WriteString("JSON_SET("); inner()
		b.WriteString(", '$.").WriteString(key).WriteString("', CAST(").Arg(payload).WriteString(" AS JSON))")
	default:
		b.AddError(fmt.Errorf("unsupported channel settings dialect %q", b.Dialect()))
	}
}
