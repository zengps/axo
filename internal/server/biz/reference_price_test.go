package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
)

type referenceTestTransport func(*http.Request) (*http.Response, error)

func (f referenceTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReferencePricesRefreshAndUsage(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:reference_prices?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	system := NewSystemService(SystemServiceParams{Ent: db})
	svc := NewReferencePriceService(system)
	body := `{
		"openai":{"models":{
			"target":{"id":"gpt-fixture","family":"gpt-fixture","modalities":{"output":["text"]},"cost":{"input":2,"output":8,"cache_read":0.5}},
			"third-party":{"id":"claude-other","family":"claude-other","modalities":{"output":["text"]},"cost":{"input":4,"output":20}},
			"incomplete":{"id":"gpt-incomplete","family":"gpt-incomplete","modalities":{"output":["text"]},"cost":{"input":4}}
		}},
		"aggregator":{"models":{"target":{"id":"gpt-fixture","family":"gpt-fixture","modalities":{"output":["text"]},"cost":{"input":27,"output":30}}}}
	}`
	fetches := 0
	svc.client.Transport = referenceTestTransport(func(r *http.Request) (*http.Response, error) {
		fetches++
		require.Equal(t, referencePriceURL, r.URL.String())
		require.Empty(t, r.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	view, err := svc.Refresh(ctx)
	require.NoError(t, err)
	require.Len(t, view.Prices, 1)
	require.Equal(t, "gpt-fixture", view.Prices[0].Model)
	body = `{"openai":{"models":{}}}`
	_, err = svc.Refresh(ctx)
	require.ErrorContains(t, err, "no usable reference prices")
	require.Equal(t, view, svc.Snapshot())

	_, err = svc.SetInterval(ctx, 0)
	require.NoError(t, err)
	svc.lastAttempt = time.Now().Add(-48 * time.Hour)
	svc.refreshIfDue(ctx)
	require.Equal(t, 2, fetches, "disabled automatic refresh must not fetch")
	_, err = svc.SetInterval(ctx, 24)
	require.NoError(t, err)
	svc.refreshIfDue(ctx)
	require.Equal(t, 3, fetches, "due refresh must run once")
	svc.refreshIfDue(ctx)
	require.Equal(t, 3, fetches, "failed refresh must not spin")

	p := db.Project.Create().SetName("price reference fixture").SaveX(ctx)
	row := db.Channel.Create().SetName("price reference fixture").SetType("openai").
		SetBaseURL("http://127.0.0.1:1/v1").SetSupportedModels([]string{"gpt-fixture"}).
		SetDefaultTestModel("gpt-fixture").SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SaveX(ctx)
	req := db.Request.Create().SetProjectID(p.ID).SetChannelID(row.ID).SetModelID("alias").
		SetStatus(request.StatusCompleted).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
	channels := NewChannelServiceForTest(db)
	ch := &Channel{Channel: row}
	channels.SetEnabledChannelsForTest([]*Channel{ch})
	logs := NewUsageLogService(db, system, channels)
	logs.referencePrices = svc
	usage := &llm.Usage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}
	params := CreateUsageLogParams{RequestID: req.ID, ProjectID: p.ID, ChannelID: row.ID, ActualModelID: "gpt-fixture", Usage: usage, Source: usagelog.SourceAPI, Format: "openai/chat_completions"}
	created, err := logs.CreateUsageLog(ctx, params)
	require.NoError(t, err)
	require.NotNil(t, created.TotalCost)
	require.InDelta(t, 0.006, *created.TotalCost, 1e-10)
	require.Empty(t, created.CostPriceReferenceID, "public estimates must not masquerade as a channel price version")
	logs.InjectUsageCost(ctx, row.ID, "gpt-fixture-custom", usage)
	require.Nil(t, usage.Cost, "unknown reseller/model variants must not silently inherit a price")

	db.ChannelModelPrice.Create().SetChannelID(row.ID).SetModelID("gpt-fixture").SetReferenceID("manual").
		SetPrice(objects.ModelPrice{Items: []objects.ModelPriceItem{{
			ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: toDecimalPtr("3")},
		}}}).SaveX(ctx)
	channels.preloadModelPrices(ctx, ch)
	_, cost, ref := logs.computeUsageCost(ctx, row.ID, "gpt-fixture", usage)
	require.Equal(t, "manual", ref)
	require.NotNil(t, cost)
	require.InDelta(t, 0.003, *cost, 1e-10)
	require.InDelta(t, 0.006, *db.UsageLog.GetX(ctx, created.ID).TotalCost, 1e-10, "existing usage is not recalculated")
}

func TestReferencePriceImportIsOfflineAndKeepsLastGoodOnInvalidInput(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:reference_import?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	system := NewSystemService(SystemServiceParams{Ent: db})
	svc := NewReferencePriceService(system)
	svc.client.Transport = referenceTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("import attempted an upstream fetch")
		return nil, nil
	})
	when := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	view := ReferencePriceSnapshot{Source: referencePriceURL, IntervalHours: 12, UpdatedAt: &when,
		Prices: []ReferencePrice{{Model: "gpt-fixture", Provider: "openai", ReferencePriceRates: ReferencePriceRates{Input: lo.ToPtr(1.0), Output: lo.ToPtr(2.0)}}}}
	_, err := svc.ImportReferencePriceSnapshot(ctx, view)
	require.NoError(t, err)
	_, found := svc.lookup("gpt-fixture", &llm.Usage{})
	require.True(t, found)
	raw, err := system.getSystemValue(ctx, referencePriceKey)
	require.NoError(t, err)
	bad := view
	bad.Prices = []ReferencePrice{view.Prices[0], view.Prices[0]}
	_, err = svc.ImportReferencePriceSnapshot(ctx, bad)
	require.ErrorIs(t, err, ErrInvalidReferencePriceSnapshot)
	require.Equal(t, view, svc.Snapshot())
	after, err := system.getSystemValue(ctx, referencePriceKey)
	require.NoError(t, err)
	require.Equal(t, raw, after)
}

