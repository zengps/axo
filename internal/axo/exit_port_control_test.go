package axo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func portControlRow(port int) exitPortRow {
	return exitPortRow{Address: fmt.Sprintf("127.0.0.1:%d", port), Port: port, Control: "managed", Listener: "listening"}
}

func portControlRows(rows ...exitPortRow) func(context.Context, map[int]bool, map[int]bool) ([]exitPortRow, error) {
	return func(context.Context, map[int]bool, map[int]bool) ([]exitPortRow, error) { return rows, nil }
}

func portControlCall(handler gin.HandlerFunc, port, method, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "port", Value: port}}
	c.Request = httptest.NewRequest(method, "/", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	handler(c)
	return w
}

// Each transcript belongs to one transport and credential. Any cross-port call,
// extra write, redirect or missing readback fails without using a real socket.
func scriptedExitPort(t *testing.T, port int, token string, steps ...sharedExitStep) *sharedExit {
	t.Helper()
	i := 0
	t.Cleanup(func() { require.Equal(t, len(steps), i, "port %d controller calls", port) })
	controller := newExitController(port, sharedExitTestTransport(func(r *http.Request) (*http.Response, error) {
		t.Helper()
		require.Less(t, i, len(steps), "unexpected call to port %d", port)
		step := steps[i]
		i++
		require.Equal(t, step.method, r.Method)
		require.Equal(t, sharedExitURL, r.URL.String())
		require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		body := step.body
		if r.Method == http.MethodPut {
			actual, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.JSONEq(t, body, string(actual))
			body = ""
		} else {
			require.Nil(t, r.Body)
		}
		return &http.Response{StatusCode: step.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}), func() (string, bool) { return token, true })
	controller.approvedHosts = func() ([]string, bool) { return []string{"example.com"}, true }
	return controller
}

func TestExitPortExplicitRegistrationAndCanonicalPorts(t *testing.T) {
	ports, ok := managedExitPorts("19081,19082")
	require.True(t, ok)
	require.Equal(t, []int{19081, 19082}, ports)
	ports, ok = managedExitPorts("")
	require.True(t, ok)
	require.Empty(t, ports)
	for _, raw := range []string{"19081,", ",19081", "19081,19081", " 19081", "19081, 19082", "+19081", "019081", "0", "65536", "-1", "19081\n", "127.0.0.1:19081", "https://host:19081", "/tmp/socket", "19081,7979"} {
		ports, ok = managedExitPorts(raw)
		require.False(t, ok, raw)
		require.Empty(t, ports, raw)
	}
	socket, token := exitPortPaths(19081)
	require.Equal(t, "/run/axo-egress-ports/19081/controller.sock", socket)
	require.Equal(t, "/etc/axo-egress-ports/19081/control.token", token)
	otherSocket, otherToken := exitPortPaths(19082)
	require.NotEqual(t, socket, otherSocket)
	require.NotEqual(t, token, otherToken)
}

func TestExitPortIndependentControllersReturnTheirOwnSelection(t *testing.T) {
	firstBefore := `{"type":"Selector","now":"First A","all":["First A","First B"]}`
	firstAfter := `{"type":"Selector","now":"First B","all":["First A","First B"]}`
	secondBefore := `{"type":"Selector","now":"Second A","all":["Second A","Second B"]}`
	secondAfter := `{"type":"Selector","now":"Second B","all":["Second A","Second B"]}`
	first := scriptedExitPort(t, 19081, "first-token",
		sharedExitStep{http.MethodGet, 200, firstBefore},
		sharedExitStep{http.MethodPut, 204, `{"name":"First B"}`},
		sharedExitStep{http.MethodGet, 200, firstAfter},
		sharedExitStep{http.MethodGet, 200, firstAfter},
	)
	second := scriptedExitPort(t, 19082, "second-token",
		sharedExitStep{http.MethodGet, 200, secondBefore},
		sharedExitStep{http.MethodGet, 200, secondBefore},
		sharedExitStep{http.MethodPut, 204, `{"name":"Second B"}`},
		sharedExitStep{http.MethodGet, 200, secondAfter},
	)
	queries := 0
	exits := newExitPortControls(map[int]*sharedExit{19081: first, 19082: second}, func(_ context.Context, managed, scoped map[int]bool) ([]exitPortRow, error) {
		queries++
		require.Equal(t, map[int]bool{19081: true, 19082: true}, managed)
		require.Empty(t, scoped)
		return []exitPortRow{portControlRow(19081), portControlRow(19082)}, nil
	})
	require.Zero(t, queries, "registry construction must not query inventory")
	require.NotEqual(t, first.gate, second.gate)
	w := portControlCall(exits.selectNode, "19081", http.MethodPost, `{"expected":"First A","node":"First B"}`)
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"available":true,"port":19081,"selected":"First B","choices":["First A","First B"]}`, w.Body.String())
	w = portControlCall(exits.get, "19082", http.MethodGet, "")
	require.JSONEq(t, `{"available":true,"port":19082,"selected":"Second A","choices":["Second A","Second B"]}`, w.Body.String())
	w = portControlCall(exits.selectNode, "19082", http.MethodPost, `{"expected":"Second A","node":"Second B"}`)
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"available":true,"port":19082,"selected":"Second B","choices":["Second A","Second B"]}`, w.Body.String())
	w = portControlCall(exits.get, "19081", http.MethodGet, "")
	require.JSONEq(t, `{"available":true,"port":19081,"selected":"First B","choices":["First A","First B"]}`, w.Body.String())
	require.Equal(t, 6, queries, "one inventory read per GET, two per selection")
}

