//go:build linux

package axo

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

const standardHTTPSSelectionEnv = "AXO_CODEX_LINUX_STANDARD_HTTPS_CHANNEL_IDS"

// Root loading and the channel selection are process-scoped. Never alter either
// process-wide cache in a test: each case starts this same test binary with its
// own CA and selection before any AXO initialization or HTTPS exchange.
func standardHTTPSChild(t *testing.T, selected string) bool {
	t.Helper()
	if os.Getenv("AXO_STANDARD_HTTPS_TEST_CHILD") == t.Name() {
		return true
	}
	dir := t.TempDir()
	ca, caKey := standardHTTPSCA(t, "trusted fixture CA")
	otherCA, otherKey := standardHTTPSCA(t, "untrusted fixture CA")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "empty-roots"), 0700))
	standardHTTPSLeaf(t, dir, "valid", ca, caKey, true)
	standardHTTPSLeaf(t, dir, "untrusted", otherCA, otherKey, true)
	standardHTTPSLeaf(t, dir, "wrong-name", ca, caKey, false)

	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1", "-test.timeout=40s")
	// Deliberately do not inherit service selection, proxy credentials, root
	// overrides, or GODEBUG settings from the invoking workstation/container.
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "AXO_") || strings.HasPrefix(upper, "SSL_CERT_") || strings.HasSuffix(upper, "_PROXY") || upper == "GODEBUG" {
			continue
		}
		cmd.Env = append(cmd.Env, value)
	}
	cmd.Env = append(cmd.Env,
		"AXO_STANDARD_HTTPS_TEST_CHILD="+t.Name(), "AXO_STANDARD_HTTPS_TEST_CERTS="+dir,
		"SSL_CERT_FILE="+filepath.Join(dir, "ca.pem"), "SSL_CERT_DIR="+filepath.Join(dir, "empty-roots"))
	if selected != "" {
		cmd.Env = append(cmd.Env, standardHTTPSSelectionEnv+"="+selected)
	}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	return false
}

func standardHTTPSCA(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certificate, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return certificate, key
}

func standardHTTPSLeaf(t *testing.T, dir, name string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, correctName bool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "fixture server"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"wrong-name.invalid"},
	}
	if correctName {
		template.DNSNames = []string{"localhost"}
		template.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	private, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private}), 0600))
}

func standardHTTPSSecret(t *testing.T) string {
	t.Helper()
	var value [16]byte
	_, err := rand.Read(value[:])
	require.NoError(t, err)
	return "fixture-" + hex.EncodeToString(value[:])
}

type standardHTTPSWireRequest struct {
	method, path, host, remote string
	headers                    http.Header
	body                       []byte
	tls                        bool
}

type standardHTTPSOrigin struct {
	server     *httptest.Server
	requests   atomic.Int32
	handshakes atomic.Int32
	observed   chan standardHTTPSWireRequest
}

func newStandardHTTPSOrigin(t *testing.T, certificate string, reply http.HandlerFunc) *standardHTTPSOrigin {
	t.Helper()
	origin := &standardHTTPSOrigin{observed: make(chan standardHTTPSWireRequest, 16)}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin.requests.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read fixture request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		origin.observed <- standardHTTPSWireRequest{r.Method, r.URL.RequestURI(), r.Host, r.RemoteAddr, r.Header.Clone(), body, r.TLS != nil}
		reply(w, r)
	}))
	dir := os.Getenv("AXO_STANDARD_HTTPS_TEST_CERTS")
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, certificate+".pem"), filepath.Join(dir, certificate+".key"))
	require.NoError(t, err)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		origin.handshakes.Add(1)
		return nil, nil
	}}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.Config.SetKeepAlivesEnabled(false)
	server.StartTLS()
	origin.server = server
	t.Cleanup(server.Close)
	return origin
}

type standardHTTPSProxy struct {
	url      string
	connects atomic.Int32
}

