package axo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestProxyHealthPersistedTimerWithoutPage(t *testing.T) {
	target := proxyHealthTarget{ID: "test-id", Address: "fixture.example:443", ProxyURL: "https://user:test-password@fixture.example"}
	path := filepath.Join(t.TempDir(), "proxy-health.json")
	calls := atomic.Int32{}
	list := func(context.Context) ([]proxyHealthTarget, error) { return []proxyHealthTarget{target}, nil }
	probe := func(ctx context.Context, t proxyHealthTarget) proxyMeasurement {
		calls.Add(1)
		at := time.Now().UTC()
		return proxyMeasurement{Status: "available", IP: "203.0.113.12", Region: "JP", CheckedAt: &at}
	}
	s, err := newProxyHealthService(path, list, probe, time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(s.stop)
	r := s.snapshot([]proxyHealthTarget{target}).Rows[0]
	require.Equal(t, "unchecked", r.Status)
	require.EqualValues(t, 0, calls.Load())
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Error(t, s.setInterval(1))
	require.NoError(t, s.setInterval(15))
	require.Eventually(t, func() bool { return s.snapshot([]proxyHealthTarget{target}).Rows[0].IP == "203.0.113.12" }, time.Second, time.Millisecond)
	s.stop()
	bytes, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, `{"interval_minutes":15}`, string(bytes), "only the instance-local opt-in is persisted")
	// New process, no HTTP consumer, no immediate catch-up on restart.
	s2, err := newProxyHealthService(path, list, probe, time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(s2.stop)
	require.Eventually(t, func() bool { return s2.snapshot([]proxyHealthTarget{target}).Rows[0].Region == "JP" }, time.Second, time.Millisecond)
	require.NoError(t, s2.setInterval(0))
	require.Equal(t, 0, s2.snapshot(nil).Interval)
	before := calls.Load()
	require.Never(t, func() bool { return calls.Load() != before }, 50*time.Millisecond, time.Millisecond)
}

func TestProxyHealthRejectsOverlapReconfigurationStaleAndFailedSamples(t *testing.T) {
	f := restSetup(t)
	store, err := activeStore()
	require.NoError(t, err)
	s := store.proxyHealth
	rows := []proxyHealthTarget{{ID: "good", Address: "127.0.0.1:12345", ProxyURL: "http://user:fixture-password@127.0.0.1:12345"}, {ID: "empty", Address: "127.0.0.1:12346"}}
	var calls atomic.Int32
	started, finish := make(chan struct{}), make(chan struct{})
	s.lookup = func(context.Context) ([]proxyHealthTarget, error) { return rows, nil }
	s.measure = func(ctx context.Context, target proxyHealthTarget) proxyMeasurement {
		n := calls.Add(1)
		at := time.Now().UTC()
		if n == 1 {
			close(started)
			select {
			case <-ctx.Done():
			case <-finish:
			}
		}
		if n == 3 {
			return proxyMeasurement{Status: "unavailable", CheckedAt: &at}
		}
		return proxyMeasurement{Status: "available", IP: "203.0.113.99", Region: "GB", CheckedAt: &at}
	}
	const api = "/proxy-health"
	action := func(id string, code int) {
		restRequest(t, f.router, http.MethodPost, api+"/check", gin.H{"id": id}, code)
	}
	read := func() proxyHealthSnapshot {
		return restJSON[proxyHealthSnapshot](t, restRequest(t, f.router, "GET", api, nil, 200))
	}
	restRequest(t, f.router, "PUT", api+"/schedule", gin.H{"interval_minutes": 1}, 400)
	restRequest(t, f.router, "POST", api+"/check", gin.H{"url": "http://example.invalid"}, 400)
	require.Equal(t, "unchecked", read().Rows[0].Status)
	action("removed", 404)
	action("empty", 409)
	require.Zero(t, calls.Load())
	action("good", 202)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("check did not run")
	}
	action("good", 429)
	s.invalidatePort(12345)
	close(finish)
	require.Eventually(t, func() bool { return !s.snapshot(rows).Running }, time.Second, time.Millisecond)
	require.Equal(t, "unchecked", read().Rows[0].Status, "late result from replaced node must not reappear")
	action("good", 202)
	require.Eventually(t, func() bool { return s.snapshot(rows).Rows[0].Status == "available" && !s.snapshot(rows).Running }, time.Second, time.Millisecond)
	action("good", 429)
	rows[0].ID = "reconfigured"
	require.Empty(t, read().Rows[0].IP, "different saved proxy identity never inherits a successful sample")
	action("reconfigured", 202)
	require.Eventually(t, func() bool { return s.snapshot(rows).Rows[0].Status == "unavailable" }, time.Second, time.Millisecond)
	got := read().Rows[0]
	require.Empty(t, got.IP)
	require.Empty(t, got.Region)
	require.NotNil(t, got.CheckedAt)
	wire, err := json.Marshal(read())
	require.NoError(t, err)
	require.NotContains(t, string(wire), "fixture-password")
}

