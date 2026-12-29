package axo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestProxyTrafficMonthBoundaryAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l := openTrafficLedger(path)
	cut := time.Date(2027, 1, 1, 0, 0, 0, 0, trafficZone).UTC()
	before := cut.Add(-time.Nanosecond)
	l.add(before, 5, 7, 0)
	v := l.view(cut, "")
	require.Equal(t, "2027-01", v.Month)
	require.Empty(t, v.Rows)
	require.Equal(t, []string{"2027-01", "2026-12"}, v.Months)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				l.add(cut, 5, 0, 11)
				l.add(before, 5, 2, 1)
			}
		})
	}
	wg.Wait()
	l.stop()
	next := openTrafficLedger(path)
	t.Cleanup(next.stop)
	require.Equal(t, trafficBytes{Upload: 1607, Download: 800}, next.view(cut, "2026-12").Rows[0].trafficBytes)
	require.Equal(t, trafficBytes{Download: 8800}, next.view(cut, "").Rows[0].trafficBytes)
	require.True(t, v.Started.Equal(next.view(cut, "").Started))
	broken := filepath.Join(t.TempDir(), "bad.json")
	require.NoError(t, os.WriteFile(broken, []byte("{"), 0600))
	require.Nil(t, openTrafficLedger(broken))
	raw, err := os.ReadFile(broken)
	require.NoError(t, err)
	require.Equal(t, "{", string(raw))
}

func TestProxyTrafficChannelAcrossTwoExitsAndStream(t *testing.T) {
	f := restSetup(t)
	ch := restCreateChannel(t, f, "channel one", objects.ChannelCredentials{APIKeys: []string{"not-for-traffic-report"}})
	const stream = "data: {\"ok\":true}\n\ndata: [DONE]\n\n"
	serve := func(status int, body string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if body == stream {
				w.Header().Set("Content-Type", "text/event-stream")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(s.Close)
		return s
	}
	a, b := serve(502, "down"), serve(200, stream)
	ctx := context.Background()
	req := &httpclient.Request{Method: "POST", URL: "http://fixture.invalid/v1", Body: []byte("abc")}
	for i, via := range []string{a.URL, b.URL} {
		p := &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: via}
		ex := MeterChannelProxy(httpclient.NewHttpClientWithProxy(p), ch.ID, p, req.URL)
		if i == 0 {
			_, err := ex.Do(ctx, req)
			require.Error(t, err)
			continue
		}
		s, err := ex.DoStream(ctx, req)
		require.NoError(t, err)
		for s.Next() {
			_ = s.Current()
		}
		require.NoError(t, s.Close())
	}
	// A direct exchange on this same channel must not inflate proxy usage.
	p := &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}
	req.URL = a.URL
	_, err := MeterChannelProxy(httpclient.NewHttpClientWithProxy(p), ch.ID, p, req.URL).Do(ctx, req)
	require.Error(t, err)
	r := restRequest(t, f.router, "GET", "/proxy-traffic", nil, 200)
	v := restJSON[trafficView](t, r)
	require.Equal(t, []trafficRow{{ch.ID, ch.Name, trafficBytes{6, int64(4 + len(stream))}}}, v.Rows)
	require.NotContains(t, r.Body.String(), "not-for-traffic-report")
	require.NotContains(t, r.Body.String(), "127.0.0.1")
	require.Equal(t, "no-store", r.Header().Get("Cache-Control"))
	restRequest(t, f.router, "GET", "/proxy-traffic?month=2026-13", nil, 400)
	historical := restJSON[trafficView](t, restRequest(t, f.router, "GET", "/proxy-traffic?month=2000-02", nil, 200))
	require.Equal(t, "2000-02", historical.Month)
	require.Empty(t, historical.Rows)
}
