package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

const (
	nativeBillingModel         = "provider-model"
	nativeBillingCompactOutput = `"output":[{"type":"compaction","id":"cmp_item","encrypted_content":"private-output"}]`
)

// Real RequestService and UsageLogService with a separate in-memory SQLite DB.
// No call is sent to a model or a pricing endpoint.
func newNativeSettlementFixture(t *testing.T, storeBody bool) (context.Context, *PersistentOutboundTransformer, func(llm.APIFormat) *ent.RequestExecution) {
	t.Helper()
	ctx, db := setupTest(t)
	project := createTestProject(t, ctx, db)
	key := db.APIKey.Create().SetProjectID(project.ID).SetName("settlement fixture").SetKey("fixture-inbound-secret").SaveX(ctx)
	row := createTestChannel(t, ctx, db)
	channels, requests, system, _ := setupTestServices(t, db)
	t.Cleanup(channels.Stop)
	require.NoError(t, system.SetStoragePolicy(ctx, &biz.StoragePolicy{StoreResponseBody: storeBody}))
	price := func(code objects.PriceItemCode, rate int64) objects.ModelPriceItem {
		perMillion := decimal.NewFromInt(rate)
		return objects.ModelPriceItem{ItemCode: code, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &perMillion}}
	}
	// Each dispatch pays its own volume tier. Repricing combined completions
	// would overcharge in the three-phase case below.
	upTo := int64(5)
	outputPrice := objects.ModelPriceItem{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{
		Mode: objects.PricingModeVolume, UsageTiered: &objects.TieredPricing{Tiers: []objects.PriceTier{
			{UpTo: &upTo, PricePerUnit: decimal.NewFromInt(3)}, {PricePerUnit: decimal.NewFromInt(12)},
		}},
	}}
	db.ChannelModelPrice.Create().SetChannelID(row.ID).SetModelID(nativeBillingModel).SetReferenceID("fixture-price").SetPrice(objects.ModelPrice{Items: []objects.ModelPriceItem{
		price(objects.PriceItemCodeUsage, 2), outputPrice,
		price(objects.PriceItemCodePromptCachedToken, 1), price(objects.PriceItemCodeWriteCachedTokens, 4),
	}}).SaveX(ctx)
	ch, err := channels.GetChannel(ctx, row.ID)
	require.NoError(t, err)
	channels.PreloadModelPricesForTest(ctx, ch)
	channels.SetEnabledChannelsForTest([]*biz.Channel{ch})
	ctx = contexts.WithSource(contexts.WithProjectID(ctx, project.ID), entrequest.SourceAPI)
	ctx = contexts.WithChannelAPIKey(contexts.WithAPIKey(ctx, key), "fixture-upstream-secret")
	clientReq := &httpclient.Request{Body: []byte(`{"model":"client-alias","input":"hello"}`)}
	req, err := requests.CreateRequest(ctx, &llm.Request{Model: "client-alias"}, clientReq, llm.APIFormatOpenAIResponse)
	require.NoError(t, err)
	p := &PersistentOutboundTransformer{state: &PersistenceState{
		Request: req, RequestService: requests, UsageLogService: biz.NewUsageLogService(db, system, channels), APIKey: key,
		capacity: failoverCapacity{tracker: NewChannelRequestTracker()},
	}}
	return ctx, p, func(format llm.APIFormat) *ent.RequestExecution {
		t.Helper()
		path := "http://provider.invalid/v1/responses"
		if format == llm.APIFormatOpenAIResponseCompact {
			path += "/compact"
		}
		exec, err := requests.CreateRequestExecution(ctx, ch, nativeBillingModel, req, httpclient.Request{
			URL: path, Body: []byte(`{"model":"provider-model","input":"hello"}`),
		}, format, false, "")
		require.NoError(t, err)
		return exec
	}
}

func nativeUsageDiagnostics(t *testing.T, exec *ent.RequestExecution) nativeTurnUsageReceipt {
	t.Helper()
	_, value, found := strings.Cut(exec.ErrorMessage, nativeTurnUsageMarker)
	require.True(t, found)
	var receipt nativeTurnUsageReceipt
	require.NoError(t, json.Unmarshal([]byte(value), &receipt))
	return receipt
}

