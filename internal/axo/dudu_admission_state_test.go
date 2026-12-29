package axo

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDuduAdmissionPendingAndInvalidStateFailClosed(t *testing.T) {
	for _, data := range []string{duduAdmissionPending, "invalid\n", ""} {
		t.Run(data, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "dudu-admission"), []byte(data), 0600))
			lane := newDuduAdmission(dir)
			_, _, err := lane.acquire()
			require.ErrorContains(t, err, "dudu_state_unavailable")
			got, err := os.ReadFile(lane.path)
			require.NoError(t, err)
			require.Equal(t, data, string(got), "invalid/uncertain receipts must not be overwritten")
		})
	}
}

func TestDuduAdmissionRollingIntervalAndLongRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 27, 10, 0, 59, 0, time.UTC)
	lane := newDuduAdmission(t.TempDir())
	lane.now = func() time.Time { return now }
	observe, release, err := lane.acquire()
	require.NoError(t, err)
	pending, err := os.ReadFile(lane.path)
	require.NoError(t, err)
	require.Equal(t, duduAdmissionPending, string(pending))
	observe(&http.Response{StatusCode: 200})
	release()
	now = now.Add(time.Second)
	_, _, err = lane.acquire()
	require.ErrorContains(t, err, "dudu_local_wait")
	now = now.Add(59 * time.Second)
	observe, release, err = lane.acquire()
	require.NoError(t, err)
	defer release()
	date := now.Add(30 * time.Minute)
	observe(&http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"900", date.Format(http.TimeFormat)}}})
	require.Equal(t, date, lane.until)
	stored, err := os.ReadFile(lane.path)
	require.NoError(t, err)
	require.Equal(t, date.Format(time.RFC3339Nano)+"\n", string(stored))
	require.Equal(t, now.Add(60*time.Second), duduRetryAt(now, http.Header{"Retry-After": {"1", "invalid", "-1"}}))
	require.Equal(t, 9999, duduRetryAt(now, http.Header{"Retry-After": {"999999999999999999999999999999"}}).Year())
}
