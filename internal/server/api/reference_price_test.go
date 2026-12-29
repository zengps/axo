package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestReferencePriceSettingsAccessAndInterval(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:reference_api_settings?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	svc := biz.NewReferencePriceService(biz.NewSystemService(biz.SystemServiceParams{Ent: db}))
	router := gin.New()
	RegisterReferencePrices(router.Group("/admin"), svc)
	do := func(u *ent.User, method, suffix, body string, status int) {
		t.Helper()
		req := httptest.NewRequest(method, "/admin/axo/model-prices"+suffix, strings.NewReader(body))
		if u != nil {
			req = req.WithContext(contexts.WithUser(ctx, u))
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", "gzip")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, status, res.Code, res.Body.String())
	}
	do(nil, http.MethodGet, "", "", http.StatusUnauthorized)
	nonOwner := &ent.User{Status: user.StatusActivated}
	do(nonOwner, http.MethodPut, "", `{"interval_hours":1}`, http.StatusForbidden)
	do(nonOwner, http.MethodPost, "/refresh", "", http.StatusForbidden)
	do(nonOwner, http.MethodPut, "/snapshot", `{}`, http.StatusForbidden)
	owner := &ent.User{IsOwner: true, Status: user.StatusActivated}
	do(owner, http.MethodGet, "", "", http.StatusOK)
	do(owner, http.MethodPut, "", `{"interval_hours":0}`, http.StatusOK)
	for _, body := range []string{`{}`, `{"interval_hours":1.5}`, `{"interval_hours":169}`, `{"interval_hours":-1}`} {
		do(owner, http.MethodPut, "", body, http.StatusBadRequest)
	}
	require.Zero(t, svc.Snapshot().IntervalHours)
	do(owner, http.MethodPut, "", `{"interval_hours":168}`, http.StatusOK)
	require.Equal(t, 168, svc.Snapshot().IntervalHours)
}

func TestReferencePriceSnapshotImportRatePresence(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := enttest.NewEntClient(t, "sqlite3", "file:reference_api_presence?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	svc := biz.NewReferencePriceService(biz.NewSystemService(biz.SystemServiceParams{Ent: db}))
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(contexts.WithUser(ctx, &ent.User{IsOwner: true, Status: user.StatusActivated}))
	})
	RegisterReferencePrices(router.Group("/admin"), svc)
	request := func(row string) *httptest.ResponseRecorder {
		body := `{"source":"https://models.dev/api.json","interval_hours":0,"updated_at":"2026-01-01T00:00:00Z","prices":[{"model":"gpt-fixture","provider":"openai",` + row + `}]}`
		req := httptest.NewRequest(http.MethodPut, "/admin/axo/model-prices/snapshot", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	res := request(`"input":2,"output":8`)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	lastGood := svc.Snapshot()
	for _, rates := range []string{`"input":2`, `"output":8`, `"input":null,"output":8`, `"input":2,"output":null`} {
		res := request(rates)
		require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
		require.Equal(t, lastGood, svc.Snapshot())
	}
	for _, rates := range []string{`"input":0,"output":8`, `"input":2,"output":0`, `"input":0,"output":0`} {
		res := request(rates)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var saved biz.ReferencePriceSnapshot
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &saved))
		require.Equal(t, svc.Snapshot(), saved)
	}
	// The current public export is accepted without obtaining a fresh catalog.
	exported, err := json.Marshal(lastGood)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, "/admin/axo/model-prices/snapshot", strings.NewReader(string(exported)))
	req.Header.Set("Content-Type", "application/json")
	res = httptest.NewRecorder()
	router.ServeHTTP(res, req)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Equal(t, lastGood, svc.Snapshot())
}