func TestNativeTurnSettlement_DispatchesShareOneRequest(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, true)
	db := ent.FromContext(ctx)
	first, compact, final := dispatch(llm.APIFormatOpenAIResponse), dispatch(llm.APIFormatOpenAIResponseCompact), dispatch(llm.APIFormatOpenAIResponse)
	// Other code may have moved the current execution; accounting must use the
	// supplied handle, not the mutable last-attempt pointer.
	p.state.RequestExec = final
	firstErr := &httpclient.Error{StatusCode: 409, URL: "http://provider.invalid/?token=fixture-upstream-secret", Body: []byte(`{"error":{"code":"session_turn_limit_exceeded","message":"Bearer fixture-upstream-secret"},"usage":{"input_tokens":5,"output_tokens":0,"total_tokens":5},"secret":"fixture-inbound-secret"}`)}
	require.NoError(t, p.settleNativeRejected(ctx, first, firstErr))
	// Reset just the test window between dispatches: assertions don't race a
	// wall-clock minute boundary. Production uses one tracker per process.
	require.Equal(t, int64(5), p.state.capacity.tracker.snapshot().windows[first.ChannelID].tokens)
	p.state.capacity.tracker = NewChannelRequestTracker()
	resp := &httpclient.Response{StatusCode: 200, Body: []byte(`{"object":"response.compaction","id":"cmp_fixture",` + nativeBillingCompactOutput + `,"usage":{"input_tokens":11,"output_tokens":5,"total_tokens":16,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":2},"output_tokens_details":{"reasoning_tokens":4},"cost":1234567}}`)}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.NoError(t, p.settleNativeCompact(canceled, compact, resp, true))
	require.Equal(t, int64(16), p.state.capacity.tracker.snapshot().windows[compact.ChannelID].tokens)
	p.state.capacity.tracker = NewChannelRequestTracker()
	finalErr := responses.DetectStreamError(&httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","status_code":503,"message":"fixture-inbound-secret"},"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`)})
	require.NotNil(t, finalErr)
	require.NoError(t, p.settleNativeRejected(canceled, final, finalErr))

	first, compact, final = db.RequestExecution.GetX(ctx, first.ID), db.RequestExecution.GetX(ctx, compact.ID), db.RequestExecution.GetX(ctx, final.ID)
	require.Equal(t, requestexecution.StatusFailed, first.Status)
	require.Equal(t, 409, *first.ResponseStatusCode)
	require.Contains(t, first.ErrorMessage, "session_turn_limit_exceeded")
	require.NotContains(t, first.ErrorMessage, "fixture-inbound-secret")
	require.NotContains(t, first.ErrorMessage, "fixture-upstream-secret")
	require.Equal(t, requestexecution.StatusCompleted, compact.Status)
	require.Equal(t, 200, *compact.ResponseStatusCode)
	require.Equal(t, "cmp_fixture", compact.ExternalID)
	require.Empty(t, compact.ErrorMessage)
	require.NotContains(t, string(compact.ResponseBody), "private-output")
	var compactMeta struct {
		Receipt nativeTurnUsageReceipt `json:"native_compact_settlement"`
	}
	require.NoError(t, json.Unmarshal(compact.ResponseBody, &compactMeta))
	require.Equal(t, requestexecution.StatusFailed, final.Status)
	require.Equal(t, 503, *final.ResponseStatusCode)
	require.NotContains(t, final.ErrorMessage, "fixture-inbound-secret")
	require.NotContains(t, final.ErrorMessage, "fixture-upstream-secret")
	require.Empty(t, final.ExternalID)
	require.Empty(t, final.ResponseBody)
	firstReceipt, lastReceipt := nativeUsageDiagnostics(t, first), nativeUsageDiagnostics(t, final)
	require.Equal(t, int64(1), lastReceipt.Counters["response.usage.output_tokens"])
	bill := db.UsageLog.Query().OnlyX(ctx)
	require.Equal(t, p.state.Request.ID, bill.RequestID)
	require.Equal(t, p.state.Request.ProjectID, bill.ProjectID)
	require.Equal(t, p.state.Request.APIKeyID, bill.APIKeyID)
	require.Equal(t, compact.ChannelID, bill.ChannelID)
	require.Equal(t, nativeBillingModel, bill.ModelID)
	require.Equal(t, p.state.Request.Format, bill.Format)
	require.Equal(t, usagelog.SourceAPI, bill.Source)
	require.Equal(t, int64(18), bill.PromptTokens)
	require.Equal(t, int64(6), bill.CompletionTokens)
	require.Equal(t, int64(24), bill.TotalTokens)
	require.Equal(t, int64(3), bill.PromptCachedTokens)
	require.Equal(t, int64(2), bill.PromptWriteCachedTokens)
	require.Equal(t, int64(4), bill.CompletionReasoningTokens)
	require.Equal(t, "fixture-price", bill.CostPriceReferenceID)
	require.NotNil(t, bill.TotalCost)
	require.InDelta(t, 0.000055, *bill.TotalCost, 1e-12, "sum of the real phase prices, not price of the total volume")
	quota, err := biz.NewQuotaService(db, p.state.UsageLogService.SystemService).GetQuota(ctx, bill.APIKeyID,
		&objects.APIKeyQuota{Period: objects.APIKeyQuotaPeriod{Type: objects.APIKeyQuotaPeriodTypeAllTime}})
	require.NoError(t, err)
	require.Equal(t, int64(1), quota.Usage.RequestCount)
	require.Equal(t, bill.TotalTokens, quota.Usage.TotalTokens)
	require.InDelta(t, *bill.TotalCost, quota.Usage.TotalCost.InexactFloat64(), 1e-12)
	for _, tc := range []struct {
		exec    *ent.RequestExecution
		receipt nativeTurnUsageReceipt
		input   int64
		output  int64
		cost    float64
	}{
		{first, firstReceipt, 5, 0, 0.000010}, {compact, compactMeta.Receipt, 11, 5, 0.000038}, {final, lastReceipt, 2, 1, 0.000007},
	} {
		require.Equal(t, "recorded", tc.receipt.State)
		require.Equal(t, bill.ID, tc.receipt.UsageLogID)
		require.Equal(t, "fixture-price", tc.receipt.PriceReferenceID)
		require.NotNil(t, tc.receipt.Cost)
		require.InDelta(t, tc.cost, *tc.receipt.Cost, 1e-12)
		prefix := "usage."
		if tc.exec.ID == final.ID {
			prefix = "response.usage."
		}
		want := map[string]int64{prefix + "input_tokens": tc.input, prefix + "output_tokens": tc.output, prefix + "total_tokens": tc.input + tc.output}
		if tc.exec.ID == compact.ID {
			want[prefix+"input_tokens_details.cached_tokens"] = 3
			want[prefix+"input_tokens_details.cache_write_tokens"] = 2
			want[prefix+"output_tokens_details.reasoning_tokens"] = 4
		}
		require.Equal(t, want, tc.receipt.Counters)
		subtotal := decimal.Zero
		quantities := make(map[objects.PriceItemCode]int64)
		for _, item := range tc.receipt.CostItems {
			subtotal = subtotal.Add(item.Subtotal)
			quantities[item.ItemCode] += item.Quantity
		}
		require.InDelta(t, tc.cost, subtotal.InexactFloat64(), 1e-12)
		require.Equal(t, tc.output, quantities[objects.PriceItemCodeCompletion])
		require.Equal(t, tc.input, quantities[objects.PriceItemCodeUsage]+quantities[objects.PriceItemCodePromptCachedToken]+quantities[objects.PriceItemCodeWriteCachedTokens])
	}
	// Re-entry with a freshly read entity doesn't bill again either.
	require.ErrorIs(t, p.settleNativeCompact(ctx, compact, resp, true), errNativeSettlementClaim)
	require.ErrorIs(t, p.settleNativeRejected(ctx, final, finalErr), errNativeSettlementClaim)
	unchanged := db.UsageLog.Query().OnlyX(ctx)
	require.Equal(t, bill.ID, unchanged.ID)
	require.Equal(t, bill.TotalTokens, unchanged.TotalTokens)
	require.Equal(t, *bill.TotalCost, *unchanged.TotalCost)
	req := db.Request.Query().OnlyX(ctx)
	require.Equal(t, entrequest.StatusProcessing, req.Status, "no native phase may terminate the logical request")
	require.Equal(t, int64(3), p.state.capacity.tracker.snapshot().windows[final.ChannelID].tokens, "a repeated settlement cannot increment TPM")
	require.Empty(t, req.ResponseBody)
}

func TestNativeTurnSettlement_UnusableCompactAndExplicitZero(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, false)
	db := ent.FromContext(ctx)
	for _, tc := range []struct {
		usable bool
		body   string
		status requestexecution.Status
		total  int64
	}{
		{false, `{"object":"response.compaction","output":"unusable","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`, requestexecution.StatusFailed, 5},
		{true, `{"object":"response.compaction","id":"resp_fixture-upstream-secret",` + nativeBillingCompactOutput + `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}`, requestexecution.StatusCompleted, 0},
	} {
		exec := dispatch(llm.APIFormatOpenAIResponseCompact)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		require.NoError(t, p.settleNativeCompact(canceled, exec, &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(tc.body)}, tc.usable))
		stored := db.RequestExecution.GetX(ctx, exec.ID)
		require.Equal(t, tc.status, stored.Status)
		require.Empty(t, stored.ResponseBody, "StoreResponseBody=false")
		require.Empty(t, stored.ExternalID, "a rejected output or echoed credential is not an external ID")
		bill := db.UsageLog.Query().OnlyX(ctx)
		require.Equal(t, p.state.Request.Format, bill.Format)
		require.Equal(t, int64(5), bill.TotalTokens)
		require.NotNil(t, bill.TotalCost)
		require.InDelta(t, 0.000013, *bill.TotalCost, 1e-12)
		r := nativeUsageDiagnostics(t, stored)
		require.Equal(t, bill.ID, r.UsageLogID, "even without body storage the dispatch identifies the logical bill")
		require.Equal(t, tc.total, r.Counters["usage.total_tokens"])
		require.NotNil(t, r.Cost)
		if tc.usable {
			require.Zero(t, *r.Cost, "this phase explicitly reported zero; the previous dispatch is not free")
		} else {
			require.InDelta(t, *bill.TotalCost, *r.Cost, 1e-12)
		}
	}
}

