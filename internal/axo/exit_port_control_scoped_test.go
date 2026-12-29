package axo

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const scopedExitBefore = `{"type":"Selector","now":"東京 🇯🇵","all":["東京 🇯🇵","香港 · ②"],"scope":"ordinary_https_only","data_port":19081,"allowed_hosts":["example.com"]}`

func scopedControlRow(port int) exitPortRow {
	row := portControlRow(port)
	row.Control = exitPortScoped
	return row
}

func TestExitPortScopedRegistrationIsExplicitAndDisjoint(t *testing.T) {
	ports, ok := registeredExitPorts("19080", "19081,19082")
	require.True(t, ok)
	require.Equal(t, map[int]bool{19080: false, 19081: true, 19082: true}, ports)
	for _, pair := range [][2]string{
		{"19081", "19081"}, {"19080,19081", "19082,19081"},
		{"", "7979"}, {"", "19081,19081"}, {"19080", "019081"},
		{"19080", "19081,"}, {"19080", " 19081"}, {"bad", "19081"},
		{"19080", "http://127.0.0.1:19081"},
	} {
		ports, ok = registeredExitPorts(pair[0], pair[1])
		require.False(t, ok, pair)
		require.Empty(t, ports, pair)
	}
	controller := scriptedSharedExit(t)
	controller.scoped = true
	exits := newExitPortControls(map[int]*sharedExit{7979: controller}, portControlRows(scopedControlRow(7979)))
	require.Empty(t, exits.controllers, "7979 cannot become a scoped controller")
	require.Empty(t, exits.scoped)
}

func TestExitPortScopedSelectionRequiresMatchingAttestationAndReadback(t *testing.T) {
	after := strings.Replace(scopedExitBefore, `"now":"東京 🇯🇵"`, `"now":"香港 · ②"`, 1)
	controller := scriptedExitPort(t, 19081, "scoped-token",
		sharedExitStep{http.MethodGet, 200, scopedExitBefore},
		sharedExitStep{http.MethodGet, 200, scopedExitBefore},
		sharedExitStep{http.MethodGet, 200, scopedExitBefore},
		sharedExitStep{http.MethodPut, 204, `{"name":"香港 · ②"}`},
		sharedExitStep{http.MethodGet, 200, after},
	)
	controller.scoped = true
	ordinary := scriptedExitPort(t, 19082, "ordinary-token")
	queries := 0
	exits := newExitPortControls(map[int]*sharedExit{19081: controller, 19082: ordinary}, func(_ context.Context, managed, scoped map[int]bool) ([]exitPortRow, error) {
		queries++
		require.Equal(t, map[int]bool{19082: true}, managed)
		require.Equal(t, map[int]bool{19081: true}, scoped)
		return []exitPortRow{scopedControlRow(19081), portControlRow(19082)}, nil
	})
	w := portControlCall(exits.get, "19081", http.MethodGet, "")
	require.JSONEq(t, `{"available":true,"port":19081,"selected":"東京 🇯🇵","choices":["東京 🇯🇵","香港 · ②"],"allowed_hosts":["example.com"]}`, w.Body.String())
	w = portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"available":true,"port":19081,"selected":"香港 · ②","choices":["東京 🇯🇵","香港 · ②"],"allowed_hosts":["example.com"]}`, w.Body.String())
	require.Equal(t, 3, queries)
}

func TestExitPortScopedMissingOrChangedProofNeverWrites(t *testing.T) {
	for _, tc := range []struct{ name, reply string }{
		{"missing all proof", sharedExitBefore},
		{"missing scope", strings.Replace(scopedExitBefore, `"scope":"ordinary_https_only",`, "", 1)},
		{"missing port", strings.Replace(scopedExitBefore, `"data_port":19081,`, "", 1)},
		{"missing hosts", strings.Replace(scopedExitBefore, `,"allowed_hosts":["example.com"]`, "", 1)},
		{"wrong scope", strings.Replace(scopedExitBefore, "ordinary_https_only", "ordinary", 1)},
		{"obsolete scope", strings.Replace(scopedExitBefore, "ordinary_https_only", "ordinary_test_only", 1)},
		{"wrong port", strings.Replace(scopedExitBefore, "19081", "19082", 1)},
		{"string port", strings.Replace(scopedExitBefore, `19081`, `"19081"`, 1)},
		{"decimal port", strings.Replace(scopedExitBefore, `19081`, `19081.0`, 1)},
		{"changed host", strings.Replace(scopedExitBefore, `example.com`, `account.invalid`, 1)},
		{"additional host", strings.Replace(scopedExitBefore, `["example.com"]`, `["example.com","account.invalid"]`, 1)},
		{"duplicate host", strings.Replace(scopedExitBefore, `["example.com"]`, `["example.com","example.com"]`, 1)},
		{"host case", strings.Replace(scopedExitBefore, `example.com`, `EXAMPLE.com`, 1)},
		{"wildcard host", strings.Replace(scopedExitBefore, `example.com`, `*.example.com`, 1)},
		{"host port", strings.Replace(scopedExitBefore, `example.com`, `example.com:443`, 1)},
		{"null hosts", strings.Replace(scopedExitBefore, `["example.com"]`, `null`, 1)},
		{"empty hosts", strings.Replace(scopedExitBefore, `["example.com"]`, `[]`, 1)},
		{"duplicate scope", strings.Replace(scopedExitBefore, `"scope":`, `"scope":"account","scope":`, 1)},
		{"wrong case key", strings.Replace(scopedExitBefore, `"scope":`, `"Scope":`, 1)},
		{"extra destination", strings.Replace(scopedExitBefore, `"scope":`, `"host":"account.invalid","scope":`, 1)},
		{"trailing JSON", scopedExitBefore + `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, phase := range []string{"initial", "prewrite"} {
				t.Run(phase, func(t *testing.T) {
					steps := []sharedExitStep{}
					if phase == "prewrite" {
						steps = append(steps, sharedExitStep{http.MethodGet, 200, scopedExitBefore})
					}
					steps = append(steps, sharedExitStep{http.MethodGet, 200, tc.reply})
					controller := scriptedExitPort(t, 19081, "scoped-token", steps...)
					controller.scoped = true
					exits := newExitPortControls(map[int]*sharedExit{19081: controller}, portControlRows(scopedControlRow(19081)))
					w := portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
					require.Equal(t, http.StatusServiceUnavailable, w.Code)
					require.JSONEq(t, `{"error":"unavailable"}`, w.Body.String())
				})
			}
		})
	}
}

