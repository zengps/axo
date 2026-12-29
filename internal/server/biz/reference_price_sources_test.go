package biz

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/llm"
)

func TestReferencePriceAggregateRefreshAndRecovery(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:reference_aggregate?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	system := NewSystemService(SystemServiceParams{Ent: db})
	svc := NewReferencePriceService(system)
	const aggregate = `{
		"openai":{"models":{"a":{"id":"gpt-example","family":"gpt","modalities":{"output":["text"]},"cost":{"input":8,"output":40,"tiers":[{"tier":{"type":"context","size":272000},"input":16,"output":60}]}}}},
		"google":{"models":{"b":{"id":"gemini-example","family":"gemini","modalities":{"output":["text"]},"cost":{"input":3,"output":15}}}}
	}`
	calls := 0
	body := aggregate
	svc.client.Transport = referenceTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "https://models.dev/api.json", r.URL.String())
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "application/json", r.Header.Get("Accept"))
		require.Empty(t, r.Header.Get("Authorization"))
		require.Empty(t, r.Header.Get("Cookie"))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	// A saved price from an earlier release remains usable offline. Refreshing
	// must replace it with the aggregate rate, not resurrect the old override.
	var legacy ReferencePriceSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{"source":"https://models.dev/api.json","interval_hours":24,"updated_at":"2026-01-01T00:00:00Z","openai_updated_at":"2026-01-01T00:00:00Z","prices":[{"model":"gpt-example","provider":"openai","openai_standard":true,"input":99,"output":100,"tiers":[{"tier":{"type":"context","size":272000},"input":120,"output":150}]}]}`), &legacy))
	_, err := svc.ImportReferencePriceSnapshot(ctx, legacy)
	require.NoError(t, err)
	require.Zero(t, calls)
	assertRate := func(model string, tokens int64, rate float64) {
		t.Helper()
		price, found := svc.lookup(model, &llm.Usage{PromptTokens: tokens})
		require.True(t, found)
		require.Equal(t, rate, price.Items[0].Pricing.UsagePerUnit.InexactFloat64())
	}
	assertRate("gpt-example", 272001, 120)
	view, err := svc.Refresh(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	assertRate("gpt-example", 272000, 8)
	assertRate("gpt-example", 272001, 16)
	assertRate("gemini-example", 100, 3)
	before, err := system.getSystemValue(ctx, referencePriceKey)
	require.NoError(t, err)
	require.NotContains(t, before, "openai_standard")
	require.NotContains(t, before, "openai_updated_at")

	body = "<html>no price data</html>"
	_, err = svc.Refresh(ctx)
	require.Error(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, view, svc.Snapshot())
	after, err := system.getSystemValue(ctx, referencePriceKey)
	require.NoError(t, err)
	require.Equal(t, before, after)

	body = strings.Replace(aggregate, `"input":3`, `"input":2`, 1)
	svc.lastAttempt = time.Now().Add(-48 * time.Hour)
	svc.refreshIfDue(ctx)
	svc.refreshIfDue(ctx)
	require.Equal(t, 3, calls)
	assertRate("gemini-example", 100, 2)
}
