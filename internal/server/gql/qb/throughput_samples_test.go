package qb

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestBuildThroughputQuery_ValidSamples(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
CREATE TABLE request_executions (
    id INTEGER PRIMARY KEY, request_id INTEGER, channel_id INTEGER,
    status TEXT, created_at INTEGER, stream BOOLEAN,
    metrics_latency_ms INTEGER, metrics_first_token_latency_ms INTEGER
);
CREATE INDEX request_executions_by_request_id_status_created_at
    ON request_executions (request_id, status, created_at);
CREATE INDEX request_executions_by_status_created_at_metrics
    ON request_executions (status, created_at, request_id, id, channel_id, stream,
        metrics_latency_ms, metrics_first_token_latency_ms);
CREATE TABLE usage_logs (request_id INTEGER PRIMARY KEY, completion_tokens INTEGER);
CREATE TABLE requests (id INTEGER PRIMARY KEY, model_id TEXT);
CREATE TABLE channels (id INTEGER PRIMARY KEY, name TEXT, type TEXT);
CREATE TABLE models (model_id TEXT, name TEXT, deleted_at INTEGER);
INSERT INTO channels VALUES
    (1, 'mixed', 'openai'), (2, 'fallback', 'openai'), (3, 'fast', 'openai'),
    (4, 'invalid-only', 'openai'), (5, 'latest-unmeasurable', 'openai'),
    (6, 'chronology', 'openai'), (7, 'outside-window', 'openai');
INSERT INTO models VALUES ('registered', 'Old fast', 1), ('registered', 'Fast model', 0);
`)
	require.NoError(t, err)

	type attempt struct {
		at      int
		status  string
		stream  bool
		latency any
		ttft    any
	}
	requestID := 0
	seed := func(channelID int, modelID string, attempts ...attempt) {
		requestID++
		_, err := db.Exec("INSERT INTO requests VALUES (?, ?)", requestID, modelID)
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO usage_logs VALUES (?, 100)", requestID)
		require.NoError(t, err)
		for _, a := range attempts {
			_, err = db.Exec(`INSERT INTO request_executions
    (request_id, channel_id, status, created_at, stream,
        metrics_latency_ms, metrics_first_token_latency_ms)
    VALUES (?, ?, ?, ?, ?, ?, ?)`, requestID, channelID, a.status, a.at, a.stream, a.latency, a.ttft)
			require.NoError(t, err)
		}
	}
	const completed, failed = "completed", "failed"
	const since = 100

	// Only the first stream has measurable output time: 100 tokens / (1500 - 500) ms.
	seed(1, "mixed", attempt{110, completed, true, 1500, 500})
	seed(1, "mixed", attempt{111, completed, true, 500, 500})
	seed(1, "mixed", attempt{112, completed, true, 500, 600})
	// Missing or zero TTFT uses total time; non-stream ignores any TTFT metric.
	seed(2, "fallback", attempt{110, completed, true, 1000, nil})
	seed(2, "fallback", attempt{111, completed, false, 1000, 2000})
	seed(2, "fallback", attempt{112, completed, true, 1000, 0})
	// A failed attempt must not hide the latest completed one; same-time ties use id.
	seed(3, "registered", attempt{110, completed, false, 2000, nil},
		attempt{110, completed, false, 500, nil}, attempt{111, failed, false, 100, nil})
	seed(4, "invalid-only", attempt{110, completed, true, 500, 500})
	seed(4, "invalid-only", attempt{111, completed, true, 500, 600})
	// Pick the latest completed attempt BEFORE checking measurement validity, never an old retry.
	for _, latest := range []attempt{
		{111, completed, true, 1000, 1000},
		{111, completed, true, 1000, 1100},
		{111, completed, false, nil, nil},
		{111, completed, false, 0, nil},
	} {
		seed(5, "latest-unmeasurable", attempt{110, completed, false, 1000, nil}, latest)
	}
	// Insertion order may differ from created_at; both query modes must use the latter first.
	seed(6, "chronology", attempt{112, completed, false, 1000, nil},
		attempt{111, completed, false, 100, nil})
	seed(5, "latest-unmeasurable", attempt{112, completed, true, 1000, 1000},
		attempt{111, completed, false, 100, nil})
	seed(7, "outside-window", attempt{since - 1, completed, false, 100, nil})
	seed(5, "latest-unmeasurable", attempt{since - 1, completed, false, 100, nil},
		attempt{since, completed, true, 1000, 1000})

	type sample struct {
		TokensCount  int
		LatencyMs    int
		RequestCount int
		Throughput   float64
	}
	want := map[string]sample{
		"mixed":      {100, 1500, 1, 100},
		"fallback":   {300, 3000, 3, 100},
		"registered": {100, 500, 1, 200},
		"chronology": {100, 1000, 1, 100},
	}
	channelModels := map[int]string{1: "mixed", 2: "fallback", 3: "registered", 6: "chronology"}

	for _, mode := range []struct {
		name  string
		value ThroughputQueryMode
	}{{"window", ThroughputModeRowNumber}, {"max-id", ThroughputModeMaxID}} {
		for _, queryType := range []struct {
			name  string
			value ThroughputQueryType
		}{{"channel", ThroughputQueryByChannel}, {"model", ThroughputQueryByModel}} {
			for _, dollar := range []bool{false, true} {
				t.Run(mode.name+"/"+queryType.name+map[bool]string{false: "/question", true: "/dollar"}[dollar], func(t *testing.T) {
					args := []any{since}
					if mode.value == ThroughputModeMaxID && !dollar {
						args = append(args, since)
					}
					query := BuildThroughputQuery(dollar, queryType.value, 20, mode.value)
					rows, err := db.Query(query, args...)
					require.NoError(t, err)
					defer rows.Close()
					got := map[string]sample{}
					var order []string
					for rows.Next() {
						var key, name, channelType string
						var s sample
						if queryType.value == ThroughputQueryByChannel {
							var channelID int
							require.NoError(t, rows.Scan(&channelID, &name, &channelType,
								&s.TokensCount, &s.LatencyMs, &s.RequestCount, &s.Throughput))
							key = channelModels[channelID]
							require.Equal(t, "openai", channelType)
						} else {
							require.NoError(t, rows.Scan(&key, &name,
								&s.TokensCount, &s.LatencyMs, &s.RequestCount, &s.Throughput))
							wantName := key
							if key == "registered" {
								wantName = "Fast model"
							}
							require.Equal(t, wantName, name)
						}
						got[key] = s
						order = append(order, key)
					}
					require.NoError(t, rows.Err())
					require.Equal(t, want, got)
					require.Len(t, order, len(want))
					require.Equal(t, "registered", order[0])
				})
			}
		}
	}
}