func TestExitPortScopedReadbackMustRetainProof(t *testing.T) {
	controller := scriptedExitPort(t, 19081, "scoped-token",
		sharedExitStep{http.MethodGet, 200, scopedExitBefore},
		sharedExitStep{http.MethodGet, 200, scopedExitBefore},
		sharedExitStep{http.MethodPut, 204, `{"name":"香港 · ②"}`},
		sharedExitStep{http.MethodGet, 200, sharedExitAfter},
	)
	controller.scoped = true
	exits := newExitPortControls(map[int]*sharedExit{19081: controller}, portControlRows(scopedControlRow(19081)))
	w := portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.JSONEq(t, `{"error":"unavailable"}`, w.Body.String())
}

func TestExitPortScopedAndOrdinaryPermissionsCannotSubstitute(t *testing.T) {
	for _, tc := range []struct {
		name, control, listener, reason string
		scoped, registered              bool
		status                          int
	}{
		{"account dedicated unregistered", exitPortFixed, "listening", exitPortFixed, false, false, 403},
		{"scope row not enabled", exitPortScoped, "listening", exitPortUnmanaged, false, false, 403},
		{"ordinary cannot claim scope", exitPortScoped, "listening", exitPortUnmanaged, false, true, 403},
		{"scope cannot claim ordinary", "managed", "listening", exitPortUnmanaged, true, true, 403},
		{"scope not attested by inventory", exitPortFixed, "listening", exitPortFixed, true, true, 403},
		{"ordinary fixed", exitPortFixed, "listening", exitPortFixed, false, true, 403},
		{"scope no listener", exitPortScoped, "not_listening", sharedExitUnavailable, true, true, 503},
		{"scope unknown listener", exitPortScoped, "unknown", sharedExitUnavailable, true, true, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controllers := map[int]*sharedExit{}
			if tc.registered {
				controller := scriptedExitPort(t, 19081, "never-read")
				controller.scoped = tc.scoped
				controller.token = func() (string, bool) { t.Fatal("permission gate must precede token access"); return "", false }
				controllers[19081] = controller
			}
			row := scopedControlRow(19081)
			row.Control, row.Listener = tc.control, tc.listener
			exits := newExitPortControls(controllers, portControlRows(row))
			w := portControlCall(exits.get, "19081", http.MethodGet, "")
			require.JSONEq(t, fmt.Sprintf(`{"available":false,"port":19081,"selected":"","choices":[],"reason":%q}`, tc.reason), w.Body.String())
			w = portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
			require.Equal(t, tc.status, w.Code)
			require.JSONEq(t, fmt.Sprintf(`{"error":%q}`, tc.reason), w.Body.String())
		})
	}
}