func TestProxyHealthTraceRequiresRealIPAndDoesNotFollowRedirect(t *testing.T) {
	var visits atomic.Int32
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trace":
			_, _ = w.Write([]byte("ip=203.0.113.10\nloc=DE\ncolo=SJC\n"))
		case "/unknown-loc":
			_, _ = w.Write([]byte("ip=2001:db8::1\nloc=XX\ncolo=NRT\n"))
		case "/redirect":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		case "/local":
			_, _ = w.Write([]byte("ip=127.0.0.1\nloc=JP\n"))
		default:
			visits.Add(1)
		}
	}))
	t.Cleanup(fake.Close)
	client := fake.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	read := func(path string) (string, string, error) {
		req, err := http.NewRequest(http.MethodGet, fake.URL+path, nil)
		require.NoError(t, err)
		return readProxyTrace(client, req)
	}
	ip, region, err := read("/trace")
	require.NoError(t, err)
	require.Equal(t, "203.0.113.10", ip)
	require.Equal(t, "DE", region)
	ip, region, err = read("/unknown-loc")
	require.NoError(t, err)
	require.Equal(t, "2001:db8::1", ip)
	require.Empty(t, region, "do not infer country from a datacenter name")
	_, _, err = read("/redirect")
	require.Error(t, err)
	require.Zero(t, visits.Load())
	_, _, err = read("/local")
	require.Error(t, err)
}

func TestProxyHealthEmptyProxyURLHasNoOutbound(t *testing.T) {
	require.Equal(t, proxyMeasurement{Status: "unavailable"}, measureProxy(context.Background(), proxyHealthTarget{}))
}

func TestProxyHealthRetriesTransientTransportEOFOnce(t *testing.T) {
	var hits atomic.Int32
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			hj, ok := w.(http.Hijacker)
			if ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
		}
		_, _ = w.Write([]byte("ip=203.0.113.55\nloc=SG\n"))
	}))
	t.Cleanup(fake.Close)

	res := measureProxyWith(
		t.Context(),
		proxyHealthTarget{ProxyURL: "http://127.0.0.1:38082"},
		fake.URL+"/trace",
		func(string) (*http.Client, error) {
			c := fake.Client()
			c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			return c, nil
		},
		time.Millisecond,
	)
	require.Equal(t, "available", res.Status)
	require.Equal(t, "203.0.113.55", res.IP)
	require.Equal(t, "SG", res.Region)
	require.EqualValues(t, 2, hits.Load())
}

func TestProxyHealthCheckAllTriggersSweep(t *testing.T) {
	f := restSetup(t)
	store, err := activeStore()
	require.NoError(t, err)
	s := store.proxyHealth
	rows := []proxyHealthTarget{
		{ID: "p1", Address: "127.0.0.1:38082", ProxyURL: "http://127.0.0.1:38082"},
		{ID: "p2", Address: "127.0.0.1:38083", ProxyURL: "http://127.0.0.1:38083"},
	}
	var calls atomic.Int32
	s.lookup = func(context.Context) ([]proxyHealthTarget, error) { return rows, nil }
	s.measure = func(_ context.Context, target proxyHealthTarget) proxyMeasurement {
		calls.Add(1)
		at := time.Now().UTC()
		return proxyMeasurement{Status: "available", IP: "203.0.113.88", Region: "JP", CheckedAt: &at}
	}
	restRequest(t, f.router, http.MethodPost, "/proxy-health/check", gin.H{"all": true}, http.StatusAccepted)
	require.Eventually(t, func() bool {
		snap := s.snapshot(rows)
		return !snap.Running && snap.Rows[0].Status == "available" && snap.Rows[1].Status == "available"
	}, time.Second, time.Millisecond)
	require.EqualValues(t, 2, calls.Load())
	// Second immediate manual sweep bypasses per-row cooldown so freshly recovered nodes re-test immediately.
	restRequest(t, f.router, http.MethodPost, "/proxy-health/check", gin.H{"all": true}, http.StatusAccepted)
	require.Eventually(t, func() bool { return !s.snapshot(rows).Running && calls.Load() == 4 }, time.Second, time.Millisecond)
}
