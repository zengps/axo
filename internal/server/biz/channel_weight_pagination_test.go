package biz

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"entgo.io/contrib/entgql"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

func TestChannelWeightCreationPagination(t *testing.T) {
	svc, client := setupTestChannelService(t)
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var rows []*ent.Channel
	for i, fixture := range []struct{ weight, day int }{{100, 4}, {100, 1}, {99, 10}, {100, 3}, {100, 3}} {
		ch, err := client.Channel.Create().SetName(string(rune('a'+i))).SetType(channel.TypeOpenai).
			SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").
			SetOrderingWeight(fixture.weight).SetCreatedAt(base.Add(time.Duration(fixture.day)*24*time.Hour)).Save(ctx)
		require.NoError(t, err)
		rows = append(rows, ch)
	}
	ids := func(connection *ent.ChannelConnection) []int {
		result := make([]int, len(connection.Edges))
		for i, edge := range connection.Edges { result[i] = edge.Node.ID }
		return result
	}
	desc := &ent.ChannelOrder{Field: ent.ChannelOrderFieldOrderingWeight, Direction: entgql.OrderDirectionDesc}
	first, err := svc.QueryChannels(ctx, QueryChannelsInput{First: lo.ToPtr(2), OrderBy: desc})
	require.NoError(t, err)
	require.Equal(t, []int{rows[0].ID, rows[4].ID}, ids(first))
	require.Equal(t, 5, first.TotalCount)
	require.True(t, first.PageInfo.HasNextPage)
	// Real GraphQL scalar encoding must preserve the time component of the cursor.
	var buffer bytes.Buffer
	first.PageInfo.EndCursor.MarshalGQL(&buffer)
	var wire string
	require.NoError(t, json.Unmarshal(buffer.Bytes(), &wire))
	var after entgql.Cursor[int]
	require.NoError(t, after.UnmarshalGQL(wire))
	middle, err := svc.QueryChannels(ctx, QueryChannelsInput{First: lo.ToPtr(2), After: &after, OrderBy: desc})
	require.NoError(t, err)
	require.Equal(t, []int{rows[3].ID, rows[1].ID}, ids(middle))
	last, err := svc.QueryChannels(ctx, QueryChannelsInput{First: lo.ToPtr(2), After: middle.PageInfo.EndCursor, OrderBy: desc})
	require.NoError(t, err)
	require.Equal(t, []int{rows[2].ID}, ids(last))
	require.False(t, last.PageInfo.HasNextPage)
	previous, err := svc.QueryChannels(ctx, QueryChannelsInput{Last: lo.ToPtr(2), Before: middle.PageInfo.StartCursor, OrderBy: desc})
	require.NoError(t, err)
	require.Equal(t, ids(first), ids(previous))
	asc := &ent.ChannelOrder{Field: ent.ChannelOrderFieldOrderingWeight, Direction: entgql.OrderDirectionAsc}
	ascending, err := svc.QueryChannels(ctx, QueryChannelsInput{OrderBy: asc})
	require.NoError(t, err)
	require.Equal(t, []int{rows[2].ID, rows[1].ID, rows[3].ID, rows[4].ID, rows[0].ID}, ids(ascending))
	filtered, err := svc.QueryChannels(ctx, QueryChannelsInput{Model: lo.ToPtr("fixture"), OrderBy: desc})
	require.NoError(t, err)
	require.Equal(t, []int{rows[0].ID, rows[4].ID, rows[3].ID, rows[1].ID, rows[2].ID}, ids(filtered))
}
