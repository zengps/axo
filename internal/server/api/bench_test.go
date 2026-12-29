package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axobench"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/user"
)

func TestBenchLocalPanelOrigins(t *testing.T) {
	for _, host := range []string{"127.0.0.1:18892", "localhost:18893", "127.0.0.1:18894", "[::1]:5173"} {
		t.Run(host, func(t *testing.T) {
			r := httptest.NewRequest("POST", "http://"+host+"/admin/axo/bench", nil)
			r.RemoteAddr = "127.0.0.1:40532"
			r.Header.Set("Origin", "http://"+host)
			require.True(t, localBenchRequest(r))
			r.Header.Set("Origin", "http://"+host+"0")
			require.False(t, localBenchRequest(r))
		})
	}
}

func TestBenchLocalBoundary(t *testing.T) {
	r := httptest.NewRequest("POST", "http://127.0.0.1:18892/admin/axo/bench", nil)
	r.RemoteAddr = "127.0.0.1:38564"
	r.Header.Set("Origin", "http://127.0.0.1:18892")
	require.True(t, localBenchRequest(r))
	r.Header.Set("Origin", "http://elsewhere.invalid")
	require.False(t, localBenchRequest(r))
	r.Header.Del("Origin")
	r.Header.Set("X-Forwarded-For", "127.0.0.1")
	require.False(t, localBenchRequest(r))
	r.Header.Del("X-Forwarded-For")
	r.RemoteAddr = "192.0.2.9:1234"
	require.False(t, localBenchRequest(r))
	r.RemoteAddr = "127.0.0.1:38564"
	r.Host = "elsewhere.invalid:18892"
	require.False(t, localBenchRequest(r))
}

func TestBenchWindowRequiresCurrentOwnerAndProject(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:bench-window?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	pid := client.Project.Create().SetName("selected").SaveX(ctx).ID
	owner := client.User.Create().SetEmail("owner@example.invalid").SetPassword("fixture").SetIsOwner(true).SetStatus(user.StatusActivated).SaveX(ctx)
	calls := 0
	serve := windowDispatch(client, owner, pid, func(ctx context.Context, w http.ResponseWriter, _ http.Header, _ []byte) {
		actual, _ := contexts.GetUser(ctx)
		projectID, _ := contexts.GetProjectID(ctx)
		require.Equal(t, owner.ID, actual.ID)
		require.Equal(t, pid, projectID)
		calls++
		w.WriteHeader(200)
	})
	w := httptest.NewRecorder()
	serve(t.Context(), w, nil, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	owner.Update().SetIsOwner(false).SaveX(ctx)
	w = httptest.NewRecorder()
	serve(t.Context(), w, nil, nil)
	require.Equal(t, 403, w.Code)
	require.Equal(t, 1, calls)
}

func TestBenchWindowRefusesBrowserCommandsAndOldRunner(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:bench-launch?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	pid := client.Project.Create().SetName("selected").SaveX(ctx).ID
	owner := &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated}
	ctx = contexts.WithProjectID(contexts.WithUser(ctx, owner), pid)
	svc := axobench.New(t.TempDir())
	t.Cleanup(svc.Close)
	router := gin.New()
	RegisterBench(router.Group("/admin/axo/bench"), client, nil, nil, nil, svc)
	post := func(path, origin, body string) int {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18892/admin/axo/bench"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:40132"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(ctx))
		return w.Code
	}
	const local = "http://127.0.0.1:18892"
	require.Equal(t, 404, post("", local, `{}`))
	require.Equal(t, 403, post("/launch", "", `{}`))
	require.Equal(t, 403, post("/launch", "https://elsewhere.invalid", `{}`))
	for _, extra := range []string{"prompt", "exe", "cwd", "args", "base_url"} {
		require.Equal(t, 400, post("/launch", local, `{"cli":"codex","`+extra+`":"override"}`))
	}
	require.Zero(t, svc.ActiveWindows())
}

