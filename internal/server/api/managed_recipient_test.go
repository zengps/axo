package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
)

const managedRecipientsPath = "/admin/axo/access-recipients"

func managedRecipientsRouter(db *ent.Client, keys *biz.APIKeyService, owner *ent.User) *gin.Engine {
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if owner != nil {
			c.Request = c.Request.WithContext(contexts.WithUser(c.Request.Context(), owner))
		}
	})
	RegisterManagedRecipients(router.Group("/admin", middleware.WithProjectID()), db, keys)
	return router
}

func managedRecipientRequest(t *testing.T, router *gin.Engine, method, suffix string, projectID, wantStatus int, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, managedRecipientsPath+suffix, strings.NewReader(body))
	if projectID > 0 {
		req.Header.Set("X-Project-ID", fmt.Sprintf("gid://axonhub/Project/%d", projectID))
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req)
	require.Equal(t, wantStatus, res.Code, "unexpected status for %s %s", method, suffix)
	return res
}

func decodeManagedRecipientResponse[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &out))
	return out
}

func TestManagedRecipientManagement(t *testing.T) {
	t.Setenv("AXO_MANAGED_RECIPIENTS", "1")
	gin.SetMode(gin.TestMode)
	db := enttest.NewEntClient(t, "sqlite3", "file:managed-recipient-api?mode=memory&cache=shared")
	t.Cleanup(func() { _ = db.Close() })
	setup := authz.WithTestBypass(context.Background())
	p1 := db.Project.Create().SetName("Local project").SaveX(setup)
	p2 := db.Project.Create().SetName("Other project").SaveX(setup)
	archived := db.Project.Create().SetName("Archived project").SetStatus(project.StatusArchived).SaveX(setup)
	owner := db.User.Create().SetEmail("managed-owner@example.invalid").SetPassword("local fixture").SetIsOwner(true).SaveX(setup)
	newChannel := func(name string, status channel.Status) *ent.Channel {
		return db.Channel.Create().SetName(name).SetType(channel.TypeOpenai).SetStatus(status).
			SetBaseURL("http://private-endpoint.invalid").SetCredentials(objects.ChannelCredentials{APIKey: "private-channel-secret"}).
			SetSupportedModels([]string{"model"}).SetDefaultTestModel("model").SaveX(setup)
	}
	selected := newChannel("Channel that will be recreated", channel.StatusDisabled)
	enabled := newChannel("Another channel", channel.StatusEnabled)
	projects := biz.NewProjectService(biz.ProjectServiceParams{Ent: db})
	keys := biz.NewAPIKeyService(biz.APIKeyServiceParams{Ent: db, ProjectService: projects, KeyPrefix: "ah"})
	t.Cleanup(keys.Stop)
	router := managedRecipientsRouter(db, keys, owner)
	call := func(method, suffix string, projectID, wantStatus int, body string) *httptest.ResponseRecorder {
		t.Helper()
		return managedRecipientRequest(t, router, method, suffix, projectID, wantStatus, body)
	}
	list := func(projectID int) biz.ManagedRecipientDirectory {
		t.Helper()
		res := call(http.MethodGet, "", projectID, http.StatusOK, "")
		for _, private := range []string{`"project_id"`, `"key":`, "private-endpoint.invalid", "private-channel-secret", biz.ManagedAPIKeyStoragePrefix, biz.ManagedAPIKeyWirePrefix} {
			require.NotContains(t, res.Body.String(), private)
		}
		return decodeManagedRecipientResponse[biz.ManagedRecipientDirectory](t, res)
	}
	createBody := func(name, ids string) string { return fmt.Sprintf(`{"name":%q,"channel_ids":%s}`, name, ids) }
	create := func(name, ids string) biz.ManagedRecipientMetadata {
		t.Helper()
		return decodeManagedRecipientResponse[biz.ManagedRecipientMetadata](t, call(http.MethodPost, "", p1.ID, http.StatusCreated, createBody(name, ids)))
	}
	updateBody := func(ids, revision string, enabled bool) string {
		return fmt.Sprintf(`{"channel_ids":%s,"enabled":%t,"revision":%q}`, ids, enabled, revision)
	}
	channelIDs := fmt.Sprintf("[%d]", selected.ID)

	// Owner, current project and body boundaries are enforced before any write.
	{
		for _, tc := range []struct {
			user *ent.User
			code int
		}{
			{nil, http.StatusUnauthorized},
			{&ent.User{ID: owner.ID, Status: user.StatusActivated}, http.StatusForbidden},
			{&ent.User{ID: owner.ID, IsOwner: true, Status: user.StatusDeactivated}, http.StatusForbidden},
			{&ent.User{ID: owner.ID, IsOwner: true, Status: user.StatusActivated, DeletedAt: 1}, http.StatusForbidden},
		} {
			managedRecipientRequest(t, managedRecipientsRouter(db, keys, tc.user), http.MethodGet, "", p1.ID, tc.code, "")
		}
		call(http.MethodGet, "", 0, http.StatusBadRequest, "")
		call(http.MethodGet, "", 999, http.StatusBadRequest, "")
		call(http.MethodGet, "", archived.ID, http.StatusBadRequest, "")
		call(http.MethodGet, "?project_id=123&key=do-not-reflect", p1.ID, http.StatusBadRequest, "")
		call(http.MethodGet, "", p1.ID, http.StatusBadRequest, `{"project_id":2}`)
		for _, invalid := range []string{
			`null`, `[]`, `{}`, `{"name":"Friend"}`, `{"name":"Friend","channel_ids":null}`,
			`{"name":"Friend","name":"Other","channel_ids":[]}`, `{"Name":"Friend","channel_ids":[]}`,
			`{"name":"Friend","channel_ids":[],"project_id":1}`, `{"name":"Friend","channel_ids":[],"key":"do-not-reflect"}`,
			`{"name":"Friend","channel_ids":[]} {}`, `{"name":"Friend","channel_ids":[-1]}`, `{"name":"Friend","channel_ids":[99999]}`,
			fmt.Sprintf(`{"name":"Friend","channel_ids":[%d,%d]}`, enabled.ID, enabled.ID),
		} {
			res := call(http.MethodPost, "", p1.ID, http.StatusBadRequest, invalid)
			require.NotContains(t, res.Body.String(), "do-not-reflect")
		}
		call(http.MethodPost, "", p1.ID, http.StatusRequestEntityTooLarge, createBody(strings.Repeat("a", maxManagedRecipientBody), "[]"))
		require.Empty(t, list(p1.ID).Recipients)
	}

	friend := create("  Friend  ", channelIDs)
	empty := create("Friend", "[]")
	require.Equal(t, "Friend", friend.Name)
	require.NotEqual(t, friend.ID, empty.ID, "names are not identity keys")
	require.Empty(t, list(p2.ID).Recipients)
	view := list(p1.ID)
	require.ElementsMatch(t, []biz.ManagedRecipientChannelMetadata{
		{ID: selected.ID, Name: selected.Name, Status: channel.StatusDisabled},
		{ID: enabled.ID, Name: enabled.Name, Status: channel.StatusEnabled},
	}, view.Channels)
	find := func(id string) biz.ManagedRecipientMetadata {
		t.Helper()
		for _, entry := range list(p1.ID).Recipients {
			if entry.ID == id {
				return entry
			}
		}
		t.Fatal("recipient not found in current project")
		return biz.ManagedRecipientMetadata{}
	}

	issue := func(id, name string, code int) *httptest.ResponseRecorder {
		return call(http.MethodPost, "/"+id+"/keys", p1.ID, code, fmt.Sprintf(`{"name":%q}`, name))
	}
	call(http.MethodPut, "/"+friend.ID, p2.ID, http.StatusNotFound, updateBody("[]", friend.Revision, false))
	call(http.MethodPost, "/"+friend.ID+"/keys", p2.ID, http.StatusNotFound, `{"name":"Foreign"}`)
	call(http.MethodPut, "/"+friend.ID, p1.ID, http.StatusBadRequest, fmt.Sprintf(`{"channel_ids":[],"revision":%q}`, friend.Revision))
	issue(empty.ID, "Empty should not issue", http.StatusNotFound)
	issue("00000000-0000-4000-8000-000000000000", "Missing should not issue", http.StatusNotFound)

	// A disabled channel can be selected as configuration. Nothing claims it
	// can be used right now or grants a same-name replacement its ID.
	firstRes := issue(friend.ID, "First", http.StatusCreated)
	require.Equal(t, "no-store", firstRes.Header().Get("Cache-Control"))
	first := decodeManagedRecipientResponse[biz.IssuedManagedRecipientKey](t, firstRes)
	require.NotEmpty(t, first.Key)
	persisted := db.APIKey.GetX(setup, first.ID)
	require.NotEqual(t, first.Key, persisted.Key)
	require.NotNil(t, persisted.ManagedRecipientID)
	require.Equal(t, friend.ID, *persisted.ManagedRecipientID)
	require.Equal(t, p1.ID, persisted.ProjectID)

	// Resolve the new credential through the real API middleware (without a
	// real server). A supplied foreign project header cannot select the policy.
	auth := biz.NewAuthService(biz.AuthServiceParams{Ent: db, APIKeyService: keys})
	consumer := gin.New()
	consumer.GET("/eligible-ids", middleware.WithEntClient(db), middleware.WithProjectID(), middleware.WithAPIKeyAuth(auth), func(c *gin.Context) {
		ctx := c.Request.Context()
		key, _ := contexts.GetAPIKey(ctx)
		ids, restricted, err := biz.ManagedChannelIDs(ctx, ent.FromContext(ctx), key)
		if err != nil || !restricted {
			c.Status(http.StatusForbidden)
			return
		}
		c.JSON(http.StatusOK, ids)
	})
	resolveIssuedKey := func(wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/eligible-ids", nil)
		req.Header.Set("Authorization", "Bearer "+first.Key)
		req.Header.Set("X-Project-ID", fmt.Sprintf("gid://axonhub/Project/%d", p2.ID))
		res := httptest.NewRecorder()
		consumer.ServeHTTP(res, req)
		require.Equal(t, wantStatus, res.Code)
		return res
	}
	require.Equal(t, []int{selected.ID}, decodeManagedRecipientResponse[[]int](t, resolveIssuedKey(http.StatusOK)))

	beforeDuplicate := find(friend.ID).Revision
	dup := issue(friend.ID, "First", http.StatusConflict)
	require.NotContains(t, dup.Body.String(), first.Key)
	require.Equal(t, beforeDuplicate, find(friend.ID).Revision, "failed issue rolls back its CAS")
	second := decodeManagedRecipientResponse[biz.IssuedManagedRecipientKey](t, issue(friend.ID, "Second", http.StatusCreated))
	require.NotEqual(t, first.ID, second.ID)
	_, err := db.APIKey.UpdateOneID(second.ID).SetStatus(apikey.StatusDisabled).Save(setup)
	require.NoError(t, err)
	require.Equal(t, []biz.ManagedRecipientKeyMetadata{
		{ID: first.ID, Name: "First", Status: apikey.StatusEnabled},
		{ID: second.ID, Name: "Second", Status: apikey.StatusDisabled},
	}, find(friend.ID).Keys)
	require.Empty(t, find(empty.ID).Keys)

	call(http.MethodPut, "/"+friend.ID, p1.ID, http.StatusConflict, updateBody("[]", friend.Revision, true))
	current := find(friend.ID)
	call(http.MethodPut, "/"+friend.ID, p1.ID, http.StatusOK, updateBody(channelIDs, current.Revision, false))
	issue(friend.ID, "Disabled should not issue", http.StatusNotFound)
	call(http.MethodPut, "/"+friend.ID, p1.ID, http.StatusConflict, updateBody(channelIDs, current.Revision, true))
	_, restricted, err := biz.ManagedChannelIDs(context.Background(), db, persisted)
	require.ErrorIs(t, err, biz.ErrManagedRecipientUnavailable)
	require.True(t, restricted)
	resolveIssuedKey(http.StatusForbidden)

	require.NoError(t, db.Channel.DeleteOneID(selected.ID).Exec(setup))
	rebuilt := newChannel(selected.Name, channel.StatusEnabled)
	require.NotEqual(t, selected.ID, rebuilt.ID)
	require.Equal(t, []int{selected.ID}, find(friend.ID).ChannelIDs)
	call(http.MethodPut, "/"+friend.ID, p1.ID, http.StatusBadRequest, updateBody(channelIDs, find(friend.ID).Revision, true))
	call(http.MethodPut, "/"+friend.ID, p1.ID, http.StatusOK, updateBody("[]", find(friend.ID).Revision, true))
	ids, restricted, err := biz.ManagedChannelIDs(context.Background(), db, persisted)
	require.NoError(t, err)
	require.True(t, restricted)
	require.Equal(t, []int{}, ids)
	require.Equal(t, []int{}, decodeManagedRecipientResponse[[]int](t, resolveIssuedKey(http.StatusOK)))
	require.Equal(t, 2, db.APIKey.Query().Where(apikey.ProjectIDEQ(p1.ID)).CountX(setup))

	// An otherwise valid JWT context cannot reuse cached owner privileges.
	_, err = db.User.UpdateOneID(owner.ID).SetStatus(user.StatusDeactivated).Save(setup)
	require.NoError(t, err)
	call(http.MethodGet, "", p1.ID, http.StatusForbidden, "")
}

func TestManagedRecipientRoutesDisabledByDefault(t *testing.T) {
	t.Setenv("AXO_MANAGED_RECIPIENTS", "")
	gin.SetMode(gin.TestMode)
	managedRecipientRequest(t, managedRecipientsRouter(nil, nil, nil), http.MethodGet, "", 1, http.StatusNotFound, "")
}