func TestExitPortGuardsNeverContactProtectedOrAmbiguousControllers(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		rows         []exitPortRow
		err          error
		status       int
	}{
		{"fixed", exitPortFixed, []exitPortRow{{Address: "127.0.0.1:19081", Port: 19081, Control: exitPortFixed, Listener: "listening"}}, nil, 403},
		{"unmanaged", exitPortUnmanaged, []exitPortRow{{Address: "127.0.0.1:19081", Port: 19081, Control: exitPortUnmanaged, Listener: "listening"}}, nil, 403},
		{"unknown port", exitPortUnmanaged, nil, nil, 403},
		{"other host", exitPortUnmanaged, []exitPortRow{{Address: "192.0.2.1:19081", Port: 19081, Control: "managed", Listener: "listening"}}, nil, 403},
		{"localhost alias", exitPortUnmanaged, []exitPortRow{{Address: "localhost:19081", Port: 19081, Control: "managed", Listener: "listening"}}, nil, 403},
		{"ipv6", exitPortUnmanaged, []exitPortRow{{Address: "[::1]:19081", Port: 19081, Control: "managed", Listener: "listening"}}, nil, 403},
		{"noncanonical address", exitPortUnmanaged, []exitPortRow{{Address: "127.0.0.1:019081", Port: 19081, Control: "managed", Listener: "listening"}}, nil, 403},
		{"wrong address port", exitPortUnmanaged, []exitPortRow{{Address: "127.0.0.1:19082", Port: 19081, Control: "managed", Listener: "listening"}}, nil, 403},
		{"ambiguous", exitPortUnmanaged, []exitPortRow{portControlRow(19081), {Address: "[::1]:19081", Port: 19081, Control: "managed", Listener: "listening"}}, nil, 403},
		{"fixed sibling", exitPortFixed, []exitPortRow{portControlRow(19081), {Address: "localhost:19081", Port: 19081, Control: exitPortFixed, Listener: "listening"}}, nil, 403},
		{"not listening", sharedExitUnavailable, []exitPortRow{{Address: "127.0.0.1:19081", Port: 19081, Control: "managed", Listener: "not_listening"}}, nil, 503},
		{"unknown listener", sharedExitUnavailable, []exitPortRow{{Address: "127.0.0.1:19081", Port: 19081, Control: "managed", Listener: "unknown"}}, nil, 503},
		{"inventory failed", sharedExitUnavailable, nil, errors.New("private database failure"), 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := scriptedExitPort(t, 19081, "never-read")
			controller.token = func() (string, bool) { t.Fatal("guard must run before credential access"); return "", false }
			exits := newExitPortControls(map[int]*sharedExit{19081: controller}, func(context.Context, map[int]bool, map[int]bool) ([]exitPortRow, error) { return tc.rows, tc.err })
			w := portControlCall(exits.get, "19081", http.MethodGet, "")
			require.Equal(t, http.StatusOK, w.Code)
			require.JSONEq(t, fmt.Sprintf(`{"available":false,"port":19081,"selected":"","choices":[],"reason":%q}`, tc.reason), w.Body.String())
			w = portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
			require.Equal(t, tc.status, w.Code)
			require.JSONEq(t, fmt.Sprintf(`{"error":%q}`, tc.reason), w.Body.String())
		})
	}
}

