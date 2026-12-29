package gql

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/99designs/gqlgen/client"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/channelmodelprice"
	"github.com/looplj/axonhub/internal/ent/channelmodelpriceversion"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestSaveChannelModelPricesGraphQLSnapshot(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:price_snapshot_gql?mode=memory&_fk=1")
	defer db.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	ch := db.Channel.Create().SetType(channel.TypeOpenai).SetName("price snapshot fixture").
		SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetSupportedModels([]string{"model-a", "model-b"}).
		SetDefaultTestModel("model-a").SetStatus(channel.StatusDisabled).SaveX(ctx)
	channels := biz.NewChannelServiceForTest(db)
	defer channels.Stop()
	handler := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: channels})
	graphqlClient := client.New(handler.Graphql, func(request *client.Request) {
		request.HTTP = request.HTTP.WithContext(authz.WithTestBypass(request.HTTP.Context()))
	})
	const query = `mutation ($channel: ID!, $input: [SaveChannelModelPriceInput!]!, $expected: [ChannelModelPriceSnapshotInput!]) {
		saveChannelModelPrices(channelId: $channel, input: $input, expectedPrices: $expected) { id modelID referenceID }
	}`
	const legacy = `mutation ($channel: ID!, $input: [SaveChannelModelPriceInput!]!) {
		saveChannelModelPrices(channelId: $channel, input: $input) { id modelID referenceID }
	}`
	type row struct {
		ID          string
		ModelID     string
		ReferenceID string
	}
	var response struct{ SaveChannelModelPrices []row }
	channelID := fmt.Sprintf("gid://axonhub/Channel/%d", ch.ID)
	input := func(modelID, amount string) map[string]any {
		return map[string]any{"modelId": modelID, "price": map[string]any{"items": []any{map[string]any{
			"itemCode": "prompt_tokens", "pricing": map[string]any{"mode": "usage_per_unit", "usagePerUnit": amount},
		}}}}
	}
	baseline := []any{input("model-a", "1")}
	require.NoError(t, graphqlClient.Post(query, &response, client.Var("channel", channelID), client.Var("input", baseline), client.Var("expected", []any{})))
	require.Len(t, response.SaveChannelModelPrices, 1)
	first := response.SaveChannelModelPrices[0]
	require.NotEmpty(t, first.ReferenceID)
	require.Equal(t, "model-a", first.ModelID)
	snapshot := []any{map[string]any{"id": first.ID, "modelId": first.ModelID, "referenceId": first.ReferenceID}}

	// A legacy caller adds a row after the editor captured its full group.
	added := []any{input("model-a", "1"), input("model-b", "2")}
	require.NoError(t, graphqlClient.Post(legacy, &response, client.Var("channel", channelID), client.Var("input", added)))
	state := func() string {
		t.Helper()
		data, err := json.Marshal(struct {
			Channel  *ent.Channel
			Prices   []*ent.ChannelModelPrice
			Versions []*ent.ChannelModelPriceVersion
		}{
			Channel:  db.Channel.GetX(ctx, ch.ID),
			Prices:   db.ChannelModelPrice.Query().Where(channelmodelprice.ChannelID(ch.ID)).Order(ent.Asc(channelmodelprice.FieldID)).AllX(ctx),
			Versions: db.ChannelModelPriceVersion.Query().Where(channelmodelpriceversion.ChannelID(ch.ID)).Order(ent.Asc(channelmodelpriceversion.FieldID)).AllX(ctx),
		})
		require.NoError(t, err)
		return string(data)
	}
	before := state()
	err := graphqlClient.Post(query, &response, client.Var("channel", channelID), client.Var("input", baseline), client.Var("expected", snapshot))
	require.ErrorContains(t, err, "CHANNEL_MODEL_PRICES_STALE")
	require.JSONEq(t, before, state())
	err = graphqlClient.Post(query, &response, client.Var("channel", channelID), client.Var("input", []any{}), client.Var("expected", []any{}))
	require.ErrorContains(t, err, "CHANNEL_MODEL_PRICES_STALE")
	require.JSONEq(t, before, state())

	// Explicit null and an omitted variable both retain legacy replacement semantics.
	updated := []any{input("model-a", "3"), input("model-b", "2")}
	require.NoError(t, graphqlClient.Post(query, &response, client.Var("channel", channelID), client.Var("input", updated), client.Var("expected", nil)))
	require.Len(t, response.SaveChannelModelPrices, 2)
	nullRevision := response.SaveChannelModelPrices[0].ReferenceID
	require.NotEqual(t, first.ReferenceID, nullRevision)
	require.NoError(t, graphqlClient.Post(query, &response, client.Var("channel", channelID), client.Var("input", added)))
	require.Len(t, response.SaveChannelModelPrices, 2)
	require.NotEqual(t, nullRevision, response.SaveChannelModelPrices[0].ReferenceID)
	current := make([]any, len(response.SaveChannelModelPrices))
	for i, item := range response.SaveChannelModelPrices {
		current[i] = map[string]any{"id": item.ID, "modelId": item.ModelID, "referenceId": item.ReferenceID}
	}
	require.NoError(t, graphqlClient.Post(query, &response, client.Var("channel", channelID), client.Var("input", []any{}), client.Var("expected", current)))
	require.Empty(t, response.SaveChannelModelPrices)
	require.Zero(t, db.ChannelModelPrice.Query().Where(channelmodelprice.ChannelID(ch.ID)).CountX(ctx))

	// The editor must round-trip contextual tiers, including an unbounded final rate.
	contextPrice := input("model-a", "1")
	contextPrice["price"] = map[string]any{"items": []any{map[string]any{
		"itemCode": "completion_tokens", "pricing": map[string]any{"mode": "usage_context", "usageTiered": map[string]any{
			"tiers": []any{map[string]any{"upTo": 272000, "pricePerUnit": "40"}, map[string]any{"upTo": nil, "pricePerUnit": "60"}},
		}},
	}}}
	require.NoError(t, graphqlClient.Post(query, &response, client.Var("channel", channelID), client.Var("input", []any{contextPrice}), client.Var("expected", []any{})))
	saved := db.ChannelModelPrice.Query().Where(channelmodelprice.ChannelID(ch.ID)).OnlyX(ctx)
	pricing := saved.Price.Items[0].Pricing
	require.Equal(t, objects.PricingModeContext, pricing.Mode)
	require.Equal(t, int64(272000), *pricing.UsageTiered.Tiers[0].UpTo)
	require.Nil(t, pricing.UsageTiered.Tiers[1].UpTo)
	require.Equal(t, "60", pricing.UsageTiered.Tiers[1].PricePerUnit.String())
}
