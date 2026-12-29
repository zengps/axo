package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	entrequest "github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	nativeIntegrationAlias         = "native-fixture-alias"
	nativeIntegrationModel         = "native-fixture-model"
	nativeIntegrationClientKey     = "fixture-client-not-upstream"
	nativeIntegrationPrefix        = `{"role":"user","content":"history A"},{"role":"assistant","content":"history B"}`
	nativeIntegrationSuffix        = `{"role":"user","content":"finish latest task"},{"type":"function_call","id":"fc_fixture","call_id":"call_fixture","name":"lookup","arguments":"{\"key\":\"saved\"}","status":"completed"},{"type":"function_call_output","call_id":"call_fixture","output":"already completed result"}`
	nativeIntegrationTool          = `{"type":"function","name":"lookup","description":"Read the saved record","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"],"additionalProperties":false},"strict":true}`
	nativeIntegrationCompactOutput = `[{"role":"user","content":"history A"},{"type":"compaction","id":"cmp_item_fixture","encrypted_content":"opaque+/<>&=fixture"}]`
	nativeIntegrationCap           = `{"error":{"type":"invalid_request_error","code":"session_turn_limit_exceeded","message":"This conversation has reached 50 model turns. Run /compact to continue with a summarized context, or /new to start a new session."}}`
	nativeIntegrationAnswer        = `{"id":"resp_final_fixture","object":"response","created_at":1,"status":"completed","model":"native-fixture-model","output":[{"type":"message","id":"msg_fixture","role":"assistant","status":"completed","content":[{"type":"output_text","text":"native final answer","annotations":[]}]}],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`
)

// Only the provider is simulated: Process, HTTP/SSE execution, transformers,
// admission, persistence, channel pricing and quota aggregation are real.
// No fixture shares a database, cache, context container or loopback listener.
type nativeIntegrationOptions struct {
	stream        bool
	sseCap        bool
	managed       bool
	defaultOff    bool
	noSupport     bool
	noRetry       bool
	budget        *int
	quotaTokens   *int64
	protocol      string
	chatOutbound  bool
	background    bool
	probe         bool
	websocket     bool
	initialStatus int
	initialBody   string
	initialUsage  string
	compactStatus int
	compactBody   string
	compactUsage  bool
	finalStatus   int
	finalBody     string
	beforeCap     string
	change        string
	changeAt      int
	cancelAt      int
}

// Keep a denial in place for ordinary retries. Otherwise the fixture's next
// generation accepts the original history even when no compact was sent.
func (o nativeIntegrationOptions) persistentDenial() nativeIntegrationOptions {
	o.finalStatus, o.finalBody = o.initialStatus, o.initialBody
	if o.finalStatus == 0 {
		o.finalStatus = http.StatusBadRequest
	}
	if o.finalBody == "" {
		o.finalBody = nativeIntegrationCap
	}
	return o
}

// Deliberately alternating: a second credential lookup would pick a different
// real configured key. Recovery must instead reuse the first dispatch's header.
type nativeIntegrationKeys struct{ calls atomic.Int32 }

func (p *nativeIntegrationKeys) Get(context.Context) string {
	if p.calls.Add(1)%2 == 1 {
		return "fixture-upstream-a"
	}
	return "fixture-upstream-b"
}

type nativeIntegrationCall struct {
	path    string
	method  string
	model   string
	body    string
	headers map[string]string
	fields  map[string]string
	input   []string
}

type nativeIntegrationFixture struct {
	t            *testing.T
	db           *ent.Client
	fixture      context.Context
	ctx          context.Context
	cancel       context.CancelFunc
	o            *ChatCompletionOrchestrator
	key          *ent.APIKey
	callerWire   string
	owner        context.Context
	recipient    biz.ManagedRecipientMetadata
	ch           *biz.Channel
	keys         *nativeIntegrationKeys
	options      nativeIntegrationOptions
	mu           sync.Mutex
	calls        []nativeIntegrationCall
	terminal     map[int][]requestexecution.Status
	serverErrors []error
}

func nativeIntegrationHash(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

func nativeIntegrationJSONHash(value []byte) string {
	var parsed any
	if json.Unmarshal(value, &parsed) != nil {
		return nativeIntegrationHash(value)
	}
	canonical, _ := json.Marshal(parsed)
	return nativeIntegrationHash(canonical)
}

func nativeIntegrationBody(stream bool) []byte {
	return []byte(fmt.Sprintf(`{"model":%q,"instructions":"Keep policy and the completed tool result.","input":[%s,%s],"tools":[%s],"tool_choice":"auto","parallel_tool_calls":false,"stream":%t,"store":false,"temperature":0.2,"max_output_tokens":128,"metadata":{"fixture":"retained"},"reasoning":{"effort":"low"},"truncation":"disabled"}`, nativeIntegrationAlias, nativeIntegrationPrefix, nativeIntegrationSuffix, nativeIntegrationTool, stream))
}

func nativeIntegrationCompact(usage bool) string {
	body := `{"object":"response.compaction","id":"cmp_response_fixture","created_at":1,"output":` + nativeIntegrationCompactOutput
	if usage {
		body += `,"usage":{"input_tokens":7,"output_tokens":1,"total_tokens":8}`
	}
	return body + `}`
}

func newNativeIntegrationFixture(t *testing.T, options nativeIntegrationOptions) *nativeIntegrationFixture {
	t.Helper()
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "native.db")) + "?_fk=0&_busy_timeout=1000"
	db := enttest.NewEntClient(t, "sqlite3", dsn)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	fixture := ent.NewContext(authz.WithTestBypass(t.Context()), db)
	f := &nativeIntegrationFixture{t: t, db: db, fixture: fixture, options: options, keys: &nativeIntegrationKeys{}, terminal: make(map[int][]requestexecution.Status), callerWire: nativeIntegrationClientKey}
	server := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	client := httpclient.NewHttpClientWithClient(server.Client())
	system := newTestSystemService(db)
	channels := biz.NewChannelServiceForTest(db)
	usage := biz.NewUsageLogService(db, system, channels)
	storage := &biz.DataStorageService{AbstractService: &biz.AbstractService{}, SystemService: system, Cache: xcache.NewFromConfig[ent.DataStorage](system.CacheConfig)}
	requests := biz.NewRequestService(db, system.CacheConfig, system, usage, storage, biz.NewLiveStreamRegistry())
	t.Cleanup(channels.Stop)
	t.Cleanup(func() {
		if f.cancel != nil {
			f.cancel()
		}
		client.CloseIdleConnections()
		server.Close()
	})
	require.NoError(t, system.SetStoragePolicy(fixture, &biz.StoragePolicy{StoreRequestBody: true, StoreResponseBody: true}))
	budget := 4
	if options.budget != nil {
		budget = *options.budget
	}
	require.NoError(t, system.SetRetryPolicy(fixture, &biz.RetryPolicy{
		Enabled: !options.noRetry, MaxSingleChannelRetries: budget, MaxChannelRetries: 0,
		OMPErrorInterception: true, EmptyResponseDetection: true,
	}))
	settings := &objects.ChannelSettings{
		PassThroughBody: lo.ToPtr(true),
		ModelMappings:   []objects.ModelMapping{{From: nativeIntegrationAlias, To: nativeIntegrationModel}},
		OverrideHeaders: []objects.HeaderEntry{{Key: "OpenAI-Project", Value: "fixture-provider-project"}, {Key: "OpenAI-Organization", Value: "fixture-provider-org"}},
	}
	if !options.defaultOff {
		settings.AxoEgress = &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{NativeTurnRecovery: true}}
	}
	endpoints := []objects.ChannelEndpoint{}
	if !options.noSupport {
		endpoints = append(endpoints, objects.ChannelEndpoint{APIFormat: llm.APIFormatOpenAIResponseCompact.String()})
	}
	row := db.Channel.Create().SetName("native loopback").SetType(channel.TypeOpenaiResponses).SetStatus(channel.StatusEnabled).
		SetBaseURL(server.URL + "/v1").SetCredentials(objects.ChannelCredentials{APIKeys: []string{"fixture-upstream-a", "fixture-upstream-b"}}).
		SetSupportedModels([]string{nativeIntegrationModel}).SetDefaultTestModel(nativeIntegrationModel).SetSettings(settings).SetEndpoints(endpoints).SaveX(fixture)
	unit := decimal.NewFromInt(1)
	db.ChannelModelPrice.Create().SetChannelID(row.ID).SetModelID(nativeIntegrationModel).SetReferenceID("native-fixture-price").
		SetPrice(objects.ModelPrice{Items: []objects.ModelPriceItem{
			{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &unit}},
			{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &unit}},
		}}).SaveX(fixture)
	var err error
	f.ch, err = channels.GetChannel(fixture, row.ID)
	require.NoError(t, err)
	actual, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: row.BaseURL, APIKeyProvider: biz.NewChannelAPIKeyContextProvider(f.keys)})
	require.NoError(t, err)
	f.ch.Outbound = actual
	f.ch.Outbounds[llm.APIFormatOpenAIResponse.String()] = actual
	f.ch.HTTPClient = client
	channels.PreloadModelPricesForTest(fixture, f.ch)
	channels.SetEnabledChannelsForTest([]*biz.Channel{f.ch})
	p := db.Project.Create().SetName("native project").SetStatus(project.StatusActive).
		SetProfiles(&objects.ProjectProfiles{ActiveProfile: "granted", Profiles: []objects.ProjectProfile{{Name: "granted", ChannelIDs: []int{row.ID}}}}).SaveX(fixture)
	u := db.User.Create().SetEmail("native@example.invalid").SetPassword("fixture-only").SetStatus(user.StatusActivated).SetIsOwner(options.managed).SaveX(fixture)
	quota := &objects.APIKeyQuota{Requests: lo.ToPtr(int64(1)), TotalTokens: options.quotaTokens, Period: objects.APIKeyQuotaPeriod{Type: objects.APIKeyQuotaPeriodTypeAllTime}}
	profiles := &objects.APIKeyProfiles{ActiveProfile: "granted", Profiles: []objects.APIKeyProfile{{Name: "granted", ChannelIDs: []int{row.ID}, ModelIDs: []string{nativeIntegrationAlias}, Quota: quota}}}
	if options.managed {
		t.Setenv("AXO_MANAGED_RECIPIENTS", "1")
		f.owner = contexts.WithProjectID(contexts.WithUser(fixture, u), p.ID)
		f.recipient, err = biz.CreateManagedRecipient(f.owner, db, "native recipient", []int{row.ID})
		require.NoError(t, err)
		projects := biz.NewProjectService(biz.ProjectServiceParams{Ent: db, CacheConfig: system.CacheConfig})
		keys := biz.NewAPIKeyService(biz.APIKeyServiceParams{Ent: db, ProjectService: projects, CacheConfig: system.CacheConfig, KeyPrefix: "fixture"})
		t.Cleanup(keys.Stop)
		issued, err := biz.IssueManagedRecipientKey(f.owner, db, keys, f.recipient.ID, "native managed client")
		require.NoError(t, err)
		f.callerWire = issued.Key
		db.APIKey.UpdateOneID(issued.ID).SetProfiles(profiles).SaveX(fixture)
		auth := biz.NewAuthService(biz.AuthServiceParams{Ent: db, SystemService: system, APIKeyService: keys})
		f.key, err = auth.AuthenticateAPIKey(fixture, f.callerWire)
		require.NoError(t, err)
		require.NotEqual(t, f.callerWire, f.key.Key, "managed authentication must retain the digest, not the bearer")
		directory, err := biz.ListManagedRecipients(f.owner, db)
		require.NoError(t, err)
		require.Len(t, directory.Recipients, 1)
		f.recipient = directory.Recipients[0]
		require.Equal(t, []int{row.ID}, f.recipient.ChannelIDs)
	} else {
		key := db.APIKey.Create().SetUserID(u.ID).SetProjectID(p.ID).SetName("native client").SetKey(nativeIntegrationClientKey).
			SetType(apikey.TypeUser).SetStatus(apikey.StatusEnabled).SetProfiles(profiles).SaveX(fixture)
		f.key = db.APIKey.Query().Where(apikey.IDEQ(key.ID)).WithProject().OnlyX(fixture)
	}
	ctx := ent.NewContext(t.Context(), db)
	ctx = contexts.WithAPIKey(contexts.WithProjectID(ctx, p.ID), f.key)
	ctx = contexts.WithSource(ctx, entrequest.SourceAPI)
	if options.protocol == "" {
		ctx = shared.WithResponsesAPI(ctx)
	}
	if options.websocket {
		ctx = shared.WithResponsesWebSocket(ctx)
	}
	if options.probe {
		ctx = context.WithValue(ctx, singleProbeContextKey{}, true)
	}
	f.ctx, f.cancel = context.WithTimeout(ctx, 3*time.Second)
	f.o = &ChatCompletionOrchestrator{
		Inbound: responses.NewInboundTransformer(), RequestService: requests, ChannelService: channels,
		SystemService: system, UsageLogService: usage, QuotaService: biz.NewQuotaService(db, system),
		PromptProvider: &stubPromptProvider{}, PipelineFactory: pipeline.NewFactory(client), ModelMapper: NewModelMapper(),
		channelSelector: NewDefaultSelector(channels, newTestModelService(db), system), channelLimiterManager: NewChannelLimiterManager(),
		responsesSessions: newResponsesSessionStore(requests.LoadCompletedResponsesSession),
	}
	if options.chatOutbound {
		chat, err := openai.NewOutboundTransformerWithConfig(&openai.Config{PlatformType: openai.PlatformOpenAI, BaseURL: row.BaseURL, APIKeyProvider: biz.NewChannelAPIKeyContextProvider(f.keys)})
		require.NoError(t, err)
		f.ch.Outbound = chat
		f.ch.Outbounds[llm.APIFormatOpenAIResponse.String()] = chat
	}
	switch options.protocol {
	case "chat":
		f.o.Inbound = openai.NewInboundTransformer()
	case "messages":
		f.o.Inbound = anthropic.NewInboundTransformer()
	case "gemini":
		f.o.Inbound = gemini.NewInboundTransformer()
	}
	db.RequestExecution.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			result, err := next.Mutate(ctx, mutation)
			if err == nil {
				if m, ok := mutation.(*ent.RequestExecutionMutation); ok {
					status, set := m.Status()
					id, known := m.ID()
					if set && known && (status == requestexecution.StatusCompleted || status == requestexecution.StatusFailed || status == requestexecution.StatusCanceled) {
						f.mu.Lock()
						f.terminal[id] = append(f.terminal[id], status)
						f.mu.Unlock()
					}
				}
			}
			return result, err
		})
	})
	return f
}