func TestNativeTurnSettlement_UnrepresentableUsageIsAuditOnly(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, false)
	db := ent.FromContext(ctx)
	const core = `"input_tokens":2,"output_tokens":1,"total_tokens":3`
	for _, tc := range []struct {
		name, body, state string
		known             map[string]int64
	}{
		{"absent", `{"object":"response.compaction",` + nativeBillingCompactOutput + `}`, "absent", nil},
		{"null", `{"usage":null}`, "null", nil},
		{"missing_total", `{"object":"response.compaction",` + nativeBillingCompactOutput + `,"usage":{"input_tokens":4,"output_tokens":0}}`, "partial", map[string]int64{"usage.input_tokens": 4, "usage.output_tokens": 0}},
		{"malformed", `{"usage":{"input_tokens":4`, "invalid", nil},
		{"invalid_utf8", `{"output":"` + "\xff" + `","usage":{` + core + `}}`, "invalid", nil},
		{"not_json", `<html>fixture-upstream-secret</html>`, "invalid", nil},
		{"noninteger", `{"usage":{"input_tokens":"2","output_tokens":1.0,"total_tokens":3e0}}`, "invalid", nil},
		{"too_large", `{"usage":{"input_tokens":9223372036854775808,"output_tokens":0,"total_tokens":9223372036854775808}}`, "invalid", map[string]int64{"usage.output_tokens": 0}},
		{"duplicate", `{"usage":{"input_tokens":2,"input_tokens":8,"output_tokens":1,"total_tokens":3}}`, "invalid", map[string]int64{"usage.output_tokens": 1, "usage.total_tokens": 3}},
		{"ambiguous_container", `{"usage":{},"Usage":{` + core + `}}`, "invalid", nil},
		{"bad_details", `{"usage":{` + core + `,"input_tokens_details":null}}`, "invalid", map[string]int64{"usage.input_tokens": 2, "usage.output_tokens": 1, "usage.total_tokens": 3}},
		{"bad_optional", `{"usage":{` + core + `,"input_tokens_details":{"cached_tokens":1,"Cached_tokens":1}}}`, "invalid", map[string]int64{"usage.input_tokens": 2, "usage.output_tokens": 1, "usage.total_tokens": 3}},
		{"negative", `{"usage":{"input_tokens":-2,"output_tokens":0,"total_tokens":-2,"unknown":"fixture-upstream-secret"}}`, "invalid", map[string]int64{"usage.input_tokens": -2, "usage.output_tokens": 0, "usage.total_tokens": -2}},
		{"bad_total", `{"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":4}}`, "invalid", map[string]int64{"usage.input_tokens": 3, "usage.output_tokens": 2, "usage.total_tokens": 4}},
		{"cache_overlaps", `{"usage":{` + core + `,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":1}}}`, "invalid", map[string]int64{"usage.input_tokens": 2, "usage.output_tokens": 1, "usage.total_tokens": 3, "usage.input_tokens_details.cached_tokens": 2, "usage.input_tokens_details.cache_write_tokens": 1}},
		{"excess_reasoning", `{"usage":{` + core + `,"output_tokens_details":{"reasoning_tokens":3}}}`, "invalid", map[string]int64{"usage.input_tokens": 2, "usage.output_tokens": 1, "usage.total_tokens": 3, "usage.output_tokens_details.reasoning_tokens": 3}},
		{"echo_not_usage", `{"output":[{"usage":{` + core + `}}],"error":{"message":"usage"}}`, "absent", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := dispatch(llm.APIFormatOpenAIResponseCompact)
			usable := tc.name == "absent" || tc.name == "missing_total"
			require.NoError(t, p.settleNativeCompact(ctx, exec, &httpclient.Response{StatusCode: 200, Body: []byte(tc.body)}, usable))
			stored := db.RequestExecution.GetX(ctx, exec.ID)
			if usable {
				require.Equal(t, requestexecution.StatusCompleted, stored.Status)
			} else {
				require.Equal(t, requestexecution.StatusFailed, stored.Status)
			}
			receipt := nativeUsageDiagnostics(t, stored)
			require.Equal(t, tc.state, receipt.State)
			require.Equal(t, tc.known, receipt.Counters)
			require.Zero(t, receipt.UsageLogID)
			require.Nil(t, receipt.Cost)
			require.Empty(t, receipt.CostItems)
			require.Empty(t, receipt.PriceReferenceID)
			require.Empty(t, stored.ResponseBody)
			require.NotContains(t, stored.ErrorMessage, "fixture-upstream-secret")
			require.Zero(t, db.UsageLog.Query().CountX(ctx), "cannot price an incomplete or invalid report")
			require.Zero(t, p.state.capacity.tracker.GetTokenCount(exec.ChannelID))
		})
	}
}