func TestBenchReadingLibraryLocalProjectScope(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:bench-reading?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	pid := client.Project.Create().SetName("selected").SaveX(ctx).ID
	other := client.Project.Create().SetName("other").SaveX(ctx).ID
	ctx = contexts.WithUser(ctx, &ent.User{ID: 1, IsOwner: true, Status: user.StatusActivated})
	svc := axobench.New(t.TempDir())
	t.Cleanup(svc.Close)
	router := gin.New()
	RegisterBench(router.Group("/admin/axo/bench"), client, nil, nil, nil, svc)
	const local = "http://127.0.0.1:18893"
	call := func(project int, method, path, origin, contentType, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, local+"/admin/axo/bench"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:40132"
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(contexts.WithProjectID(ctx, project)))
		require.Equal(t, status, w.Code, w.Body.String())
		return w.Body.String()
	}
	var initial struct {
		Library  axobench.Library `json:"library"`
		Revision string           `json:"library_revision"`
	}
	require.NoError(t, json.Unmarshal([]byte(call(pid, "GET", "/keepalive", "", "", "", 200)), &initial))
	require.NotEmpty(t, initial.Revision)
	require.Len(t, initial.Library.Tasks, 365)
	poll := "/keepalive?library_revision=" + initial.Revision
	unchanged := call(pid, "GET", poll, "", "", "", 200)
	require.NotContains(t, unchanged, `"library":`)
	require.Contains(t, unchanged, `"runs":`)
	const upload = "/keepalive/papers?name=study.md"
	const binary = "application/octet-stream"
	for _, origin := range []string{"", "https://elsewhere.invalid"} {
		call(pid, "POST", upload, origin, binary, "data", 403)
		call(pid, "POST", "/keepalive/groups", origin, "application/json", "{}", 403)
	}
	call(pid, "POST", upload, local, "application/json", "{}", 415)
	call(pid, "POST", upload, local, binary, "", 400)
	call(pid, "PUT", "/keepalive/tasks", local, "application/json", `{"tasks":[]}`, 400)
	call(pid, "PUT", "/keepalive/tasks", local, "application/json", `{"tasks":["提取论点"],"requires_paper":[true,false]}`, 400)
	call(pid, "PUT", "/keepalive/tasks", local, "application/json", `{"tasks":["分析数据"],"requires_paper":[false]}`, 200)
	changed := call(pid, "GET", poll, "", "", "", 200)
	require.Contains(t, changed, `"tasks":["分析数据"]`)
	require.NotContains(t, changed, `"library_revision":"`+initial.Revision+`"`)
	require.Contains(t, call(pid, "GET", "/keepalive", "", "", "", 200), `"requires_paper":[false]`)
	// New parallel fields are validated and returned; legacy requests still work.
	call(pid, "PUT", "/keepalive/tasks", local, "application/json", `{"tasks":["提取论点"],"task_categories":["论文"],"requires_paper":[false]}`, 400)
	call(pid, "PUT", "/keepalive/tasks", local, "application/json", `{"tasks":["提取论点"],"task_ids":["not-a-uuid"]}`, 400)
	call(pid, "PUT", "/keepalive/tasks", local, "application/json", `{"tasks":["提取论点"],"follow_up_messages":[["","extra"]]}`, 400)
	created := call(pid, "PUT", "/keepalive/tasks", local, "application/json", `{"tasks":["提取论点","分析数据"],"task_categories":["论文","数据对账"],"follow_up_messages":[["继续说明"],[]]}`, 200)
	require.Contains(t, created, `"task_ids":[`)
	require.Contains(t, created, `"task_categories":["论文","数据对账"]`)
	require.Contains(t, created, `"follow_up_messages":[["继续说明"],[]]`)
	require.Contains(t, created, `"requires_paper":[true,false]`)
	require.JSONEq(t, `{"tasks":["提取论点"],"requires_paper":[true],"task_ids":["`+func() string {
		var out axobench.ReadingTasksResult
		require.NoError(t, json.Unmarshal([]byte(created), &out))
		return out.TaskIDs[0]
	}()+`"],"task_categories":["论文"],"follow_up_messages":[[]]}`,
		call(pid, "PUT", "/keepalive/tasks", local, "application/json", `{"tasks":["提取论点"]}`, 200))
	var paper axobench.Paper
	require.NoError(t, json.Unmarshal([]byte(call(pid, "POST", upload, local, binary, "private material", 200)), &paper))
	require.NotEmpty(t, paper.ID)
	path := "/keepalive/papers/" + paper.ID
	call(other, "DELETE", path, local, "", "", 204)
	call(pid, "DELETE", path, "", "", "", 403)
	g, err := svc.Keepalive().SetGroup(pid, 1, axobench.Group{Name: "论文轮转", IntervalMinutes: 60, Targets: []axobench.GroupTarget{
		{Channel: "甲", Input: axobench.Input{ChannelID: "gid://axonhub/Channel/1", Model: "alpha", CLI: "codex"}},
		{Channel: "乙", Input: axobench.Input{ChannelID: "gid://axonhub/Channel/2", Model: "beta", CLI: "claude"}},
	}})
	require.NoError(t, err)
	groupPath := "/keepalive/groups/" + g.ID
	call(other, "DELETE", groupPath, local, "", "", 404)
	call(pid, "DELETE", "/groups/"+g.ID, local, "", "", 404)
	call(pid, "POST", groupPath+"/next", local, "application/json", `{"model":"other"}`, 400)
	index := call(pid, "GET", "/keepalive", "", "", "", 200)
	require.Contains(t, index, g.ID)
	require.NotContains(t, call(other, "GET", "/keepalive", "", "", "", 200), g.ID)
	require.NotContains(t, call(pid, "GET", "", "", "", "", 200), g.ID)
	call(pid, "DELETE", groupPath, local, "", "", 204)
	require.NotContains(t, call(pid, "GET", "/keepalive", "", "", "", 200), g.ID)
	require.Contains(t, index, paper.ID)
	require.Contains(t, index, "提取论点")
	require.NotContains(t, index, "private material")
	require.NotContains(t, call(other, "GET", "/keepalive", "", "", "", 200), paper.ID)
	require.NotContains(t, call(pid, "GET", "", "", "", "", 200), "library")
	require.JSONEq(t, `{}`, call(pid, "GET", "/keepalive/health", "", "", "", 200))
	call(pid, "DELETE", path, local, "", "", 204)
	require.NotContains(t, call(pid, "GET", "/keepalive", "", "", "", 200), paper.ID)
}

