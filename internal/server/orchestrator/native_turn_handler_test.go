package orchestrator_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/server/api"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

func TestNativeTurnRecoveryHTTPHandler(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		denied bool
	}{{"json", false, false}, {"sse", true, false}, {"json_no_compact_support", false, true}, {"sse_new_session_only", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := orchestrator.NewNativeTurnHandlerFixture
			if tc.denied {
				fixture = orchestrator.NewNativeTurnDeniedHandlerFixture
			}
			o, ctx, payload, verify := fixture(t, tc.stream)
			handlers := &api.OpenAIHandlers{ResponseCompletionHandlers: api.NewChatCompletionHandlers(o)}
			router := gin.New()
			router.POST("/v1/responses", handlers.CreateResponse)
			// Replace only authentication middleware with the fixture's admitted
			// key/project. CreateResponse, the SSE writer and pipeline are real.
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				router.ServeHTTP(w, r.WithContext(ctx))
			}))
			defer gateway.Close()
			res, err := gateway.Client().Post(gateway.URL+"/v1/responses", "application/json", bytes.NewReader(payload))
			require.NoError(t, err)
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			if tc.denied {
				require.Equal(t, http.StatusBadRequest, res.StatusCode)
				require.NotContains(t, string(body), "native final answer")
				require.NotContains(t, string(body), "response.completed")
				verify()
				return
			}
			require.Equal(t, 200, res.StatusCode)
			require.Contains(t, string(body), "native final answer")
			require.NotContains(t, string(body), "session_turn_limit_exceeded")
			require.NotContains(t, string(body), "resp_failed_fixture")
			require.NotContains(t, string(body), "response.compaction")
			if tc.stream {
				require.True(t, strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream"))
				require.Regexp(t, `(?m)^event: ?response\.completed\r?$`, string(body))
			} else {
				require.True(t, strings.HasPrefix(res.Header.Get("Content-Type"), "application/json"))
			}
			verify()
		})
	}
}