func TestReferencePriceImportRejectsMissingRatesAndPreservesZero(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:reference_presence?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	system := NewSystemService(SystemServiceParams{Ent: db})
	svc := NewReferencePriceService(system)
	svc.client.Transport = referenceTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("snapshot import must be offline")
		return nil, nil
	})
	decode := func(row string) ReferencePriceSnapshot {
		var view ReferencePriceSnapshot
		require.NoError(t, json.Unmarshal([]byte(`{"source":"`+referencePriceURL+`","interval_hours":0,"updated_at":"2026-01-01T00:00:00Z","prices":[`+row+`]}`), &view))
		return view
	}
	good := decode(`{"model":"gpt-presence","provider":"openai","input":1,"output":2}`)
	_, err := svc.ImportReferencePriceSnapshot(ctx, good)
	require.NoError(t, err)
	raw, err := system.getSystemValue(ctx, referencePriceKey)
	require.NoError(t, err)
	for _, rates := range []string{`"input":2`, `"output":2`, `"input":null,"output":2`, `"input":2,"output":null`} {
		t.Run(rates, func(t *testing.T) {
			_, err := svc.ImportReferencePriceSnapshot(ctx, decode(`{"model":"gpt-presence","provider":"openai",`+rates+`}`))
			require.ErrorIs(t, err, ErrInvalidReferencePriceSnapshot)
			require.Equal(t, good, svc.Snapshot())
			after, err := system.getSystemValue(ctx, referencePriceKey)
			require.NoError(t, err)
			require.Equal(t, raw, after)
		})
	}
	for _, rates := range []string{`"input":0,"output":2`, `"input":2,"output":0`, `"input":0,"output":0,"cache_read":0,"cache_write":0`} {
		view := decode(`{"model":"gpt-presence","provider":"openai",` + rates + `}`)
		_, err := svc.ImportReferencePriceSnapshot(ctx, view)
		require.NoError(t, err)
		price, ok := svc.lookup("gpt-presence", &llm.Usage{})
		require.True(t, ok)
		require.Equal(t, *view.Prices[0].Input, price.Items[0].Pricing.UsagePerUnit.InexactFloat64())
		require.Equal(t, *view.Prices[0].Output, price.Items[1].Pricing.UsagePerUnit.InexactFloat64())
	}
}

