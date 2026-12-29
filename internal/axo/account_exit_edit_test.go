package axo

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/llm/httpclient"
)

const (
	editFixtureOldExit = "http://127.0.0.1:30881"
	editFixtureNewExit = "http://127.0.0.1:30882"
	editFixtureKey     = "exit-edit-fixture-upstream-key"
)

func seedExitEditPresets(t *testing.T, f restFixture, entries ...savedExitPreset) {
	t.Helper()
	raw, err := json.Marshal(entries)
	require.NoError(t, err)
	f.db.System.Create().SetKey(proxyPresetsKey).SetValue(string(raw)).SaveX(f.ctx)
}

func bindExitEditChannel(t *testing.T, f restFixture, name string, accountID int, keys ...string) *ent.Channel {
	t.Helper()
	ch := restCreateChannel(t, f, name, objects.ChannelCredentials{APIKeys: keys})
	bindings := make([]objects.ChannelEgressBinding, 0, len(keys))
	for _, key := range keys {
		bindings = append(bindings, objects.ChannelEgressBinding{CredentialID: CredentialID(key), AccountID: accountID})
	}
	restSaveChannel(t, f, ch.ID, testConfig(objects.ChannelEgressConfig{Isolation: IsolationStrict}), bindings, http.StatusOK)
	return restLoadedChannel(t, f, ch.ID)
}

func exitEditOption(t *testing.T, f restFixture, accountID int) channelExitAccountOption {
	t.Helper()
	response := restRequest(t, f.router, http.MethodGet, "/channel-exit-options", nil, http.StatusOK)
	require.NotContains(t, response.Body.String(), editFixtureKey)
	require.NotContains(t, response.Body.String(), CredentialID(editFixtureKey))
	options := restJSON[channelExitOptionList](t, response)
	for _, account := range options.Accounts {
		if account.ID == accountID {
			return account
		}
	}
	t.Fatalf("missing exit directory account %d", accountID)
	return channelExitAccountOption{}
}

func readExitEditAccount(t *testing.T, s *runtimeStore, id int) storedAccount {
	t.Helper()
	s.mu.RLock()
	defer s.mu.RUnlock()
	account, ok := s.state.Accounts[id]
	require.True(t, ok)
	return account
}