func TestNativeTurnSettlement_RollbackAndReconciliationUseSameExecution(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, true)
	db := ent.FromContext(ctx)
	exec := dispatch(llm.APIFormatOpenAIResponseCompact)
	// Fail the last write, AFTER pricing and inserting usage. The bill must
	// not survive without the execution receipt (or be charged on retry).
	fail := true
	db.RequestExecution.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if update, ok := m.(*ent.RequestExecutionMutation); ok && fail {
				if status, set := update.Status(); set && status == requestexecution.StatusCompleted {
					return nil, errors.New("storage unavailable")
				}
			}
			return next.Mutate(ctx, m)
		})
	})
	resp := &httpclient.Response{StatusCode: 200, Body: []byte(`{"object":"response.compaction",` + nativeBillingCompactOutput + `,"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`)}
	require.ErrorIs(t, p.settleNativeCompact(ctx, exec, resp, true), errNativeSettlementPersist)
	require.Equal(t, requestexecution.StatusProcessing, db.RequestExecution.GetX(ctx, exec.ID).Status)
	require.Nil(t, db.RequestExecution.GetX(ctx, exec.ID).ResponseStatusCode)
	require.Zero(t, db.UsageLog.Query().CountX(ctx))
	require.Zero(t, p.state.capacity.tracker.GetTokenCount(exec.ChannelID))
	postFailed := nativeUsageDiagnostics(t, db.RequestExecution.GetX(ctx, exec.ID))
	require.Equal(t, "unposted", postFailed.State)
	require.Zero(t, postFailed.UsageLogID)
	require.Nil(t, postFailed.Cost)
	require.Empty(t, postFailed.CostItems)
	require.Empty(t, postFailed.PriceReferenceID)
	require.Equal(t, int64(5), postFailed.Counters["usage.total_tokens"])
	fail = false
	require.NoError(t, p.settleNativeCompact(ctx, exec, resp, true))
	require.Equal(t, int64(5), db.UsageLog.Query().OnlyX(ctx).TotalTokens)
	require.Empty(t, db.RequestExecution.GetX(ctx, exec.ID).ErrorMessage)
	require.ErrorIs(t, p.settleNativeCompact(ctx, exec, resp, true), errNativeSettlementClaim)
	require.Equal(t, 1, db.UsageLog.Query().CountX(ctx))
	require.Equal(t, int64(5), p.state.capacity.tracker.snapshot().windows[exec.ChannelID].tokens)
}