func TestBenchDeleteRun(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:bench-delete?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	pid := client.Project.Create().SetName("selected").SaveX(ctx).ID
	other := client.Project.Create().SetName("other").SaveX(ctx).ID
	root := t.TempDir()
	svc := axobench.New(root)
	t.Cleanup(svc.Close)
	router := gin.New()
	RegisterBench(router.Group("/admin/axo/bench"), client, nil, nil, nil, svc)
	remove := func(project int, id string) int {
		req := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:18893/admin/axo/bench/"+id, nil)
		req.RemoteAddr = "127.0.0.1:40132"
		owner := &ent.User{IsOwner: true, Status: user.StatusActivated}
		req = req.WithContext(contexts.WithProjectID(contexts.WithUser(ctx, owner), project))
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp.Code
	}
	dir := filepath.Join(root, strconv.Itoa(pid))
	require.NoError(t, os.MkdirAll(dir, 0700))
	for _, status := range []string{"completed", "failed", "stopped", "running"} {
		id := uuid.NewString()
		data, err := json.Marshal(axobench.Run{ID: id, Status: status})
		require.NoError(t, err)
		path := filepath.Join(dir, id+".json")
		require.NoError(t, os.WriteFile(path, data, 0600))
		require.Equal(t, http.StatusNotFound, remove(other, id))
		if status == "running" {
			require.Equal(t, http.StatusConflict, remove(pid, id))
			require.FileExists(t, path)
			continue
		}
		require.Equal(t, http.StatusNoContent, remove(pid, id), status)
		require.NoFileExists(t, path)
		require.Equal(t, http.StatusNotFound, remove(pid, id))
	}
}

func TestBenchCoverRoute(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:bench-cover?mode=memory&_fk=0")
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	pid := client.Project.Create().SetName("selected").SaveX(ctx).ID
	other := client.Project.Create().SetName("other").SaveX(ctx).ID
	root := t.TempDir()
	svc := axobench.New(root)
	t.Cleanup(svc.Close)
	router := gin.New()
	RegisterBench(router.Group("/admin/axo/bench"), client, nil, nil, nil, svc)

	dir := filepath.Join(root, strconv.Itoa(pid))
	require.NoError(t, os.MkdirAll(dir, 0700))
	id := uuid.NewString()
	data, err := json.Marshal(axobench.Run{ID: id, Status: "completed", Artifact: true})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, id+".json"), data, 0600))
	png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("test")...)
	require.NoError(t, os.WriteFile(filepath.Join(dir, id+".png"), png, 0600))

	getCover := func(project int, runID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18893/admin/axo/bench/"+runID+"/cover", nil)
		req.RemoteAddr = "127.0.0.1:40132"
		owner := &ent.User{IsOwner: true, Status: user.StatusActivated}
		req = req.WithContext(contexts.WithProjectID(contexts.WithUser(ctx, owner), project))
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}

	ok := getCover(pid, id)
	require.Equal(t, http.StatusOK, ok.Code)
	require.Equal(t, "image/png", ok.Header().Get("Content-Type"))
	require.Equal(t, "nosniff", ok.Header().Get("X-Content-Type-Options"))
	require.Equal(t, "default-src 'none'", ok.Header().Get("Content-Security-Policy"))
	require.Equal(t, png, ok.Body.Bytes())

	require.Equal(t, http.StatusNotFound, getCover(other, id).Code)
	require.Equal(t, http.StatusNotFound, getCover(pid, uuid.NewString()).Code)
}
