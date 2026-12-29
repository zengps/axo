package axo

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

type scriptedExecutor struct {
	response  *httpclient.Response
	err       error
	stream    streams.Stream[*httpclient.StreamEvent]
	streamErr error
}

func (e scriptedExecutor) Do(context.Context, *httpclient.Request) (*httpclient.Response, error) {
	return e.response, e.err
}

func (e scriptedExecutor) DoStream(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return e.stream, e.streamErr
}

type sliceStream struct {
	events []*httpclient.StreamEvent
	index  int
	err    error
}

func (s *sliceStream) Next() bool {
	if s.index >= len(s.events) {
		return false
	}
	s.index++
	return true
}

func (s *sliceStream) Current() *httpclient.StreamEvent { return s.events[s.index-1] }
func (s *sliceStream) Err() error                       { return s.err }
func (s *sliceStream) Close() error                     { return nil }

func TestProxyIPStatsLedgerAggregatesWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ip-stats.json")
	l := openIPStatsLedger(path)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, trafficZone)

	l.record(now.Add(-time.Hour), 7, "203.0.113.9", "JP", 200, true, 2*time.Second, 300*time.Millisecond, true)
	l.record(now.Add(-2*time.Hour), 7, "203.0.113.9", "JP", 502, false, 4*time.Second, 0, false)
	l.record(now.Add(-3*time.Hour), 9, "198.51.100.4", "SG", 403, false, time.Second, 0, false)
	l.record(now.AddDate(0, 0, -8), 7, "203.0.113.9", "JP", 502, false, time.Second, 0, false)

	week := l.view(now, 7)
	require.Len(t, week.Rows, 2)
	require.Equal(t, 7, week.Rows[0].ChannelID)
	require.Equal(t, "203.0.113.9", week.Rows[0].IP)
	require.Equal(t, "JP", week.Rows[0].Region)
	require.Equal(t, 1, week.Rows[0].Success)
	require.Equal(t, 1, week.Rows[0].Failure)
	require.Equal(t, map[string]int{"200": 1, "502": 1}, week.Rows[0].Statuses)
	require.Equal(t, int64(3000), week.Rows[0].AvgLatencyMS)
	require.Equal(t, int64(300), week.Rows[0].AvgFirstMS)

	day := l.view(now, 1)
	require.Len(t, day.Rows, 2, "only today's attempts")
	l.stop()
}

func TestProxyIPStatsSkipsUnknownIPAndDamagedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ip-stats.json")
	l := openIPStatsLedger(path)
	now := time.Now().In(trafficZone)
	l.record(now, 7, "", "", 200, true, time.Second, 0, false)
	require.Empty(t, l.view(now, 7).Rows)
	l.record(now, 0, "203.0.113.9", "JP", 200, true, time.Second, 0, false)
	require.Empty(t, l.view(now, 7).Rows)
	l.stop()

	broken := filepath.Join(t.TempDir(), "bad.json")
	require.NoError(t, os.WriteFile(broken, []byte("{not json"), 0600))
	require.Nil(t, openIPStatsLedger(broken), "a damaged ledger is reported, never zeroed")
	raw, err := os.ReadFile(broken)
	require.NoError(t, err)
	require.Equal(t, "{not json", string(raw))
}

func TestProxyIPStatsPrunesOldDays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ip-stats.json")
	l := openIPStatsLedger(path)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, trafficZone)
	l.record(now.AddDate(0, 0, -ipStatsRetentionDays-1), 7, "203.0.113.9", "JP", 502, false, time.Second, 0, false)
	l.record(now, 7, "203.0.113.10", "JP", 200, true, time.Second, 0, false)
	l.mu.Lock()
	days := len(l.data.Days)
	l.mu.Unlock()
	require.Equal(t, 1, days)
	l.stop()
}

func TestObservedExecutorRecordsAttemptOutcome(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ip-stats.json")
	l := openIPStatsLedger(path)
	t.Cleanup(l.stop)
	observe := func(inner scriptedExecutor) observedExecutor {
		return observedExecutor{Executor: inner, ledger: l, channelID: 7, address: "127.0.0.1:38081",
			sample: func(string) (string, string) { return "203.0.113.9", "JP" }}
	}

	ok := observe(scriptedExecutor{response: &httpclient.Response{StatusCode: 200}})
	res, err := ok.Do(context.Background(), &httpclient.Request{})
	require.NoError(t, err)
	require.Equal(t, 200, res.StatusCode)

	failed := observe(scriptedExecutor{err: errors.New("dial refused")})
	_, err = failed.Do(context.Background(), &httpclient.Request{})
	require.Error(t, err)

	v := l.view(time.Now(), 7)
	require.Len(t, v.Rows, 1)
	require.Equal(t, 1, v.Rows[0].Success)
	require.Equal(t, 1, v.Rows[0].Failure)
}