// This is only a tunnel, not a TLS interceptor. Its only permitted destination
// is the one literal loopback listener created by the test, never DNS/network.
func newStandardHTTPSProxy(t *testing.T, target string, refuse bool) *standardHTTPSProxy {
	t.Helper()
	u, err := url.Parse(target)
	require.NoError(t, err)
	require.True(t, net.ParseIP(u.Hostname()).IsLoopback())
	proxy := &standardHTTPSProxy{}
	user, password := standardHTTPSSecret(t), standardHTTPSSecret(t)
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
	var mu sync.Mutex
	var tunnels []net.Conn
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.connects.Add(1)
		if r.Method != http.MethodConnect || r.Host != u.Host || r.Header.Get("Proxy-Authorization") != wantAuth || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected CONNECT method, destination or authentication")
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		if refuse {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		upstream, err := net.DialTimeout("tcp", u.Host, time.Second)
		if err != nil {
			t.Errorf("dial fixture listener: %v", err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		downstream, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = upstream.Close()
			t.Errorf("hijack fixture tunnel: %v", err)
			return
		}
		mu.Lock()
		tunnels = append(tunnels, downstream, upstream)
		mu.Unlock()
		defer downstream.Close()
		defer upstream.Close()
		_, _ = buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		if err := buffered.Flush(); err != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(upstream, buffered)
			_ = upstream.Close()
			close(done)
		}()
		_, _ = io.Copy(downstream, upstream)
		_ = downstream.Close()
		<-done
	}))
	proxyURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	proxyURL.User = url.UserPassword(user, password)
	proxy.url = proxyURL.String()
	t.Cleanup(func() {
		server.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range tunnels {
			_ = conn.Close()
		}
	})
	return proxy
}

func standardHTTPSEnvironmentTrap(t *testing.T) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(trap.Close)
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(name, trap.URL)
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	return &calls
}

func standardHTTPSChannel(t *testing.T, f restFixture, origin *standardHTTPSOrigin, isolation, profile string, keys []string, proxies []*standardHTTPSProxy) *ent.Channel {
	t.Helper()
	require.Len(t, proxies, len(keys))
	settings := &objects.ChannelSettings{}
	if isolation == IsolationStandard {
		settings.Proxy = &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: proxies[0].url}
	}
	ch, err := f.db.Channel.Create().SetName("ordinary Responses fixture").SetType(channel.TypeOpenaiResponses).
		SetBaseURL(origin.server.URL + "/v1").SetCredentials(objects.ChannelCredentials{APIKeys: keys}).
		SetSupportedModels([]string{"fixture-model"}).SetDefaultTestModel("fixture-model").SetSettings(settings).SetStatus(channel.StatusEnabled).Save(f.ctx)
	require.NoError(t, err)
	require.Equal(t, 1, ch.ID, "the subprocess selects exactly the first channel in its private empty database")
	bindings := make([]objects.ChannelEgressBinding, len(keys))
	for i, key := range keys {
		account := restCreateAccount(t, f, fmt.Sprintf("fixture owner %d", i+1), proxies[i].url)
		bindings[i] = objects.ChannelEgressBinding{CredentialID: CredentialID(key), AccountID: account.ID}
	}
	config := testConfig(objects.ChannelEgressConfig{Persona: "codex-cli", ProfileID: profile, Gate: "basic", Auth: "bearer", Isolation: isolation})
	view := restSaveChannel(t, f, ch.ID, config, bindings, http.StatusOK)
	require.NotContains(t, view.Body.String(), keys[0])
	stored := restLoadedChannel(t, f, ch.ID)
	require.Equal(t, config, ChannelConfigFor(stored))
	require.ElementsMatch(t, bindings, stored.Settings.AxoEgress.Bindings)
	require.NoError(t, ValidateChannelEgressRuntime(stored))
	return stored
}

const standardHTTPSRequestFields = `"model":"fixture-model","instructions":"Return only the requested object.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"calculate 6 times 7"}]},{"type":"function_call","call_id":"call_previous","name":"calculate","arguments":"{\"value\":42}"},{"type":"function_call_output","call_id":"call_previous","output":"42"}],"tools":[{"type":"function","name":"calculate","description":"fixture calculation","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"],"additionalProperties":false},"strict":true}],"text":{"format":{"type":"json_schema","name":"answer","schema":{"type":"object","properties":{"answer":{"type":"integer"}},"required":["answer"],"additionalProperties":false},"strict":true}},"store":false`

func standardHTTPSRequest(stream bool) *httpclient.Request {
	return &httpclient.Request{Method: http.MethodPost, Path: "/v1/responses", Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(fmt.Sprintf(`{%s,"prompt_cache_key":"fixture-business-cache","reasoning":{"effort":"high"},"stream":%t}`, standardHTTPSRequestFields, stream))}
}

const standardHTTPSOutput = `[{"id":"msg_fixture","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"answer\":42}","annotations":[]}]},{"id":"fc_fixture","type":"function_call","call_id":"call_fixture","name":"calculate","arguments":"{\"value\":42}","status":"completed"}]`
const standardHTTPSUsage = `{"input_tokens":91,"output_tokens":17,"total_tokens":108,"input_tokens_details":{"cached_tokens":37,"cache_write_tokens":11},"output_tokens_details":{"reasoning_tokens":5}}`

func standardHTTPSResponse(withUsage bool) string {
	body := `{"id":"resp_fixture","object":"response","created_at":1700000000,"model":"fixture-upstream-model","status":"completed","output":` + standardHTTPSOutput
	if withUsage {
		body += `,"usage":` + standardHTTPSUsage
	}
	return body + "}"
}

