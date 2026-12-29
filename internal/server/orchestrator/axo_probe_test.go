package orchestrator

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMonitorProbeContinuesAfterUpstreamFailures(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if call <= 2 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"local fixture failure","type":"server_error"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"local-fixture","object":"chat.completion","model":"fixture","choices":[{"index":0,"message":{"role":"assistant","content":"21"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))
	}))
	defer upstream.Close()
	client := enttest.NewEntClient(t, "sqlite3", "file:monitor_probe_failure?mode=memory&_fk=0")
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	project := createTestProject(t, ctx, client)
	ctx = contexts.WithProjectID(ctx, project.ID)
	ch, err := client.Channel.Create().SetType(channel.TypeOpenai).SetName("local monitor fixture").SetBaseURL(upstream.URL).
		SetCredentials(objects.ChannelCredentials{APIKey: "local-fixture-key"}).SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").Save(ctx)
	require.NoError(t, err)
	channels, requests, system, usage := setupTestServices(t, client)
	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: client})
	defer protection.Stop()
	tester := NewTestChannelOrchestrator(channels, requests, system, usage, protection, httpclient.NewHttpClient())
	input := ProbeRequest{ChannelID: objects.GUID{Type: ent.TypeChannel, ID: ch.ID}, Model: "fixture", APIKey: "local-fixture-key", UserPrompt: "fixture question", MaxTokens: 20}
	for i := range 4 {
		result, err := tester.Probe(ctx, input)
		require.NoError(t, err)
		if i < 2 {
			require.False(t, result.Success)
		} else {
			require.True(t, result.Success)
			require.Equal(t, "21", *result.Message)
		}
	}
	require.EqualValues(t, 4, calls.Load())
}

func TestMonitorProbeSkipsDisabledCredentialButAllowsExpiredDisableAndDisabledRoute(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("monitor request did not use the explicitly selected credential")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"local-fixture","object":"chat.completion","model":"fixture","choices":[{"index":0,"message":{"role":"assistant","content":"21"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	defer upstream.Close()
	client := enttest.NewEntClient(t, "sqlite3", "file:monitor_disabled_credential?mode=memory&_fk=0")
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ctx = contexts.WithProjectID(ctx, createTestProject(t, ctx, client).ID)
	disabledAt := time.Now()
	ch, err := client.Channel.Create().SetType(channel.TypeOpenai).SetName("disabled route fixture").SetStatus(channel.StatusDisabled).SetBaseURL(upstream.URL).
		SetCredentials(objects.ChannelCredentials{APIKeys: []string{"fixture-key", "another-key"}}).
		SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "fixture-key", DisabledAt: disabledAt, ErrorCode: http.StatusUnauthorized}}).
		SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").Save(ctx)
	require.NoError(t, err)
	channels, requests, system, usage := setupTestServices(t, client)
	defer channels.Stop()
	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: client})
	defer protection.Stop()
	tester := NewTestChannelOrchestrator(channels, requests, system, usage, protection, httpclient.NewHttpClient())
	input := ProbeRequest{ChannelID: objects.GUID{Type: ent.TypeChannel, ID: ch.ID}, Model: "fixture", APIKey: "fixture-key", UserPrompt: "fixture question", MaxTokens: 20}
	result, err := tester.Probe(ctx, input)
	require.Error(t, err)
	require.Contains(t, err.Error(), "monitor credential is disabled")
	require.Nil(t, result)
	require.Zero(t, calls.Load(), "a disabled credential must never reach the upstream")

	expiresAt := time.Now().Add(-time.Minute)
	_, err = client.Channel.UpdateOneID(ch.ID).SetDisabledAPIKeys([]objects.DisabledAPIKey{{
		Key: "fixture-key", DisabledAt: disabledAt, ErrorCode: http.StatusUnauthorized, ExpiresAt: &expiresAt,
	}}).Save(ctx)
	require.NoError(t, err)
	result, err = tester.Probe(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Success)
	require.EqualValues(t, 1, calls.Load(), "an expired disable and a disabled ordinary route remain monitorable")
}