func (f *nativeIntegrationFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	var fields map[string]json.RawMessage
	if err == nil {
		err = json.Unmarshal(body, &fields)
	}
	if err != nil {
		f.recordError(err)
		http.Error(w, "fixture decode failed", 400)
		return
	}
	if f.options.managed {
		wireHeaders, _ := json.Marshal(r.Header)
		for _, forbidden := range []string{f.callerWire, f.key.Key, *f.key.ManagedRecipientID, biz.ManagedAPIKeyWirePrefix, biz.ManagedAPIKeyStoragePrefix} {
			if strings.Contains(string(body), forbidden) || strings.Contains(string(wireHeaders), forbidden) || strings.Contains(r.URL.String(), forbidden) {
				f.recordError(fmt.Errorf("managed caller identity leaked into upstream request"))
			}
		}
	}
	call := nativeIntegrationCall{path: r.URL.Path, method: r.Method, body: nativeIntegrationJSONHash(body), headers: make(map[string]string), fields: make(map[string]string)}
	_ = json.Unmarshal(fields["model"], &call.model)
	for name, raw := range fields {
		call.fields[name] = nativeIntegrationJSONHash(raw)
	}
	var input []json.RawMessage
	_ = json.Unmarshal(fields["input"], &input)
	for _, item := range input {
		call.input = append(call.input, nativeIntegrationJSONHash(item))
	}
	for _, name := range []string{"Authorization", "OpenAI-Project", "OpenAI-Organization", "User-Agent", "Content-Type"} {
		call.headers[name] = nativeIntegrationHash([]byte(r.Header.Get(name)))
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	ordinal := len(f.calls)
	f.mu.Unlock()
	if f.options.changeAt == ordinal {
		f.changeGrant()
	}
	if f.options.cancelAt == ordinal {
		f.cancel()
		<-r.Context().Done()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	status, reply := http.StatusOK, nativeIntegrationAnswer
	if strings.HasSuffix(r.URL.Path, "/compact") {
		if f.options.compactStatus != 0 {
			status = f.options.compactStatus
		}
		reply = nativeIntegrationCompact(f.options.compactUsage)
		if f.options.compactBody != "" {
			reply = f.options.compactBody
		}
	} else if ordinal == 1 {
		status, reply = http.StatusBadRequest, nativeIntegrationCap
		if f.options.initialStatus != 0 {
			status = f.options.initialStatus
		}
		if f.options.initialBody != "" {
			reply = f.options.initialBody
		}
		if f.options.sseCap {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_failed_fixture\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"native-fixture-model\",\"output\":[]}}\n\n")
			if f.options.beforeCap != "" {
				_, _ = io.WriteString(w, f.options.beforeCap)
			}
			usage := ""
			if f.options.initialUsage != "" {
				usage = `"usage":` + f.options.initialUsage + ","
			}
			_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_failed_fixture\",\"object\":\"response\",\"status\":\"failed\",\"model\":\"native-fixture-model\",\"output\":[],"+usage+strings.TrimPrefix(reply, "{")+"}\n\n")
			return
		}
		if f.options.initialUsage != "" {
			reply = strings.TrimSuffix(reply, "}") + `,"usage":` + f.options.initialUsage + "}"
		}
	} else {
		if f.options.finalStatus != 0 {
			status = f.options.finalStatus
		}
		if f.options.finalBody != "" {
			reply = f.options.finalBody
		}
		if f.options.stream && status == http.StatusOK {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_final_fixture\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"native-fixture-model\",\"output\":[]}}\n\n")
			_, _ = io.WriteString(w, "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_fixture\",\"role\":\"assistant\",\"status\":\"in_progress\",\"content\":[]}}\n\n")
			_, _ = io.WriteString(w, "event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_fixture\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n")
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_fixture\",\"output_index\":0,\"content_index\":0,\"delta\":\"native final answer\"}\n\n")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":"+reply+"}\n\n")
			return
		}
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, reply)
}

func (f *nativeIntegrationFixture) recordError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serverErrors = append(f.serverErrors, err)
}

func (f *nativeIntegrationFixture) changeGrant() {
	var err error
	switch f.options.change {
	case "key":
		_, err = f.db.APIKey.UpdateOneID(f.key.ID).SetStatus(apikey.StatusDisabled).Save(f.fixture)
	case "key_profile":
		_, err = f.db.APIKey.UpdateOneID(f.key.ID).SetProfiles(&objects.APIKeyProfiles{ActiveProfile: "denied", Profiles: []objects.APIKeyProfile{{Name: "denied", ModelIDs: []string{"not-granted"}}}}).Save(f.fixture)
	case "project":
		_, err = f.db.Project.UpdateOneID(f.key.ProjectID).SetStatus(project.StatusArchived).Save(f.fixture)
	case "project_profile":
		_, err = f.db.Project.UpdateOneID(f.key.ProjectID).SetProfiles(&objects.ProjectProfiles{ActiveProfile: "denied", Profiles: []objects.ProjectProfile{{Name: "denied", ChannelIDs: []int{f.ch.ID + 1000}}}}).Save(f.fixture)
	case "user":
		_, err = f.db.User.UpdateOneID(f.key.UserID).SetStatus(user.StatusDeactivated).Save(f.fixture)
	case "channel":
		_, err = f.db.Channel.UpdateOneID(f.ch.ID).SetStatus(channel.StatusDisabled).Save(f.fixture)
	case "credential":
		_, err = f.db.Channel.UpdateOneID(f.ch.ID).SetCredentials(objects.ChannelCredentials{APIKey: "fixture-replacement"}).Save(f.fixture)
	case "managed_grant":
		err = biz.UpdateManagedRecipient(f.owner, f.db, f.recipient.ID, []int{}, true, f.recipient.Revision)
	}
	if err != nil {
		f.recordError(err)
	}
}

func (f *nativeIntegrationFixture) request() *httpclient.Request {
	body, path := nativeIntegrationBody(f.options.stream), "/v1/responses"
	if f.options.background {
		body = []byte(strings.TrimSuffix(string(body), "}") + `,"background":true}`)
	}
	switch f.options.protocol {
	case "chat":
		body, path = []byte(`{"model":"native-fixture-alias","messages":[{"role":"user","content":"history A"},{"role":"assistant","content":"history B"},{"role":"user","content":"latest"}]}`), "/v1/chat/completions"
	case "messages":
		body, path = []byte(`{"model":"native-fixture-alias","max_tokens":128,"messages":[{"role":"user","content":"history A"},{"role":"assistant","content":"history B"},{"role":"user","content":"latest"}]}`), "/v1/messages"
	case "gemini":
		body, path = []byte(`{"contents":[{"role":"user","parts":[{"text":"history A"}]},{"role":"model","parts":[{"text":"history B"}]},{"role":"user","parts":[{"text":"latest"}]}]}`), "/v1beta/models/native-fixture-alias:generateContent"
	}
	return &httpclient.Request{Method: http.MethodPost, URL: path, Path: path, Headers: http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + f.callerWire}}, Body: body}
}

func (f *nativeIntegrationFixture) run() ([]byte, error) {
	f.t.Helper()
	result, err := f.o.Process(f.ctx, f.request())
	if err != nil {
		return nil, err
	}
	if result.ChatCompletion != nil {
		return result.ChatCompletion.Body, nil
	}
	require.NotNil(f.t, result.ChatCompletionStream)
	var client strings.Builder
	for result.ChatCompletionStream.Next() {
		event := result.ChatCompletionStream.Current()
		client.WriteString("event: " + event.Type + "\ndata: ")
		client.Write(event.Data)
		client.WriteString("\n\n")
	}
	err = result.ChatCompletionStream.Err()
	closeErr := result.ChatCompletionStream.Close()
	if err == nil {
		err = closeErr
	}
	return []byte(client.String()), err
}