type standardHTTPSTraps struct {
	fallback atomic.Int32
	recovery atomic.Int32
	out      *duduFixtureOutbound
}

func standardHTTPSProcess(t *testing.T, ctx context.Context, ch *ent.Channel, boundKey, sentKey string, stream bool, options ...pipeline.Option) (*pipeline.Result, error, *standardHTTPSTraps) {
	t.Helper()
	traps := &standardHTTPSTraps{}
	fallback := httpclient.NewHttpClientWithClient(&http.Client{Transport: duduFixtureTransport(func(*http.Request) (*http.Response, error) {
		traps.fallback.Add(1)
		return nil, errors.New("shared executor fallback trap")
	})})
	executor := CustomizeExecutor(ch, EgressTarget{CredentialRef: boundKey, ChannelProxy: ch.Settings.Proxy, TargetURL: ch.BaseURL + "/responses"}, fallback)
	out, err := responses.NewOutboundTransformer(ch.BaseURL, sentKey)
	require.NoError(t, err)
	traps.out = &duduFixtureOutbound{Outbound: out}
	options = append(options, pipeline.WithRetry(2, 2, 0), pipeline.WithExhaustedRecovery(func(context.Context, *llm.Request, error) (bool, error) {
		traps.recovery.Add(1)
		return false, nil
	}))
	p := pipeline.NewFactory(executor).Pipeline(responses.NewInboundTransformer(), traps.out, options...)
	result, err := p.Process(ctx, standardHTTPSRequest(stream))
	return result, err, traps
}

func (traps *standardHTTPSTraps) assertUntouched(t *testing.T) {
	t.Helper()
	require.Zero(t, traps.fallback.Load(), "no shared executor fallback")
	require.Zero(t, traps.recovery.Load(), "no exhausted-channel recovery")
	require.Zero(t, traps.out.retries, "no same-key retry or alternate channel")
}

func standardHTTPSAssertRequest(t *testing.T, origin *standardHTTPSOrigin, key string, stream bool) standardHTTPSWireRequest {
	t.Helper()
	var observed standardHTTPSWireRequest
	select {
	case observed = <-origin.observed:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not observe the HTTPS request")
	}
	require.True(t, observed.tls)
	require.Equal(t, http.MethodPost, observed.method)
	require.Equal(t, "/v1/responses", observed.path)
	require.Equal(t, strings.TrimPrefix(origin.server.URL, "https://"), observed.host)
	require.Equal(t, []string{"Bearer " + key}, observed.headers.Values("Authorization"))
	require.Empty(t, observed.headers.Get("Proxy-Authorization"))
	require.Empty(t, observed.headers.Get("X-Api-Key"))
	// The ordinary Go user-agent is honest; no captured Codex UA, generated
	// installation/session/turn metadata or platform identity is permitted.
	require.Equal(t, "Go-http-client/1.1", observed.headers.Get("User-Agent"))
	for name := range observed.headers {
		lower := strings.ToLower(name)
		require.False(t, strings.HasPrefix(lower, "x-codex-") || strings.HasPrefix(lower, "x-openai-internal-") || strings.HasPrefix(lower, "x-stainless-"), "unexpected persona header: %s", name)
	}
	for _, name := range []string{"Originator", "Session-Id", "Thread-Id", "X-Client-Request-Id", "Chatgpt-Account-Id"} {
		require.Empty(t, observed.headers.Get(name), name)
	}
	var wanted, actual map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(standardHTTPSRequest(stream).Body, &wanted))
	require.NoError(t, json.Unmarshal(observed.body, &actual))
	for _, field := range []string{"model", "instructions", "input", "tools", "text", "store", "prompt_cache_key", "reasoning", "stream"} {
		require.JSONEq(t, string(wanted[field]), string(actual[field]), field)
	}
	for _, field := range []string{"client_metadata", "session_id", "installation_id"} {
		require.NotContains(t, actual, field)
	}
	return observed
}

func standardHTTPSAssertResponse(t *testing.T, raw []byte, withUsage bool) {
	t.Helper()
	var response responses.Response
	require.NoError(t, json.Unmarshal(raw, &response))
	require.Equal(t, "fixture-upstream-model", response.Model)
	require.NotNil(t, response.Status)
	require.Equal(t, "completed", *response.Status)
	var texts, calls int
	for _, item := range response.Output {
		switch item.Type {
		case "message":
			require.NotNil(t, item.Content)
			for _, part := range item.Content.Items {
				if part.Type == "output_text" {
					require.NotNil(t, part.Text)
					require.JSONEq(t, `{"answer":42}`, *part.Text)
					texts++
				}
			}
		case "function_call":
			require.Equal(t, "call_fixture", item.CallID)
			require.Equal(t, "calculate", item.Name)
			require.JSONEq(t, `{"value":42}`, item.Arguments)
			calls++
		}
	}
	require.Equal(t, 1, texts)
	require.Equal(t, 1, calls)
	if withUsage {
		require.NotNil(t, response.Usage)
		usage, err := json.Marshal(response.Usage)
		require.NoError(t, err)
		require.JSONEq(t, standardHTTPSUsage, string(usage))
	} else {
		require.Nil(t, response.Usage, "missing upstream usage must not be estimated")
	}
}

