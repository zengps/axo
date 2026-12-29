package biz

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/channelmodelprice"
	"github.com/looplj/axonhub/internal/ent/channelmodelpriceversion"
	"github.com/looplj/axonhub/internal/objects"
)

func TestChannelService_SaveChannelModelPrices(t *testing.T) {
	svc, client := setupTestChannelService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a test channel
	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenai).
		SetName("Test Channel").
		SetBaseURL("https://api.openai.com/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "key1"}).
		SetSupportedModels([]string{"gpt-4", "gpt-3.5-turbo"}).
		SetDefaultTestModel("gpt-4").
		SetStatus(channel.StatusEnabled).
		Save(ctx)
	require.NoError(t, err)

	price1 := objects.ModelPrice{
		Items: []objects.ModelPriceItem{
			{
				ItemCode: objects.PriceItemCodeUsage,
				Pricing: objects.Pricing{
					Mode:         objects.PricingModeUsagePerUnit,
					UsagePerUnit: loToDecimalPtr("0.01"),
				},
			},
		},
	}

	price2 := objects.ModelPrice{
		Items: []objects.ModelPriceItem{
			{
				ItemCode: objects.PriceItemCodeCompletion,
				Pricing: objects.Pricing{
					Mode:         objects.PricingModeUsagePerUnit,
					UsagePerUnit: loToDecimalPtr("0.02"),
				},
			},
		},
	}

	t.Run("batch create", func(t *testing.T) {
		inputs := []SaveChannelModelPriceInput{
			{
				ModelID: "gpt-4",
				Price:   price1,
			},
			{
				ModelID: "gpt-3.5-turbo",
				Price:   price2,
			},
		}

		results, err := svc.SaveChannelModelPrices(ctx, ch.ID, inputs)
		require.NoError(t, err)
		require.Len(t, results, 2)

		for _, res := range results {
			// Check if version is created
			version, err := client.ChannelModelPriceVersion.Query().
				Where(channelmodelpriceversion.ChannelModelPriceID(res.ID)).
				Only(ctx)
			require.NoError(t, err)
			require.Equal(t, channelmodelpriceversion.StatusActive, version.Status)
			require.Equal(t, res.ReferenceID, version.ReferenceID)
			require.Len(t, res.ReferenceID, 8)
		}
	})

	t.Run("batch update and archive old version", func(t *testing.T) {
		// First update gpt-4
		newPrice1 := price1
		newPrice1.Items[0].Pricing.UsagePerUnit = loToDecimalPtr("0.015")

		inputs := []SaveChannelModelPriceInput{
			{
				ModelID: "gpt-4",
				Price:   newPrice1,
			},
		}

		// Store old ref id
		oldPrice, err := client.ChannelModelPrice.Query().
			Where(
				channelmodelprice.ChannelID(ch.ID),
				channelmodelprice.ModelID("gpt-4"),
			).Only(ctx)
		require.NoError(t, err)

		oldRefID := oldPrice.ReferenceID

		// Wait a bit to ensure time difference
		time.Sleep(10 * time.Millisecond)

		results, err := svc.SaveChannelModelPrices(ctx, ch.ID, inputs)
		require.NoError(t, err)
		require.Len(t, results, 1)

		updatedPrice := results[0]
		require.NotEqual(t, oldRefID, updatedPrice.ReferenceID)
		require.Equal(t, newPrice1, updatedPrice.Price)

		// Check versions
		versions, err := client.ChannelModelPriceVersion.Query().
			Where(channelmodelpriceversion.ChannelModelPriceID(updatedPrice.ID)).
			Order(ent.Asc(channelmodelpriceversion.FieldEffectiveStartAt)).
			All(ctx)
		require.NoError(t, err)
		require.Len(t, versions, 2)

		// Old version should be archived
		require.Equal(t, channelmodelpriceversion.StatusArchived, versions[0].Status)
		require.NotNil(t, versions[0].EffectiveEndAt)
		require.Equal(t, oldRefID, versions[0].ReferenceID)

		// New version should be active
		require.Equal(t, channelmodelpriceversion.StatusActive, versions[1].Status)
		require.Nil(t, versions[1].EffectiveEndAt)
		require.Equal(t, updatedPrice.ReferenceID, versions[1].ReferenceID)
	})

	t.Run("delete missing models", func(t *testing.T) {
		// Only send gpt-3.5-turbo, gpt-4 should be deleted
		inputs := []SaveChannelModelPriceInput{
			{
				ModelID: "gpt-3.5-turbo",
				Price:   price2,
			},
		}

		// Verify gpt-4 exists before delete
		exists, err := client.ChannelModelPrice.Query().
			Where(
				channelmodelprice.ChannelID(ch.ID),
				channelmodelprice.ModelID("gpt-4"),
			).Exist(ctx)
		require.NoError(t, err)
		require.True(t, exists)

		results, err := svc.SaveChannelModelPrices(ctx, ch.ID, inputs)
		require.NoError(t, err)
		require.Len(t, results, 1) // Only gpt-3.5-turbo remains (as skip/update)

		// Verify gpt-4 is deleted
		exists, err = client.ChannelModelPrice.Query().
			Where(
				channelmodelprice.ChannelID(ch.ID),
				channelmodelprice.ModelID("gpt-4"),
			).Exist(ctx)
		require.NoError(t, err)
		require.False(t, exists)

		// Verify gpt-4 versions are archived
		versions, err := client.ChannelModelPriceVersion.Query().
			Where(
				channelmodelpriceversion.ChannelID(ch.ID),
				channelmodelpriceversion.ModelID("gpt-4"),
			).All(ctx)
		require.NoError(t, err)

		for _, v := range versions {
			require.Equal(t, channelmodelpriceversion.StatusArchived, v.Status)
			require.NotNil(t, v.EffectiveEndAt)
		}
	})

	t.Run("duplicate model id should error", func(t *testing.T) {
		inputs := []SaveChannelModelPriceInput{
			{
				ModelID: "gpt-4",
				Price:   price1,
			},
			{
				ModelID: "gpt-4",
				Price:   price2,
			},
		}

		_, err := svc.SaveChannelModelPrices(ctx, ch.ID, inputs)
		require.Error(t, err)
		require.Contains(t, err.Error(), "duplicate model price input")
		require.Contains(t, err.Error(), "model_id=gpt-4")
	})
}