func (f *nativeIntegrationFixture) snapshot() []nativeIntegrationCall {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Empty(f.t, f.serverErrors)
	return append([]nativeIntegrationCall(nil), f.calls...)
}

// One dispatch's actual provider-reported usage; exec is its position among
// the request's executions. The fixture price is 1 per million tokens.
type nativeIntegrationCharge struct {
	exec               int
	prompt, completion int64
}

var (
	nativeIntegrationCompactCharge = nativeIntegrationCharge{exec: 1, prompt: 7, completion: 1}
	nativeIntegrationFinalCharge   = nativeIntegrationCharge{exec: 2, prompt: 2, completion: 3}
)

// Persisted JSON shape of a native phase receipt, as panels and backups read it.
type nativeIntegrationReceiptView struct {
	State            string             `json:"state"`
	Counters         map[string]int64   `json:"counters"`
	UsageLogID       int                `json:"usage_log_id"`
	Cost             *float64           `json:"cost"`
	PriceReferenceID string             `json:"price_reference_id"`
	CostItems        []objects.CostItem `json:"cost_items"`
}

// A phase receipt is kept in the execution's error message or, for a completed
// compact, in its stored settlement body. Two retained copies must agree.
func nativeIntegrationReceipt(t *testing.T, execution *ent.RequestExecution) (nativeIntegrationReceiptView, bool) {
	t.Helper()
	var receipt nativeIntegrationReceiptView
	_, audit, found := strings.Cut(execution.ErrorMessage, nativeTurnUsageMarker)
	if found {
		require.NoError(t, json.Unmarshal([]byte(audit), &receipt))
	}
	if execution.Format == llm.APIFormatOpenAIResponseCompact.String() && len(execution.ResponseBody) != 0 {
		var stored struct {
			Settlement *nativeIntegrationReceiptView `json:"native_compact_settlement"`
		}
		require.NoError(t, json.Unmarshal(execution.ResponseBody, &stored))
		require.NotNil(t, stored.Settlement, "a stored compact body is its settlement receipt, not provider output")
		if found {
			require.Equal(t, receipt, *stored.Settlement, "both retained copies describe the same dispatch")
		}
		receipt, found = *stored.Settlement, true
	}
	return receipt, found
}

// A logical request has at most one effective ledger row, summing every billed
// phase; each phase execution keeps a receipt with its own counts and cost.
func (f *nativeIntegrationFixture) assertAccounting(charges ...nativeIntegrationCharge) {
	f.t.Helper()
	t := f.t
	executions := f.db.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(f.fixture)
	charged := make(map[int]nativeIntegrationCharge, len(charges))
	var prompt, completion int64
	for _, c := range charges {
		require.Less(t, c.exec, len(executions))
		charged[executions[c.exec].ID] = c
		prompt, completion = prompt+c.prompt, completion+c.completion
	}
	tokens := prompt + completion
	logs := f.db.UsageLog.Query().AllX(f.fixture)
	var bill *ent.UsageLog
	if len(charges) == 0 {
		require.Empty(t, logs, "no complete provider usage, no charge")
	} else {
		require.Len(t, logs, 1, "one logical request has one effective ledger row")
		bill = logs[0]
		req := f.db.Request.Query().OnlyX(f.fixture)
		require.Equal(t, req.ID, bill.RequestID)
		require.Equal(t, req.Format, bill.Format, "the row describes the client request, not an internal phase")
		require.Equal(t, f.key.ID, bill.APIKeyID)
		require.Equal(t, f.key.ProjectID, bill.ProjectID)
		require.Equal(t, f.ch.ID, bill.ChannelID)
		require.Equal(t, nativeIntegrationModel, bill.ModelID)
		require.Equal(t, prompt, bill.PromptTokens)
		require.Equal(t, completion, bill.CompletionTokens)
		require.Equal(t, tokens, bill.TotalTokens)
		require.NotNil(t, bill.TotalCost)
		require.InDelta(t, float64(tokens)/1e6, *bill.TotalCost, 1e-12)
		require.Equal(t, "native-fixture-price", bill.CostPriceReferenceID, "every phase used the same price version")
	}
	for i, execution := range executions {
		receipt, found := nativeIntegrationReceipt(t, execution)
		c, billed := charged[execution.ID]
		switch {
		case !billed:
			if found {
				require.NotEqual(t, "recorded", receipt.State, "execution %d", i)
				require.Zero(t, receipt.UsageLogID, "execution %d", i)
				require.Nil(t, receipt.Cost, "execution %d", i)
				require.Empty(t, receipt.PriceReferenceID, "execution %d", i)
				require.Empty(t, receipt.CostItems, "execution %d", i)
			}
		case !found:
			require.Len(t, executions, 1, "billed native phase %d has no receipt; only an ordinary single dispatch may omit one", i)
		default:
			require.Equal(t, "recorded", receipt.State, "execution %d", i)
			require.Equal(t, bill.ID, receipt.UsageLogID, "phase %d links to the request's single row", i)
			counters := make(map[string]int64, len(receipt.Counters))
			for k, v := range receipt.Counters {
				counters[strings.TrimPrefix(k, "response.")] = v
			}
			require.Equal(t, map[string]int64{"usage.input_tokens": c.prompt, "usage.output_tokens": c.completion, "usage.total_tokens": c.prompt + c.completion}, counters, "phase %d keeps its own counts", i)
			require.NotNil(t, receipt.Cost, "phase %d", i)
			require.InDelta(t, float64(c.prompt+c.completion)/1e6, *receipt.Cost, 1e-12, "phase %d keeps its own cost", i)
			require.Equal(t, "native-fixture-price", receipt.PriceReferenceID, "phase %d", i)
			require.NotEmpty(t, receipt.CostItems, "phase %d", i)
			subtotal := decimal.Zero
			for _, item := range receipt.CostItems {
				subtotal = subtotal.Add(item.Subtotal)
			}
			require.InDelta(t, *receipt.Cost, subtotal.InexactFloat64(), 1e-12, "phase %d cost items", i)
		}
	}
	quota, err := f.o.QuotaService.GetQuota(f.fixture, f.key.ID, &objects.APIKeyQuota{Period: objects.APIKeyQuotaPeriod{Type: objects.APIKeyQuotaPeriodTypeAllTime}})
	require.NoError(t, err)
	wantRequests := int64(0)
	if len(charges) != 0 {
		wantRequests = 1
	}
	require.Equal(t, wantRequests, quota.Usage.RequestCount, "an internal phase is not a second logical request")
	require.Equal(t, tokens, quota.Usage.TotalTokens)
	require.InDelta(t, float64(tokens)/1e6, quota.Usage.TotalCost.InexactFloat64(), 1e-12)
}

const ompTurnCapFixture = `{"error":{"type":"api_error","message":"当前会话模型已回复 105 轮，达到上限。Codex 请输入 /compact 压缩上下文后继续，或输入 /new 新开会话；其他客户端请新建对话。This conversation has reached 105 model turns. Run /compact to continue with a summarized context, or /new to start a new session."}}`

func enableFixtureOMP(t *testing.T, f *nativeIntegrationFixture) {
	t.Helper()
	root := t.TempDir()
	profiles := fmt.Sprintf(`{"version":1,"next_account_id":1,"accounts":{},"api_key_profiles":{"%d":"omp"}}`, f.key.ID)
	require.NoError(t, os.WriteFile(filepath.Join(root, "axo.json"), []byte(profiles), 0600))
	require.NoError(t, axo.Initialize(filepath.Join(root, "egress")))
	t.Cleanup(axo.Shutdown)
}

func ompMessageHistory(replies int) []llm.Message {
	messages := make([]llm.Message, 2*replies+1)
	for i := range messages {
		role := "user"
		if i%2 != 0 {
			role = "assistant"
		}
		messages[i] = llm.Message{Role: role, Content: llm.MessageContent{Content: lo.ToPtr("history")}}
	}
	return messages
}

