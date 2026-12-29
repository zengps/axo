package axo

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/egress/wire"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/stretchr/testify/require"
)

func profileSampleTestHello(t *testing.T) (string, []byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "egress", "wire", "testdata", "claude-2.1.281-hello.hex"))
	require.NoError(t, err)
	encoded := strings.TrimSpace(string(raw))
	hello, err := hex.DecodeString(encoded)
	require.NoError(t, err)
	return encoded, hello
}

func TestProfileSampleCapturesActualWireHello(t *testing.T) {
	_, hello := profileSampleTestHello(t)
	before := append([]byte(nil), hello...)
	alpn := []string{"h2", "http/1.1"}
	// An unusable environment proxy must not redirect the local sample.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:1")
	record, err := captureProfileHello(hello, alpn)
	require.NoError(t, err)
	require.Equal(t, byte(22), record[0])
	observed, err := wire.FingerprintHello(record)
	require.NoError(t, err)
	template, err := wire.FingerprintHello(hello)
	require.NoError(t, err)
	require.NotEmpty(t, observed.JA3)
	require.NotEmpty(t, observed.JA4)
	require.Equal(t, alpn, observed.ALPN)
	require.Equal(t, template.Version, observed.Version, "sampling must not change offered TLS versions")
	require.NotEqual(t, template.JA4, observed.JA4, "an ALPN/SNI-adjusted emitted hello is not its static template")
	require.False(t, bytes.Equal(hello, record[5:]), "uTLS must emit fresh handshake bytes")
	require.Equal(t, before, hello, "sampling must not mutate the catalog hello")
	require.Equal(t, []string{"h2", "http/1.1"}, alpn)
}

func TestProfileSampleKeyIncludesExactHelloAndALPNBoundaries(t *testing.T) {
	entry := profiles.Entry{ID: "first", ClientHelloHex: "010203", ALPN: []string{"h2", "http/1.1"}}
	key := profileSampleKeyFor(entry)
	other := entry
	other.ID, other.Source, other.Capture, other.JA3 = "second", "different source", "different capture", "same-static-digest"
	other.Overrides = json.RawMessage(`{"unused":"different"}`)
	require.Equal(t, key, profileSampleKeyFor(other), "non-TLS profile metadata must not prevent result reuse")
	for _, test := range []struct {
		name  string
		hello string
		alpn  []string
	}{
		{"hello bytes", "010204", entry.ALPN},
		{"protocol order", entry.ClientHelloHex, []string{"http/1.1", "h2"}},
		{"protocol boundaries", entry.ClientHelloHex, []string{"h2\x00http/1.1"}},
		{"no ALPN override", entry.ClientHelloHex, nil},
		{"empty protocol", entry.ClientHelloHex, []string{""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NotEqual(t, key, profileSampleKeyFor(profiles.Entry{ClientHelloHex: test.hello, ALPN: test.alpn}))
		})
	}
	require.Equal(t, profileSampleKeyFor(profiles.Entry{ClientHelloHex: entry.ClientHelloHex}),
		profileSampleKeyFor(profiles.Entry{ClientHelloHex: entry.ClientHelloHex, ALPN: []string{}}))
	encoded, hello := profileSampleTestHello(t)
	changed := append([]byte(nil), hello...)
	changed[6] ^= 1 // Client random differs, but JA3/JA4 must not.
	firstFingerprint, err := wire.FingerprintHello(hello)
	require.NoError(t, err)
	secondFingerprint, err := wire.FingerprintHello(changed)
	require.NoError(t, err)
	require.Equal(t, firstFingerprint.JA3, secondFingerprint.JA3)
	require.Equal(t, firstFingerprint.JA4, secondFingerprint.JA4)
	require.NotEqual(t, profileSampleKeyFor(profiles.Entry{ClientHelloHex: encoded}),
		profileSampleKeyFor(profiles.Entry{ClientHelloHex: hex.EncodeToString(changed)}),
		"equal static fingerprints do not identify an equal transport preset")
}

func TestProfileSampleFailureNeverInventsObservedFingerprint(t *testing.T) {
	encoded, _ := profileSampleTestHello(t)
	for _, test := range []struct {
		name   string
		hello  string
		alpn   []string
		reason string
	}{
		{"missing hello", "", nil, "ClientHello is missing"},
		{"bad hex", "not-hex", nil, "invalid ClientHello hex"},
		{"bad handshake", "00", nil, "construct wire client"},
		{"bad ALPN", encoded, []string{""}, "ALPN contains an empty protocol"},
	} {
		t.Run(test.name, func(t *testing.T) {
			sample := measureUTLSProfile(profiles.Entry{ID: test.name, Family: profiles.FamilyClaudeCode,
				ClientHelloHex: test.hello, ALPN: test.alpn, JA3: "configured-template-only"})
			require.True(t, sample.Done)
			require.Contains(t, sample.Err, test.reason)
			view := ProfileView{TemplateJA3: "configured-template-only", ObservedALPN: []string{}}
			setProfileObservation(&view, sample)
			require.Equal(t, sample.Err, view.ObservedError)
			require.Empty(t, view.ObservedJA3)
			require.Empty(t, view.ObservedJA3String)
			require.Empty(t, view.ObservedJA4)
			require.Empty(t, view.ObservedALPN)
			require.Empty(t, view.ObservedSource)
			require.Equal(t, "configured-template-only", view.TemplateJA3)
		})
	}
}