func TestExitPortUnregisteredAndInvalidRequestsCannotBorrowSharedController(t *testing.T) {
	controller := scriptedSharedExit(t)
	exits := newExitPortControls(map[int]*sharedExit{sharedExitPort: controller}, portControlRows(portControlRow(sharedExitPort), portControlRow(19081)))
	for _, raw := range []string{"019081", "+19081", "0", "65536", "127.0.0.1:19081", "19081 ", "19081\n"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			handler := exits.get
			if method == http.MethodPost {
				handler = exits.selectNode
			}
			w := portControlCall(handler, raw, method, sharedExitChange)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.JSONEq(t, `{"error":"invalid_port"}`, w.Body.String())
		}
	}
	for _, port := range []string{"19081", "19082", "18082", "18083", "18084"} {
		w := portControlCall(exits.get, port, http.MethodGet, "")
		require.JSONEq(t, fmt.Sprintf(`{"available":false,"port":%s,"selected":"","choices":[],"reason":"unmanaged"}`, port), w.Body.String())
		w = portControlCall(exits.selectNode, port, http.MethodPost, sharedExitChange)
		require.Equal(t, http.StatusForbidden, w.Code)
	}
	// These numbers alone imply no authority or prohibition: live account usage
	// decides, even when a host administrator registered a private controller.
	for _, port := range []int{18082, 18083, 18084} {
		ports, ok := managedExitPorts(fmt.Sprint(port))
		require.True(t, ok)
		require.Equal(t, []int{port}, ports)
		row := portControlRow(port)
		row.Control = exitPortFixed
		blocked := newExitPortControls(map[int]*sharedExit{port: scriptedExitPort(t, port, "blocked")}, portControlRows(row))
		require.True(t, blocked.managed[port])
		w := portControlCall(blocked.selectNode, fmt.Sprint(port), http.MethodPost, sharedExitChange)
		require.Equal(t, http.StatusForbidden, w.Code)
		require.JSONEq(t, `{"error":"account_fixed"}`, w.Body.String())
	}
	mismatched := newExitPortControls(map[int]*sharedExit{19081: controller}, portControlRows(portControlRow(19081)))
	require.Empty(t, mismatched.controllers, "a registry key cannot relabel the shared controller")
}

func TestExitPortRevalidatesOwnershipImmediatelyBeforeWrite(t *testing.T) {
	for _, reason := range []string{exitPortFixed, exitPortUnmanaged, sharedExitUnavailable} {
		t.Run(reason, func(t *testing.T) {
			controller := scriptedExitPort(t, 19081, "private-token", sharedExitStep{http.MethodGet, 200, sharedExitBefore})
			queries := 0
			exits := newExitPortControls(map[int]*sharedExit{19081: controller}, func(context.Context, map[int]bool, map[int]bool) ([]exitPortRow, error) {
				queries++
				row := portControlRow(19081)
				if queries == 2 {
					if reason == sharedExitUnavailable {
						return nil, errors.New("inventory became unavailable")
					}
					row.Control = reason
				}
				return []exitPortRow{row}, nil
			})
			w := portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
			status := http.StatusForbidden
			if reason == sharedExitUnavailable {
				status = http.StatusServiceUnavailable
			}
			require.Equal(t, status, w.Code)
			require.JSONEq(t, fmt.Sprintf(`{"error":%q}`, reason), w.Body.String())
			require.Equal(t, 2, queries)
		})
	}
}