func TestNativeTurnOMPFullHistorySelection(t *testing.T) {
	for _, mode := range []string{
		"portable", "signed", "cold-signed", "sticky-signed", "previous-capped", "unrelated",
		"cooling", "full", "other-model", "all-capped", "websocket", "pinned", "retry", "recovery",
		"hosted", "probe", "previous-response-id", "compact", "redacted", "below",
	} {
		t.Run(mode, func(t *testing.T) {
			first := duduFailoverCandidate(t, 1, "https://one.invalid/v1", channel.TypeOpenaiResponses)
			first.Channel.Settings = &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{NativeTurnRecovery: true}}}
			first.modelAPIFormats = []string{llm.APIFormatOpenAIResponse.String()}
			var err error
			first.Channel.Outbound, err = responses.NewOutboundTransformer(first.Channel.BaseURL, "fixture")
			require.NoError(t, err)
			peer := duduFailoverCandidate(t, 2, "https://two.invalid/v1", channel.TypeOpenaiResponses)
			peer.Channel.Settings = &objects.ChannelSettings{RateLimit: &objects.ChannelRateLimit{MaxConcurrent: lo.ToPtr(int64(1))}}
			key := &ent.APIKey{ID: 3, ProjectID: 4}
			trace := &ent.Trace{ID: 5, ProjectID: 4}
			ctx := contexts.WithTrace(contexts.WithAPIKey(t.Context(), key), trace)
			raw := &httpclient.Request{Path: "/v1/messages", APIFormat: llm.APIFormatAnthropicMessage.String()}
			s := &PersistenceState{APIKey: key, AXOOriginalRaw: raw, OriginalModel: "any", CandidateSelector: &DefaultSelector{},
				RequestService: biz.NewRequestService(nil, xcache.Config{Mode: xcache.ModeMemory}, nil, nil, nil, nil),
				RoutingPolicy:  EffectiveRoutingPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: biz.TraceStickyPreferPreviousChannel},
				Request:        &ent.Request{ID: 6, ProjectID: 4, APIKeyID: 3, TraceID: 5}, RequestExec: &ent.RequestExecution{RequestID: 6, ChannelID: 2, ModelID: "fixture"},
				ChannelModelsCandidates: []*ChannelModelsCandidate{first, peer}, capacity: failoverCapacity{manager: NewChannelLimiterManager(), tracker: NewChannelRequestTracker()}}
			req := &llm.Request{Model: "any", Messages: ompMessageHistory(125)}
			if mode != "portable" {
				req.Messages[1].ReasoningSignature = lo.ToPtr("opaque")
			}
			switch mode {
			case "previous-capped":
				s.RequestExec.ChannelID = 1
				failoverAffinitySuccess(ctx, s)()
			case "portable", "cold-signed", "sticky-signed":
				// no prior OMP continuity remembered
			default:
				failoverAffinitySuccess(ctx, s)()
			}
			s.Request, s.RequestExec = nil, nil
			switch mode {
			case "below":
				req.Messages = req.Messages[:2*99+1]
			case "sticky-signed":
				first.TraceSticky = true
			case "unrelated":
				first.TraceSticky = true
				ctx = contexts.WithTrace(ctx, &ent.Trace{ID: 9, ProjectID: 4})
			case "cooling":
				s.capacity.tracker.SetCooldown(2, time.Now().Add(time.Minute))
			case "full":
				lim := s.capacity.manager.GetOrCreate(peer.Channel)
				require.True(t, lim.tryAcquire())
				defer lim.Release()
			case "other-model":
				peer.Models[0].ActualModel = "different"
			case "all-capped":
				peer.Channel.Settings = first.Channel.Settings
			case "websocket":
				ctx = shared.WithResponsesWebSocket(ctx)
			case "pinned":
				s.CandidateSelector = nil
			case "retry":
				s.CurrentCandidateIndex = 1
			case "recovery":
				s.Request = &ent.Request{ID: 9}
			case "hosted":
				req.Tools = []llm.Tool{{Type: "web_search"}}
			case "probe":
				ctx = context.WithValue(ctx, singleProbeContextKey{}, true)
			case "previous-response-id":
				req.PreviousResponseID = lo.ToPtr("resp_prev")
			case "compact":
				req.Messages[1].Content = llm.MessageContent{MultipleContent: []llm.MessageContentPart{{Type: "compaction_summary", Compact: &llm.CompactContent{EncryptedContent: "enc"}}}}
			case "redacted":
				req.Messages[1].RedactedReasoningContent = lo.ToPtr("redacted")
			}
			s.ompAtTurnLimit = ompHistoryAtLimit(raw, req)
			s.capacity.mode = s.admissionSpillMode(ctx, req)
			s.capacity.choose = s.capacity.mode != capacitySpillNone
			before, err := json.Marshal(req)
			require.NoError(t, err)
			s.preferFullHistory(ctx, req)
			want := []int{1, 2}
			if mode == "portable" || mode == "signed" || mode == "cold-signed" {
				want = []int{2, 1}
			}
			require.Equal(t, want, lo.Map(s.ChannelModelsCandidates, func(c *ChannelModelsCandidate, _ int) int { return c.Channel.ID }))
			after, err := json.Marshal(req)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestNativeTurnOMPFullHistorySelectionMultiPeer(t *testing.T) {
	capped := func(id int) *ChannelModelsCandidate {
		c := duduFailoverCandidate(t, id, fmt.Sprintf("https://capped-%d.invalid/v1", id), channel.TypeOpenaiResponses)
		c.Channel.Settings = &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{NativeTurnRecovery: true}}}
		c.modelAPIFormats = []string{llm.APIFormatOpenAIResponse.String()}
		var err error
		c.Channel.Outbound, err = responses.NewOutboundTransformer(c.Channel.BaseURL, "fixture")
		require.NoError(t, err)
		return c
	}
	uncapped := func(id int, model string) *ChannelModelsCandidate {
		c := duduFailoverCandidate(t, id, fmt.Sprintf("https://peer-%d.invalid/v1", id), channel.TypeOpenaiResponses)
		c.Models[0].ActualModel = model
		return c
	}
	for _, tc := range []struct {
		name  string
		build func() ([]*ChannelModelsCandidate, int, int, int)
		want  []int
	}{
		{
			name: "prefer-previous-over-other-peer",
			build: func() ([]*ChannelModelsCandidate, int, int, int) {
				return []*ChannelModelsCandidate{capped(1), uncapped(3, "fixture"), uncapped(2, "fixture")}, 2, 5, 0
			},
			want: []int{2, 3, 1},
		},
		{
			name: "unrelated-cold-trace-ignores-other-trace-previous",
			build: func() ([]*ChannelModelsCandidate, int, int, int) {
				return []*ChannelModelsCandidate{capped(1), uncapped(3, "fixture"), uncapped(2, "fixture")}, 2, 9, 0
			},
			want: []int{3, 2, 1},
		},
		{
			name: "previous-cooling-fallback",
			build: func() ([]*ChannelModelsCandidate, int, int, int) {
				return []*ChannelModelsCandidate{capped(1), uncapped(2, "fixture"), uncapped(3, "fixture")}, 2, 5, 2
			},
			want: []int{3, 1, 2},
		},
		{
			name: "defer-later-capped",
			build: func() ([]*ChannelModelsCandidate, int, int, int) {
				return []*ChannelModelsCandidate{uncapped(2, "fixture"), capped(1), uncapped(3, "fixture"), uncapped(4, "other-model")}, 0, 5, 0
			},
			want: []int{2, 3, 1, 4},
		},
		{
			name: "defer-multiple-capped",
			build: func() ([]*ChannelModelsCandidate, int, int, int) {
				return []*ChannelModelsCandidate{capped(1), capped(5), uncapped(4, "other-model"), uncapped(2, "fixture"), uncapped(3, "fixture")}, 0, 5, 0
			},
			want: []int{2, 3, 1, 5, 4},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidates, prevCh, queryTraceID, coolID := tc.build()
			key := &ent.APIKey{ID: 3, ProjectID: 4}
			ctx := contexts.WithTrace(contexts.WithAPIKey(t.Context(), key), &ent.Trace{ID: 5, ProjectID: 4})
			raw := &httpclient.Request{Path: "/v1/messages", APIFormat: llm.APIFormatAnthropicMessage.String()}
			s := &PersistenceState{
				APIKey: key, AXOOriginalRaw: raw, OriginalModel: "any", CandidateSelector: &DefaultSelector{},
				RequestService:          biz.NewRequestService(nil, xcache.Config{Mode: xcache.ModeMemory}, nil, nil, nil, nil),
				RoutingPolicy:           EffectiveRoutingPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: biz.TraceStickyPreferPreviousChannel},
				ChannelModelsCandidates: candidates,
				capacity:                failoverCapacity{manager: NewChannelLimiterManager(), tracker: NewChannelRequestTracker()},
			}
			if prevCh != 0 {
				s.Request = &ent.Request{ID: 6, ProjectID: 4, APIKeyID: 3, TraceID: 5}
				s.RequestExec = &ent.RequestExecution{RequestID: 6, ChannelID: prevCh, ModelID: "fixture"}
				failoverAffinitySuccess(ctx, s)()
				s.Request, s.RequestExec = nil, nil
			}
			if coolID != 0 {
				s.capacity.tracker.SetCooldown(coolID, time.Now().Add(time.Minute))
			}
			ctx = contexts.WithTrace(ctx, &ent.Trace{ID: queryTraceID, ProjectID: 4})
			req := &llm.Request{Model: "any", Messages: ompMessageHistory(108)}
			req.Messages[1].ReasoningSignature = lo.ToPtr("opaque")
			s.ompAtTurnLimit = ompHistoryAtLimit(raw, req)
			s.capacity.mode = s.admissionSpillMode(ctx, req)
			s.capacity.choose = s.capacity.mode != capacitySpillNone
			require.False(t, s.capacity.choose)
			s.preferFullHistory(ctx, req)
			require.Equal(t, tc.want, lo.Map(s.ChannelModelsCandidates, func(c *ChannelModelsCandidate, _ int) int { return c.Channel.ID }))
		})
	}
}

func TestNativeTurnOMPDispatchPreservesJournal(t *testing.T) {
	f := newNativeIntegrationFixture(t, nativeIntegrationOptions{protocol: "messages", noSupport: true, initialStatus: 200, initialBody: nativeIntegrationAnswer})
	enableFixtureOMP(t, f)
	f.ch.OrderingWeight = 100
	settings := &objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: nativeIntegrationAlias, To: nativeIntegrationModel}}}
	row := f.db.Channel.Create().SetName("full history").SetType(channel.TypeOpenaiResponses).SetStatus(channel.StatusEnabled).
		SetBaseURL(f.ch.BaseURL).SetCredentials(objects.ChannelCredentials{APIKey: "fixture-full"}).SetSettings(settings).
		SetSupportedModels([]string{nativeIntegrationModel}).SetDefaultTestModel(nativeIntegrationModel).SetOrderingWeight(1).SaveX(f.fixture)
	full, err := f.o.ChannelService.GetChannel(f.fixture, row.ID)
	require.NoError(t, err)
	full.HTTPClient = f.ch.HTTPClient
	f.o.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{f.ch, full})
	f.key.Profiles.Profiles[0].ChannelIDs = append(f.key.Profiles.Profiles[0].ChannelIDs, row.ID)
	f.key.Edges.Project.Profiles.Profiles[0].ChannelIDs = append(f.key.Edges.Project.Profiles.Profiles[0].ChannelIDs, row.ID)
	f.o.failoverLoadBalancer = NewLoadBalancer(f.o.SystemService, f.o.ChannelService, NewWeightStrategy())
	require.NoError(t, f.o.SystemService.SetRetryPolicy(f.fixture, &biz.RetryPolicy{Enabled: true, MaxChannelRetries: 1, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, OMPErrorInterception: true}))
	req := f.request()
	req.Body = fmt.Appendf(nil, `{"model":%q,"max_tokens":128,"messages":[%s{"role":"user","content":"latest task"}]}`, nativeIntegrationAlias, strings.Repeat(nativeIntegrationPrefix+",", 100))
	_, err = f.o.Process(f.ctx, req)
	require.NoError(t, err)
	calls := f.snapshot()
	require.Len(t, calls, 1)
	require.Len(t, calls[0].input, 201)
	require.Equal(t, row.ID, f.db.RequestExecution.Query().OnlyX(f.fixture).ChannelID)
	require.Zero(t, f.keys.calls.Load(), "local guard must not dispatch or look up a credential on the capped route")
}