func standardHTTPSAssertState(t *testing.T, f restFixture, ch *ent.Channel, transports int) {
	t.Helper()
	stateResponse := restRequest(t, f.router, http.MethodGet, "/state", nil, http.StatusOK)
	var state struct {
		Channels []struct {
			ID             int                         `json:"id"`
			RuntimeBackend string                      `json:"runtime_backend"`
			Config         objects.ChannelEgressConfig `json:"config"`
		} `json:"channels"`
	}
	require.NoError(t, json.Unmarshal(stateResponse.Body.Bytes(), &state))
	require.Len(t, state.Channels, 1)
	require.Equal(t, ch.ID, state.Channels[0].ID)
	require.Equal(t, "standard-https", state.Channels[0].RuntimeBackend)
	require.Equal(t, ChannelConfigFor(ch), state.Channels[0].Config, "the original Windows profile contract remains stored")
	status := restJSON[StatusView](t, restRequest(t, f.router, http.MethodGet, "/status", nil, http.StatusOK))
	require.Len(t, status.Transports, transports)
	for _, transport := range status.Transports {
		require.Equal(t, "standard-https", transport.Kind)
		require.Zero(t, transport.InFlight)
		require.Empty(t, transport.InstallationID)
		require.Empty(t, transport.Session)
	}
	for _, check := range status.Checks {
		require.NotEqual(t, "runtime_backend_unavailable", check.Code)
	}
	for _, name := range []string{"codex-state.json", "codex-seed.bin"} {
		_, err := os.Stat(filepath.Join(f.stateDir, name))
		require.True(t, os.IsNotExist(err), "ordinary HTTPS must not generate %s: %v", name, err)
	}
}

func TestLinuxStandardHTTPSConsumer(t *testing.T) {
	if !standardHTTPSChild(t, "1") {
		return
	}
	for _, tc := range []struct {
		name, isolation, profile string
		usage                    bool
	}{
		{"strict", IsolationStrict, "", true},
		{"registered_profile_is_stored_not_applied", IsolationStrict, "synthetic-codex", true},
		{"explicit_channel_proxy", IsolationStandard, "", true},
		{"absent_usage_stays_absent", IsolationStrict, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := restSetup(t)
			environment := standardHTTPSEnvironmentTrap(t)
			origin := newStandardHTTPSOrigin(t, "valid", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, standardHTTPSResponse(tc.usage))
			})
			proxy := newStandardHTTPSProxy(t, origin.server.URL, false)
			key := standardHTTPSSecret(t)
			ch := standardHTTPSChannel(t, f, origin, tc.isolation, tc.profile, []string{key}, []*standardHTTPSProxy{proxy})
			var options []pipeline.Option
			if tc.profile != "" {
				var err error
				ch, err = f.db.Channel.UpdateOneID(ch.ID).SetEndpoints([]objects.ChannelEndpoint{{
					APIFormat: string(llm.APIFormatOpenAIResponse), BaseURL: origin.server.URL, Path: "/v1/responses",
				}}).Save(f.ctx)
				require.NoError(t, err)
				config := ChannelConfigFor(ch)
				config.Instructions = "fold"
				restSaveChannel(t, f, ch.ID, config, ch.Settings.AxoEgress.Bindings, http.StatusOK)
				ch = restLoadedChannel(t, f, ch.ID)
				require.Equal(t, "synthetic-codex", ChannelConfigFor(ch).ProfileID)
				require.NoError(t, ValidateChannelEgressRuntime(ch))
				require.Equal(t, "fold", ChannelConfigFor(ch).Instructions)
				options = append(options, pipeline.WithMiddlewares(pipeline.OnRawRequest("stored legacy headers fixture", func(_ context.Context, request *httpclient.Request) (*httpclient.Request, error) {
					request.Headers.Set("User-Agent", "codex_cli_rs/0.156.1 (Windows 10.0.26200; x86_64) dumb (codex_exec; 0.156.1)")
					request.Headers.Set("Originator", "codex_cli_rs")
					request.Headers.Set("X-Codex-Beta-Features", "remote_compaction_v2")
					request.Headers.Set("X-Openai-Internal-Codex-Responses-Lite", "true")
					return request, nil
				})))
			}
			if tc.isolation == IsolationStandard {
				var err error
				ch, err = f.db.Channel.UpdateOneID(ch.ID).SetEndpoints([]objects.ChannelEndpoint{{APIFormat: string(llm.APIFormatOpenAIResponse), Transport: objects.ChannelEndpointTransportHTTP}}).Save(f.ctx)
				require.NoError(t, err)
				require.NoError(t, ValidateChannelEgressRuntime(ch))
			}
			result, err, traps := standardHTTPSProcess(t, t.Context(), ch, key, key, false, options...)
			require.NoError(t, err)
			require.NotNil(t, result.Response)
			standardHTTPSAssertResponse(t, result.Response.Body, tc.usage)
			standardHTTPSAssertRequest(t, origin, key, false)
			require.EqualValues(t, 1, origin.requests.Load())
			require.EqualValues(t, 1, origin.handshakes.Load())
			require.EqualValues(t, 1, proxy.connects.Load())
			require.Zero(t, environment.Load())
			traps.assertUntouched(t)
			standardHTTPSAssertState(t, f, ch, 1)
		})
	}
}