func TestNativeTurnSettlement_CodeLessTurnCapAndPrivateMessages(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, false)
	db := ent.FromContext(ctx)
	const capMessage = "This conversation has reached 73 model turns. Run /compact to continue with a summarized context, or /new to start a new session."
	for _, tc := range []struct {
		name, message string
		isCap         bool
	}{
		{"supported_without_code", capMessage, true},
		{"mentions_not_a_cap", "input included: " + capMessage + " fixture-inbound-secret", false},
		{"arbitrary_secret", "fixture-upstream-secret", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := dispatch(llm.APIFormatOpenAIResponse)
			wire, err := json.Marshal(map[string]any{"error": map[string]string{"type": "invalid_request_error", "message": tc.message}})
			require.NoError(t, err)
			require.NoError(t, p.settleNativeRejected(ctx, exec, &httpclient.Error{StatusCode: http.StatusBadRequest, Headers: http.Header{"Content-Type": {"application/json"}}, Body: wire}))
			stored := db.RequestExecution.GetX(ctx, exec.ID)
			require.Equal(t, requestexecution.StatusFailed, stored.Status)
			require.NotContains(t, stored.ErrorMessage, "fixture-")
			if tc.isCap {
				require.Contains(t, stored.ErrorMessage, "conversation reached 73 model turns")
			} else {
				require.NotContains(t, stored.ErrorMessage, "73")
			}
			require.Zero(t, db.UsageLog.Query().CountX(ctx))
		})
	}
}