func TestProfileSampleRuntimeCachesOnceAndViewStaysReadOnly(t *testing.T) {
	Shutdown()
	t.Cleanup(Shutdown)
	encoded, _ := profileSampleTestHello(t)
	stateDir := filepath.Join(t.TempDir(), "egress")
	require.NoError(t, os.MkdirAll(stateDir, 0700))
	capturePath := filepath.Join(stateDir, "capture.json")
	capture := []byte(`{"requests":[{"headers":[["User-Agent","local-profile-test"],["x-api-key","fixture-key-must-not-be-used"]],"body_text":"{\"prompt\":\"fixture-body-must-not-be-used\"}"}]}`)
	require.NoError(t, os.WriteFile(capturePath, capture, 0600))
	catalog, err := json.Marshal(map[string]any{
		"default": map[string]string{profiles.FamilyClaudeCode: "claude-a"},
		"profiles": map[string]any{
			"claude-a": map[string]any{"family": profiles.FamilyClaudeCode, "capture": "capture.json", "client_hello_hex": encoded, "alpn": []string{"h2", "http/1.1"}},
			"claude-b": map[string]any{"family": profiles.FamilyClaudeCode, "capture": "capture.json", "client_hello_hex": encoded, "alpn": []string{"h2", "http/1.1"}},
			"claude-broken": map[string]any{"family": profiles.FamilyClaudeCode, "capture": "capture.json", "client_hello_hex": "00", "ja3": "configured-template-only"},
			"codex": map[string]any{"family": profiles.FamilyCodexCLI, "capture": "capture.json"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "profiles.json"), catalog, 0600))
	require.NoError(t, Initialize(stateDir), "a failed sample must not block initialization")
	store, err := activeStore()
	require.NoError(t, err)
	require.Len(t, store.profileSamples, 3, "Claude samples must not replace the independent Codex helper sample")
	require.Empty(t, store.profileSamples["claude-a"].Err)
	require.Equal(t, store.profileSamples["claude-a"], store.profileSamples["claude-b"])
	require.NotEmpty(t, store.profileSamples["claude-broken"].Err)
	entry, ok := store.catalog.Get("claude-a")
	require.True(t, ok)
	staticOnly := readProfileView(entry)
	require.Empty(t, staticOnly.ObservedJA3, "the GET detail reader itself must not perform a handshake")
	require.Empty(t, staticOnly.ObservedSource)
	require.Empty(t, staticOnly.ObservedError)
	first := store.restStateView(nil)
	require.Len(t, first.Profiles, 4)
	for i := range first.Profiles {
		view := &first.Profiles[i]
		switch view.ID {
		case "claude-a", "claude-b":
			require.Empty(t, view.ObservedError)
			require.NotEmpty(t, view.ObservedJA3)
			require.NotEmpty(t, view.ObservedJA3String)
			require.NotEmpty(t, view.ObservedJA4)
			require.Equal(t, "local-profile-sample", view.ObservedSource)
			require.Equal(t, []string{"h2", "http/1.1"}, view.ObservedALPN)
			view.ObservedALPN[0] = "view-mutation"
		case "claude-broken":
			require.NotEmpty(t, view.ObservedError)
			require.Empty(t, view.ObservedJA3)
			require.Empty(t, view.ObservedSource)
		}
	}
	// Removing a capture can change the read-only template error, but it must
	// neither discard nor rerun the startup sample while rendering the view.
	require.NoError(t, os.Remove(capturePath))
	second := store.restStateView(nil)
	for _, view := range second.Profiles {
		if view.ID == "claude-a" || view.ID == "claude-b" {
			require.Equal(t, []string{"h2", "http/1.1"}, view.ObservedALPN)
			require.Equal(t, store.profileSamples[view.ID].JA3, view.ObservedJA3)
			require.Equal(t, "local-profile-sample", view.ObservedSource)
			require.NotEmpty(t, view.Error)
			require.Equal(t, store.profileSamples[view.ID].JA4, view.ObservedJA4)
			require.Equal(t, store.profileSamples[view.ID].JA3String, view.ObservedJA3String)
		}
	}
	raw, err := json.Marshal(second)
	require.NoError(t, err)
	for _, secret := range []string{"fixture-key-must-not-be-used", "fixture-body-must-not-be-used", encoded, strings.ReplaceAll(stateDir, "\\", "\\\\")} {
		require.NotContains(t, string(raw), secret)
	}
	require.NoError(t, Initialize(stateDir), "idempotent initialization must not reload the now-missing capture")
	for _, name := range []string{"claude-seed.bin", "codex-state.json", "codex-seed.bin"} {
		require.NoFileExists(t, filepath.Join(stateDir, name))
	}
	persisted, err := os.ReadFile(filepath.Join(stateDir, "profiles.json"))
	require.NoError(t, err)
	require.Equal(t, catalog, persisted)
}

func TestProfileSampleListenerHasBoundedAccept(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer listener.Close()
	start := time.Now()
	result := readProfileHelloRecord(listener, start.Add(100*time.Millisecond))
	require.Error(t, result.err)
	require.Empty(t, result.record)
	require.Less(t, time.Since(start), time.Second, "a probe that never connects must not block startup")
}

func TestViewLiteralEmptyUserAgentMeansRemoved(t *testing.T) {
	ch := &ent.Channel{Settings: &objects.ChannelSettings{HeaderOverrideOperations: []objects.OverrideOperation{
		{Op: objects.OverrideOpSet, Path: "User-Agent", Value: ""},
	}}}
	agent, source := plainChannelAgent(ch)
	require.Empty(t, agent)
	require.Equal(t, "removed", source)
}