func TestReferencePriceContextBandsCreateUsageLog(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:reference_context?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	system := NewSystemService(SystemServiceParams{Ent: db})
	svc := NewReferencePriceService(system)
	svc.client.Transport = referenceTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("snapshot import must not fetch prices")
		return nil, nil
	})
	// Synthetic quote using the exact context-band shape and Gemini 3.1 Pro
	// input/output/cache-read rates published in the bundled models.dev catalog.
	var view ReferencePriceSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{
		"source":"`+referencePriceURL+`","interval_hours":0,"updated_at":"2026-01-01T00:00:00Z","prices":[
		{"model":"gemini-context-fixture","provider":"google","input":2,"output":12,"cache_read":0.2,"tiers":[
			{"input":4,"output":18,"cache_read":0.4,"tier":{"type":"context","size":200000}}
		],"context_over_200k":{"input":4,"output":18,"cache_read":0.4}},
		{"model":"gpt-zero-fixture","provider":"openai","input":1,"output":2,"cache_read":0.5,"cache_write":1.25,"tiers":[
			{"input":0,"output":0,"cache_read":0,"cache_write":0,"tier":{"type":"context","size":200000}}
		]},
		{"model":"gpt-three-bands","provider":"openai","input":1,"output":2,"tiers":[
			{"input":5,"output":6,"tier":{"type":"context","size":400000}},
			{"input":3,"output":4,"tier":{"type":"context","size":200000}}
		]},
		{"model":"gpt-272k-fixture","provider":"openai","input":10,"output":50,"cache_read":1,"cache_write":12.5,"tiers":[
			{"input":20,"output":75,"cache_read":2,"cache_write":25,"tier":{"size":272000}}
		],"context_over_200k":{"input":20,"output":75,"cache_read":2,"cache_write":25}}
	]}`), &view))
	installed, err := svc.ImportReferencePriceSnapshot(ctx, view)
	require.NoError(t, err)
	require.Len(t, installed.Prices[0].Tiers, 1, "synonymous bands must not be charged twice")
	require.Nil(t, installed.Prices[0].ContextOver200k)
	project := db.Project.Create().SetName("context quote fixture").SaveX(ctx)
	row := db.Channel.Create().SetName("context quote fixture").SetType("openai").
		SetBaseURL("http://127.0.0.1:1/v1").SetSupportedModels([]string{"gemini-context-fixture"}).
		SetDefaultTestModel("gemini-context-fixture").SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SaveX(ctx)
	channels := NewChannelServiceForTest(db)
	ch := &Channel{Channel: row}
	channels.SetEnabledChannelsForTest([]*Channel{ch})
	logs := NewUsageLogService(db, system, channels)
	logs.referencePrices = svc
	tests := []struct {
		name, model                string
		input, output, read, write int64
		want                       float64
	}{
		{"boundary", "gemini-context-fixture", 200000, 10, 0, 0, 0.40012},
		{"above boundary", "gemini-context-fixture", 200001, 10, 0, 0, 0.800184},
		{"cached input counts toward band", "gemini-context-fixture", 200001, 10, 200000, 0, 0.080184},
		{"output does not select band", "gemini-context-fixture", 200000, 200001, 0, 0, 2.800012},
		{"explicit zero base band", "gpt-zero-fixture", 200000, 10, 100000, 50000, 0.16252},
		{"explicit zero context band", "gpt-zero-fixture", 200001, 10, 100000, 50000, 0},
		{"intermediate band boundary", "gpt-three-bands", 400000, 1, 0, 0, 1.200004},
		{"highest band", "gpt-three-bands", 400001, 1, 0, 0, 2.000011},
		{"higher threshold does not start at 200k", "gpt-272k-fixture", 200001, 1, 0, 0, 2.00006},
		{"higher threshold boundary", "gpt-272k-fixture", 272000, 1, 0, 0, 2.72005},
		{"higher threshold above boundary", "gpt-272k-fixture", 272001, 1, 0, 0, 5.440095},
		{"higher threshold includes cached input", "gpt-272k-fixture", 272001, 1, 200000, 50000, 2.090095},
	}
	var first *ent.UsageLog
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := db.Request.Create().SetProjectID(project.ID).SetChannelID(row.ID).SetModelID("alias").
				SetStatus(request.StatusCompleted).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
			usage := &llm.Usage{PromptTokens: test.input, CompletionTokens: test.output, TotalTokens: test.input + test.output,
				PromptTokensDetails: &llm.PromptTokensDetails{CachedTokens: test.read, WriteCachedTokens: test.write}}
			logs.InjectUsageCost(ctx, row.ID, test.model, usage)
			require.NotNil(t, usage.Cost)
			require.InDelta(t, test.want, *usage.Cost, 1e-10, "client estimate")
			created, err := logs.CreateUsageLog(ctx, CreateUsageLogParams{RequestID: req.ID, ProjectID: project.ID, ChannelID: row.ID,
				ActualModelID: test.model, Usage: usage, Source: usagelog.SourceAPI, Format: "openai/chat_completions"})
			require.NoError(t, err)
			require.NotNil(t, created.TotalCost)
			require.InDelta(t, test.want, *created.TotalCost, 1e-10, "stored estimate")
			require.Empty(t, created.CostPriceReferenceID)
			if first == nil {
				first = created
			}
		})
	}
	// Reimporting a legitimate export preserves all tier rates and performs no fetch.
	exported, err := json.Marshal(svc.Snapshot())
	require.NoError(t, err)
	var imported ReferencePriceSnapshot
	require.NoError(t, json.Unmarshal(exported, &imported))
	_, err = svc.ImportReferencePriceSnapshot(ctx, imported)
	require.NoError(t, err)
	db.ChannelModelPrice.Create().SetChannelID(row.ID).SetModelID("gemini-context-fixture").SetReferenceID("manual-context").
		SetPrice(objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage,
			Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: toDecimalPtr("3")}}}}).SaveX(ctx)
	channels.preloadModelPrices(ctx, ch)
	manualUsage := &llm.Usage{PromptTokens: 200001, CompletionTokens: 10, TotalTokens: 200011}
	req := db.Request.Create().SetProjectID(project.ID).SetChannelID(row.ID).SetModelID("alias").
		SetStatus(request.StatusCompleted).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
	created, err := logs.CreateUsageLog(ctx, CreateUsageLogParams{RequestID: req.ID, ProjectID: project.ID, ChannelID: row.ID,
		ActualModelID: "gemini-context-fixture", Usage: manualUsage, Source: usagelog.SourceAPI, Format: "openai/chat_completions"})
	require.NoError(t, err)
	require.Equal(t, "manual-context", created.CostPriceReferenceID)
	require.InDelta(t, 0.600003, *created.TotalCost, 1e-10)
	require.InDelta(t, 0.40012, *db.UsageLog.GetX(ctx, first.ID).TotalCost, 1e-10, "historic reference estimates are immutable")
}

func TestReferencePriceInvalidContextBandsKeepLastGood(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:reference_invalid_context?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	system := NewSystemService(SystemServiceParams{Ent: db})
	svc := NewReferencePriceService(system)
	var view ReferencePriceSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{"source":"`+referencePriceURL+`","interval_hours":0,"updated_at":"2026-01-01T00:00:00Z","prices":[{"model":"gpt-bands","provider":"openai","input":1,"output":2}]}`), &view))
	_, err := svc.ImportReferencePriceSnapshot(ctx, view)
	require.NoError(t, err)
	raw, err := system.getSystemValue(ctx, referencePriceKey)
	require.NoError(t, err)
	for _, shape := range []string{
		`"tiers":[{"input":3,"output":4,"tier":{"type":"output","size":200000}}]`,
		`"tiers":[{"input":3,"output":4,"tier":{"type":"context","size":0}}]`,
		`"tiers":[{"input":3,"tier":{"type":"context","size":200000}}]`,
		`"tiers":[{"input":3,"output":null,"tier":{"type":"context","size":200000}}]`,
		`"tiers":[{"input":3,"output":4,"tier":{"type":"context","size":200000}},{"input":5,"output":6,"tier":{"type":"context","size":200000}}]`,
		`"tiers":[{"input":3,"output":4,"tier":{"type":"context","size":200000}}],"context_over_200k":{"input":5,"output":6}`,
		`"tiers":[{"input":3,"output":4,"tier":{"type":"context","size":128000}}],"context_over_200k":{"input":3,"output":4}`,
		`"tiers":[{"input":3,"output":4,"tier":{"type":"context","size":200000,"up_to":400000}}]`,
		`"context_over_500k":{"input":3,"output":4}`,
		`"tiers":null`,
		`"context_over_200k":null`,
		`"tiers":[{"input":3,"output":4,"tier":{"type":null,"size":200000}}]`,
		`"tiers":[{"input":3,"output":4,"tier":{"type":"","size":200000}}]`,
		`"context_over_200k":{"input":3,"output":4,"tier":{"type":"output","size":200000}}`,
		`"tiers":[{"input":3,"output":4,"tier":{"type":"context","size":200000}},{"input":5,"output":6,"tier":{"type":"context","size":400000}}],"context_over_200k":{"input":3,"output":4}`,
	} {
		t.Run(shape, func(t *testing.T) {
			row := `{"model":"gpt-bands","provider":"openai","input":1,"output":2,` + shape + `}`
			bad := fmt.Sprintf(`{"source":%q,"interval_hours":0,"updated_at":"2026-01-01T00:00:00Z","prices":[%s]}`, referencePriceURL, row)
			var imported ReferencePriceSnapshot
			err := json.Unmarshal([]byte(bad), &imported)
			if err == nil {
				_, err = svc.ImportReferencePriceSnapshot(ctx, imported)
			}
			require.Error(t, err)
			require.Equal(t, view, svc.Snapshot())
			after, err := system.getSystemValue(ctx, referencePriceKey)
			require.NoError(t, err)
			require.Equal(t, raw, after)
			catalog := `{"openai":{"models":{"fixture":{"id":"gpt-bands","family":"gpt","modalities":{"output":["text"]},"cost":` + row + `}}}}`
			svc.client.Transport = referenceTestTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(catalog))}, nil
			})
			refreshed, err := svc.Refresh(ctx)
			require.NoError(t, err)
			require.Empty(t, refreshed.Prices, "a bad tier must not degrade to its cheaper base rate")
			require.Len(t, refreshed.Issues, 1)
			require.Equal(t, "gpt-bands", refreshed.Issues[0].Model)
			_, found := svc.lookup("gpt-bands", &llm.Usage{PromptTokens: 200001})
			require.False(t, found)
			_, err = svc.ImportReferencePriceSnapshot(ctx, view)
			require.NoError(t, err)
		})
	}
}