func TestExitPortScopedRequestsCannotSelectAccountSiteOrHost(t *testing.T) {
	controller := scriptedExitPort(t, 19081, "never-read")
	controller.scoped = true
	exits := newExitPortControls(map[int]*sharedExit{19081: controller}, portControlRows(scopedControlRow(19081)))
	for _, extra := range []string{`"account":123`, `"site":"account.invalid"`, `"host":"example.com"`, `"url":"https://example.com"`, `"socket":"/tmp/socket"`} {
		body := strings.TrimSuffix(sharedExitChange, "}") + "," + extra + "}"
		w := portControlCall(exits.selectNode, "19081", http.MethodPost, body)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.JSONEq(t, `{"error":"invalid_request"}`, w.Body.String())
	}
}

func TestExitPortScopedControllersNeverShareAttestationsOrSelection(t *testing.T) {
	otherProof := strings.ReplaceAll(scopedExitBefore, "19081", "19082")
	first := scriptedExitPort(t, 19081, "first-token", sharedExitStep{http.MethodGet, 200, scopedExitBefore})
	second := scriptedExitPort(t, 19082, "second-token", sharedExitStep{http.MethodGet, 200, otherProof})
	first.scoped, second.scoped = true, true
	exits := newExitPortControls(map[int]*sharedExit{19081: first, 19082: second}, portControlRows(scopedControlRow(19081), scopedControlRow(19082)))
	for _, port := range []string{"19081", "19082"} {
		w := portControlCall(exits.get, port, http.MethodGet, "")
		require.Equal(t, http.StatusOK, w.Code)
		require.JSONEq(t, fmt.Sprintf(`{"available":true,"port":%s,"selected":"東京 🇯🇵","choices":["東京 🇯🇵","香港 · ②"],"allowed_hosts":["example.com"]}`, port), w.Body.String())
	}
	require.NotEqual(t, first.gate, second.gate)
}

func TestExitPortApprovedHostsManifestValidation(t *testing.T) {
	hosts, ok := decodeApprovedExitHosts([]byte(`["b.example.com","example.com","a.example.com"]`))
	require.True(t, ok)
	require.Equal(t, []string{"a.example.com", "b.example.com", "example.com"}, hosts)
	for _, raw := range []string{
		`null`, `[]`, `{}`, `["example.com", "example.com"]`, `["example.com"] {}`,
		`["Example.com"]`, `["example.com."]`, `["*.example.com"]`, `["https://example.com"]`,
		`["example.com:443"]`, `["user@example.com"]`, `["127.0.0.1"]`, `["10.0.0.1"]`, `["::1"]`,
		`["localhost"]`, `["host.local"]`, `["host.internal"]`, `["host.localhost"]`, `["home.arpa"]`,
		`["host.invalid"]`, `["host.test"]`, `["host.onion"]`, `["host.lan"]`, `["host.home"]`,
		`["-host.com"]`, `["host-.com"]`, `["host..com"]`, `["host_name.com"]`, `["host.123"]`,
		`[" host.com"]`, `["host.com "]`, `["host.com\n"]`, `["例子.com"]`, `[null]`,
		`["` + strings.Repeat("a", 64) + `.com"]`,
		`["example.com"]` + strings.Repeat(" ", 4096),
	} {
		hosts, ok := decodeApprovedExitHosts([]byte(raw))
		require.False(t, ok, raw)
		require.Empty(t, hosts, raw)
	}
	tooMany := make([]string, 17)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("host%d.example.com", i)
	}
	require.False(t, canonicalExitHosts(tooMany))
}