func TestAccountExitPresetEditPreservesIdentityAndChangesStrictTransport(t *testing.T) {
	f := restSetup(t)
	var oldHits, newHits, directHits atomic.Int32
	oldProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oldHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer oldProxy.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer upstream.Close()

	const name, password = "fixture-proxy-user", "fixture:p@ss/word"
	authentication := "Basic " + base64.StdEncoding.EncodeToString([]byte(name+":"+password))
	targetURL := upstream.URL + "/v1/chat/completions"
	newProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		newHits.Add(1)
		if r.URL.String() != targetURL || r.Method != http.MethodPost || r.Header.Get("Proxy-Authorization") != authentication {
			t.Error("strict attempt did not reach the selected proxy with its server-side authentication")
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		_, _ = w.Write([]byte(`{"via":"new-exit"}`))
	}))
	defer newProxy.Close()
	seedExitEditPresets(t, f, savedExitPreset{URL: newProxy.URL, Username: name, Password: password})

	account := restCreateAccount(t, f, "fixture account", oldProxy.URL)
	otherAccount := restCreateAccount(t, f, "unrelated account", editFixtureOldExit)
	restRequest(t, f.router, http.MethodPut, fmt.Sprintf("/accounts/%d/display-group", account.ID), map[string]string{"display_group": "keep group"}, http.StatusOK)
	const disabled = "fixture-second-disabled-key"
	ch := bindExitEditChannel(t, f, "two-key channel", account.ID, editFixtureKey, disabled)
	f.db.Channel.UpdateOneID(ch.ID).SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: disabled, DisabledAt: time.Now()}}).SaveX(f.ctx)
	beforeChannel := restLoadedChannel(t, f, ch.ID)
	beforeChannelJSON := settingsStoreRaw(t, f, ch.ID)

	s, err := activeStore()
	require.NoError(t, err)
	beforeAccount := readExitEditAccount(t, s, account.ID)
	beforeOther := readExitEditAccount(t, s, otherAccount.ID)
	futurePath := fmt.Sprintf("accounts.:%d.future_identity_fields", account.ID)
	seeded, err := sjson.SetRawBytes(s.raw, futurePath, []byte(`{"known_only_to_a_newer_version":9007199254740993}`))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(s.path, seeded, 0600))
	s.mu.Lock()
	s.raw = seeded
	s.mu.Unlock()

	// Keep an old transport generation pinned. A fresh acquisition for the same
	// saved channel and exact credential must pick the new authenticated proxy.
	target := EgressTarget{Channel: beforeChannel, CredentialRef: editFixtureKey, TargetURL: targetURL}
	_, releaseOld, err := AcquireExecutor(target)
	require.NoError(t, err)
	defer releaseOld()

	option := exitEditOption(t, f, account.ID)
	require.Equal(t, []int{ch.ID}, option.ChannelIDs)
	require.Equal(t, 2, option.BindingCount)
	path := fmt.Sprintf("/accounts/%d/exit-preset", account.ID)
	input := accountExitPresetInput{ChannelID: ch.ID, ExpectedRevision: option.Revision, PresetURL: newProxy.URL, Confirmed: true}
	response := restRequest(t, f.router, http.MethodPut, path, input, http.StatusNoContent)
	require.Empty(t, response.Body.String())

	afterAccount := readExitEditAccount(t, s, account.ID)
	u, err := url.Parse(newProxy.URL)
	require.NoError(t, err)
	u.User = url.UserPassword(name, password)
	want := beforeAccount
	want.ProxyURL = u.String()
	require.Equal(t, want, afterAccount)
	require.Equal(t, beforeOther, readExitEditAccount(t, s, otherAccount.ID))
	disk, err := os.ReadFile(s.path)
	require.NoError(t, err)
	wantDisk, err := sjson.SetBytes(seeded, fmt.Sprintf("accounts.:%d.proxy_url", account.ID), want.ProxyURL)
	require.NoError(t, err)
	require.Equal(t, wantDisk, disk)
	afterChannel := restLoadedChannel(t, f, ch.ID)
	require.Equal(t, beforeChannel.UpdatedAt, afterChannel.UpdatedAt)
	require.Equal(t, beforeChannel.Credentials, afterChannel.Credentials)
	require.Equal(t, beforeChannel.DisabledAPIKeys, afterChannel.DisabledAPIKeys)
	require.Equal(t, beforeChannelJSON, settingsStoreRaw(t, f, ch.ID))
	afterOption := exitEditOption(t, f, account.ID)
	require.NotEqual(t, option.Revision, afterOption.Revision)
	require.Equal(t, newProxy.URL, *afterOption.ExitURL)
	stale := restRequest(t, f.router, http.MethodPut, path, input, http.StatusConflict)
	for _, secret := range []string{name, password, editFixtureKey, option.Revision} {
		require.NotContains(t, stale.Body.String(), secret)
	}

	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	executor := CustomizeExecutor(beforeChannel, target, nil)
	attempt, err := executor.Do(ctx, &httpclient.Request{Method: http.MethodPost, URL: targetURL, Body: []byte(`{"model":"fixture"}`)})
	require.NoError(t, err)
	require.JSONEq(t, `{"via":"new-exit"}`, string(attempt.Body))
	require.EqualValues(t, 1, newHits.Load())
	require.Zero(t, directHits.Load())
	require.Zero(t, oldHits.Load())
}

