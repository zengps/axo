package axo

import (
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/user"
)

const (
	sharedExitFixtureToken = "dedicated-test-bearer"
	sharedExitBefore       = `{"type":"Selector","now":"東京 🇯🇵","all":["東京 🇯🇵","香港 · ②"]}`
	sharedExitAfter        = `{"type":"Selector","now":"香港 · ②","all":["東京 🇯🇵","香港 · ②"]}`
	sharedExitChange       = `{"node":"香港 · ②","expected":"東京 🇯🇵"}`
	sharedExitOffline      = `{"available":false,"port":7979,"selected":"","choices":[],"reason":"unavailable"}`
)

type sharedExitTestTransport func(*http.Request) (*http.Response, error)

func (f sharedExitTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type sharedExitStep struct {
	method string
	status int
	body   string
}

// An exact transcript: an unexpected PUT, redirect, probe or missing read-back
// fails the test without ever creating a listener or touching the real socket.
func scriptedSharedExit(t *testing.T, steps ...sharedExitStep) *sharedExit {
	t.Helper()
	i := 0
	t.Cleanup(func() { require.Equal(t, len(steps), i, "controller call count") })
	return newExitController(sharedExitPort, sharedExitTestTransport(func(r *http.Request) (*http.Response, error) {
		t.Helper()
		require.Less(t, i, len(steps), "unexpected controller call")
		step := steps[i]
		i++
		require.Equal(t, step.method, r.Method)
		require.Equal(t, "http://localhost/proxies/AXO-SHARED", r.URL.String())
		require.Equal(t, "Bearer "+sharedExitFixtureToken, r.Header.Get("Authorization"))
		if r.Method == http.MethodPut {
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			b, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, r.Body.Close())
			require.JSONEq(t, `{"name":"香港 · ②"}`, string(b))
		} else {
			require.Nil(t, r.Body)
		}
		header := make(http.Header)
		if step.status == http.StatusFound {
			header.Set("Location", "http://not-control.invalid/sensitive")
		}
		return &http.Response{StatusCode: step.status, Header: header, ContentLength: -1, Body: io.NopCloser(strings.NewReader(step.body))}, nil
	}), func() (string, bool) { return sharedExitFixtureToken, true })
}

func sharedExitCall(handler gin.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, "/", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	handler(c)
	return w
}

func TestSharedExitRegisteredBehindOwnerAndExplicitOptIn(t *testing.T) {
	t.Setenv("AXO_SHARED_EXIT_ENABLED", "true") // only the literal 1 opts in
	t.Setenv("AXO_MANAGED_EXIT_PORTS", "")
	t.Setenv("AXO_SCOPED_EXIT_PORTS", "")
	router := gin.New()
	var actor *ent.User
	router.Use(func(c *gin.Context) {
		if actor != nil {
			c.Request = c.Request.WithContext(contexts.WithUser(c.Request.Context(), actor))
		}
		c.Next()
	})
	RegisterRoutes(router.Group("/admin/axo"), nil, nil, nil)
	for _, gate := range []struct {
		actor  *ent.User
		status int
	}{
		{nil, http.StatusUnauthorized},
		{&ent.User{Status: user.StatusActivated}, http.StatusForbidden},
		{&ent.User{IsOwner: true, Status: user.StatusDeactivated}, http.StatusForbidden},
	} {
		actor = gate.actor
		restRequest(t, router, http.MethodGet, "/exit-ports", nil, gate.status)
		restRequest(t, router, http.MethodGet, "/exit-ports/7979/node", nil, gate.status)
		restRequest(t, router, http.MethodPost, "/exit-ports/7979/select", nil, gate.status)
	}
	actor = &ent.User{IsOwner: true, Status: user.StatusActivated}
	w := restRequest(t, router, http.MethodGet, "/exit-ports/7979/node", nil, http.StatusOK)
	require.JSONEq(t, `{"available":false,"port":7979,"selected":"","choices":[],"reason":"unavailable"}`, w.Body.String())
	w = restRequest(t, router, http.MethodPost, "/exit-ports/7979/select", nil, http.StatusServiceUnavailable)
	require.JSONEq(t, `{"error":"unavailable"}`, w.Body.String())
	for _, legacy := range []struct{ method, path string }{{http.MethodGet, "/shared-exit"}, {http.MethodPost, "/shared-exit/select"}} {
		w = httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(legacy.method, "/admin/axo"+legacy.path, nil))
		require.Equal(t, http.StatusNotFound, w.Code)
	}
	t.Setenv("AXO_SHARED_EXIT_ENABLED", "1")
	require.Equal(t, runtime.GOOS == "linux", configuredSharedExit() != nil) // no I/O
}