func TestObservedStreamRecordsFirstTokenAndOutcome(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ip-stats.json")
	l := openIPStatsLedger(path)
	t.Cleanup(l.stop)
	sample := func(string) (string, string) { return "203.0.113.9", "JP" }
	e := observedExecutor{Executor: scriptedExecutor{stream: &sliceStream{events: []*httpclient.StreamEvent{{}, {}}}}, ledger: l,
		channelID: 7, address: "127.0.0.1:38081", sample: sample}
	stream, err := e.DoStream(context.Background(), &httpclient.Request{})
	require.NoError(t, err)
	for stream.Next() {
		_ = stream.Current()
	}
	require.NoError(t, stream.Close())
	require.NoError(t, stream.Close()) // a second close must not record a second attempt

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	canceledRun := observedExecutor{Executor: scriptedExecutor{stream: &sliceStream{}}, ledger: l,
		channelID: 7, address: "127.0.0.1:38081", sample: sample}
	stream, err = canceledRun.DoStream(canceled, &httpclient.Request{})
	require.NoError(t, err)
	for stream.Next() {
	}
	_ = stream.Close()

	broken := observedExecutor{Executor: scriptedExecutor{stream: &sliceStream{events: nil, err: io.ErrUnexpectedEOF}},
		ledger: l, channelID: 7, address: "127.0.0.1:38081", sample: sample}
	stream, err = broken.DoStream(context.Background(), &httpclient.Request{})
	require.NoError(t, err)
	for stream.Next() {
	}
	require.Error(t, stream.Err())
	_ = stream.Close()

	v := l.view(time.Now(), 7)
	require.Len(t, v.Rows, 1)
	require.Equal(t, 1, v.Rows[0].Success)
	require.Equal(t, 1, v.Rows[0].Failure)

	l.mu.Lock()
	var firstSamples int64
	for _, entries := range l.data.Days {
		for _, entry := range entries {
			firstSamples += entry.FirstN
		}
	}
	l.mu.Unlock()
	require.Equal(t, int64(1), firstSamples, "only the healthy stream reports a first-token sample")
}

func TestProxyAddressOf(t *testing.T) {
	require.Equal(t, "127.0.0.1:38081", proxyAddressOf("http://127.0.0.1:38081"))
	require.Equal(t, "proxy.example:3128", proxyAddressOf("socks5://user:pass@proxy.example:3128"))
	require.Empty(t, proxyAddressOf(""))
	require.Empty(t, proxyAddressOf("not a url"))
	require.Equal(t, "127.0.0.1:7897", proxyAddressOf("http://127.0.0.1:7897/"))
}

func TestProxyIPStatsEndpoint(t *testing.T) {
	f := restSetup(t)
	ch := restCreateChannel(t, f, "ip stats channel", objects.ChannelCredentials{APIKeys: []string{"not-for-ip-stats"}})
	s, err := activeStore()
	require.NoError(t, err)
	require.NotNil(t, s.ipStats)
	s.ipStats.record(time.Now(), ch.ID, "203.0.113.9", "JP", 502, false, 2*time.Second, 0, false)
	s.ipStats.record(time.Now(), ch.ID, "203.0.113.9", "JP", 200, true, time.Second, 200*time.Millisecond, true)

	r := restRequest(t, f.router, "GET", "/proxy-ip-stats?days=1", nil, 200)
	v := restJSON[ipStatsView](t, r)
	require.Equal(t, 1, v.Days)
	require.Len(t, v.Rows, 1)
	require.Equal(t, ch.Name, v.Rows[0].Name)
	require.Equal(t, "203.0.113.9", v.Rows[0].IP)
	require.Equal(t, 1, v.Rows[0].Success)
	require.Equal(t, 1, v.Rows[0].Failure)
	require.Equal(t, "no-store", r.Header().Get("Cache-Control"))
	require.NotContains(t, r.Body.String(), "not-for-ip-stats")
	restRequest(t, f.router, "GET", "/proxy-ip-stats?days=99", nil, 400)
	restRequest(t, f.router, "GET", "/proxy-ip-stats?days=abc", nil, 400)
}