func TestAccountExitPresetEditRejectsSharedOrOutOfScopeBindings(t *testing.T) {
	f := restSetup(t)
	seedExitEditPresets(t, f, savedExitPreset{URL: editFixtureNewExit})
	account := restCreateAccount(t, f, "fixture account", editFixtureOldExit)
	ch := bindExitEditChannel(t, f, "strict channel", account.ID, editFixtureKey)
	path := fmt.Sprintf("/accounts/%d/exit-preset", account.ID)
	input := accountExitPresetInput{ChannelID: ch.ID, PresetURL: editFixtureNewExit, Confirmed: true}
	first := exitEditOption(t, f, account.ID)

	other := bindExitEditChannel(t, f, "second channel", account.ID, "fixture-second-channel-key")
	f.db.Channel.UpdateOneID(other.ID).SetStatus(channel.StatusDisabled).SaveX(f.ctx)
	shared := exitEditOption(t, f, account.ID)
	require.Equal(t, []int{ch.ID, other.ID}, shared.ChannelIDs)
	require.Equal(t, 2, shared.BindingCount)
	require.NotEqual(t, first.Revision, shared.Revision)
	input.ExpectedRevision = shared.Revision
	restRequest(t, f.router, http.MethodPut, path, input, http.StatusConflict)

	f.db.Channel.UpdateOneID(other.ID).SetStatus(channel.StatusArchived).SaveX(f.ctx)
	archived := exitEditOption(t, f, account.ID)
	require.Equal(t, shared.ChannelIDs, archived.ChannelIDs)
	require.Equal(t, 2, archived.BindingCount)
	require.NotEqual(t, shared.Revision, archived.Revision)
	input.ExpectedRevision = archived.Revision
	restRequest(t, f.router, http.MethodPut, path, input, http.StatusConflict)
	input.ChannelID = other.ID
	restRequest(t, f.router, http.MethodPut, path, input, http.StatusConflict)

	require.NoError(t, f.db.Channel.DeleteOneID(other.ID).Exec(f.ctx))
	retained := exitEditOption(t, f, account.ID)
	require.Equal(t, []int{ch.ID}, retained.ChannelIDs)
	require.Equal(t, 1, retained.BindingCount)
	input.ChannelID = ch.ID
	input.ExpectedRevision = archived.Revision
	restRequest(t, f.router, http.MethodPut, path, input, http.StatusConflict)

	unboundAccount := restCreateAccount(t, f, "unbound", editFixtureOldExit)
	unbound := exitEditOption(t, f, unboundAccount.ID)
	require.Empty(t, unbound.ChannelIDs)
	require.Zero(t, unbound.BindingCount)
	input.ExpectedRevision = unbound.Revision
	restRequest(t, f.router, http.MethodPut, fmt.Sprintf("/accounts/%d/exit-preset", unboundAccount.ID), input, http.StatusConflict)

	// A syntactically valid saved digest still counts as a potential reference
	// after a legacy or out-of-band credential replacement. It cannot authorize PUT.
	f.db.Channel.UpdateOneID(ch.ID).SetCredentials(objects.ChannelCredentials{APIKeys: []string{"rotated-fixture-key"}}).SaveX(f.ctx)
	orphan := exitEditOption(t, f, account.ID)
	require.Equal(t, []int{ch.ID}, orphan.ChannelIDs)
	input.ExpectedRevision = orphan.Revision
	restRequest(t, f.router, http.MethodPut, path, input, http.StatusConflict)

	// Even though the account and the number of references are unchanged,
	// replacing an exact credential binding invalidates the previous revision.
	restSaveChannel(t, f, ch.ID, testConfig(objects.ChannelEgressConfig{Isolation: IsolationStrict}),
		[]objects.ChannelEgressBinding{{CredentialID: CredentialID("rotated-fixture-key"), AccountID: account.ID}}, http.StatusOK)
	rekeyed := exitEditOption(t, f, account.ID)
	require.Equal(t, orphan.BindingCount, rekeyed.BindingCount)
	require.NotEqual(t, orphan.Revision, rekeyed.Revision)
	restRequest(t, f.router, http.MethodPut, path, input, http.StatusConflict)

	// A standard channel can retain a valid binding but must not change a strict exit.
	restSaveChannel(t, f, ch.ID, testConfig(objects.ChannelEgressConfig{}),
		[]objects.ChannelEgressBinding{{CredentialID: CredentialID("rotated-fixture-key"), AccountID: account.ID}}, http.StatusOK)
	input.ExpectedRevision = exitEditOption(t, f, account.ID).Revision
	restRequest(t, f.router, http.MethodPut, path, input, http.StatusConflict)
	s, err := activeStore()
	require.NoError(t, err)
	require.Equal(t, editFixtureOldExit, readExitEditAccount(t, s, account.ID).ProxyURL)
}