func TestSharedExitProjectsOnlySafeNamesInControllerOrder(t *testing.T) {
	selector := `{"type":"Selector","now":"香港 · ②","all":["東京 🇯🇵","DIRECT","reject","REJECT-DROP","COMPATIBLE","PASS","GLOBAL","AXO-SHARED","香港 · ②","東京 🇯🇵","","bad\u000aname","bad\u202elabel","ss://u:pw@private.invalid/sub","u:pw@private.invalid","file:/private/path","data:text/plain,private","` + sharedExitFixtureToken + `","` + strings.Repeat("長", 257) + `"],"provider":{"secret":"never-return","url":"https://private.invalid"}}`
	s := scriptedSharedExit(t, sharedExitStep{http.MethodGet, 200, selector})
	w := sharedExitCall(s.get, http.MethodGet, "")
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"available":true,"port":7979,"selected":"香港 · ②","choices":["東京 🇯🇵","香港 · ②"]}`, w.Body.String())
}

func TestSharedExitUnavailableDoesNotExposeControllerDetails(t *testing.T) {
	for _, tc := range []struct {
		name string
		step sharedExitStep
	}{
		{"redirect", sharedExitStep{http.MethodGet, 302, `sensitive controller details`}},
		{"denied", sharedExitStep{http.MethodGet, 401, `sensitive controller details`}},
		{"not selector", sharedExitStep{http.MethodGet, 200, `{"type":"URLTest","now":"A","all":["A"]}`}},
		{"unsafe current", sharedExitStep{http.MethodGet, 200, `{"type":"Selector","now":"DIRECT","all":["DIRECT","A"]}`}},
		{"malformed", sharedExitStep{http.MethodGet, 200, sharedExitBefore + ` {}`}},
		{"oversize stream", sharedExitStep{http.MethodGet, 200, sharedExitBefore + strings.Repeat(" ", sharedExitMaxReply)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := scriptedSharedExit(t, tc.step)
			w := sharedExitCall(s.get, http.MethodGet, "")
			require.Equal(t, http.StatusOK, w.Code)
			require.JSONEq(t, sharedExitOffline, w.Body.String())
		})
	}
	t.Run("no bearer never contacts controller", func(t *testing.T) {
		s := scriptedSharedExit(t)
		s.token = func() (string, bool) { return "", false }
		w := sharedExitCall(s.get, http.MethodGet, "")
		require.Equal(t, http.StatusOK, w.Code)
		require.JSONEq(t, sharedExitOffline, w.Body.String())
		w = sharedExitCall(s.selectNode, http.MethodPost, sharedExitChange)
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		require.JSONEq(t, `{"error":"unavailable"}`, w.Body.String())
	})
}

func TestSharedExitRejectsInvalidAndStaleSelectionsWithoutWrite(t *testing.T) {
	live := []sharedExitStep{{http.MethodGet, 200, sharedExitBefore}}
	for _, tc := range []struct {
		name, request, reason string
		status                int
		steps                 []sharedExitStep
	}{
		{"missing expected", `{"node":"A"}`, "invalid_request", 400, nil},
		{"null expected", `{"node":"A","expected":null}`, "invalid_request", 400, nil},
		{"wrong case", `{"Node":"A","expected":"B"}`, "invalid_request", 400, nil},
		{"duplicate key", `{"node":"A","expected":"B","node":"C"}`, "invalid_request", 400, nil},
		{"unknown field", `{"node":"A","expected":"B","url":"https://bad.invalid"}`, "invalid_request", 400, nil},
		{"trailing JSON", sharedExitChange + ` {}`, "invalid_request", 400, nil},
		{"builtin", `{"node":"DIRECT","expected":"東京 🇯🇵"}`, "invalid_node", 400, nil},
		{"absent from live choices", `{"node":"未授权","expected":"東京 🇯🇵"}`, "invalid_node", 400, live},
		{"stale expected", `{"node":"香港 · ②","expected":"旧节点"}`, "conflict", 409, live},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := scriptedSharedExit(t, tc.steps...)
			w := sharedExitCall(s.selectNode, http.MethodPost, tc.request)
			require.Equal(t, tc.status, w.Code)
			require.JSONEq(t, `{"error":"`+tc.reason+`"}`, w.Body.String())
		})
	}
}

func TestSharedExitSelectionRequiresMatchingReadback(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		readback       sharedExitStep
		status         int
	}{
		{"confirmed", `{"available":true,"port":7979,"selected":"香港 · ②","choices":["東京 🇯🇵","香港 · ②"]}`, sharedExitStep{http.MethodGet, 200, sharedExitAfter}, 200},
		{"different node", `{"error":"conflict"}`, sharedExitStep{http.MethodGet, 200, sharedExitBefore}, 409},
		{"readback failed", `{"error":"unavailable"}`, sharedExitStep{http.MethodGet, 502, `sensitive failure`}, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := scriptedSharedExit(t,
				sharedExitStep{http.MethodGet, 200, sharedExitBefore},
				sharedExitStep{http.MethodPut, 204, ""},
				tc.readback,
			)
			w := sharedExitCall(s.selectNode, http.MethodPost, sharedExitChange)
			require.Equal(t, tc.status, w.Code)
			require.JSONEq(t, tc.response, w.Body.String())
		})
	}
}