func TestLinuxStandardHTTPSAccountIsolation(t *testing.T) {
	if !standardHTTPSChild(t, "1") {
		return
	}
	f := restSetup(t)
	environment := standardHTTPSEnvironmentTrap(t)
	origin := newStandardHTTPSOrigin(t, "valid", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, standardHTTPSResponse(true))
	})
	proxies := []*standardHTTPSProxy{newStandardHTTPSProxy(t, origin.server.URL, false), newStandardHTTPSProxy(t, origin.server.URL, false)}
	keys := []string{standardHTTPSSecret(t), standardHTTPSSecret(t)}
	ch := standardHTTPSChannel(t, f, origin, IsolationStrict, "synthetic-codex", keys, proxies)
	for i, key := range keys {
		config, source, display, err := ResolveEgressConfig(EgressTarget{Channel: ch, CredentialRef: key})
		require.NoError(t, err)
		require.Equal(t, ProxySourceAccount, source)
		require.Equal(t, proxies[i].url, config.ProxyURL)
		accountID, bound := channelAccountID(ch, CredentialID(key))
		require.True(t, bound)
		require.Equal(t, accountID, config.AccountID)
		require.Equal(t, CredentialID(key), config.KeyID)
		require.NotEqual(t, config.ProxyURL, display, "proxy credentials must be redacted")
		for _, stream := range []bool{false, true} {
			before := origin.requests.Load()
			beforeProxy := proxies[i].connects.Load()
			result, err, traps := standardHTTPSProcess(t, t.Context(), ch, key, keys[1-i], stream)
			require.Error(t, err, "another valid key is not authorized by this account binding")
			require.Nil(t, result)
			require.Equal(t, before, origin.requests.Load())
			require.Equal(t, beforeProxy, proxies[i].connects.Load())
			traps.assertUntouched(t)
		}
		result, err, traps := standardHTTPSProcess(t, t.Context(), ch, key, key, false)
		require.NoError(t, err)
		standardHTTPSAssertResponse(t, result.Response.Body, true)
		standardHTTPSAssertRequest(t, origin, key, false)
		traps.assertUntouched(t)
		require.EqualValues(t, 1, proxies[i].connects.Load())
		if i == 0 {
			require.Zero(t, proxies[1].connects.Load(), "the second account's exit cannot serve the first key")
		}
	}
	require.EqualValues(t, 2, origin.requests.Load())
	require.Zero(t, environment.Load())
	standardHTTPSAssertState(t, f, ch, 2)
	status := restJSON[StatusView](t, restRequest(t, f.router, http.MethodGet, "/status", nil, http.StatusOK))
	require.NotEqual(t, status.Transports[0].AccountID, status.Transports[1].AccountID)
	require.NotEqual(t, status.Transports[0].Generation, status.Transports[1].Generation)
}

func standardHTTPSSendEvent(w http.ResponseWriter, kind, payload string) {
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, payload)
	w.(http.Flusher).Flush()
}