func TestNativeTurnOMPColdSignedHistoryFailover(t *testing.T) {
	f := newNativeIntegrationFixture(t, nativeIntegrationOptions{protocol: "messages", noSupport: true, initialStatus: 200, initialBody: nativeIntegrationAnswer})
	enableFixtureOMP(t, f)
	f.ch.OrderingWeight = 100

	var failingHits atomic.Int32
	failingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		failingHits.Add(1)
		http.Error(w, `{"error":{"type":"server_error","message":"temporary 503"}}`, http.StatusServiceUnavailable)
	}))
	t.Cleanup(failingSrv.Close)

	settings := &objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: nativeIntegrationAlias, To: nativeIntegrationModel}}}
	badRow := f.db.Channel.Create().SetName("uncapped 503").SetType(channel.TypeOpenaiResponses).SetStatus(channel.StatusEnabled).
		SetBaseURL(failingSrv.URL + "/v1").SetCredentials(objects.ChannelCredentials{APIKey: "fixture-bad"}).SetSettings(settings).
		SetSupportedModels([]string{nativeIntegrationModel}).SetDefaultTestModel(nativeIntegrationModel).SetOrderingWeight(90).SaveX(f.fixture)
	goodRow := f.db.Channel.Create().SetName("uncapped healthy").SetType(channel.TypeOpenaiResponses).SetStatus(channel.StatusEnabled).
		SetBaseURL(f.ch.BaseURL).SetCredentials(objects.ChannelCredentials{APIKey: "fixture-good"}).SetSettings(settings).
		SetSupportedModels([]string{nativeIntegrationModel}).SetDefaultTestModel(nativeIntegrationModel).SetOrderingWeight(88).SaveX(f.fixture)

	bad, err := f.o.ChannelService.GetChannel(f.fixture, badRow.ID)
	require.NoError(t, err)
	bad.HTTPClient = httpclient.NewHttpClientWithClient(failingSrv.Client())
	good, err := f.o.ChannelService.GetChannel(f.fixture, goodRow.ID)
	require.NoError(t, err)
	good.HTTPClient = f.ch.HTTPClient

	f.o.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{f.ch, bad, good})
	f.key.Profiles.Profiles[0].ChannelIDs = append(f.key.Profiles.Profiles[0].ChannelIDs, badRow.ID, goodRow.ID)
	f.key.Edges.Project.Profiles.Profiles[0].ChannelIDs = append(f.key.Edges.Project.Profiles.Profiles[0].ChannelIDs, badRow.ID, goodRow.ID)
	f.o.failoverLoadBalancer = NewLoadBalancer(f.o.SystemService, f.o.ChannelService, NewWeightStrategy())
	require.NoError(t, f.o.SystemService.SetRetryPolicy(f.fixture, &biz.RetryPolicy{
		Enabled: true, MaxSingleChannelRetries: 0, MaxChannelRetries: 2,
		LoadBalancerStrategy: biz.LoadBalancerStrategyFailover, TraceStickyMode: biz.TraceStickyPreferPreviousChannel,
		OMPErrorInterception: true,
	}))

	signedTurn := `{"role":"user","content":"history A"},{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"gAAAAABfixture"},{"type":"text","text":"history B"}]}`
	req := f.request()
	req.Body = fmt.Appendf(nil, `{"model":%q,"max_tokens":128,"messages":[%s{"role":"user","content":"latest task"}]}`, nativeIntegrationAlias, strings.Repeat(signedTurn+",", 108))
	_, err = f.o.Process(f.ctx, req)
	require.NoError(t, err)
	require.Equal(t, int32(1), failingHits.Load(), "higher-weight uncapped peer is tried first")
	calls := f.snapshot()
	require.Len(t, calls, 1, "fails over directly to healthy uncapped peer without hitting capped primary")
	require.Equal(t, goodRow.ID, f.db.Request.Query().OnlyX(f.fixture).ChannelID)
	require.Zero(t, f.keys.calls.Load(), "capped route must not be dispatched when uncapped peers succeed")
}

func TestNativeTurnOMPSignedHistorySpillsToCompatibleCapacity(t *testing.T) {
	f := newNativeIntegrationFixture(t, nativeIntegrationOptions{
		protocol: "messages", defaultOff: true, noSupport: true, initialStatus: http.StatusOK, initialBody: nativeIntegrationAnswer,
	})
	enableFixtureOMP(t, f)
	limit := &objects.ChannelRateLimit{MaxConcurrent: new(int64(1))}
	f.ch.OrderingWeight = 100
	f.ch.Settings.RateLimit = limit
	add := func(name, model string, weight int) *biz.Channel {
		settings := &objects.ChannelSettings{
			ModelMappings: []objects.ModelMapping{{From: nativeIntegrationAlias, To: model}},
			RateLimit:     limit,
		}
		row := f.db.Channel.Create().SetName(name).SetType(channel.TypeOpenaiResponses).SetStatus(channel.StatusEnabled).
			SetBaseURL(f.ch.BaseURL).SetCredentials(objects.ChannelCredentials{APIKey: "fixture-" + name}).SetSettings(settings).
			SetSupportedModels([]string{model}).SetDefaultTestModel(model).SetOrderingWeight(weight).SaveX(f.fixture)
		ch, err := f.o.ChannelService.GetChannel(f.fixture, row.ID)
		require.NoError(t, err)
		ch.HTTPClient = f.ch.HTTPClient
		f.key.Profiles.Profiles[0].ChannelIDs = append(f.key.Profiles.Profiles[0].ChannelIDs, row.ID)
		f.key.Edges.Project.Profiles.Profiles[0].ChannelIDs = append(f.key.Edges.Project.Profiles.Profiles[0].ChannelIDs, row.ID)
		return ch
	}
	wrongModel := add("other-model", "different-fixture-model", 90)
	spare := add("spare", nativeIntegrationModel, 1)
	f.o.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{f.ch, wrongModel, spare})
	f.o.failoverLoadBalancer = NewLoadBalancer(f.o.SystemService, f.o.ChannelService, NewWeightStrategy())
	require.NoError(t, f.o.SystemService.SetRetryPolicy(f.fixture, &biz.RetryPolicy{
		Enabled: false, LoadBalancerStrategy: biz.LoadBalancerStrategyFailover,
	}))
	lim := f.o.channelLimiterManager.GetOrCreate(f.ch)
	require.True(t, lim.tryAcquire())
	defer lim.Release()
	const history = `{"role":"user","content":"earlier task"},{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"gAAAAABfixture"},{"type":"text","text":"prior work"}]}`
	req := f.request()
	req.Body = fmt.Appendf(nil, `{"model":%q,"max_tokens":128,"messages":[%s,{"role":"user","content":"latest task"}]}`, nativeIntegrationAlias, history)
	result, err := f.o.Process(f.ctx, req)
	require.NoError(t, err)
	require.Contains(t, string(result.ChatCompletion.Body), "native final answer")
	calls := f.snapshot()
	require.Len(t, calls, 1, "pre-dispatch redirection does not spend a retry")
	require.Equal(t, nativeIntegrationModel, calls[0].model)
	require.Equal(t, "/v1/responses", calls[0].path)
	require.Equal(t, nativeIntegrationHash([]byte("Bearer fixture-spare")), calls[0].headers["Authorization"])
	require.Contains(t, calls[0].input, nativeIntegrationJSONHash([]byte(`{"type":"reasoning","encrypted_content":"gAAAAABfixture","summary":[{"type":"summary_text","text":"plan"}]}`)))
	require.Equal(t, spare.ID, f.db.RequestExecution.Query().OnlyX(f.fixture).ChannelID)
}

func TestNativeTurnOMPBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, protocol             string
		answers                    int
		off, probe, ordinary, want bool
	}{
		{"reply_100_allowed", "messages", 99, false, false, false, false},
		{"reply_101_blocked", "messages", 100, false, false, false, true},
		{"long_history", "messages", 186, false, false, false, true},
		{"chat", "chat", 100, false, false, false, true},
		{"responses", "", 100, false, false, false, true},
		{"off", "messages", 105, true, false, false, false},
		{"probe", "messages", 100, false, true, false, false},
		{"ordinary", "messages", 100, false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeIntegrationFixture(t, nativeIntegrationOptions{protocol: tc.protocol, defaultOff: tc.off, probe: tc.probe, noSupport: true, initialStatus: 200, initialBody: nativeIntegrationAnswer})
			if !tc.ordinary {
				enableFixtureOMP(t, f)
			}
			req := f.request()
			field := "messages"
			if tc.protocol == "" {
				field = "input"
			}
			req.Body = fmt.Appendf(nil, `{"model":%q,"max_tokens":128,"%s":[%s{"role":"user","content":"latest task"}]}`, nativeIntegrationAlias, field, strings.Repeat(nativeIntegrationPrefix+",", tc.answers))
			_, err := f.o.Process(f.ctx, req)
			if !tc.want {
				require.NoError(t, err)
				require.Len(t, f.snapshot(), 1)
				return
			}
			failure, ok := errors.AsType[*llm.ResponseError](err)
			require.True(t, ok, "%v", err)
			require.Equal(t, "context_length_exceeded", failure.Detail.Code)
			require.Empty(t, f.snapshot())
			require.Zero(t, f.db.RequestExecution.Query().CountX(f.fixture))
			require.Zero(t, f.db.UsageLog.Query().CountX(f.fixture))
			require.Equal(t, entrequest.StatusFailed, f.db.Request.Query().OnlyX(f.fixture).Status)
		})
	}
}

func TestNativeTurnOMPMessageGroups(t *testing.T) {
	const split = `{"role":"user","content":"read"},{"role":"assistant","content":"checking"},`
	const claude = `{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"read","input":{}},{"type":"tool_use","id":"b","name":"read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"b","content":"B"},{"type":"tool_result","tool_use_id":"a","content":"A"}]}`
	const chat = `{"role":"assistant","tool_calls":[{"type":"function","id":"a","function":{"name":"read","arguments":"{}"}},{"type":"function","id":"b","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"b","content":"B"},{"role":"tool","tool_call_id":"a","content":"A"}`
	const empty = `{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"text","text":""},{"type":"text","text":" "}]},{"role":"user","content":"continue"}`
	for _, path := range []string{"/v1/messages", "/anthropic/v1/messages", "/v1/chat/completions"} {
		t.Run(path, func(t *testing.T) {
			parse, batch := anthropic.NewInboundTransformer().TransformRequest, claude
			if path == "/v1/chat/completions" {
				parse, batch = openai.NewInboundTransformer().TransformRequest, chat
			}
			for _, tc := range []struct {
				history int
				tail    string
				want    bool
			}{
				{98, split + batch, false},
				{99, split + batch, true},
				{99, empty, false},
				{99, `{"role":"user","content":"write"},{"role":"assistant","content":"prefill"}`, false},
			} {
				raw := &httpclient.Request{Path: path, Headers: http.Header{"Content-Type": {"application/json"}},
					Body: fmt.Appendf(nil, `{"model":%q,"max_tokens":128,"messages":[%s%s]}`, nativeIntegrationAlias, strings.Repeat(nativeIntegrationPrefix+",", tc.history), tc.tail)}
				req, err := parse(t.Context(), raw)
				require.NoError(t, err)
				require.Equal(t, tc.want, ompHistoryAtLimit(raw, req), "%d replies then %s", tc.history, tc.tail)
			}
		})
	}
}

func TestNativeTurnOMPResponseCompactionBoundary(t *testing.T) {
	const marker = `{"type":"compaction","id":"cmp_x","encrypted_content":"opaque"},`
	const empty = `{"role":"assistant","content":[{"type":"output_text","text":" "}]},{"role":"user","content":"again"},`
	const batch = `{"type":"function_call","call_id":"a","name":"read","arguments":"{}"},{"type":"custom_tool_call","call_id":"b","name":"patch","input":"edit"},{"type":"custom_tool_call_output","call_id":"b","output":"done"},{"type":"function_call_output","call_id":"a","output":"done"}`
	for _, prefix := range []string{"", strings.Repeat(nativeIntegrationPrefix+",", 100) + marker} {
		for _, n := range []int{98, 99} {
			body := `{"model":"fixture","input":[` + prefix + strings.Repeat(nativeIntegrationPrefix+",", n) + empty + batch + `]}`
			raw := &httpclient.Request{Path: "/v1/responses", Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)}
			req, err := responses.NewInboundTransformer().TransformRequest(t.Context(), raw)
			require.NoError(t, err)
			require.Equal(t, n == 99, ompHistoryAtLimit(raw, req), "only complete replies after compaction count; parallel calls close once")
		}
	}
}

func TestNativeTurnOMPResponseGroups(t *testing.T) {
	group := `{"type":"reasoning"},{"role":"assistant","content":"checking"},{"type":"function_call"},{"type":"function_call"},{"type":"function_call_output"},{"type":"function_call_output"}`
	for _, n := range []int{99, 100} {
		body := `{"input":[` + strings.Repeat(group+",", n) + `{"role":"user","content":"go"}]}`
		require.Equal(t, n == 100, ompResponsesAtLimit([]byte(body)))
		for _, prefix := range []string{`{"type":"compaction"}`, `{"type":"item_reference"}`, `{"type":"message","role":"assistant","status":"incomplete"}`} {
			require.False(t, ompResponsesAtLimit([]byte(strings.Replace(body, `[`, `[`+prefix+`,`, 1))))
		}
		require.False(t, ompResponsesAtLimit([]byte(`{"previous_response_id":"remote",`+body[1:])))
	}
}

