package biz

import (
	"context"
	"encoding/json"
	"testing"

	"entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

func TestChannelServiceRoutingParticipationSettingsPatchAndCache(t *testing.T) {
	fixture, client := setupTestChannelService(t)
	fixture.Stop()
	svc := NewChannelService(ChannelServiceParams{Ent: client, SystemService: fixture.SystemService})
	t.Cleanup(func() { svc.Stop(); _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ch := createChannelEgressFixture(t, client, ctx, &objects.ChannelSettings{})
	ch = client.Channel.UpdateOne(ch).SetSupportedModels([]string{"group-a", "group-b"}).SetStatus(channel.StatusEnabled).SaveX(ctx)
	const original = `{"futureSettings":{"large":9007199254740993,"value":false},"headerOverrideOperations":[],"bodyOverrideOperations":[],"passThroughBody":false,"axoExcludedRoutingGroups":["group-b"]}`
	_, err := client.Channel.Update().Where(channel.IDEQ(ch.ID)).Modify(func(u *sql.UpdateBuilder) { u.Set(channel.FieldSettings, original) }).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, svc.ReloadEnabledChannelsCache(ctx))
	before := svc.GetEnabledChannel(ch.ID)
	require.NotNil(t, before)
	require.True(t, before.Settings.RoutingParticipationEnabled("group-a"))

	require.NoError(t, svc.SetRoutingGroupParticipation(ctx, ch.ID, "group-a", false))
	after := svc.GetEnabledChannel(ch.ID)
	require.NotNil(t, after)
	require.False(t, after.Settings.RoutingParticipationEnabled("group-a"))
	require.False(t, after.Settings.RoutingParticipationEnabled("group-b"))
	require.True(t, before.Settings.RoutingParticipationEnabled("group-a"), "published cache snapshots are immutable")
	require.Equal(t, channel.StatusEnabled, after.Status)

	var values []string
	require.NoError(t, client.Channel.Query().Where(channel.IDEQ(ch.ID)).Select(channel.FieldSettings).Scan(ctx, &values))
	require.Len(t, values, 1)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(values[0]), &fields))
	require.JSONEq(t, `{"large":9007199254740993,"value":false}`, string(fields["futureSettings"]))
	require.JSONEq(t, `[]`, string(fields["headerOverrideOperations"]))
	require.JSONEq(t, `[]`, string(fields["bodyOverrideOperations"]))
	require.Equal(t, "false", string(fields["passThroughBody"]))

	require.NoError(t, svc.SetRoutingGroupParticipation(ctx, ch.ID, "group-a", true))
	stored := client.Channel.GetX(ctx, ch.ID)
	require.Equal(t, []string{"group-b"}, stored.Settings.AxoExcludedRoutingGroups)
	require.NoError(t, svc.SetRoutingGroupParticipation(ctx, ch.ID, "group-b", true))
	require.True(t, svc.GetEnabledChannel(ch.ID).Settings.RoutingParticipationEnabled("group-b"))
}

func TestChannelServiceRoutingParticipationPublishesOnlyCommittedState(t *testing.T) {
	fixture, client := setupTestChannelService(t)
	fixture.Stop()
	svc := NewChannelService(ChannelServiceParams{Ent: client, SystemService: fixture.SystemService})
	t.Cleanup(func() { svc.Stop(); _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ch := createChannelEgressFixture(t, client, ctx, &objects.ChannelSettings{})
	ch = client.Channel.UpdateOne(ch).SetStatus(channel.StatusEnabled).SaveX(ctx)
	require.NoError(t, svc.ReloadEnabledChannelsCache(ctx))
	before := svc.GetEnabledChannel(ch.ID)
	version := svc.GetCacheVersion()
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	txCtx := ent.NewContext(ent.NewTxContext(ctx, tx), tx.Client())
	require.NoError(t, svc.SetRoutingGroupParticipation(txCtx, ch.ID, "any", false))
	require.Same(t, before, svc.GetEnabledChannel(ch.ID), "uncommitted settings must not affect admission")
	require.NoError(t, tx.Rollback())
	require.Equal(t, version, svc.GetCacheVersion())
	require.True(t, client.Channel.GetX(ctx, ch.ID).Settings.RoutingParticipationEnabled("any"))

	// An unrelated channel edit is committed but not yet in the cache. A
	// metadata-only patch must not stamp the newer version on the stale wrapper.
	client.Channel.UpdateOne(ch).SetName("new registration").SaveX(ctx)
	require.NoError(t, svc.RunInTransaction(ctx, func(txCtx context.Context) error {
		return svc.SetRoutingGroupParticipation(txCtx, ch.ID, "any", false)
	}))
	after := svc.GetEnabledChannel(ch.ID)
	require.NotNil(t, after)
	require.Equal(t, "new registration", after.Name)
	require.False(t, after.Settings.RoutingParticipationEnabled("any"))
	require.True(t, before.Settings.RoutingParticipationEnabled("any"))
	require.Greater(t, svc.GetCacheVersion(), version)
}

func TestChannelServiceRoutingParticipationOmittedPreservedEmptyCleared(t *testing.T) {
	svc, client := setupTestChannelService(t)
	t.Cleanup(func() { svc.Stop(); _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ch := createChannelEgressFixture(t, client, ctx, &objects.ChannelSettings{AxoExcludedRoutingGroups: []string{"group-a"}})
	updated, err := svc.UpdateChannel(ctx, ch.ID, &ent.UpdateChannelInput{Settings: &objects.ChannelSettings{HideOriginalModels: true}})
	require.NoError(t, err)
	require.Equal(t, []string{"group-a"}, updated.Settings.AxoExcludedRoutingGroups)
	updated, err = svc.UpdateChannel(ctx, ch.ID, &ent.UpdateChannelInput{Settings: &objects.ChannelSettings{AxoExcludedRoutingGroups: []string{}}})
	require.NoError(t, err)
	require.Empty(t, updated.Settings.AxoExcludedRoutingGroups)
	require.True(t, client.Channel.GetX(ctx, ch.ID).Settings.RoutingParticipationEnabled("group-a"))
}