func TestAccountExitEditRequiresOnePlainAccountForWholeChannel(t *testing.T) {
	f := restSetup(t)
	seedExitEditPresets(t, f, savedExitPreset{URL: editFixtureNewExit})
	a := restCreateAccount(t, f, "network A", editFixtureOldExit)
	b := restCreateAccount(t, f, "network B", editFixtureOldExit)
	ch := restCreateChannel(t, f, "scoped account network", objects.ChannelCredentials{APIKeys: []string{"local-one", "local-two"}})
	bindings := []objects.ChannelEgressBinding{{CredentialID: CredentialID("local-one"), AccountID: a.ID}, {CredentialID: CredentialID("local-two"), AccountID: b.ID}}
	config := testConfig(objects.ChannelEgressConfig{Isolation: IsolationStrict})
	refuse := func() {
		t.Helper()
		option := exitEditOption(t, f, a.ID)
		before := settingsStoreRaw(t, f, ch.ID)
		input := accountExitPresetInput{ChannelID: ch.ID, PresetURL: editFixtureNewExit, ExpectedRevision: option.Revision, Confirmed: true}
		restRequest(t, f.router, http.MethodPut, fmt.Sprintf("/accounts/%d/exit-preset", a.ID), input, http.StatusConflict)
		require.Equal(t, before, settingsStoreRaw(t, f, ch.ID))
		require.Equal(t, option, exitEditOption(t, f, a.ID))
	}
	restSaveChannel(t, f, ch.ID, config, bindings, http.StatusOK)
	refuse() // Exclusive to this channel is not enough if another account serves its other key.
	bindings[1].AccountID = a.ID
	config.Persona = "headers"
	restSaveChannel(t, f, ch.ID, config, bindings, http.StatusOK)
	refuse() // This editor is not authorized to maintain a different client mode.
}

func TestAccountExitPresetEditRequiresOwnerAndConfirmation(t *testing.T) {
	f := restSetup(t)
	seedExitEditPresets(t, f, savedExitPreset{URL: editFixtureNewExit})
	account := restCreateAccount(t, f, "fixture account", editFixtureOldExit)
	ch := bindExitEditChannel(t, f, "strict channel", account.ID, editFixtureKey)
	path := fmt.Sprintf("/accounts/%d/exit-preset", account.ID)
	input := accountExitPresetInput{ChannelID: ch.ID, ExpectedRevision: exitEditOption(t, f, account.ID).Revision, PresetURL: editFixtureNewExit, Confirmed: true}

	scoped := &ent.User{ID: 2, Status: user.StatusActivated, Scopes: []string{string(scopes.ScopeReadChannels), string(scopes.ScopeWriteChannels)}}
	ctx := contexts.WithUser(context.Background(), scoped)
	ctx, err := authz.WithPrincipal(ctx, authz.Principal{Type: authz.PrincipalTypeUser, UserID: &scoped.ID})
	require.NoError(t, err)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Request = c.Request.WithContext(ctx); c.Next() })
	RegisterRoutes(router.Group("/admin/axo"), f.db, nil, nil)
	restRequest(t, router, http.MethodGet, "/channel-exit-options", nil, http.StatusForbidden)
	restRequest(t, router, http.MethodPut, path, input, http.StatusForbidden)

	unconfirmed := input
	unconfirmed.Confirmed = false
	restRequest(t, f.router, http.MethodPut, path, unconfirmed, http.StatusBadRequest)
	forged := input
	forged.PresetURL = "http://forged:fixture-request-secret@127.0.0.1:30882"
	response := restRequest(t, f.router, http.MethodPut, path, forged, http.StatusBadRequest)
	require.NotContains(t, response.Body.String(), "fixture-request-secret")
	missing := input
	missing.ChannelID = ch.ID + 1000
	restRequest(t, f.router, http.MethodPut, path, missing, http.StatusNotFound)

	s, err := activeStore()
	require.NoError(t, err)
	require.Equal(t, editFixtureOldExit, readExitEditAccount(t, s, account.ID).ProxyURL)
}

func TestAccountExitPresetEditRejectsDiskDriftAndFailedSave(t *testing.T) {
	f := restSetup(t)
	seedExitEditPresets(t, f, savedExitPreset{URL: editFixtureOldExit}, savedExitPreset{URL: editFixtureNewExit})
	account := restCreateAccount(t, f, "fixture account", editFixtureOldExit)
	ch := bindExitEditChannel(t, f, "strict channel", account.ID, editFixtureKey)
	s, err := activeStore()
	require.NoError(t, err)
	before := readExitEditAccount(t, s, account.ID)
	stateFile := s.path
	disk, err := os.ReadFile(stateFile)
	require.NoError(t, err)
	drifted := append(append([]byte(nil), disk...), '\n')
	require.NoError(t, os.WriteFile(stateFile, drifted, 0600))

	option := exitEditOption(t, f, account.ID)
	path := fmt.Sprintf("/accounts/%d/exit-preset", account.ID)
	input := accountExitPresetInput{ChannelID: ch.ID, ExpectedRevision: option.Revision, Confirmed: true}
	for _, preset := range []string{editFixtureOldExit, editFixtureNewExit} {
		input.PresetURL = preset
		restRequest(t, f.router, http.MethodPut, path, input, http.StatusConflict)
	}
	unchanged, err := os.ReadFile(stateFile)
	require.NoError(t, err)
	require.Equal(t, drifted, unchanged)
	require.Equal(t, before, readExitEditAccount(t, s, account.ID))

	require.NoError(t, os.WriteFile(stateFile, disk, 0600))
	s.mu.Lock()
	s.path = filepath.Join(f.stateDir, "missing-parent", "axo.json")
	s.mu.Unlock()
	t.Cleanup(func() { s.mu.Lock(); s.path = stateFile; s.mu.Unlock() })
	input.PresetURL = editFixtureNewExit
	restRequest(t, f.router, http.MethodPut, path, input, http.StatusInternalServerError)
	unchanged, err = os.ReadFile(stateFile)
	require.NoError(t, err)
	require.Equal(t, disk, unchanged)
	require.Equal(t, before, readExitEditAccount(t, s, account.ID))
	require.Equal(t, option.Revision, exitEditOption(t, f, account.ID).Revision)
}