func TestLinuxStandardHTTPSSSEAndCancellation(t *testing.T) {
	if !standardHTTPSChild(t, "1") {
		return
	}
	for _, cancelStream := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelStream), func(t *testing.T) {
			f := restSetup(t)
			environment := standardHTTPSEnvironmentTrap(t)
			continueStream := make(chan struct{})
			var release sync.Once
			releaseStream := func() { release.Do(func() { close(continueStream) }) }
			serverDone := make(chan struct{})
			origin := newStandardHTTPSOrigin(t, "valid", func(w http.ResponseWriter, r *http.Request) {
				defer close(serverDone)
				w.Header().Set("Content-Type", "text/event-stream")
				standardHTTPSSendEvent(w, "response.created", `{"type":"response.created","response":{"id":"resp_fixture","object":"response","created_at":1700000000,"model":"fixture-upstream-model","status":"in_progress","output":[]}}`)
				standardHTTPSSendEvent(w, "response.output_text.delta", `{"type":"response.output_text.delta","item_id":"msg_fixture","output_index":0,"content_index":0,"delta":"{\"answer\":"}`)
				select {
				case <-r.Context().Done():
					return
				case <-continueStream:
				}
				standardHTTPSSendEvent(w, "response.output_text.delta", `{"type":"response.output_text.delta","item_id":"msg_fixture","output_index":0,"content_index":0,"delta":"42}"}`)
				standardHTTPSSendEvent(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_fixture","type":"function_call","call_id":"call_fixture","name":"calculate","arguments":""}}`)
				standardHTTPSSendEvent(w, "response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_fixture","output_index":1,"delta":"{\"value\":42}"}`)
				standardHTTPSSendEvent(w, "response.completed", `{"type":"response.completed","response":`+standardHTTPSResponse(true)+`}`)
			})
			// Registered after server cleanup so a failed assertion cannot leave a
			// blocked fixture handler behind when testing.T runs its cleanups.
			t.Cleanup(releaseStream)
			proxy := newStandardHTTPSProxy(t, origin.server.URL, false)
			key := standardHTTPSSecret(t)
			ch := standardHTTPSChannel(t, f, origin, IsolationStrict, "synthetic-codex", []string{key}, []*standardHTTPSProxy{proxy})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result, err, traps := standardHTTPSProcess(t, ctx, ch, key, key, true)
			require.NoError(t, err)
			require.True(t, result.Stream)
			defer result.EventStream.Close()
			type streamResult struct {
				events []*httpclient.StreamEvent
				err    error
			}
			firstDelta := make(chan string, 1)
			finished := make(chan streamResult, 1)
			go func() {
				var got streamResult
				first := true
				for result.EventStream.Next() {
					event := result.EventStream.Current()
					got.events = append(got.events, event)
					if first && event.Type == "response.output_text.delta" {
						first = false
						firstDelta <- string(event.Data)
					}
				}
				got.err = result.EventStream.Err()
				_ = result.EventStream.Close()
				finished <- got
			}()
			select {
			case delta := <-firstDelta:
				require.Contains(t, delta, `\"answer\"`)
			case <-time.After(3 * time.Second):
				t.Fatal("first delta was buffered until completion")
			}
			select {
			case <-serverDone:
				t.Fatal("server completed before the caller consumed the incremental delta")
			default:
			}
			if cancelStream {
				cancel()
			} else {
				releaseStream()
			}
			var got streamResult
			select {
			case got = <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("stream did not finish or honor cancellation")
			}
			var text strings.Builder
			var completed []json.RawMessage
			for _, event := range got.events {
				var payload struct {
					Delta    string          `json:"delta"`
					Response json.RawMessage `json:"response"`
				}
				require.NoError(t, json.Unmarshal(event.Data, &payload))
				if event.Type == "response.output_text.delta" {
					text.WriteString(payload.Delta)
				}
				if event.Type == "response.completed" {
					completed = append(completed, payload.Response)
				}
			}
			if cancelStream {
				require.ErrorIs(t, got.err, context.Canceled)
				require.Empty(t, completed, "cancellation must not invent successful completion or usage")
				require.Equal(t, `{"answer":`, text.String())
			} else {
				require.NoError(t, got.err)
				require.JSONEq(t, `{"answer":42}`, text.String())
				require.Len(t, completed, 1)
				standardHTTPSAssertResponse(t, completed[0], true)
			}
			select {
			case <-serverDone:
			case <-time.After(3 * time.Second):
				t.Fatal("origin request stayed alive after stream cancellation/close")
			}
			standardHTTPSAssertRequest(t, origin, key, true)
			require.EqualValues(t, 1, origin.requests.Load())
			require.EqualValues(t, 1, proxy.connects.Load())
			require.Zero(t, environment.Load())
			traps.assertUntouched(t)
			standardHTTPSAssertState(t, f, ch, 1)
		})
	}
}