func TestExitPortSelectionConflictAndUnavailableNeverReportSuccess(t *testing.T) {
	for _, tc := range []struct {
		name, body, reason string
		steps              []sharedExitStep
		status             int
	}{
		{"stale", `{"expected":"Old","node":"香港 · ②"}`, sharedExitConflict, []sharedExitStep{{http.MethodGet, 200, sharedExitBefore}}, 409},
		{"foreign choice", `{"expected":"東京 🇯🇵","node":"Other port"}`, sharedExitInvalidNode, []sharedExitStep{{http.MethodGet, 200, sharedExitBefore}}, 400},
		{"client path", `{"expected":"東京 🇯🇵","node":"香港 · ②","socket":"/tmp/control.sock"}`, "invalid_request", nil, 400},
		{"controller offline", sharedExitChange, sharedExitUnavailable, []sharedExitStep{{http.MethodGet, 503, "private details"}}, 503},
		{"readback failed", sharedExitChange, sharedExitUnavailable, []sharedExitStep{{http.MethodGet, 200, sharedExitBefore}, {http.MethodPut, 204, `{"name":"香港 · ②"}`}, {http.MethodGet, 503, "private details"}}, 503},
		{"readback disagrees", sharedExitChange, sharedExitConflict, []sharedExitStep{{http.MethodGet, 200, sharedExitBefore}, {http.MethodPut, 204, `{"name":"香港 · ②"}`}, {http.MethodGet, 200, sharedExitBefore}}, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := scriptedExitPort(t, 19081, "first-token", tc.steps...)
			second := scriptedExitPort(t, 19082, "second-token")
			exits := newExitPortControls(map[int]*sharedExit{19081: first, 19082: second}, portControlRows(portControlRow(19081), portControlRow(19082)))
			w := portControlCall(exits.selectNode, "19081", http.MethodPost, tc.body)
			require.Equal(t, tc.status, w.Code)
			require.JSONEq(t, fmt.Sprintf(`{"error":%q}`, tc.reason), w.Body.String())
		})
	}
}

func TestExitPortGatesArePerControllerAndSharedAcrossRoutes(t *testing.T) {
	first := scriptedExitPort(t, 19081, "first-token")
	second := scriptedExitPort(t, 19082, "second-token", sharedExitStep{http.MethodGet, 200, sharedExitBefore})
	controllers := map[int]*sharedExit{19081: first, 19082: second}
	rows := portControlRows(portControlRow(19081), portControlRow(19082))
	exits := newExitPortControls(controllers, rows)
	another := newExitPortControls(controllers, rows)
	require.Equal(t, exits.controllers[19081].gate, another.controllers[19081].gate)
	first.gate <- struct{}{}
	defer func() { <-first.gate }()
	w := portControlCall(exits.get, "19082", http.MethodGet, "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"available":true`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, reason := exits.controllers[19081].control(ctx, nil)
	require.Equal(t, sharedExitUnavailable, reason)
}

func TestExitPortDefaultControllerCannotBypassCurrentAccountGuard(t *testing.T) {
	controller := scriptedSharedExit(t,
		sharedExitStep{http.MethodGet, 200, sharedExitBefore},
		sharedExitStep{http.MethodGet, 200, sharedExitBefore},
		sharedExitStep{http.MethodPut, 204, ""},
		sharedExitStep{http.MethodGet, 200, sharedExitAfter},
	)
	row := portControlRow(sharedExitPort)
	exits := newExitPortControls(map[int]*sharedExit{sharedExitPort: controller}, func(context.Context, map[int]bool, map[int]bool) ([]exitPortRow, error) { return []exitPortRow{row}, nil })
	w := portControlCall(exits.get, "7979", http.MethodGet, "")
	require.JSONEq(t, `{"available":true,"port":7979,"selected":"東京 🇯🇵","choices":["東京 🇯🇵","香港 · ②"]}`, w.Body.String())
	w = portControlCall(exits.selectNode, "7979", http.MethodPost, sharedExitChange)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"port":7979`)
	row.Control = exitPortFixed
	w = portControlCall(exits.get, "7979", http.MethodGet, "")
	require.JSONEq(t, `{"available":false,"port":7979,"selected":"","choices":[],"reason":"account_fixed"}`, w.Body.String())
	w = portControlCall(exits.selectNode, "7979", http.MethodPost, sharedExitChange)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.JSONEq(t, `{"error":"account_fixed"}`, w.Body.String())
}