func TestReferencePriceCatalogContextAliases(t *testing.T) {
	for _, shape := range []string{
		`"context_over_200k":{"input":4,"output":18,"cache_read":0.4}`,
		`"tiers":[{"input":4,"output":18,"cache_read":0.4,"tier":{"type":"context","size":200000}}]`,
		`"tiers":[{"input":4,"output":18,"cache_read":0.4,"tier":{"type":"context","size":200000}},{"input":4,"output":18,"cache_read":0.4,"tier":{"type":"context","size":200000}}],"context_over_200k":{"input":4,"output":18,"cache_read":0.4}`,
	} {
		catalog := `{"google":{"models":{"fixture":{"id":"gemini-bands","family":"gemini","modalities":{"output":["text"]},"cost":{"input":2,"output":12,"cache_read":0.2,` + shape + `}}}}}`
		prices, issues, err := parseReferencePrices([]byte(catalog))
		require.NoError(t, err)
		require.Empty(t, issues)
		require.Len(t, prices, 1)
		require.Len(t, prices[0].Tiers, 1)
		svc := NewReferencePriceService(nil)
		svc.state.Store(buildReferencePriceState(ReferencePriceSnapshot{Prices: prices}))
		price, ok := svc.lookup("gemini-bands", &llm.Usage{PromptTokens: 200001})
		require.True(t, ok)
		require.Equal(t, 4.0, price.Items[0].Pricing.UsagePerUnit.InexactFloat64())
		require.Equal(t, 18.0, price.Items[1].Pricing.UsagePerUnit.InexactFloat64())
		require.Equal(t, 0.4, price.Items[2].Pricing.UsagePerUnit.InexactFloat64())
	}
}