func TestNativeTurnSettlement_FinalUsageAuditIsNotACompletion(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, false)
	db := ent.FromContext(ctx)
	exec := dispatch(llm.APIFormatOpenAIResponse)
	receipt := nativeTurnUsageReceipt{State: "partial", Counters: map[string]int64{"response.usage.input_tokens": 0}}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.NoError(t, p.auditNativeFinalUsage(canceled, exec, receipt))
	row := db.RequestExecution.GetX(ctx, exec.ID)
	require.Equal(t, requestexecution.StatusProcessing, row.Status)
	require.Empty(t, row.ExternalID)
	require.Empty(t, row.ResponseBody)
	require.Equal(t, receipt, nativeUsageDiagnostics(t, row))
	// Only the generation's normal accepted-response path may complete it.
	require.NoError(t, p.state.RequestService.UpdateRequestExecutionCompleted(ctx, exec.ID, "resp_generated", []byte(`{"status":"completed"}`), nil))
	row = db.RequestExecution.GetX(ctx, exec.ID)
	require.Equal(t, requestexecution.StatusCompleted, row.Status)
	require.Equal(t, "resp_generated", row.ExternalID)
	require.Equal(t, receipt, nativeUsageDiagnostics(t, row))
	require.Zero(t, db.UsageLog.Query().CountX(ctx))
	require.Zero(t, p.state.capacity.tracker.GetTokenCount(exec.ChannelID))
	bad := nativeTurnUsageReceipt{State: "partial", Counters: map[string]int64{"fixture-inbound-secret": 1}}
	require.ErrorIs(t, p.auditNativeFinalUsage(ctx, exec, bad), errNativeSettlementInput)
	require.NotContains(t, db.RequestExecution.GetX(ctx, exec.ID).ErrorMessage, "fixture-inbound-secret")
}