func TestNativeTurnOMPPinnedBilingualCap(t *testing.T) {
	f := newNativeIntegrationFixture(t, nativeIntegrationOptions{initialBody: ompTurnCapFixture})
	enableFixtureOMP(t, f)
	_, err := f.o.Process(f.ctx, f.request())
	failure, ok := errors.AsType[*llm.ResponseError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, "context_length_exceeded", failure.Detail.Code)
	require.Len(t, f.snapshot(), 1, "local recovery must not issue a paid Compact")
	require.Contains(t, f.db.RequestExecution.Query().OnlyX(f.fixture).ErrorMessage, "105 model turns")
}

func TestNativeTurnOMPSSEBilingualCap(t *testing.T) {
	for _, noSupport := range []bool{true, false} {
		t.Run(fmt.Sprintf("no_compact_endpoint=%t", noSupport), func(t *testing.T) {
			f := newNativeIntegrationFixture(t, nativeIntegrationOptions{stream: true, sseCap: true, noSupport: noSupport, initialBody: ompTurnCapFixture})
			enableFixtureOMP(t, f)
			client, err := f.run()
			failure, ok := errors.AsType[*llm.ResponseError](err)
			require.True(t, ok, "%v", err)
			require.Equal(t, "context_length_exceeded", failure.Detail.Code)
			require.Empty(t, client)
			require.Len(t, f.snapshot(), 1, "don't replay or pay for a compact on a client-only refusal")
			require.Equal(t, requestexecution.StatusFailed, f.db.RequestExecution.Query().OnlyX(f.fixture).Status)
		})
	}
}

func TestNativeTurnOMPSSERequiresCurrentPreOutputFailure(t *testing.T) {
	ev := &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"error",` + ompTurnCapFixture[1:])}
	failure := responses.DetectStreamError(ev)
	require.NotNil(t, failure)
	exec := &ent.RequestExecution{ID: 1}
	stream := &OutboundPersistentStream{ctx: t.Context(), requestExec: exec, terminalError: failure, responseChunks: []*httpclient.StreamEvent{ev}}
	out := &PersistentOutboundTransformer{state: &PersistenceState{RequestExec: exec}, emptyResponseStream: stream}
	raw := &httpclient.Error{StatusCode: http.StatusOK, Body: ev.Data}
	require.Equal(t, nativeStopOnly, out.ompStreamTurnDecision(raw))
	out.state.RequestExec = &ent.RequestExecution{ID: 2}
	require.Equal(t, nativeNoSignal, out.ompStreamTurnDecision(raw))
	out.state.RequestExec = exec
	stream.responseChunks = []*httpclient.StreamEvent{{Type: "response.function_call_arguments.delta", Data: []byte(`{"delta":"{}"}`)}, ev}
	require.Equal(t, nativeNoSignal, out.ompStreamTurnDecision(raw))
}

func TestNativeTurnOMPStopsBeforeIndependentBackup(t *testing.T) {
	for _, turns := range []string{"100", "105"} {
		t.Run(turns, func(t *testing.T) {
			primary := duduFailoverCandidate(t, 1, "https://primary.invalid", channel.TypeOpenaiResponses, "recovery-scope:a")
			primary.Channel.Settings = &objects.ChannelSettings{AxoEgress: &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{NativeTurnRecovery: true}}}
			backup := duduFailoverCandidate(t, 2, "https://backup.invalid", channel.TypeOpenai, "recovery-scope:b")
			state, inbound, outbound, executor := newDuduFailoverFixture(t, primary, backup)
			state.preOutput = &preOutputRoutes{}
			state.APIKey = &ent.APIKey{ID: 1}
			state.AXOOriginalRaw = &httpclient.Request{Path: "/v1/chat/completions"}
			executor.do = func(_ context.Context, r *httpclient.Request, id int) (*httpclient.Response, error) {
				if id == 2 {
					return duduFailoverResponse(r, buildMockOpenAIResponse("fixture", "fixture", "unwanted backup answer", 1, 1)), nil
				}
				state.RequestExec = &ent.RequestExecution{ChannelID: id, Format: llm.APIFormatOpenAIResponse.String()}
				return nil, &httpclient.Error{StatusCode: 400, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(strings.ReplaceAll(ompTurnCapFixture, "105", turns))}
			}
			pipe := pipeline.NewFactory(executor).Pipeline(inbound, outbound, pipeline.WithErrorInterception(), pipeline.WithRetry(10, 2, 0), pipeline.WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
				t.Fatal("turn limit entered hold recovery")
				return false, nil
			}))
			_, err := pipe.Process(t.Context(), buildTestRequest("fixture", "continue", false))
			require.ErrorAs(t, err, &ompTurnLimit{})
			require.Equal(t, []int{1}, executor.calls)
		})
	}
}

func TestNativeTurnOMPClientRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, body string
		off, probe, stream   bool
		want                 bool
	}{
		{"messages_105", "messages", ompTurnCapFixture, false, false, true, true},
		{"chat_100", "chat", strings.ReplaceAll(ompTurnCapFixture, "105", "100"), false, false, false, true},
		{"responses", "", ompTurnCapFixture, false, false, false, true},
		{"switch_off", "messages", ompTurnCapFixture, true, false, true, false},
		{"probe", "messages", ompTurnCapFixture, false, true, false, false},
		{"different_counts", "messages", strings.Replace(ompTurnCapFixture, "105", "104", 1), false, false, false, false},
		{"quota", "messages", strings.Replace(ompTurnCapFixture, `"api_error"`, `"api_error","code":"insufficient_quota"`, 1), false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeIntegrationFixture(t, nativeIntegrationOptions{protocol: tc.protocol, noSupport: true, defaultOff: tc.off, probe: tc.probe, initialBody: tc.body}.persistentDenial())
			enableFixtureOMP(t, f)
			request := f.request()
			if tc.stream {
				request.Body = []byte(strings.TrimSuffix(string(request.Body), "}") + `,"stream":true}`)
			}
			_, err := f.o.Process(f.ctx, request)
			require.Error(t, err)
			attempts := 1
			if !tc.want && !tc.probe {
				attempts = 5 // ordinary pre-output failure: original plus four retries
			}
			f.assertGenerationFailures(attempts)
			failure, ok := errors.AsType[*llm.ResponseError](err)
			require.Equal(t, tc.want, ok && failure.Detail.Code == "context_length_exceeded")
			if tc.want {
				require.NotErrorIs(t, err, ErrClientTransportOnly)
				require.NotContains(t, err.Error(), "Codex")
				require.Contains(t, f.db.RequestExecution.Query().OnlyX(f.fixture).ErrorMessage, "model turns")
			}
		})
	}
}

func TestNativeTurnIntegration_HTTPAndSSE(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options nativeIntegrationOptions
	}{
		{"native_http", nativeIntegrationOptions{}},
		{"native_http_compact_usage", nativeIntegrationOptions{compactUsage: true}},
		{"native_http_exact_budget", nativeIntegrationOptions{budget: lo.ToPtr(2)}},
		{"native_sse_http_cap", nativeIntegrationOptions{stream: true}},
		{"native_sse_event_cap", nativeIntegrationOptions{stream: true, sseCap: true, compactUsage: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeIntegrationFixture(t, tc.options)
			client, err := f.run()
			require.NoError(t, err)
			require.Contains(t, string(client), "native final answer")
			for _, forbidden := range []string{"session_turn_limit_exceeded", "resp_failed_fixture", "response.failed", "cmp_response_fixture", "opaque+", "history B"} {
				require.NotContains(t, string(client), forbidden)
			}
			if tc.options.stream {
				require.Contains(t, string(client), "event: response.output_text.delta")
				require.Contains(t, string(client), "event: response.completed")
			} else {
				require.JSONEq(t, nativeIntegrationAnswer, string(client))
			}
			calls := f.snapshot()
			require.Len(t, calls, 3)
			require.Equal(t, int32(1), f.keys.calls.Load(), "credential selection occurs once, not once per phase")
			for i, call := range calls {
				require.Equal(t, http.MethodPost, call.method)
				require.Equal(t, nativeIntegrationModel, call.model)
				require.Equal(t, nativeIntegrationHash([]byte("Bearer fixture-upstream-a")), call.headers["Authorization"])
				require.NotEqual(t, nativeIntegrationHash([]byte("Bearer "+nativeIntegrationClientKey)), call.headers["Authorization"])
				require.Equal(t, nativeIntegrationHash([]byte("fixture-provider-project")), call.headers["OpenAI-Project"])
				require.Equal(t, nativeIntegrationHash([]byte("fixture-provider-org")), call.headers["OpenAI-Organization"])
				require.Equal(t, calls[0].headers, call.headers, "header identity at phase %d", i)
			}
			require.Equal(t, []string{"/v1/responses", "/v1/responses/compact", "/v1/responses"}, []string{calls[0].path, calls[1].path, calls[2].path})
			original := strings.Replace(string(nativeIntegrationBody(tc.options.stream)), nativeIntegrationAlias, nativeIntegrationModel, 1)
			original = strings.Replace(original, `,"status":"completed"`, "", 1)
			require.Equal(t, nativeIntegrationJSONHash([]byte(original)), calls[0].body, "session preparation may remove completed status, never roles, instructions, call IDs or results")
			require.Equal(t, calls[0].input[:2], calls[1].input)
			require.Equal(t, map[string]string{"model": calls[0].fields["model"], "instructions": calls[0].fields["instructions"], "input": nativeIntegrationJSONHash([]byte("[" + nativeIntegrationPrefix + "]"))}, calls[1].fields)
			for name, value := range calls[0].fields {
				if name != "input" {
					require.Equal(t, value, calls[2].fields[name], name)
				}
			}
			require.Len(t, calls[2].fields, len(calls[0].fields))
			require.Equal(t, nativeIntegrationJSONHash([]byte(strings.TrimSuffix(nativeIntegrationCompactOutput, "]")+","+nativeIntegrationSuffix+"]")), calls[2].fields["input"], "opaque compaction plus the existing paired result, not a fresh tool execution")
			executions := f.db.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(f.fixture)
			require.Len(t, executions, 3)
			for i, execution := range executions {
				require.Equal(t, f.ch.ID, execution.ChannelID)
				require.Equal(t, nativeIntegrationModel, execution.ModelID)
				require.True(t, strings.HasSuffix(execution.RequestURL, calls[i].path))
				require.Equal(t, executions[0].RequestID, execution.RequestID)
				require.Equal(t, calls[i].body, nativeIntegrationJSONHash(execution.RequestBody))
				want := requestexecution.StatusCompleted
				if i == 0 {
					want = requestexecution.StatusFailed
				}
				require.Equal(t, want, execution.Status)
				f.mu.Lock()
				callbacks := append([]requestexecution.Status(nil), f.terminal[execution.ID]...)
				f.mu.Unlock()
				require.Equal(t, []requestexecution.Status{want}, callbacks, "exactly one terminal persistence callback for phase %d", i)
			}
			require.Contains(t, executions[0].ErrorMessage, "session_turn_limit_exceeded")
			require.Equal(t, llm.APIFormatOpenAIResponseCompact.String(), executions[1].Format)
			require.Equal(t, "cmp_response_fixture", executions[1].ExternalID)
			require.Equal(t, "resp_final_fixture", executions[2].ExternalID)
			req := f.db.Request.Query().OnlyX(f.fixture)
			require.Equal(t, entrequest.StatusCompleted, req.Status)
			require.Equal(t, f.key.ID, req.APIKeyID)
			charges := []nativeIntegrationCharge{nativeIntegrationFinalCharge}
			if tc.options.compactUsage {
				charges = append(charges, nativeIntegrationCompactCharge)
			}
			f.assertAccounting(charges...)
		})
	}
}

func (f *nativeIntegrationFixture) assertGenerationFailures(attempts int) {
	f.t.Helper()
	calls := f.snapshot()
	require.Len(f.t, calls, attempts)
	for _, call := range calls {
		require.NotContains(f.t, call.path, "/compact")
		require.Equal(f.t, calls[0].path, call.path)
		require.Equal(f.t, calls[0].input, call.input)
	}
	executions := f.db.RequestExecution.Query().AllX(f.fixture)
	require.Len(f.t, executions, attempts)
	for _, execution := range executions {
		require.Equal(f.t, requestexecution.StatusFailed, execution.Status)
	}
	f.assertAccounting()
}

func TestNativeTurnIntegration_IneligibleDoesNotCompact(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options nativeIntegrationOptions
	}{
		{"default_off", nativeIntegrationOptions{defaultOff: true}},
		{"no_budget", nativeIntegrationOptions{budget: lo.ToPtr(0)}},
		{"one_slot_is_not_two", nativeIntegrationOptions{budget: lo.ToPtr(1)}},
		{"retry_disabled", nativeIntegrationOptions{noRetry: true}},
		{"no_explicit_support", nativeIntegrationOptions{noSupport: true}},
		{"chat", nativeIntegrationOptions{protocol: "chat"}},
		{"chat_outbound", nativeIntegrationOptions{chatOutbound: true}},
		{"messages", nativeIntegrationOptions{protocol: "messages"}},
		{"gemini", nativeIntegrationOptions{protocol: "gemini"}},
		{"websocket", nativeIntegrationOptions{websocket: true}},
		{"background", nativeIntegrationOptions{background: true}},
		{"probe", nativeIntegrationOptions{probe: true}},
		{"auth", nativeIntegrationOptions{initialStatus: 401, initialBody: `{"error":{"type":"authentication_error","code":"invalid_api_key","message":"This conversation has reached 100 model turns. Run /compact to continue."}}`}},
		{"policy", nativeIntegrationOptions{initialStatus: 403, initialBody: `{"error":{"type":"invalid_request_error","code":"moderation_blocked","message":"This conversation has reached 100 model turns. Run /compact to continue."}}`}},
		{"balance", nativeIntegrationOptions{initialStatus: 400, initialBody: `{"error":{"type":"invalid_request_error","code":"insufficient_balance","message":"This conversation has reached 50 model turns. Run /compact to continue."}}`}},
		{"context_length", nativeIntegrationOptions{initialStatus: 409, initialBody: `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"This conversation has reached 50 model turns. Run /compact to continue."}}`}},
		{"cli_only_bilingual", nativeIntegrationOptions{initialStatus: 400, initialBody: `{"error":{"type":"api_error","message":"当前会话模型已回复 105 轮，达到上限。Claude Code 请输入 /compact 压缩上下文后继续，或输入 /clear 新开会话；其他客户端请新建对话。This conversation has reached 105 model turns. Run /compact to continue."}}`}},
		{"rate_limit", nativeIntegrationOptions{initialStatus: 429, initialBody: `{"error":{"type":"rate_limit_error","code":"rate_limit_error","message":"This conversation has reached 50 model turns. Run /compact to continue."}}`}},
		{"new_conversation_only", nativeIntegrationOptions{initialBody: `{"error":{"type":"invalid_request_error","code":"session_turn_limit_exceeded","message":"This conversation has reached 50 model turns. Please start a new session."}}`}},
		{"typed_new_session_only", nativeIntegrationOptions{initialStatus: 409, initialBody: `{"error":{"type":"conversation_turn_limit_exceeded","message":"Please start a new session."}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeIntegrationFixture(t, tc.options.persistentDenial())
			client, err := f.run()
			require.Error(t, err)
			require.NotContains(t, string(client), "native final answer")
			// Only a recognized refusal on a pinned route owns the retry
			// budget. Unsupported transports and unrelated errors retain it.
			attempts := 1
			switch tc.name {
			case "default_off", "no_explicit_support", "chat", "chat_outbound", "messages", "gemini", "websocket", "background",
				"auth", "policy", "balance", "context_length", "rate_limit":
				attempts = 5
			}
			f.assertGenerationFailures(attempts)
		})
	}
}

