package orchestrator

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

func TestNativeTurnWireDoesNotFollowOrReplay(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var first, other atomic.Int32
			outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				other.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer outside.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				first.Add(1)
				w.Header().Set("Location", outside.URL+"/v1/responses/compact")
				w.WriteHeader(status)
			}))
			defer server.Close()
			u := server.URL + "/v1/responses"
			client := nativeSingleSendClient(httpclient.NewHttpClientWithClient(server.Client()), u, u+"/compact")
			require.NotNil(t, client)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err := client.Do(ctx, &httpclient.Request{Method: "POST", URL: u, Headers: http.Header{"Authorization": {"Bearer synthetic-provider"}}, Body: []byte(`{"model":"loopback"}`)})
			require.Error(t, err)
			require.Equal(t, int32(1), first.Load())
			require.Zero(t, other.Load(), "a redirect must not forward either the bearer or the body")
			_, err = client.Do(ctx, &httpclient.Request{Method: "POST", URL: outside.URL, Body: []byte(`{}`)})
			require.Error(t, err)
			require.Zero(t, other.Load(), "even a caller with a constructed request cannot change this lease's resource")
		})
	}
}