func TestNativeTurnSettlement_TransportCancelAndAbsentResponse(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, false)
	db := ent.FromContext(ctx)
	exec := dispatch(llm.APIFormatOpenAIResponseCompact)
	require.NoError(t, p.settleNativeRejected(ctx, exec, context.Canceled))
	stored := db.RequestExecution.GetX(ctx, exec.ID)
	require.Equal(t, requestexecution.StatusCanceled, stored.Status)
	require.Nil(t, stored.ResponseStatusCode, "there was no wire response")
	require.Empty(t, stored.ExternalID)
	require.Equal(t, "absent", nativeUsageDiagnostics(t, stored).State)
	exec = dispatch(llm.APIFormatOpenAIResponseCompact)
	require.NoError(t, p.settleNativeCompact(ctx, exec, nil, false))
	stored = db.RequestExecution.GetX(ctx, exec.ID)
	require.Equal(t, requestexecution.StatusFailed, stored.Status)
	require.Nil(t, stored.ResponseStatusCode)
	require.Zero(t, db.UsageLog.Query().CountX(ctx))
}

func TestNativeTurnSettlement_AuthenticatedUnpricedUsage(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, true)
	db := ent.FromContext(ctx)
	exec := dispatch(llm.APIFormatOpenAIResponseCompact)
	// Dispatch already happened. No cached price is not a zero price and
	// does not make actual tokens disappear from usage or TPM.
	p.state.UsageLogService.ChannelService.SetEnabledChannelsForTest(nil)
	call := contexts.WithAPIKey(contexts.WithProjectID(ent.NewContext(t.Context(), db), exec.ProjectID), p.state.APIKey)
	resp := &httpclient.Response{StatusCode: 200, Body: []byte(`{"object":"response.compaction","id":"cmp_unpriced",` + nativeBillingCompactOutput + `,"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`)}
	require.NoError(t, p.settleNativeCompact(call, exec, resp, true), "authenticated API caller, not test-bypassed settlement")
	stored := db.RequestExecution.GetX(ctx, exec.ID)
	require.Equal(t, requestexecution.StatusCompleted, stored.Status)
	require.Equal(t, "cmp_unpriced", stored.ExternalID)
	var meta struct {
		Receipt nativeTurnUsageReceipt `json:"native_compact_settlement"`
	}
	require.NoError(t, json.Unmarshal(stored.ResponseBody, &meta))
	require.Nil(t, meta.Receipt.Cost)
	require.Empty(t, meta.Receipt.CostItems)
	require.Empty(t, meta.Receipt.PriceReferenceID)
	bill := db.UsageLog.Query().OnlyX(ctx)
	require.Equal(t, bill.ID, meta.Receipt.UsageLogID)
	require.Nil(t, bill.TotalCost)
	require.Equal(t, int64(4), bill.TotalTokens)
	require.Equal(t, int64(4), p.state.capacity.tracker.snapshot().windows[exec.ChannelID].tokens)
}

