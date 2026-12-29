package axo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestExitPortUnregisteredDefaultIsReadOnly(t *testing.T) {
	exits := newExitPortControls(nil, portControlRows(portControlRow(sharedExitPort)))
	w := portControlCall(exits.get, "7979", http.MethodGet, "")
	require.JSONEq(t, `{"available":false,"port":7979,"selected":"","choices":[],"reason":"unmanaged"}`, w.Body.String())
	w = portControlCall(exits.selectNode, "7979", http.MethodPost, sharedExitChange)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.JSONEq(t, `{"error":"unmanaged"}`, w.Body.String())
}

func TestExitPortControllerTransportFailureDoesNotWrite(t *testing.T) {
	calls := 0
	controller := newExitController(19081, sharedExitTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, http.MethodGet, r.Method)
		return nil, context.DeadlineExceeded
	}), func() (string, bool) { return "private-token", true })
	exits := newExitPortControls(map[int]*sharedExit{19081: controller}, portControlRows(portControlRow(19081)))
	w := portControlCall(exits.selectNode, "19081", http.MethodPost, sharedExitChange)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.JSONEq(t, `{"error":"unavailable"}`, w.Body.String())
	require.Equal(t, 1, calls)
}

func TestExitPortDefaultRoutesReadBackSelectedNode(t *testing.T) {
	controller := scriptedSharedExit(t,
		sharedExitStep{http.MethodGet, 200, sharedExitBefore},
		sharedExitStep{http.MethodPut, 204, ""},
		sharedExitStep{http.MethodGet, 200, sharedExitAfter},
		sharedExitStep{http.MethodGet, 200, sharedExitAfter},
	)
	exits := newExitPortControls(map[int]*sharedExit{sharedExitPort: controller}, portControlRows(portControlRow(sharedExitPort)))
	router := gin.New()
	router.GET("/exit-ports/:port/node", exits.get)
	router.POST("/exit-ports/:port/select", exits.selectNode)
	request := httptest.NewRequest(http.MethodPost, "/exit-ports/7979/select", strings.NewReader(sharedExitChange))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	request = httptest.NewRequest(http.MethodGet, "/exit-ports/7979/node", nil)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var state sharedExitState
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &state))
	require.Equal(t, sharedExitPort, state.Port)
	require.Equal(t, "香港 · ②", state.Selected)
}