func TestNativeTurnContinuationContradictionAfterText(t *testing.T) {
	f := newNativeIntegrationFixture(t, nativeIntegrationOptions{stream: true, sseCap: true, compactUsage: true,
		finalBody: `{"id":"resp_final_fixture","object":"response","status":"incomplete","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"native final answer"}]}]}`})
	client, err := f.run()
	require.Error(t, err)
	require.Contains(t, string(client), "native final answer", "already delivered text is not retracted")
	require.NotContains(t, string(client), "event: response.completed")
	calls := f.snapshot()
	require.Len(t, calls, 3, "do not replay the output or start a fourth dispatch")
	require.Equal(t, "/v1/responses/compact", calls[1].path)
	execs := f.db.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(f.fixture)
	require.Len(t, execs, 3)
	require.Equal(t, requestexecution.StatusCompleted, execs[1].Status)
	require.Equal(t, requestexecution.StatusFailed, execs[2].Status)
	require.Equal(t, entrequest.StatusFailed, f.db.Request.Query().OnlyX(f.fixture).Status)
	f.assertAccounting(nativeIntegrationCompactCharge)
}

func TestNativeTurnIntegration_RecoveryFailureNeverRestarts(t *testing.T) {
	for _, tc := range []struct {
		name        string
		options     nativeIntegrationOptions
		calls       int
		compactBill bool
	}{
		{"compact_unsupported", nativeIntegrationOptions{compactStatus: 404, compactBody: `{"error":{"code":"unsupported","message":"no compact endpoint"}}`}, 2, false},
		{"compact_500", nativeIntegrationOptions{compactStatus: 500, compactBody: `{"error":{"code":"server_error","message":"compact failed"}}`}, 2, false},
		{"compact_invalid", nativeIntegrationOptions{compactBody: `{"object":"response.compaction","id":"cmp_invalid","output":[{"type":"compaction","id":"cmp_item","encrypted_content":"opaque"}]}`}, 2, false},
		{"compact_partial_usage", nativeIntegrationOptions{compactBody: `{"object":"response.compaction","id":"cmp_invalid","output":[],"usage":{"input_tokens":7,"output_tokens":1}}`}, 2, false},
		{"compact_invalid_usage", nativeIntegrationOptions{compactBody: `{"object":"response.compaction","id":"cmp_invalid","output":[],"usage":{"input_tokens":"7","output_tokens":1,"total_tokens":8}}`}, 2, false},
		{"compact_invalid_but_billable", nativeIntegrationOptions{compactBody: `{"object":"response.compaction","id":"cmp_invalid","output":[],"usage":{"input_tokens":7,"output_tokens":1,"total_tokens":8}}`}, 2, true},
		{"generation_turn_cap", nativeIntegrationOptions{finalStatus: 400, finalBody: nativeIntegrationCap}, 3, false},
		{"not_a_generation", nativeIntegrationOptions{finalBody: `{"object":"response.compaction","id":"cmp_stray","output":[{"type":"compaction","id":"c","encrypted_content":"not an answer"}]}`}, 3, false},
		{"in_progress_is_not_final", nativeIntegrationOptions{finalBody: `{"id":"r","object":"response","status":"in_progress","model":"native-fixture-model","output":[]}`}, 3, false},
		{"generation_500", nativeIntegrationOptions{compactUsage: true, finalStatus: 500, finalBody: `{"error":{"code":"server_error","message":"generation failed"}}`}, 3, true},
		{"sse_generation_500", nativeIntegrationOptions{stream: true, sseCap: true, compactUsage: true, finalStatus: 500, finalBody: `{"error":{"code":"server_error","message":"generation failed"}}`}, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeIntegrationFixture(t, tc.options)
			client, err := f.run()
			require.Error(t, err)
			require.NotContains(t, string(client), "native final answer")
			require.NotContains(t, string(client), "response.completed")
			calls := f.snapshot()
			require.Len(t, calls, tc.calls, "ordinary retry budget must not restart a consumed native cycle")
			require.Equal(t, "/v1/responses/compact", calls[1].path)
			executions := f.db.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(f.fixture)
			require.Len(t, executions, tc.calls)
			require.Equal(t, requestexecution.StatusFailed, executions[0].Status)
			if tc.calls == 2 {
				require.Equal(t, requestexecution.StatusFailed, executions[1].Status)
			}
			if tc.calls == 3 {
				require.Equal(t, requestexecution.StatusCompleted, executions[1].Status)
				require.Equal(t, requestexecution.StatusFailed, executions[2].Status)
				if tc.name == "not_a_generation" || tc.name == "in_progress_is_not_final" {
					require.Equal(t, http.StatusBadGateway, ExtractStatusCodeFromError(err))
				}
			}
			for _, execution := range executions {
				f.mu.Lock()
				callbacks := append([]requestexecution.Status(nil), f.terminal[execution.ID]...)
				f.mu.Unlock()
				require.Equal(t, []requestexecution.Status{execution.Status}, callbacks, "failed recovery must not finalize a phase twice")
			}
			require.Equal(t, entrequest.StatusFailed, f.db.Request.Query().OnlyX(f.fixture).Status)
			var charges []nativeIntegrationCharge
			if tc.compactBill {
				charges = append(charges, nativeIntegrationCompactCharge)
			}
			f.assertAccounting(charges...)
		})
	}
}

func TestNativeTurnIntegration_EmittedOrUnknownToolStreamNeverReplays(t *testing.T) {
	for _, tc := range []struct{ name, event, visible string }{
		{"text", "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_partial\",\"output_index\":0,\"content_index\":0,\"delta\":\"already emitted\"}\n\n", "already emitted"},
		{"unknown_tool", "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"future_external_tool_call\",\"id\":\"tool_unknown\",\"status\":\"in_progress\"}}\n\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeIntegrationFixture(t, nativeIntegrationOptions{stream: true, sseCap: true, beforeCap: tc.event})
			client, err := f.run()
			require.Error(t, err)
			if tc.visible != "" {
				require.Contains(t, string(client), tc.visible)
			}
			require.NotContains(t, string(client), "native final answer")
			require.NotContains(t, string(client), "response.completed")
			require.Len(t, f.snapshot(), 1)
			require.Equal(t, 1, f.db.RequestExecution.Query().CountX(f.fixture))
			f.assertAccounting()
		})
	}
}