func TestNativeTurnSettlement_ConflictingSSEReportsDoNotChooseACharge(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, false)
	db := ent.FromContext(ctx)
	exec := dispatch(llm.APIFormatOpenAIResponse)
	err := responses.DetectStreamError(&httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","usage":{"input_tokens":4},"response":{"status":"failed","error":{"code":"server_error"},"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}}`)})
	require.NoError(t, p.settleNativeRejected(ctx, exec, err))
	receipt := nativeUsageDiagnostics(t, db.RequestExecution.GetX(ctx, exec.ID))
	require.Equal(t, "invalid", receipt.State)
	require.Equal(t, map[string]int64{"usage.input_tokens": 4, "response.usage.input_tokens": 5, "response.usage.output_tokens": 1, "response.usage.total_tokens": 6}, receipt.Counters)
	require.Zero(t, db.UsageLog.Query().CountX(ctx))
}

func TestNativeTurnSettlement_ConcurrentCallbacksChargeOneDispatch(t *testing.T) {
	ctx, p, dispatch := newNativeSettlementFixture(t, false)
	db := ent.FromContext(ctx)
	exec := dispatch(llm.APIFormatOpenAIResponseCompact)
	resp := &httpclient.Response{StatusCode: 200, Body: []byte(`{"object":"response.compaction",` + nativeBillingCompactOutput + `,"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}`)}
	var results [2]error
	t.Run("duplicate notifications", func(t *testing.T) {
		for i, name := range []string{"first", "second"} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				results[i] = p.settleNativeCompact(ctx, exec, resp, true)
			})
		}
	})
	require.ElementsMatch(t, []error{nil, errNativeSettlementClaim}, results[:])
	require.Equal(t, int64(12), db.UsageLog.Query().OnlyX(ctx).TotalTokens)
	require.Equal(t, requestexecution.StatusCompleted, db.RequestExecution.GetX(ctx, exec.ID).Status)
	require.Equal(t, int64(12), p.state.capacity.tracker.snapshot().windows[exec.ChannelID].tokens)
}

func TestNativeTurnSettlement_PriceAvailabilityChangesBetweenDispatches(t *testing.T) {
	for _, firstPriced := range []bool{true, false} {
		t.Run(map[bool]string{true: "known_then_unknown", false: "unknown_then_known"}[firstPriced], func(t *testing.T) {
			ctx, p, dispatch := newNativeSettlementFixture(t, false)
			db := ent.FromContext(ctx)
			first, second := dispatch(llm.APIFormatOpenAIResponse), dispatch(llm.APIFormatOpenAIResponseCompact)
			channels := p.state.UsageLogService.ChannelService
			configured := channels.GetEnabledChannels()
			if !firstPriced {
				channels.SetEnabledChannelsForTest(nil)
			}
			wireUsage := `"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}`
			require.NoError(t, p.settleNativeRejected(ctx, first, &httpclient.Error{StatusCode: 400, Body: []byte(`{"error":{"code":"session_turn_limit_exceeded"},` + wireUsage + `}`)}))
			if firstPriced {
				channels.SetEnabledChannelsForTest(nil)
			} else {
				channels.SetEnabledChannelsForTest(configured)
			}
			resp := &httpclient.Response{StatusCode: 200, Body: []byte(`{"object":"response.compaction",` + nativeBillingCompactOutput + `,` + wireUsage + `}`)}
			require.NoError(t, p.settleNativeCompact(ctx, second, resp, true))
			bill := db.UsageLog.Query().OnlyX(ctx)
			require.Equal(t, int64(4), bill.TotalTokens, "unpriced tokens still count")
			require.NotNil(t, bill.TotalCost, "an unpriced dispatch cannot erase another dispatch's known subtotal")
			require.InDelta(t, 0.000005, *bill.TotalCost, 1e-12)
			known := nativeUsageDiagnostics(t, db.RequestExecution.GetX(ctx, first.ID))
			unknown := nativeUsageDiagnostics(t, db.RequestExecution.GetX(ctx, second.ID))
			if !firstPriced {
				known, unknown = unknown, known
			}
			require.Equal(t, bill.ID, known.UsageLogID)
			require.Equal(t, bill.ID, unknown.UsageLogID)
			require.NotNil(t, known.Cost)
			require.InDelta(t, 0.000005, *known.Cost, 1e-12)
			require.NotEmpty(t, known.CostItems)
			require.Equal(t, "fixture-price", known.PriceReferenceID)
			require.Nil(t, unknown.Cost)
			require.Empty(t, unknown.CostItems)
			require.Empty(t, unknown.PriceReferenceID)
		})
	}
}