func TestExitPortScopedProofMustMatchEntireApprovedHostSet(t *testing.T) {
	proof := strings.Replace(scopedExitBefore, `["example.com"]`, `["b.example.com","example.com","a.example.com"]`, 1)
	for _, tc := range []struct {
		name string
		hosts []string
		valid bool
		wantAvailable bool
	}{
		{"equal set different order", []string{"example.com", "a.example.com", "b.example.com"}, true, true},
		{"missing manifest", nil, false, false},
		{"empty manifest", nil, true, false},
		{"manifest subset", []string{"example.com"}, true, false},
		{"manifest superset", []string{"example.com", "a.example.com", "b.example.com", "c.example.com"}, true, false},
		{"manifest changed host", []string{"example.com", "a.example.com", "c.example.com"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := scriptedExitPort(t, 19081, "scoped-token", sharedExitStep{http.MethodGet, 200, proof})
			controller.scoped = true
			controller.approvedHosts = func() ([]string, bool) { return tc.hosts, tc.valid }
			exits := newExitPortControls(map[int]*sharedExit{19081: controller}, portControlRows(scopedControlRow(19081)))
			w := portControlCall(exits.get, "19081", http.MethodGet, "")
			require.Contains(t, w.Body.String(), fmt.Sprintf(`"available":%t`, tc.wantAvailable))
			if tc.wantAvailable {
				require.Contains(t, w.Body.String(), `"allowed_hosts":["a.example.com","b.example.com","example.com"]`)
			} else {
				require.NotContains(t, w.Body.String(), `allowed_hosts`)
			}
		})
	}
}

func TestExitPortScopedManifestChangeBeforeWriteRejects(t *testing.T) {
	controller := scriptedExitPort(t, 19081, "scoped-token",
		sharedExitStep{http.MethodGet, 200, scopedExitBefore},
		sharedExitStep{http.MethodGet, 200, scopedExitBefore},
	)
	controller.scoped = true
	reads := 0
	controller.approvedHosts = func() ([]string, bool) {
		reads++
		if reads == 1 {
			return []string{"example.com"}, true
		}
		return []string{"other.example.com"}, true
	}
	exits := newExitPortControls(map[int]*sharedExit{19081: controller}, portControlRows(scopedControlRow(19081)))
	w := portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.JSONEq(t, `{"error":"unavailable"}`, w.Body.String())
	require.Equal(t, 2, reads)
}

func TestExitPortScopedCanonicalProofDoesNotControlFixedAlias(t *testing.T) {
	controller := scriptedExitPort(t, 19081, "scoped-token",
		sharedExitStep{http.MethodGet, 200, scopedExitBefore},
		sharedExitStep{http.MethodGet, 200, scopedExitBefore},
		sharedExitStep{http.MethodPut, 204, `{"name":"香港 · ②"}`},
		sharedExitStep{http.MethodGet, 200, strings.Replace(scopedExitBefore, `"now":"東京 🇯🇵"`, `"now":"香港 · ②"`, 1)},
	)
	controller.scoped = true
	alias := exitPortRow{Address: "localhost:19081", Port: 19081, Control: exitPortFixed, Listener: "listening"}
	exits := newExitPortControls(map[int]*sharedExit{19081: controller}, portControlRows(alias, scopedControlRow(19081)))
	w := portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
	require.Equal(t, http.StatusOK, w.Code)
	// An alias alone cannot be used as proof for the private canonical socket.
	exits = newExitPortControls(map[int]*sharedExit{19081: controller}, portControlRows(alias))
	w = portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
	require.Equal(t, http.StatusForbidden, w.Code)
}

func TestExitPortStrictProxyGuardUsesRegisteredScope(t *testing.T) {
	scope := accountExitScope{ordinary: map[int]bool{19081: true}}
	for _, raw := range []string{
		"http://127.0.0.1:19081", "socks5://127.0.0.2:19081", "http://127.255.255.254:19081",
		"http://localhost:19081", "http://LOCALHOST.:19081", "http://user:private@localhost:19081",
		"http://[::1]:19081", "socks5://[::ffff:127.0.0.1]:19081", "http://127.0.0.1:019081",
		"http://proxy.example.com:19081", "http://localhost.example.com:19081",
	} {
		require.ErrorIs(t, scope.validateTransport(raw), errStrictExitReserved)
		require.NoError(t, (accountExitScope{}).validateTransport(raw))
	}
	for _, raw := range []string{"http://127.0.0.1:7979", "http://localhost:19082", "http://[::1]:19082", "http://192.0.2.1:19081", "http://127.0.0.1", "http://[::1]"} {
		require.NoError(t, scope.validateTransport(raw))
	}
	// A valid older private address does not need to be a selectable preset.
	require.ErrorIs(t, scope.validateTransport("http://[::1%25lo]:19081"), errStrictExitReserved)
	require.NoError(t, (accountExitScope{}).validateTransport("http://[::1%25lo]:19081"))
	for _, raw := range []string{"", "://invalid", "http://localhost:not-port"} {
		require.ErrorIs(t, scope.validateTransport(raw), errStrictExitInvalid)
	}
}