func TestReferencePriceRefreshQuarantinesOnlyAmbiguousModel(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:reference_quarantine?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	svc := NewReferencePriceService(NewSystemService(SystemServiceParams{Ent: db}))
	var old ReferencePriceSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{"source":"`+referencePriceURL+`","interval_hours":0,"updated_at":"2026-01-01T00:00:00Z","prices":[
		{"model":"gpt-known-bands","provider":"openai","input":1,"output":2,"tiers":[{"input":3,"output":4,"tier":{"type":"context","size":272000}}]},
		{"model":"gpt-flat","provider":"openai","input":1,"output":2},
		{"model":"gpt-duplicate","provider":"openai","input":1,"output":2,"tiers":[{"input":3,"output":4,"tier":{"type":"context","size":272000}}]}
	]}`), &old))
	_, err := svc.ImportReferencePriceSnapshot(ctx, old)
	require.NoError(t, err)
	svc.client.Transport = referenceTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"openai":{"models":{
			"known":{"id":"gpt-known-bands","family":"gpt","modalities":{"output":["text"]},"cost":{"input":10,"output":20,"tiers":[{"input":30,"output":40,"tier":{"type":"context","size":272000}}],"context_over_200k":{"input":31,"output":40}}},
			"flat":{"id":"gpt-flat","family":"gpt","modalities":{"output":["text"]},"cost":{"input":10,"output":20,"tiers":[{"input":30,"output":40,"tier":{"type":"output","size":272000}}]}},
			"good":{"id":"gpt-good","family":"gpt","modalities":{"output":["text"]},"cost":{"input":5,"output":6}},
			"duplicate":{"id":"gpt-duplicate","family":"gpt","modalities":{"output":["text"]},"cost":{"input":10,"output":20}}
		}},"anthropic":{"models":{
			"duplicate":{"id":"gpt-duplicate","family":"claude","modalities":{"output":["text"]},"cost":{"input":10,"output":20,"tiers":[{"input":30,"output":40,"tier":{"type":"output","size":272000}}]}}
		}}}`))}, nil
	})
	view, err := svc.Refresh(ctx)
	require.NoError(t, err)
	require.Len(t, view.Prices, 2)
	require.Len(t, view.Issues, 3)
	_, foundDuplicate := svc.lookup("gpt-duplicate", &llm.Usage{PromptTokens: 272001})
	require.False(t, foundDuplicate, "one valid and one invalid source quote must not restore the former provider's tier")
	for _, issue := range view.Issues {
		if issue.Model == "gpt-duplicate" {
			require.False(t, issue.Retained)
		}
	}
	// The final lookup table must reject duplicate candidates as well, even if
	// a future refresh merge accidentally appends a retained quote twice.
	duplicateState := buildReferencePriceState(ReferencePriceSnapshot{Prices: []ReferencePrice{old.Prices[0], old.Prices[0]}})
	duplicateLookup := NewReferencePriceService(nil)
	duplicateLookup.state.Store(duplicateState)
	_, foundDuplicate = duplicateLookup.lookup("gpt-known-bands", &llm.Usage{PromptTokens: 272001})
	require.False(t, foundDuplicate)
	require.True(t, slices.ContainsFunc(view.Issues, func(issue ReferencePriceIssue) bool { return issue.Model == "gpt-known-bands" && issue.Retained }))
	_, found := svc.lookup("gpt-flat", &llm.Usage{PromptTokens: 200001})
	require.False(t, found, "a flattened old price cannot prove long-context rates")
	price, found := svc.lookup("gpt-known-bands", &llm.Usage{PromptTokens: 272001})
	require.True(t, found)
	require.Equal(t, 3.0, price.Items[0].Pricing.UsagePerUnit.InexactFloat64(), "retain a prior explicit-band quote")
	price, found = svc.lookup("gpt-good", &llm.Usage{PromptTokens: 200001})
	require.True(t, found)
	require.Equal(t, 5.0, price.Items[0].Pricing.UsagePerUnit.InexactFloat64(), "unrelated good models still update")
	project := db.Project.Create().SetName("quarantined quote fixture").SaveX(ctx)
	row := db.Channel.Create().SetName("quarantined quote fixture").SetType("openai").
		SetBaseURL("http://127.0.0.1:1/v1").SetSupportedModels([]string{"gpt-flat"}).
		SetDefaultTestModel("gpt-flat").SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).SaveX(ctx)
	channels := NewChannelServiceForTest(db)
	channels.SetEnabledChannelsForTest([]*Channel{{Channel: row}})
	logs := NewUsageLogService(db, svc.system, channels)
	logs.referencePrices = svc
	for _, model := range []string{"gpt-flat", "gpt-duplicate", "gpt-known-bands", "gpt-good"} {
		req := db.Request.Create().SetProjectID(project.ID).SetChannelID(row.ID).SetModelID("alias").
			SetStatus(request.StatusCompleted).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(ctx)
		usage := &llm.Usage{PromptTokens: 272001, CompletionTokens: 1, TotalTokens: 272002}
		logs.InjectUsageCost(ctx, row.ID, model, usage)
		created, err := logs.CreateUsageLog(ctx, CreateUsageLogParams{RequestID: req.ID, ProjectID: project.ID, ChannelID: row.ID,
			ActualModelID: model, Usage: usage, Source: usagelog.SourceAPI, Format: "openai/chat_completions"})
		require.NoError(t, err)
		if model == "gpt-flat" || model == "gpt-duplicate" {
			require.Nil(t, usage.Cost, "ambiguous quotes must not produce a client amount")
			require.Nil(t, created.TotalCost, "ambiguous quotes must not persist a fabricated amount")
		} else {
			want := 0.816007
			if model == "gpt-good" {
				want = 1.360011
			}
			require.NotNil(t, usage.Cost)
			require.NotNil(t, created.TotalCost)
			require.InDelta(t, want, *usage.Cost, 1e-10)
			require.InDelta(t, want, *created.TotalCost, 1e-10)
		}
	}
}