func TestAccountExitSQLiteWriterReservationExcludesIndependentBindingWriter(t *testing.T) {
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "exit-lock.db")) + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(20)"
	db := enttest.NewEntClient(t, "sqlite3", dsn)
	defer db.Close()
	writer, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer writer.Close()
	ctx, cancel := context.WithTimeout(authz.WithSystemBypass(t.Context(), "exit-lock-fixture"), 5*time.Second)
	defer cancel()
	ch := restCreateChannel(t, restFixture{db: db, ctx: ctx}, "binding lock fixture", objects.ChannelCredentials{APIKey: editFixtureKey})
	require.NoError(t, writer.PingContext(ctx))

	tx, err := db.Tx(ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	require.NoError(t, LockAccountExitSQLite(ctx, tx))

	const bindingWrite = "UPDATE channels SET settings = json_set(settings, '$.axoEgress', json(?)) WHERE id = ?"
	egress := fmt.Sprintf(`{"config":{"isolation":"strict"},"bindings":[{"credential_id":%q,"account_id":1}]}`, CredentialID(editFixtureKey))
	_, err = writer.ExecContext(ctx, bindingWrite, egress, ch.ID)
	require.ErrorContains(t, err, "locked")
	require.NoError(t, tx.Rollback())

	_, err = writer.ExecContext(ctx, bindingWrite, egress, ch.ID)
	require.NoError(t, err)
	refs, _, err := scanAccountExitReferences(ctx, db, 0, nil)
	require.NoError(t, err)
	require.Equal(t, []accountExitChannelReference{{ChannelID: ch.ID, CredentialID: CredentialID(editFixtureKey), Status: channel.StatusEnabled, Strict: true}}, refs[1])
}

func TestAccountExitRevisionUsesPrivateIdentityAndCanonicalReferenceSet(t *testing.T) {
	account := storedAccount{
		Account:         Account{ID: 4, ProxyURL: "http://fixture:old-secret@127.0.0.1:30881"},
		ClaudeNamespace: "claude-identity", CodexNamespace: "codex-identity",
	}
	first := accountExitChannelReference{ChannelID: 7, CredentialID: CredentialID("first exact key"), Status: channel.StatusEnabled, Strict: true}
	second := accountExitChannelReference{ChannelID: 9, CredentialID: CredentialID("second exact key"), Status: channel.StatusDisabled, Strict: true}
	salt := []byte("fixture instance one salt")
	revision := accountExitRevision(salt, account, []accountExitChannelReference{first, second})
	require.True(t, validCredentialID(revision))
	require.Equal(t, revision, accountExitRevision(salt, account, []accountExitChannelReference{second, first}))
	require.NotEqual(t, revision, accountExitRevision([]byte("fixture instance two salt"), account, []accountExitChannelReference{first, second}))
	authChanged := account
	authChanged.ProxyURL = "http://fixture:new-secret@127.0.0.1:30881"
	require.Equal(t, publicAccount(authChanged.Account), publicAccount(account.Account))
	require.NotEqual(t, revision, accountExitRevision(salt, authChanged, []accountExitChannelReference{first, second}))
	identityChanged := account
	identityChanged.CodexNamespace = "different-codex-identity"
	require.NotEqual(t, revision, accountExitRevision(salt, identityChanged, []accountExitChannelReference{first, second}))
	second.CredentialID = CredentialID("replacement exact key")
	require.NotEqual(t, revision, accountExitRevision(salt, account, []accountExitChannelReference{first, second}))
}