func TestNativeTurnIntegration_RevocationBetweenPhases(t *testing.T) {
	for _, change := range []string{"key", "key_profile", "project", "project_profile", "user", "channel", "credential"} {
		for _, phase := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s_after_%d", change, phase), func(t *testing.T) {
				f := newNativeIntegrationFixture(t, nativeIntegrationOptions{change: change, changeAt: phase, compactUsage: true})
				client, err := f.run()
				require.Error(t, err)
				require.NotContains(t, string(client), "native final answer")
				require.Len(t, f.snapshot(), phase, "stale authenticated key/channel snapshot must not authorize another phase")
				var charges []nativeIntegrationCharge
				if phase == 2 {
					charges = append(charges, nativeIntegrationCompactCharge)
				}
				f.assertAccounting(charges...)
			})
		}
	}
}

func TestNativeTurnIntegration_CancellationStopsDispatch(t *testing.T) {
	for _, phase := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("phase_%d", phase), func(t *testing.T) {
			f := newNativeIntegrationFixture(t, nativeIntegrationOptions{cancelAt: phase, compactUsage: true})
			client, err := f.run()
			require.Error(t, err)
			require.ErrorIs(t, f.ctx.Err(), context.Canceled)
			require.Empty(t, client)
			require.Len(t, f.snapshot(), phase)
			if phase == 3 {
				f.assertAccounting(nativeIntegrationCompactCharge)
			} else {
				f.assertAccounting()
			}
		})
	}
}

func TestNativeTurnIntegration_CompactExhaustsTokenQuota(t *testing.T) {
	f := newNativeIntegrationFixture(t, nativeIntegrationOptions{compactUsage: true, quotaTokens: lo.ToPtr(int64(8))})
	client, err := f.run()
	require.Error(t, err)
	require.NotContains(t, string(client), "native final answer")
	require.Len(t, f.snapshot(), 2, "a successful compact may exhaust tokens; do not dispatch the continuation")
	executions := f.db.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(f.fixture)
	require.Len(t, executions, 2)
	require.Equal(t, requestexecution.StatusFailed, executions[0].Status)
	require.Equal(t, requestexecution.StatusCompleted, executions[1].Status)
	f.assertAccounting(nativeIntegrationCompactCharge)
}

func TestNativeTurnIntegration_OrdinarySuccessCanQuoteTurnCap(t *testing.T) {
	text := "This conversation has reached 50 model turns. Run /compact to continue with a summarized context, or /new to start a new session."
	body := strings.Replace(nativeIntegrationAnswer, "native final answer", text, 1)
	f := newNativeIntegrationFixture(t, nativeIntegrationOptions{initialStatus: http.StatusOK, initialBody: body})
	client, err := f.run()
	require.NoError(t, err)
	require.JSONEq(t, body, string(client))
	require.Len(t, f.snapshot(), 1, "assistant prose is not a structured provider error")
	execution := f.db.RequestExecution.Query().OnlyX(f.fixture)
	require.Equal(t, requestexecution.StatusCompleted, execution.Status)
	require.Empty(t, execution.ErrorMessage)
	f.assertAccounting(nativeIntegrationCharge{exec: 0, prompt: 2, completion: 3})
}

func TestNativeTurnIntegration_ManagedEntitlement(t *testing.T) {
	for _, phase := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("revoke_after_%d", phase), func(t *testing.T) {
			f := newNativeIntegrationFixture(t, nativeIntegrationOptions{managed: true, compactUsage: true, change: "managed_grant", changeAt: phase})
			scope, err := biz.LoadManagedRoutingScope(f.ctx, f.db, f.key)
			require.NoError(t, err)
			require.Equal(t, []int{f.ch.ID}, scope.ChannelIDs)
			require.Equal(t, []int{f.ch.ID}, scope.LiveChannelIDs)
			client, err := f.run()
			wantCalls := phase
			if phase == 0 {
				require.NoError(t, err)
				require.JSONEq(t, nativeIntegrationAnswer, string(client))
				wantCalls = 3
			} else {
				require.ErrorIs(t, err, biz.ErrManagedRouteDenied)
				require.Empty(t, client)
			}
			calls := f.snapshot()
			require.Len(t, calls, wantCalls)
			require.Equal(t, int32(1), f.keys.calls.Load())
			for _, call := range calls {
				require.Equal(t, nativeIntegrationModel, call.model)
				require.Equal(t, nativeIntegrationHash([]byte("Bearer fixture-upstream-a")), call.headers["Authorization"])
				require.Equal(t, nativeIntegrationHash([]byte("fixture-provider-project")), call.headers["OpenAI-Project"])
				require.Equal(t, nativeIntegrationHash([]byte("fixture-provider-org")), call.headers["OpenAI-Organization"])
			}
			if phase == 0 {
				require.Equal(t, []string{"/v1/responses", "/v1/responses/compact", "/v1/responses"}, []string{calls[0].path, calls[1].path, calls[2].path})
				require.Equal(t, nativeIntegrationJSONHash([]byte(strings.TrimSuffix(nativeIntegrationCompactOutput, "]")+","+nativeIntegrationSuffix+"]")), calls[2].fields["input"])
				for name, value := range calls[0].fields {
					if name != "input" {
						require.Equal(t, value, calls[2].fields[name], name)
					}
				}
			}
			for _, execution := range f.db.RequestExecution.Query().AllX(f.fixture) {
				require.Equal(t, f.ch.ID, execution.ChannelID)
				require.Equal(t, f.key.ProjectID, execution.ProjectID)
			}
			for _, forbidden := range []string{f.callerWire, f.key.Key, *f.key.ManagedRecipientID} {
				require.NotContains(t, string(client), forbidden)
			}
			var charges []nativeIntegrationCharge
			if phase != 1 {
				charges = append(charges, nativeIntegrationCompactCharge)
			}
			if phase == 0 {
				charges = append(charges, nativeIntegrationFinalCharge)
			}
			f.assertAccounting(charges...)
		})
	}
}

func TestNativeTurnIntegration_GenerationsWithoutCompleteUsage(t *testing.T) {
	for _, tc := range []struct {
		name                                               string
		stream                                             bool
		initialUsage, finalUsage, initialState, finalState string
	}{
		{"http_absent", false, "", "", "absent", "absent"},
		{"http_final_partial", false, "", `{"input_tokens":2}`, "absent", "partial"},
		{"http_partial", false, `{"input_tokens":11}`, `{"input_tokens":2}`, "partial", "partial"},
		{"sse_absent", true, "", "", "absent", "absent"},
		{"sse_partial", true, `{"input_tokens":11}`, `{"input_tokens":2}`, "partial", "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Replace(nativeIntegrationAnswer, `,"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}`, "", 1)
			if tc.finalUsage != "" {
				body = strings.TrimSuffix(body, "}") + `,"usage":` + tc.finalUsage + "}"
			}
			f := newNativeIntegrationFixture(t, nativeIntegrationOptions{stream: tc.stream, sseCap: tc.stream, initialUsage: tc.initialUsage, finalBody: body})
			client, err := f.run()
			require.NoError(t, err)
			require.Contains(t, string(client), "native final answer")
			require.NotContains(t, string(client), "session_turn_limit_exceeded")
			require.Len(t, f.snapshot(), 3)
			executions := f.db.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(f.fixture)
			require.Len(t, executions, 3)
			require.Equal(t, requestexecution.StatusFailed, executions[0].Status)
			require.Equal(t, requestexecution.StatusCompleted, executions[2].Status)
			for _, index := range []int{0, 2} {
				_, audit, found := strings.Cut(executions[index].ErrorMessage, nativeTurnUsageMarker)
				require.True(t, found, "generation %d must keep its real usage evidence", index)
				var receipt nativeIntegrationReceiptView
				require.NoError(t, json.Unmarshal([]byte(audit), &receipt))
				state := tc.initialState
				if index == 2 {
					state = tc.finalState
				}
				require.Equal(t, state, receipt.State)
				require.Zero(t, receipt.UsageLogID)
				if state == "partial" {
					count := int64(11)
					if index == 2 {
						count = 2
					}
					path := "usage.input_tokens"
					if tc.stream {
						path = "response." + path
					}
					require.Equal(t, map[string]int64{path: count}, receipt.Counters)
				} else {
					require.Empty(t, receipt.Counters)
				}
			}
			f.assertAccounting()
		})
	}
}

func TestNativeTurnIntegration_InitialCapUsageChargedOnce(t *testing.T) {
	final := strings.Replace(nativeIntegrationAnswer, `,"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}`, "", 1)
	f := newNativeIntegrationFixture(t, nativeIntegrationOptions{initialUsage: `{"input_tokens":11,"output_tokens":4,"total_tokens":15}`, finalBody: final})
	client, err := f.run()
	require.NoError(t, err)
	require.JSONEq(t, final, string(client))
	require.Len(t, f.snapshot(), 3, "a real initial usage receipt must not disable the structured turn-cap signal")
	executions := f.db.RequestExecution.Query().Order(ent.Asc(requestexecution.FieldID)).AllX(f.fixture)
	require.Len(t, executions, 3)
	require.Equal(t, requestexecution.StatusFailed, executions[0].Status)
	require.Equal(t, requestexecution.StatusCompleted, executions[1].Status)
	require.Equal(t, requestexecution.StatusCompleted, executions[2].Status)
	// The sole charge belongs to the initial failed execution; neither the
	// usage-less compact nor the final response may add a fabricated one.
	f.assertAccounting(nativeIntegrationCharge{exec: 0, prompt: 11, completion: 4})
}

// NewNativeTurnHandlerFixture is a test-only bridge so the external package
// can exercise the real HTTP handler without an orchestrator/api import cycle.
func NewNativeTurnHandlerFixture(t *testing.T, stream bool) (*ChatCompletionOrchestrator, context.Context, []byte, func()) {
	f := newNativeIntegrationFixture(t, nativeIntegrationOptions{stream: stream, sseCap: stream})
	return f.o, f.ctx, nativeIntegrationBody(stream), func() {
		require.Len(t, f.snapshot(), 3)
		f.assertAccounting(nativeIntegrationFinalCharge)
	}
}

// NewNativeTurnDeniedHandlerFixture runs authenticated client denials through
// the real HTTP error writer with no Hold clock or retry delay in the fixture.
func NewNativeTurnDeniedHandlerFixture(t *testing.T, stream bool) (*ChatCompletionOrchestrator, context.Context, []byte, func()) {
	settings := nativeIntegrationOptions{stream: stream, sseCap: stream, noSupport: !stream}
	if stream {
		settings.initialBody = `{"error":{"type":"invalid_request_error","code":"session_turn_limit_exceeded","message":"This conversation has reached 50 model turns. Please start a new session."}}`
	}
	f := newNativeIntegrationFixture(t, settings.persistentDenial())
	return f.o, f.ctx, nativeIntegrationBody(stream), func() {
		attempts := 1
		if settings.noSupport {
			attempts = 5
		}
		f.assertGenerationFailures(attempts)
		require.Equal(t, "/v1/responses", f.snapshot()[0].path)
	}
}