func TestLinuxStandardHTTPSFailuresAreNotReplayed(t *testing.T) {
	if !standardHTTPSChild(t, "1") {
		return
	}
	for _, isolation := range []string{IsolationStrict, IsolationStandard} {
		for _, stream := range []bool{false, true} {
			for _, failure := range []string{"untrusted", "wrong-name", "401", "403", "proxy-forbidden"} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", isolation, stream, failure), func(t *testing.T) {
					f := restSetup(t)
					environment := standardHTTPSEnvironmentTrap(t)
					certificate := "valid"
					if failure == "untrusted" || failure == "wrong-name" {
						certificate = failure
					}
					status, body := http.StatusUnauthorized, `{"error":{"type":"authentication_error","message":"fixture key rejected"}}`
					if failure == "403" {
						status, body = http.StatusForbidden, "<html><body>fixture access denied</body></html>"
					}
					origin := newStandardHTTPSOrigin(t, certificate, func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						if failure == "403" {
							w.Header().Set("Content-Type", "text/html")
						}
						w.Header().Set("Retry-After", "37")
						w.Header().Set("X-Request-Id", "fixture-real-error")
						w.WriteHeader(status)
						_, _ = io.WriteString(w, body)
					})
					proxy := newStandardHTTPSProxy(t, origin.server.URL, failure == "proxy-forbidden")
					key := standardHTTPSSecret(t)
					ch := standardHTTPSChannel(t, f, origin, isolation, "", []string{key}, []*standardHTTPSProxy{proxy})
					result, err, traps := standardHTTPSProcess(t, t.Context(), ch, key, key, stream)
					require.Error(t, err)
					require.Nil(t, result)
					var terminal interface{ NonRetryable() bool }
					require.True(t, errors.As(err, &terminal) && terminal.NonRetryable(), "%v", err)
					switch failure {
					case "untrusted":
						var unknown x509.UnknownAuthorityError
						require.ErrorAs(t, err, &unknown)
						require.Zero(t, origin.requests.Load())
						require.EqualValues(t, 1, origin.handshakes.Load())
					case "wrong-name":
						var mismatch x509.HostnameError
						require.ErrorAs(t, err, &mismatch)
						require.Zero(t, origin.requests.Load())
						require.EqualValues(t, 1, origin.handshakes.Load())
					case "proxy-forbidden":
						require.Contains(t, err.Error(), "Forbidden")
						require.Zero(t, origin.requests.Load())
						require.Zero(t, origin.handshakes.Load())
					default:
						raw := pipeline.PreservedHTTPError(err)
						require.NotNil(t, raw)
						require.True(t, pipeline.IsUpstreamError(err))
						require.Equal(t, status, raw.StatusCode)
						require.Equal(t, body, string(raw.Body))
						require.Equal(t, "37", raw.Headers.Get("Retry-After"))
						require.Equal(t, "fixture-real-error", raw.Headers.Get("X-Request-Id"))
						require.EqualValues(t, 1, origin.requests.Load())
						standardHTTPSAssertRequest(t, origin, key, stream)
					}
					require.EqualValues(t, 1, proxy.connects.Load())
					require.Zero(t, environment.Load())
					traps.assertUntouched(t)
				})
			}
		}
	}
}