func TestChannelService_SaveChannelModelPrices_StaleSnapshot(t *testing.T) {
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{{
		ItemCode: objects.PriceItemCodeUsage,
		Pricing:  objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: loToDecimalPtr("1")},
	}}}
	updatedPrice := objects.ModelPrice{Items: []objects.ModelPriceItem{{
		ItemCode: objects.PriceItemCodeUsage,
		Pricing:  objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: loToDecimalPtr("2")},
	}}}
	baselineInput := []SaveChannelModelPriceInput{{ModelID: "model-a", Price: price}, {ModelID: "model-b", Price: price}}
	for _, change := range []string{"addition", "update", "updated deletion target", "delete", "delete then recreate", "wrong row ID", "wrong model ID", "duplicate snapshot row"} {
		t.Run(change, func(t *testing.T) {
			svc, db := setupTestChannelService(t)
			defer db.Close()
			defer svc.Stop()
			ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
			ch := db.Channel.Create().SetType(channel.TypeOpenai).SetName("snapshot fixture").
				SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).
				SetSupportedModels([]string{"model-a", "model-b"}).SetDefaultTestModel("model-a").
				SetStatus(channel.StatusDisabled).SaveX(ctx)
			rows, err := svc.SaveChannelModelPrices(ctx, ch.ID, baselineInput)
			require.NoError(t, err)
			sessionA := lo.Map(rows, func(row *ent.ChannelModelPrice, _ int) ChannelModelPriceSnapshotInput {
				return ChannelModelPriceSnapshotInput{ID: row.ID, ModelID: row.ModelID, ReferenceID: row.ReferenceID}
			})
			sessionB := append([]ChannelModelPriceSnapshotInput(nil), sessionA...)
			var writerInput []SaveChannelModelPriceInput
			switch change {
			case "addition":
				writerInput = append(append([]SaveChannelModelPriceInput(nil), baselineInput...), SaveChannelModelPriceInput{ModelID: "model-c", Price: price})
			case "update":
				writerInput = []SaveChannelModelPriceInput{{ModelID: "model-a", Price: updatedPrice}, baselineInput[1]}
			case "updated deletion target":
				writerInput = []SaveChannelModelPriceInput{baselineInput[0], {ModelID: "model-b", Price: updatedPrice}}
			case "delete", "delete then recreate":
				writerInput = baselineInput[:1]
			case "wrong row ID":
				sessionA[0].ID = -1
			case "wrong model ID":
				sessionA[0].ModelID = "not-model-a"
			case "duplicate snapshot row":
				sessionA[1] = sessionA[0]
			}
			if writerInput != nil {
				_, err = svc.SaveChannelModelPrices(ctx, ch.ID, writerInput, sessionB)
				require.NoError(t, err)
			}
			if change == "delete then recreate" {
				_, err = svc.SaveChannelModelPrices(ctx, ch.ID, baselineInput)
				require.NoError(t, err)
			}

			state := func() []byte {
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
				return data
			}
			before := state()
			// A attempts an update plus an intentional deletion from its old snapshot.
			result, err := svc.SaveChannelModelPrices(ctx, ch.ID, []SaveChannelModelPriceInput{{ModelID: "model-a", Price: updatedPrice}}, sessionA)
			require.ErrorContains(t, err, "CHANNEL_MODEL_PRICES_STALE")
			require.Nil(t, result)
			require.JSONEq(t, string(before), string(state()), "rejected saves must roll back channel timestamps, current prices and version history")
		})
	}
}

