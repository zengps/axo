package gql

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
)

// The dashboard charts rank channels, models and API keys by request count, then look up each
// item's cost by name. Cost stats must therefore cover every group: a cost-ranked top 10 makes a
// busy but cheap item show $0 because its cost is never returned.
func TestCostStats_IncludeGroupsOutsideCostTopTen(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:cost-stats-outside-top-ten?mode=memory&_fk=1")
	defer client.Close()

	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	project := client.Project.Create().SetName("cost-stats").SaveX(ctx)

	seed := func(name string, requests int, costPerRequest float64) {
		ch := client.Channel.Create().
			SetType(channel.TypeOpenai).
			SetName(name).
			SetCredentials(objects.ChannelCredentials{APIKey: "key-" + name}).
			SetSupportedModels([]string{name}).
			SetDefaultTestModel(name).
			SetStatus(channel.StatusEnabled).
			SaveX(ctx)
		key := client.APIKey.Create().
			SetProjectID(project.ID).
			SetKey("ah-test-" + name).
			SetName(name).
			SaveX(ctx)

		for range requests {
			req := client.Request.Create().
				SetProjectID(project.ID).
				SetAPIKeyID(key.ID).
				SetChannelID(ch.ID).
				SetModelID(name).
				SetRequestBody(objects.JSONRawMessage(`{}`)).
				SetStatus(request.StatusCompleted).
				SaveX(ctx)
			client.UsageLog.Create().
				SetRequestID(req.ID).
				SetProjectID(project.ID).
				SetAPIKeyID(key.ID).
				SetChannelID(ch.ID).
				SetModelID(name).
				SetTotalCost(costPerRequest).
				SaveX(ctx)
		}
	}

	// Ten rarely used, expensive groups fill the cost top 10; the busiest group is 11th by cost.
	for i := range 10 {
		seed(fmt.Sprintf("expensive-%02d", i), 1, float64(10+i))
	}
	seed("busy-cheap", 5, 0.01)

	resolver := &queryResolver{&Resolver{
		client: client,
		systemService: biz.NewSystemService(biz.SystemServiceParams{
			CacheConfig: xcache.Config{Mode: xcache.ModeMemory},
			Ent:         client,
		}),
	}}

	requestStats, err := resolver.RequestStatsByChannel(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, "busy-cheap", requestStats[0].ChannelName, "fixture must rank busy-cheap first by requests")

	channelCosts, err := resolver.CostStatsByChannel(ctx, nil)
	require.NoError(t, err)
	byChannel := map[string]float64{}
	for _, item := range channelCosts {
		byChannel[item.ChannelName] = item.Cost
	}
	require.Contains(t, byChannel, "busy-cheap")
	require.InDelta(t, 0.05, byChannel["busy-cheap"], 1e-9)

	modelCosts, err := resolver.CostStatsByModel(ctx, nil)
	require.NoError(t, err)
	byModel := map[string]float64{}
	for _, item := range modelCosts {
		byModel[item.ModelID] = item.Cost
	}
	require.Contains(t, byModel, "busy-cheap")
	require.InDelta(t, 0.05, byModel["busy-cheap"], 1e-9)

	apiKeyCosts, err := resolver.CostStatsByAPIKey(ctx, nil)
	require.NoError(t, err)
	byAPIKey := map[string]float64{}
	for _, item := range apiKeyCosts {
		byAPIKey[item.APIKeyName] = item.Cost
	}
	require.Contains(t, byAPIKey, "busy-cheap")
	require.InDelta(t, 0.05, byAPIKey["busy-cheap"], 1e-9)
}