func TestLinuxStandardHTTPSAdmissionAndCredentialBinding(t *testing.T) {
	if !standardHTTPSChild(t, "1") {
		return
	}
	for _, rejection := range []string{"wrong-type", "non-basic", "template", "oauth", "http-base", "custom-path", "websocket", "additional-endpoint", "missing-proxy", "disabled-proxy", "environment-proxy", "unbound", "wrong-sent-key", "ambiguous-authorization"} {
		t.Run(rejection, func(t *testing.T) {
			f := restSetup(t)
			environment := standardHTTPSEnvironmentTrap(t)
			origin := newStandardHTTPSOrigin(t, "valid", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
			proxy := newStandardHTTPSProxy(t, origin.server.URL, false)
			key := standardHTTPSSecret(t)
			ch := standardHTTPSChannel(t, f, origin, IsolationStandard, "", []string{key}, []*standardHTTPSProxy{proxy})
			sentKey := key
			switch rejection {
			case "wrong-type":
				ch.Type = channel.TypeCodex
			case "non-basic":
				ch.Settings.AxoEgress.Config.Gate = "any"
			case "template":
				ch.Settings.AxoEgress.Config.HeaderTemplateID = "synthetic-codex"
			case "oauth":
				ch.Credentials.OAuth = &objects.OAuthCredentials{}
			case "http-base":
				ch.BaseURL = strings.Replace(ch.BaseURL, "https:", "http:", 1)
			case "custom-path":
				ch.Endpoints = []objects.ChannelEndpoint{{APIFormat: string(llm.APIFormatOpenAIResponse), Path: "/custom/responses"}}
			case "websocket":
				ch.Endpoints = []objects.ChannelEndpoint{{APIFormat: string(llm.APIFormatOpenAIResponse), Transport: objects.ChannelEndpointTransportWebSocket}}
			case "additional-endpoint":
				ch.Endpoints = []objects.ChannelEndpoint{{APIFormat: string(llm.APIFormatOpenAIResponse)}, {APIFormat: string(llm.APIFormatOpenAIChatCompletion)}}
			case "missing-proxy":
				ch.Settings.Proxy = nil
			case "disabled-proxy":
				ch.Settings.Proxy = &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}
			case "environment-proxy":
				ch.Settings.Proxy = &httpclient.ProxyConfig{Type: httpclient.ProxyTypeEnvironment}
			case "unbound":
				ch.Settings.AxoEgress.Bindings = nil
			case "wrong-sent-key":
				sentKey = standardHTTPSSecret(t)
			}
			// Persist the stale/ineligible snapshot without using admission to
			// manufacture eligibility; runtime must reject it independently.
			_, err := f.db.Channel.UpdateOneID(ch.ID).SetType(ch.Type).SetBaseURL(ch.BaseURL).
				SetCredentials(ch.Credentials).SetSettings(ch.Settings).SetEndpoints(ch.Endpoints).Save(f.ctx)
			require.NoError(t, err)
			ch = restLoadedChannel(t, f, ch.ID)
			if rejection == "wrong-sent-key" || rejection == "ambiguous-authorization" {
				require.NoError(t, ValidateChannelEgressRuntime(ch))
			} else {
				require.Error(t, ValidateChannelEgressRuntime(ch))
			}
			for _, stream := range []bool{false, true} {
				var options []pipeline.Option
				if rejection == "ambiguous-authorization" {
					options = append(options, pipeline.WithMiddlewares(pipeline.OnRawRequest("ambiguous bearer fixture", func(_ context.Context, request *httpclient.Request) (*httpclient.Request, error) {
						request.Headers.Add("Authorization", "Bearer "+standardHTTPSSecret(t))
						return request, nil
					})))
				}
				result, err, traps := standardHTTPSProcess(t, t.Context(), ch, key, sentKey, stream, options...)
				require.Error(t, err)
				require.Nil(t, result)
				var terminal interface{ NonRetryable() bool }
				require.True(t, errors.As(err, &terminal) && terminal.NonRetryable(), "%v", err)
				traps.assertUntouched(t)
			}
			require.Zero(t, origin.requests.Load())
			require.Zero(t, origin.handshakes.Load())
			require.Zero(t, proxy.connects.Load())
			require.Zero(t, environment.Load())
		})
	}
}

func TestLinuxStandardHTTPSSelectionFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, selection string }{
		{"unset", ""}, {"other_channel", "2"}, {"malformed", "1,no"}, {"zero", "0,1"}, {"negative", "-1,1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !standardHTTPSChild(t, tc.selection) {
				return
			}
			f := restSetup(t)
			environment := standardHTTPSEnvironmentTrap(t)
			origin := newStandardHTTPSOrigin(t, "valid", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
			proxy := newStandardHTTPSProxy(t, origin.server.URL, false)
			key := standardHTTPSSecret(t)
			account := restCreateAccount(t, f, "unselected fixture owner", proxy.url)
			ch, err := f.db.Channel.Create().SetName("unselected Responses").SetType(channel.TypeOpenaiResponses).
				SetBaseURL(origin.server.URL + "/v1").SetCredentials(objects.ChannelCredentials{APIKey: key}).
				SetSupportedModels([]string{"fixture-model"}).SetDefaultTestModel("fixture-model").SetStatus(channel.StatusDisabled).Save(f.ctx)
			require.NoError(t, err)
			require.Equal(t, 1, ch.ID)
			config := testConfig(objects.ChannelEgressConfig{Persona: "codex-cli", ProfileID: "synthetic-codex", Gate: "basic", Auth: "bearer", Isolation: IsolationStrict})
			restSaveChannel(t, f, ch.ID, config, []objects.ChannelEgressBinding{{CredentialID: CredentialID(key), AccountID: account.ID}}, http.StatusOK)
			ch = restLoadedChannel(t, f, ch.ID)
			wantError := "Windows SChannel"
			if tc.name != "unset" && tc.name != "other_channel" {
				wantError = standardHTTPSSelectionEnv
			}
			require.ErrorContains(t, ValidateChannelEgressRuntime(ch), wantError)
			// A later environment edit is not live reconfiguration of the fixed
			// per-process selection. It must not authorize this saved channel.
			t.Setenv(standardHTTPSSelectionEnv, "1")
			for _, stream := range []bool{false, true} {
				result, err, traps := standardHTTPSProcess(t, t.Context(), ch, key, key, stream)
				require.ErrorContains(t, err, wantError)
				require.Nil(t, result)
				traps.assertUntouched(t)
			}
			require.Equal(t, config, ChannelConfigFor(restLoadedChannel(t, f, ch.ID)))
			require.Zero(t, origin.requests.Load())
			require.Zero(t, proxy.connects.Load())
			require.Zero(t, environment.Load())
		})
	}
}