func TestChannelService_SaveChannelModelPrices_CurrentSnapshotDeletion(t *testing.T) {
	svc, db := setupTestChannelService(t)
	defer db.Close()
	defer svc.Stop()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	ch := db.Channel.Create().SetType(channel.TypeOpenai).SetName("deletion fixture").
		SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetSupportedModels([]string{"keep", "delete"}).
		SetDefaultTestModel("keep").SetStatus(channel.StatusDisabled).SaveX(ctx)
	price := objects.ModelPrice{
		Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{
			Mode: objects.PricingModeTiered,
			UsageTiered: &objects.TieredPricing{Tiers: []objects.PriceTier{
				{UpTo: lo.ToPtr(int64(1000)), PricePerUnit: decimal.RequireFromString("1")},
				{PricePerUnit: decimal.RequireFromString("2")},
			}},
		}}},
		Schedule: &objects.PriceSchedule{Timezone: "UTC", Overrides: []objects.PriceOverride{{
			Name: "weekday", Priority: 1, When: objects.OverrideWhen{Weekdays: []int{1}},
			Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{
				Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: loToDecimalPtr("0.5"),
			}}},
		}}},
	}
	rows, err := svc.SaveChannelModelPrices(ctx, ch.ID, []SaveChannelModelPriceInput{{ModelID: "keep", Price: price}, {ModelID: "delete", Price: price}})
	require.NoError(t, err)
	expected := []ChannelModelPriceSnapshotInput{
		{ID: rows[1].ID, ModelID: rows[1].ModelID, ReferenceID: rows[1].ReferenceID},
		{ID: rows[0].ID, ModelID: rows[0].ModelID, ReferenceID: rows[0].ReferenceID},
	}
	results, err := svc.SaveChannelModelPrices(ctx, ch.ID, []SaveChannelModelPriceInput{{ModelID: "keep", Price: price}}, expected)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, rows[0].ReferenceID, results[0].ReferenceID)
	require.True(t, price.Equals(results[0].Price), "tier and schedule must survive the unchanged row")
	versions := db.ChannelModelPriceVersion.Query().Where(channelmodelpriceversion.ChannelID(ch.ID)).Order(ent.Asc(channelmodelpriceversion.FieldID)).AllX(ctx)
	require.Len(t, versions, 2)
	require.Equal(t, channelmodelpriceversion.StatusActive, versions[0].Status)
	require.Equal(t, channelmodelpriceversion.StatusArchived, versions[1].Status)
	require.NotNil(t, versions[1].EffectiveEndAt)

	_, err = svc.SaveChannelModelPrices(ctx, ch.ID, nil, []ChannelModelPriceSnapshotInput{{ID: results[0].ID, ModelID: "keep", ReferenceID: results[0].ReferenceID}})
	require.NoError(t, err)
	require.Zero(t, db.ChannelModelPrice.Query().Where(channelmodelprice.ChannelID(ch.ID)).CountX(ctx))
}