func TestReferencePriceCatalogHigherThresholdMirror(t *testing.T) {
	for _, size := range []int64{256000, 272000, 512000} {
		catalog := fmt.Sprintf(`{"openai":{"models":{"fixture":{"id":"gpt-high-context","family":"gpt","modalities":{"output":["text"]},"cost":{"input":2,"output":3,"tiers":[{"input":4,"output":6,"tier":{"type":"context","size":%d}}],"context_over_200k":{"input":4,"output":6}}}}}}`, size)
		prices, issues, err := parseReferencePrices([]byte(catalog))
		require.NoError(t, err)
		require.Empty(t, issues)
		require.Len(t, prices, 1)
		require.Len(t, prices[0].Tiers, 1)
		require.Equal(t, size, prices[0].Tiers[0].Tier.Size)
		svc := NewReferencePriceService(nil)
		svc.state.Store(buildReferencePriceState(ReferencePriceSnapshot{Prices: prices}))
		for _, input := range []int64{200001, size, size + 1} {
			price, found := svc.lookup("gpt-high-context", &llm.Usage{PromptTokens: input})
			require.True(t, found)
			want := 2.0
			if input > size {
				want = 4.0
			}
			require.Equal(t, want, price.Items[0].Pricing.UsagePerUnit.InexactFloat64())
		}
	}
}
