package axomonitor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
)

func TestLatestChannelHealthUsesCurrentTargetsEvenWhenTaskPaused(t *testing.T) {
	now := time.Unix(1800000000, 0)
	opus := Target{ChannelID: 12, Model: "opus", CredentialID: "current-key"}
	oldKey := Target{ChannelID: 12, Model: "opus", CredentialID: "removed-key"}
	stale := Target{ChannelID: 20, Model: "opus", CredentialID: "current-key"}
	missing := Target{ChannelID: 33, Model: "gpt", CredentialID: "current-key"}
	latest := now.Add(-time.Minute).UnixMilli()
	s := store{data: diskState{
		Tasks: []Task{{ID: "paused", TaskInput: TaskInput{Targets: []Target{opus, stale, missing}}}},
		Samples: []Sample{
			{TaskID: "paused", Target: opus, ProbedAt: latest, OK: true, LatencyMS: 42},
			{TaskID: "paused", Target: opus, ProbedAt: latest - 1, OK: false},
			{TaskID: "paused", Target: oldKey, ProbedAt: now.UnixMilli(), OK: false},
			{TaskID: "paused", Target: stale, ProbedAt: now.Add(-Retention - time.Second).UnixMilli(), OK: true},
			{TaskID: "removed", Target: missing, ProbedAt: now.UnixMilli(), OK: true},
		},
	}}
	require.Equal(t, map[int]channelHealth{12: {Model: "opus", ProbedAt: latest, OK: true, LatencyMS: 42}}, s.latestChannelHealth(now))
}

func TestChannelHealthRouteProjectsRetainedVerdicts(t *testing.T) {
	probedAt := time.Now().Add(-time.Hour).UnixMilli()
	// Legacy retained JSON has only the raw error, with no projected verdict flag.
	const retainedJSON = `{
		"version": 1,
		"tasks": [{"id": "paused", "enabled": false, "targets": [
			{"channel_id": 12, "model": "fixture-model", "credential_id": "fixture-credential-id"}
		]}],
		"samples": [{
			"id": "legacy-sample", "task_id": "paused",
			"target": {"channel_id": 12, "model": "fixture-model", "credential_id": "fixture-credential-id"},
			"probed_at": %d, "latency_ms": 42, "ok": %t, "error": %s,
			"reply": "synthetic-private-reply", "credential_label": "synthetic-private-label"
		}]
	}`
	for _, test := range []struct {
		name          string
		ok            bool
		error         string
		notApplicable bool
	}{
		{name: "success", ok: true},
		{name: "failure", error: "upstream rejected synthetic-secret"},
		{name: "not applicable", error: "probe_not_applicable: synthetic-secret", notApplicable: true},
		{name: "marker only", error: "probe_not_applicable:", notApplicable: true},
		{name: "successful marker", ok: true, error: "probe_not_applicable: synthetic-secret"},
		{name: "embedded marker", error: "upstream said probe_not_applicable: synthetic-secret"},
		{name: "leading whitespace", error: " probe_not_applicable: synthetic-secret"},
		{name: "missing colon", error: "probe_not_applicable synthetic-secret"},
		{name: "different case", error: "Probe_not_applicable: synthetic-secret"},
	} {
		t.Run(test.name, func(t *testing.T) {
			errorJSON, err := json.Marshal(test.error)
			require.NoError(t, err)
			s := &Service{store: &store{}}
			require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(retainedJSON, probedAt, test.ok, errorJSON)), &s.store.data))
			before, err := json.Marshal(s.store.data)
			require.NoError(t, err)

			const base = "/admin/axo/monitor"
			router := gin.New()
			RegisterRoutes(router.Group(base), s)
			req := httptest.NewRequest(http.MethodGet, base+"/channel-health", nil)
			req = req.WithContext(contexts.WithUser(req.Context(), &ent.User{IsOwner: true}))
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			flag := ""
			if test.notApplicable {
				flag = `,"not_applicable":true`
			}
			require.Equal(t, fmt.Sprintf(`{"12":{"model":"fixture-model","probed_at":%d,"latency_ms":42,"ok":%t%s}}`, probedAt, test.ok, flag), response.Body.String())
			for _, private := range []string{`"error"`, `"reason"`, "synthetic-secret", "fixture-credential-id", "synthetic-private-reply", "synthetic-private-label"} {
				require.NotContains(t, response.Body.String(), private)
			}
			after, err := json.Marshal(s.store.data)
			require.NoError(t, err)
			require.Equal(t, before, after, "projection must leave retained tasks and raw samples unchanged")
			require.False(t, s.store.dirty)
		})
	}
}