func TestChannelService_SaveChannelModelPrices_EmptySnapshot(t *testing.T) {
	svc, db := setupTestChannelService(t)
	defer db.Close()
	defer svc.Stop()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	ch := db.Channel.Create().SetType(channel.TypeOpenai).SetName("empty fixture").
		SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SetSupportedModels([]string{"model"}).
		SetDefaultTestModel("model").SetStatus(channel.StatusDisabled).SaveX(ctx)
	input := []SaveChannelModelPriceInput{{ModelID: "model", Price: objects.ModelPrice{Items: []objects.ModelPriceItem{{
		ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: loToDecimalPtr("1")},
	}}}}}
	_, err := svc.SaveChannelModelPrices(ctx, ch.ID, nil, []ChannelModelPriceSnapshotInput{})
	require.NoError(t, err)
	rows, err := svc.SaveChannelModelPrices(ctx, ch.ID, input, []ChannelModelPriceSnapshotInput{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	_, err = svc.SaveChannelModelPrices(ctx, ch.ID, nil, []ChannelModelPriceSnapshotInput{})
	require.ErrorContains(t, err, "CHANNEL_MODEL_PRICES_STALE")
	require.Equal(t, rows[0].ReferenceID, db.ChannelModelPrice.GetX(ctx, rows[0].ID).ReferenceID)
	// Explicit nil, like GraphQL null, keeps the legacy unconditional behavior.
	_, err = svc.SaveChannelModelPrices(ctx, ch.ID, nil, nil)
	require.NoError(t, err)
	require.Zero(t, db.ChannelModelPrice.Query().Where(channelmodelprice.ChannelID(ch.ID)).CountX(ctx))
}

func loToDecimalPtr(s string) *decimal.Decimal {
	d, _ := decimal.NewFromString(s)
	return &d
}

func TestChannelService_DuplicateChannelCopiesModelPrices(t *testing.T) {
	svc, client := setupTestChannelService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	source, err := client.Channel.Create().
		SetType(channel.TypeOpenai).
		SetName("Source Channel").
		SetBaseURL("https://api.openai.com/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "key1"}).
		SetSupportedModels([]string{"gpt-4", "gpt-4o"}).
		SetDefaultTestModel("gpt-4").
		SetStatus(channel.StatusEnabled).
		Save(ctx)
	require.NoError(t, err)

	price := objects.ModelPrice{
		Items: []objects.ModelPriceItem{
			{
				ItemCode: objects.PriceItemCodeUsage,
				Pricing: objects.Pricing{
					Mode:         objects.PricingModeUsagePerUnit,
					UsagePerUnit: loToDecimalPtr("0.01"),
				},
			},
		},
	}

	sourcePrices, err := svc.SaveChannelModelPrices(ctx, source.ID, []SaveChannelModelPriceInput{
		{ModelID: "gpt-4", Price: price},
	})
	require.NoError(t, err)
	require.Len(t, sourcePrices, 1)

	duplicated, err := svc.DuplicateChannel(ctx, source.ID, ent.CreateChannelInput{
		Type:             channel.TypeOpenai,
		BaseURL:          lo.ToPtr("https://api.openai.com/v1"),
		Name:             "Source Channel (1)",
		Credentials:      objects.ChannelCredentials{APIKey: "key2"},
		SupportedModels:  []string{"gpt-4", "gpt-4o"},
		DefaultTestModel: "gpt-4",
	})
	require.NoError(t, err)

	copiedPrices, err := client.ChannelModelPrice.Query().
		Where(channelmodelprice.ChannelID(duplicated.ID)).
		All(ctx)
	require.NoError(t, err)
	require.Len(t, copiedPrices, 1)

	copiedPrice := copiedPrices[0]
	require.Equal(t, "gpt-4", copiedPrice.ModelID)
	require.Equal(t, price, copiedPrice.Price)
	require.NotEqual(t, sourcePrices[0].ReferenceID, copiedPrice.ReferenceID)
	require.Len(t, copiedPrice.ReferenceID, 8)

	copiedVersion, err := client.ChannelModelPriceVersion.Query().
		Where(channelmodelpriceversion.ChannelModelPriceID(copiedPrice.ID)).
		Only(ctx)
	require.NoError(t, err)
	require.Equal(t, duplicated.ID, copiedVersion.ChannelID)
	require.Equal(t, "gpt-4", copiedVersion.ModelID)
	require.Equal(t, price, copiedVersion.Price)
	require.Equal(t, channelmodelpriceversion.StatusActive, copiedVersion.Status)
	require.Nil(t, copiedVersion.EffectiveEndAt)
	require.Equal(t, copiedPrice.ReferenceID, copiedVersion.ReferenceID)
}

func TestCalculatePriceChanges(t *testing.T) {
	price1 := objects.ModelPrice{
		Items: []objects.ModelPriceItem{
			{ItemCode: objects.PriceItemCodeUsage},
		},
	}
	price2 := objects.ModelPrice{
		Items: []objects.ModelPriceItem{
			{ItemCode: objects.PriceItemCodeCompletion},
		},
	}

	existingPrices := []*ent.ChannelModelPrice{
		{
			ID:      1,
			ModelID: "gpt-4",
			Price:   price1,
		},
	}

	tests := []struct {
		name           string
		existingPrices []*ent.ChannelModelPrice
		inputs         []SaveChannelModelPriceInput
		want           []PriceChangeAction
	}{
		{
			name:           "create and update",
			existingPrices: existingPrices,
			inputs: []SaveChannelModelPriceInput{
				{
					ModelID: "gpt-4",
					Price:   price1,
				},
				{
					ModelID: "gpt-3.5-turbo",
					Price:   price2,
				},
			},
			want: []PriceChangeAction{
				{
					Type:          ActionTypeSkip,
					ModelID:       "gpt-4",
					Price:         price1,
					ExistingPrice: existingPrices[0],
				},
				{
					Type:          ActionTypeCreate,
					ModelID:       "gpt-3.5-turbo",
					Price:         price2,
					ExistingPrice: nil,
				},
			},
		},
		{
			name:           "all create",
			existingPrices: []*ent.ChannelModelPrice{},
			inputs: []SaveChannelModelPriceInput{
				{
					ModelID: "gpt-4",
					Price:   price1,
				},
			},
			want: []PriceChangeAction{
				{
					Type:          ActionTypeCreate,
					ModelID:       "gpt-4",
					Price:         price1,
					ExistingPrice: nil,
				},
			},
		},
		{
			name:           "all update",
			existingPrices: existingPrices,
			inputs: []SaveChannelModelPriceInput{
				{
					ModelID: "gpt-4",
					Price:   price2,
				},
			},
			want: []PriceChangeAction{
				{
					Type:          ActionTypeUpdate,
					ModelID:       "gpt-4",
					Price:         price2,
					ExistingPrice: existingPrices[0],
				},
			},
		},
		{
			name:           "delete missing",
			existingPrices: existingPrices,
			inputs:         []SaveChannelModelPriceInput{},
			want: []PriceChangeAction{
				{
					Type:          ActionTypeDelete,
					ModelID:       "gpt-4",
					ExistingPrice: existingPrices[0],
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculatePriceChanges(tt.existingPrices, tt.inputs)
			assert.Equal(t, tt.want, got)
		})
	}
}
