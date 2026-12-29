package orchestrator

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/pipeline/stream"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// The real entry methods below share one persisted, site-wide cooldown. No
// fixture contacts the provider or the synthetic account proxy. Initialize's
// existing loopback-only TLS fingerprint self-measurement is the sole socket use.
func TestDuduAdmissionSharedByProcessTestChannelSingleAPIKeyAndProbe(t *testing.T) {
	const (
		model        = "gemini-3-pro-preview"
		baseURL      = "https://wududu.edu.kg/v1#"
		endpointURL  = "https://wududu.edu.kg/v1/chat/completions"
		accountProxy = "http://synthetic-user:synthetic-pass@127.0.0.1:7897"
		answer       = "offline admission fixture"
	)
	root := t.TempDir()
	stateDir := filepath.Join(root, "egress")
	require.NoError(t, os.MkdirAll(stateDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "axo.json"), []byte(`{
		"version":1,"next_account_id":2,"api_key_profiles":{},
		"accounts":{"1":{
			"id":1,"name":"synthetic Dudu strict account","site":"wududu.edu.kg",
			"proxy_url":"`+accountProxy+`",
			"claude_namespace":"synthetic-claude","codex_namespace":"synthetic-codex"
		}}
	}`), 0600))
	until := time.Now().UTC().Add(24 * time.Hour)
	cooldown := []byte(until.Format(time.RFC3339Nano) + "\n")
	cooldownPath := filepath.Join(stateDir, "dudu-admission")
	require.NoError(t, os.WriteFile(cooldownPath, cooldown, 0600))
	require.NoError(t, axo.Initialize(stateDir))
	t.Cleanup(axo.Shutdown)

	client := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	project := createTestProject(t, ctx, client)
	caller, err := client.APIKey.Create().
		SetName("offline admission caller").
		SetKey("synthetic-inbound-key").
		SetType(apikey.TypeUser).
		SetProjectID(project.ID).
		Save(ctx)
	require.NoError(t, err)

	createChannel := func(name, url string, kind channel.Type, tags []string, strict bool) *ent.Channel {
		t.Helper()
		key := "synthetic-" + name + "-key"
		settings := &objects.ChannelSettings{}
		weight := 1
		if name == "untagged" {
			weight = 50 // same-site clone ahead of the independent backup in the real top two
		}
		if strict {
			config := objects.ChannelEgressConfig{Isolation: axo.IsolationStrict, Persona: "none"}
			objects.NormalizeChannelEgressConfig(&config)
			settings.AxoEgress = &objects.ChannelEgressSettings{
				Config: config,
				Bindings: []objects.ChannelEgressBinding{{
					CredentialID: axo.CredentialID(key), AccountID: 1,
				}},
			}
			weight = 100
		}
		row, err := client.Channel.Create().
			SetName(name).
			SetType(kind).
			SetBaseURL(url).
			SetCredentials(objects.ChannelCredentials{APIKey: key}).
			SetSupportedModels([]string{model}).
			SetDefaultTestModel(model).
			SetStatus(channel.StatusEnabled).
			SetOrderingWeight(weight).
			SetTags(tags).
			SetSettings(settings).
			Save(ctx)
		require.NoError(t, err)
		return row
	}
	entries := []string{"Process", "TestChannel", "TestSingleAPIKey", "Probe"}
	bound := make(map[string]*ent.Channel, len(entries))
	for _, entry := range entries {
		bound[entry] = createChannel(entry, baseURL, channel.TypeGeminiOpenai, []string{"gemini-tool-continuity"}, true)
	}
	controls := []struct {
		name string
		row  *ent.Channel
		url  string
	}{
		{"untagged_same_site", createChannel("untagged", baseURL, channel.TypeGeminiOpenai, nil, false), endpointURL},
		{"tagged_different_site", createChannel("different-site", "https://other-provider.invalid/v1#", channel.TypeGeminiOpenai, []string{"gemini-tool-continuity"}, false), "https://other-provider.invalid/v1/chat/completions"},
		{"tagged_different_provider_type", createChannel("different-type", baseURL, channel.TypeOpenai, []string{"gemini-tool-continuity"}, false), endpointURL},
	}

	transport := &duduAdmissionOfflineTransport{body: buildMockOpenAIResponse("offline-admission-response", model, answer, 5, 1)}
	httpClient := httpclient.NewHttpClientWithClient(&http.Client{Transport: transport})
	system := newTestSystemService(client)
	channels := biz.NewChannelService(biz.ChannelServiceParams{
		Ent: client, SystemService: system, HttpClient: httpClient,
		CacheConfig: system.CacheConfig,
	})
	t.Cleanup(channels.Stop)
	usage := biz.NewUsageLogService(client, system, channels)
	storage := biz.NewDataStorageService(biz.DataStorageServiceParams{Client: client, SystemService: system, CacheConfig: system.CacheConfig})
	requests := biz.NewRequestService(client, system.CacheConfig, system, usage, storage, biz.NewLiveStreamRegistry())
	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: client})
	t.Cleanup(protection.Stop)
	policy := *system.RetryPolicyOrDefault(ctx)
	policy.Enabled = true
	policy.MaxChannelRetries = 1
	policy.MaxSingleChannelRetries = 1
	policy.RetryDelayMs = 0
	require.NoError(t, system.SetRetryPolicy(ctx, &policy))

	normal := &ChatCompletionOrchestrator{
		channelSelector:       NewDefaultSelector(channels, newTestModelService(client), system),
		Inbound:               openai.NewInboundTransformer(),
		RequestService:        requests,
		ChannelService:        channels,
		PromptProvider:        &stubPromptProvider{},
		PromptProtecter:       protection,
		SystemService:         system,
		UsageLogService:       usage,
		PipelineFactory:       pipeline.NewFactory(httpClient),
		ModelMapper:           NewModelMapper(),
		channelLimiterManager: NewChannelLimiterManager(),
		adaptiveLoadBalancer:  NewLoadBalancer(system, channels, NewWeightStrategy()),
		modelCircuitBreaker:   biz.NewModelCircuitBreaker(),
		rateLimitTracker:      NewChannelRequestTracker(),
		Middlewares:           []pipeline.Middleware{stream.EnsureUsage()},
	}
	tester := NewTestChannelOrchestrator(channels, requests, system, usage, protection, httpClient)
	var socketAttempts atomic.Int64
	invoke := func(t *testing.T, entry string, row *ent.Channel, proxy *httpclient.ProxyConfig, wantCode string) string {
		t.Helper()
		// The base context has no mutable request container. Give each invocation
		// its own so the client key and Probe source do not leak between entries.
		requestCtx, cancel := context.WithCancel(contexts.WithProjectID(ctx, project.ID))
		defer cancel()
		// GetConn runs synchronously before a native Transport starts dialing.
		// This also guards fresh native clients made by test proxy overrides.
		requestCtx = httptrace.WithClientTrace(requestCtx, &httptrace.ClientTrace{
			GetConn: func(address string) {
				socketAttempts.Add(1)
				cancel()
				panic("offline admission fixture attempted socket I/O: " + address)
			},
		})
		guid := objects.GUID{Type: ent.TypeChannel, ID: row.ID}
		if entry == "Process" {
			requestCtx = contexts.WithAPIKey(requestCtx, caller)
			allowed := []int{row.ID}
			if wantCode != "" {
				if wantCode == "dudu_local_wait" {
					// A same-host channel is not an independent fallback, even
					// if its Dudu admission tag is absent.
					allowed = append(allowed, controls[0].row.ID)
				} else {
					// Proxy/credential refusals cannot be circumvented even
					// when a genuine backup is available.
					allowed = append(allowed, controls[1].row.ID)
				}
			}
			started := time.Now()
			result, err := normal.WithAllowedChannels(allowed).WithProxy(proxy).
				Process(requestCtx, buildTestRequest(model, answer, false))
			if wantCode == "" {
				require.NoError(t, err)
				require.NotNil(t, result.ChatCompletion)
				require.Nil(t, result.ChatCompletionStream)
				require.Equal(t, answer, gjson.GetBytes(result.ChatCompletion.Body, "choices.0.message.content").String())
				return ""
			}
			var refusal *axo.DuduAdmissionError
			require.ErrorAs(t, err, &refusal)
			require.False(t, refusal.AllowIndependentRoute(), "the low-level refusal has no routing context")
			require.True(t, refusal.LocalAdmission())
			raw := pipeline.PreservedHTTPError(err)
			require.NotNil(t, raw)
			require.Nil(t, result.ChatCompletion)
			require.Nil(t, result.ChatCompletionStream)
			require.Equal(t, wantCode, gjson.GetBytes(raw.Body, "error.code").String())
			require.Equal(t, "local_admission_error", gjson.GetBytes(raw.Body, "error.type").String())
			if wantCode == "dudu_local_wait" {
				require.Equal(t, http.StatusTooManyRequests, raw.StatusCode)
				seconds, err := strconv.ParseInt(raw.Headers.Get("Retry-After"), 10, 64)
				require.NoError(t, err)
				// Allow rounding and time spent in Process, not a shorter generic cooldown.
				require.GreaterOrEqual(t, seconds, int64(time.Until(until)/time.Second))
				require.LessOrEqual(t, seconds, int64(until.Sub(started)/time.Second)+1)
			} else {
				require.Equal(t, http.StatusServiceUnavailable, raw.StatusCode)
			}
			return gjson.GetBytes(raw.Body, "error.message").String()
		}

		var success bool
		var failure, message *string
		switch entry {
		case "TestChannel":
			result, err := tester.TestChannel(requestCtx, guid, nil, proxy)
			require.NoError(t, err)
			require.NotNil(t, result)
			success, failure, message = result.Success, result.Error, result.Message
		case "TestSingleAPIKey":
			result, err := tester.TestSingleAPIKey(requestCtx, guid, row.Credentials.APIKey, nil, proxy)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.False(t, result.Disabled)
			success, failure = result.Success, result.Error
		case "Probe":
			require.Nil(t, proxy, "Probe has no proxy override input")
			result, err := tester.Probe(requestCtx, ProbeRequest{
				ChannelID: guid, Model: model, APIKey: row.Credentials.APIKey,
				UserPrompt: answer, MaxTokens: 20,
			})
			require.NoError(t, err)
			require.NotNil(t, result)
			success, failure, message = result.Success, result.Error, result.Message
		default:
			t.Fatalf("unknown entry %q", entry)
		}
		if wantCode == "" {
			require.True(t, success)
			require.Nil(t, failure)
			if entry != "TestSingleAPIKey" {
				require.NotNil(t, message)
				require.Equal(t, answer, *message)
			}
			return ""
		}
		require.False(t, success)
		require.NotNil(t, failure)
		return *failure
	}
	checkAttempt := func(t *testing.T, entry string, row *ent.Channel, proxy *httpclient.ProxyConfig, wantCode string) string {
		t.Helper()
		before, err := client.RequestExecution.Query().Count(ctx)
		require.NoError(t, err)
		sends := transport.calls.Load()
		message := invoke(t, entry, row, proxy, wantCode)
		after, err := client.RequestExecution.Query().Count(ctx)
		require.NoError(t, err)
		require.Equal(t, before+1, after, "the real entry must persist exactly one attempt, without retries or fallback")
		execution, err := client.RequestExecution.Query().Order(ent.Desc(requestexecution.FieldID)).First(ctx)
		require.NoError(t, err)
		require.Equal(t, row.ID, execution.ChannelID, "the attempt must use this entry's selected channel")
		if wantCode == "" {
			require.Equal(t, sends+1, transport.calls.Load())
		} else {
			require.Equal(t, sends, transport.calls.Load(), "a local refusal must never reach the fallback transport")
		}
		require.Zero(t, socketAttempts.Load())
		return message
	}

	var sharedMessage string
	t.Run("shared_long_cooldown", func(t *testing.T) {
		for _, entry := range entries {
			t.Run(entry, func(t *testing.T) {
				row := bound[entry]
				config, source, _, err := axo.ResolveEgressConfig(axo.EgressTarget{
					Channel: row, CredentialRef: row.Credentials.APIKey, TargetURL: endpointURL,
				})
				require.NoError(t, err)
				require.Equal(t, axo.ProxySourceAccount, source)
				require.Equal(t, 1, config.AccountID)
				require.Equal(t, accountProxy, config.ProxyURL)
				require.Equal(t, "none", config.Persona)
				message := checkAttempt(t, entry, row, nil, "dudu_local_wait")
				require.Contains(t, message, "Dudu was not sent")
				require.Contains(t, message, until.Format(time.RFC3339Nano))
				if sharedMessage == "" {
					sharedMessage = message
				} else {
					require.Equal(t, sharedMessage, message, "different channel IDs and credentials must share the same site cooldown")
				}
			})
		}
	})
	t.Run("process_cooldown_respects_independent_routes_and_probe_budget", func(t *testing.T) {
		for _, entry := range []string{"enabled", "retry_disabled", "zero_switch_budget", "single_probe", "monitor"} {
			t.Run(entry, func(t *testing.T) {
				selectedPolicy := policy
				if entry == "retry_disabled" {
					selectedPolicy.Enabled = false
				}
				if entry == "zero_switch_budget" {
					selectedPolicy.MaxChannelRetries = 0
				}
				require.NoError(t, system.SetRetryPolicy(ctx, &selectedPolicy))
				defer func() { require.NoError(t, system.SetRetryPolicy(ctx, &policy)) }()
				requestCtx, cancel := context.WithCancel(contexts.WithAPIKey(contexts.WithProjectID(ctx, project.ID), caller))
				defer cancel()
				if entry == "single_probe" || entry == "monitor" {
					requestCtx = context.WithValue(requestCtx, singleProbeContextKey{}, true)
				}
				if entry == "monitor" {
					requestCtx = contexts.WithSource(requestCtx, request.SourceMonitor)
				}
				requestCtx = httptrace.WithClientTrace(requestCtx, &httptrace.ClientTrace{GetConn: func(address string) {
					socketAttempts.Add(1)
					cancel()
					panic("offline cooldown fixture attempted socket I/O: " + address)
				}})
				primary, backup := bound["Process"], controls[1].row
				before, err := client.RequestExecution.Query().Count(ctx)
				require.NoError(t, err)
				sends := transport.calls.Load()
				result, err := normal.WithAllowedChannels([]int{primary.ID, controls[0].row.ID, backup.ID}).Process(requestCtx, buildTestRequest(model, answer, false))
				if entry == "enabled" {
					require.NoError(t, err)
					require.NotNil(t, result.ChatCompletion)
					require.Equal(t, answer, gjson.GetBytes(result.ChatCompletion.Body, "choices.0.message.content").String())
					require.Equal(t, sends+1, transport.calls.Load(), "only the independent backup may be sent")
					sent := transport.last.Load()
					require.NotNil(t, sent)
					require.Equal(t, controls[1].url, sent.URL.String())
				} else {
					var refusal *axo.DuduAdmissionError
					require.ErrorAs(t, err, &refusal)
					require.Nil(t, result.ChatCompletion)
					require.Nil(t, result.ChatCompletionStream)
					raw := pipeline.PreservedHTTPError(err)
					require.Same(t, refusal.HTTPError, raw)
					require.Equal(t, "dudu_local_wait", gjson.GetBytes(raw.Body, "error.code").String())
					require.NotEmpty(t, raw.Headers.Get("Retry-After"))
					require.Equal(t, sends, transport.calls.Load())
				}
				after, err := client.RequestExecution.Query().Count(ctx)
				require.NoError(t, err)
				execution, err := client.RequestExecution.Query().Order(ent.Desc(requestexecution.FieldID)).First(ctx)
				require.NoError(t, err)
				if entry == "enabled" {
					require.Equal(t, before+2, after)
					require.Equal(t, backup.ID, execution.ChannelID)
					require.Equal(t, requestexecution.StatusCompleted, execution.Status)
				} else {
					require.Equal(t, before+1, after)
					require.Equal(t, primary.ID, execution.ChannelID)
				}
				require.Zero(t, socketAttempts.Load())
			})
		}
	})
	t.Run("ordinary_channels_succeed_offline", func(t *testing.T) {
		for _, control := range controls {
			t.Run(control.name, func(t *testing.T) {
				for _, entry := range entries {
					t.Run(entry, func(t *testing.T) {
						checkAttempt(t, entry, control.row, nil, "")
						sent := transport.last.Load()
						require.NotNil(t, sent)
						require.Equal(t, http.MethodPost, sent.Method)
						require.Equal(t, control.url, sent.URL.String())
						require.Equal(t, []string{"Bearer " + control.row.Credentials.APIKey}, sent.Header.Values("Authorization"))
					})
				}
			})
		}
	})
	t.Run("test_proxy_overrides_cannot_escape", func(t *testing.T) {
		for _, override := range []struct {
			name  string
			proxy *httpclient.ProxyConfig
		}{
			{"direct", &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}},
			{"environment", &httpclient.ProxyConfig{Type: httpclient.ProxyTypeEnvironment}},
			{"other_proxy", &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: "http://override.invalid:18888"}},
		} {
			t.Run(override.name, func(t *testing.T) {
				var refusalMessage string
				for _, entry := range []string{"Process", "TestChannel", "TestSingleAPIKey"} {
					t.Run(entry, func(t *testing.T) {
						message := checkAttempt(t, entry, bound[entry], override.proxy, "dudu_proxy_override_refused")
						require.Contains(t, message, "cannot replace the existing strict account exit")
						if refusalMessage == "" {
							refusalMessage = message
						} else {
							require.Equal(t, refusalMessage, message)
						}
					})
				}
			})
		}
	})
	persisted, err := os.ReadFile(cooldownPath)
	require.NoError(t, err)
	require.Equal(t, cooldown, persisted, "refused and unrelated requests must not reserve or shorten the known cooldown")
}

type duduAdmissionOfflineTransport struct {
	body  []byte
	calls atomic.Int64
	last  atomic.Pointer[http.Request]
}

func (tr *duduAdmissionOfflineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.calls.Add(1)
	tr.last.Store(req)
	defer req.Body.Close()
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(tr.body)),
		Request:    req,
	}, nil
}