// Exercise the real Chat -> Responses -> Chat pipeline: its client-facing model
// is remapped, so checking that model or classifying reply prose alone is wrong.
func TestChannelTestsDistinguishResponsesNoticeFromModelAnswer(t *testing.T) {
	const systemPrompt = "Ordinary configured test instructions."
	const rowQuestion = "Row test question"
	const iqQuestion = "Saved IQ question — keep this exact text."
	const restriction = "仅限指定客户端，不支持其他客户端。"
	var notice atomic.Bool
	notice.Store(true)
	wire := make(chan []byte, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/v1/responses" {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		select {
		case wire <- body:
		default:
			http.Error(w, "unexpected duplicate request", http.StatusBadRequest)
			return
		}
		model := "fixture"
		if notice.Load() {
			model = "notice"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_fixture","object":"response","status":"completed","model":"`+model+`","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"`+restriction+`"}]}],"usage":{"input_tokens":0,"output_tokens":12,"total_tokens":12}}`)
	}))
	defer upstream.Close()
	client := enttest.NewEntClient(t, "sqlite3", "file:channel_test_responses_notice?mode=memory&_fk=0")
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ctx = contexts.WithProjectID(ctx, createTestProject(t, ctx, client).ID)
	ch, err := client.Channel.Create().SetType(channel.TypeOpenaiResponses).SetName("fixture responses").SetBaseURL(upstream.URL + "/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "fixture-key"}).SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").Save(ctx)
	require.NoError(t, err)
	channels, requests, system, usage := setupTestServices(t, client)
	defer channels.Stop()
	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: client})
	defer protection.Stop()
	tester := NewTestChannelOrchestrator(channels, requests, system, usage, protection, httpclient.NewHttpClient())
	id := objects.GUID{Type: ent.TypeChannel, ID: ch.ID}
	checkWire := func(wantSystem, wantUser string, wantBudget int64) {
		t.Helper()
		select {
		case body := <-wire:
			require.Equal(t, wantSystem, gjson.GetBytes(body, "instructions").String())
			require.Equal(t, wantUser, gjson.GetBytes(body, "input.0.content.0.text").String())
			require.Equal(t, wantBudget, gjson.GetBytes(body, "max_output_tokens").Int())
		default:
			t.Fatal("fixture received no request")
		}
	}
	checkNotice := func(ok bool, failure *string) {
		t.Helper()
		require.False(t, ok)
		require.NotNil(t, failure)
		require.Equal(t, "probe_not_applicable: upstream restricts this endpoint to supported clients; the channel test is not a supported client", *failure)
	}
	// Keep the configured greeting intact on the wire, including over Responses.
	defaultSystem, defaultUser, err := system.ChannelTestPrompts(ctx)
	require.NoError(t, err)
	row, err := tester.TestChannel(ctx, id, nil, nil)
	require.NoError(t, err)
	checkNotice(row.Success, row.Error)
	checkWire(defaultSystem, defaultUser, channelTestMaxTokens)

	require.NoError(t, system.SetChannelSetting(ctx, biz.SystemChannelSettings{TestSystemPrompt: systemPrompt, TestUserPrompt: rowQuestion}))
	row, err = tester.TestChannel(ctx, id, nil, nil)
	require.NoError(t, err)
	checkNotice(row.Success, row.Error)
	checkWire(systemPrompt, rowQuestion, channelTestMaxTokens)
	key, err := tester.TestSingleAPIKey(ctx, id, "fixture-key", nil, nil)
	require.NoError(t, err)
	checkNotice(key.Success, key.Error)
	checkWire(systemPrompt, rowQuestion, channelTestMaxTokens)
	input := ProbeRequest{ChannelID: id, Model: "fixture", APIKey: "fixture-key", UserPrompt: iqQuestion, MaxTokens: 2048}
	iq, err := tester.Probe(ctx, input)
	require.NoError(t, err)
	checkNotice(iq.Success, iq.Error)
	checkWire(systemPrompt, iqQuestion, 2048)

	// Identical words from the actual model are not a protocol notice. Explicit
	// system instructions take precedence over the global test setting.
	notice.Store(false)
	input.SystemPrompt = "Explicit fixture instructions."
	iq, err = tester.Probe(ctx, input)
	require.NoError(t, err)
	require.True(t, iq.Success)
	require.Nil(t, iq.Error)
	require.Equal(t, restriction, *iq.Message)
	checkWire(input.SystemPrompt, iqQuestion, 2048)
}
