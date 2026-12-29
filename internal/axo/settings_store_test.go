package axo

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

// Seed the actual JSON column, not ChannelSettings: a typed marshal cannot
// represent unknown settings and may erase the distinction between [] and null.
func settingsStoreSeedRaw(t *testing.T, f restFixture, id int, raw string) *ent.Channel {
	t.Helper()
	require.True(t, json.Valid([]byte(raw)))
	affected, err := f.db.Channel.Update().Where(channel.IDEQ(id)).Modify(func(update *sql.UpdateBuilder) {
		update.Set(channel.FieldSettings, raw)
	}).Save(f.ctx)
	require.NoError(t, err)
	require.Equal(t, 1, affected)
	return restLoadedChannel(t, f, id)
}

func settingsStoreRaw(t *testing.T, f restFixture, id int) string {
	t.Helper()
	var values []string
	err := f.db.Channel.Query().Where(channel.IDEQ(id)).Select(channel.FieldSettings).Scan(f.ctx, &values)
	require.NoError(t, err)
	require.Len(t, values, 1)
	return values[0]
}

func settingsStoreObject(t *testing.T, raw string) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(raw), &fields))
	return fields
}

func settingsStoreRestart(t *testing.T, f restFixture, raw []byte) {
	t.Helper()
	Shutdown()
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(f.stateDir), "axo.json"), raw, 0600))
	require.NoError(t, Initialize(f.stateDir))
}

func TestMigrateLegacyChannelsPreservesSettingsAndIdentity(t *testing.T) {
	f := restSetup(t)
	account := restCreateAccount(t, f, "migration identity", "http://127.0.0.1:10081")
	legacyChannel := restCreateChannel(t, f, "legacy settings", objects.ChannelCredentials{APIKeys: []string{" exact-key ", "disabled-key"}})
	_, err := f.db.Channel.UpdateOneID(legacyChannel.ID).
		SetStatus(channel.StatusDisabled).
		SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "disabled-key"}}).Save(f.ctx)
	require.NoError(t, err)
	withoutLegacy := restCreateChannel(t, f, "no legacy entry", objects.ChannelCredentials{APIKey: "unbound-key"})
	const originalSettings = `{
		"futureSettings":{"nested":[null,{"large":9007199254740993,"enabled":false}],"tag":"keep"},
		"modelMappings":[{"from":"public-model","to":"upstream-model"}],
		"overrideHeaders":[{"key":"User-Agent","value":"legacy-agent"}],
		"headerOverrideOperations":[],
		"overrideParameters":"{\"temperature\":0.75}",
		"bodyOverrideOperations":[],
		"passThroughBody":false
	}`
	settingsStoreSeedRaw(t, f, legacyChannel.ID, originalSettings)

	// A stale credential and a nonexistent account are deliberately retained.
	// Migration copies ownership data; it must not silently run edit-time pruning.
	legacy := fmt.Sprintf(`{"%d":{"config":{
		"persona":"codex-cli","profile_id":"synthetic-codex","gate":"ag",
		"auth":"bearer","instructions":"fold","isolation":"strict",
		"omp_history_compatibility":true,"omp_tool_name_rewrite":false,
		"header_template_id":"legacy-template"
	},"bindings":{"%s":%d,"%s":%d,"%s":98765}}}`,
		legacyChannel.ID, CredentialID(" exact-key "), account.ID,
		CredentialID("disabled-key"), account.ID, CredentialID("removed-key"))
	diskPath := filepath.Join(filepath.Dir(f.stateDir), "axo.json")
	disk, err := os.ReadFile(diskPath)
	require.NoError(t, err)
	disk, err = sjson.SetRawBytes(disk, "channels", []byte(legacy))
	require.NoError(t, err)
	disk, err = sjson.SetRawBytes(disk, "api_key_profiles", []byte(`{ "31" : "omp", "41" : "default" }`))
	require.NoError(t, err)
	disk, err = sjson.SetRawBytes(disk, "future_state", []byte(`{"opaque":[true,9007199254740993]}`))
	require.NoError(t, err)
	settingsStoreRestart(t, f, disk)
	originalDisk := settingsStoreObject(t, string(disk))

	s, err := activeStore()
	require.NoError(t, err)
	s.mu.RLock()
	originalAccount := s.state.Accounts[account.ID]
	s.mu.RUnlock()
	require.NotEmpty(t, originalAccount.ClaudeNamespace)
	require.NotEmpty(t, originalAccount.CodexNamespace)
	require.NotEqual(t, originalAccount.ClaudeNamespace, originalAccount.CodexNamespace)

	seed := bytes.Repeat([]byte{0x5a}, 32)
	require.NoError(t, os.WriteFile(filepath.Join(f.stateDir, "claude-seed.bin"), seed, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(f.stateDir, "codex-state.json"), []byte(`{"installations":{"existing":"fixed-installation"},"sessions":{"opaque":"keep"}}`), 0600))
	identityFiles := make(map[string][]byte)
	for _, name := range []string{"profiles.json", "synthetic.json", "claude-seed.bin", "codex-state.json", "omp-device-salt"} {
		identityFiles[name], err = os.ReadFile(filepath.Join(f.stateDir, name))
		require.NoError(t, err)
	}

	require.NoError(t, MigrateLegacyChannels(f.ctx, f.db))
	migrated := restLoadedChannel(t, f, legacyChannel.ID)
	require.NotNil(t, migrated.Settings)
	require.NotNil(t, migrated.Settings.AxoEgress)
	require.Equal(t, objects.ChannelEgressConfig{
		Persona: "codex-cli", ProfileID: "synthetic-codex", Gate: "ag",
		Auth: "bearer", Instructions: "fold", Isolation: "strict",
		OMPHistoryCompatibility: true, OMPToolNameRewrite: true, HeaderTemplateID: "legacy-template",
	}, migrated.Settings.AxoEgress.Config)
	require.ElementsMatch(t, []objects.ChannelEgressBinding{
		{CredentialID: CredentialID(" exact-key "), AccountID: account.ID},
		{CredentialID: CredentialID("disabled-key"), AccountID: account.ID},
		{CredentialID: CredentialID("removed-key"), AccountID: 98765},
	}, migrated.Settings.AxoEgress.Bindings)
	require.Equal(t, channel.StatusDisabled, migrated.Status)
	require.Equal(t, legacyChannel.Credentials, migrated.Credentials)

	storedFields := settingsStoreObject(t, settingsStoreRaw(t, f, legacyChannel.ID))
	originalFields := settingsStoreObject(t, originalSettings)
	require.Len(t, storedFields, len(originalFields)+1)
	for key, value := range originalFields {
		require.JSONEq(t, string(value), string(storedFields[key]), key)
	}
	require.Equal(t, "[]", string(storedFields["headerOverrideOperations"]))
	require.Equal(t, "[]", string(storedFields["bodyOverrideOperations"]))
	require.NotNil(t, migrated.Settings.HeaderOverrideOperations)
	require.Empty(t, migrated.Settings.HeaderOverrideOperations)
	require.NotNil(t, migrated.Settings.BodyOverrideOperations)
	require.Empty(t, migrated.Settings.BodyOverrideOperations)
	view := restChannelView(migrated, map[int]storedAccount{account.ID: originalAccount})
	require.Zero(t, view.HeaderOverrideCount, "explicit [] must suppress the nonempty legacy headers")
	require.Zero(t, view.BodyOverrideCount, "explicit [] must suppress the nonempty legacy body")

	defaultChannel := restLoadedChannel(t, f, withoutLegacy.ID)
	require.NotNil(t, defaultChannel.Settings)
	require.Equal(t, &objects.ChannelEgressSettings{
		Config: testConfig(objects.ChannelEgressConfig{OMPToolNameRewrite: true}),
		Bindings: []objects.ChannelEgressBinding{},
	}, defaultChannel.Settings.AxoEgress)

	assertIdentityUnchanged := func() {
		t.Helper()
		currentDisk, err := os.ReadFile(diskPath)
		require.NoError(t, err)
		fields := settingsStoreObject(t, string(currentDisk))
		require.NotContains(t, fields, "channels")
		require.Equal(t, "true", string(fields["egress_settings_migrated"]))
		for key, value := range originalDisk {
			if key != "channels" {
				require.Equal(t, value, fields[key], "raw disk field %s", key)
			}
		}
		store, err := activeStore()
		require.NoError(t, err)
		store.mu.RLock()
		storedAccount := store.state.Accounts[account.ID]
		store.mu.RUnlock()
		require.Equal(t, originalAccount, storedAccount)
		require.Equal(t, "omp", ClientProfile(31))
		require.Equal(t, "default", ClientProfile(41))
		for name, contents := range identityFiles {
			current, err := os.ReadFile(filepath.Join(f.stateDir, name))
			require.NoError(t, err)
			require.Equal(t, contents, current, name)
		}
	}
	assertIdentityUnchanged()

	// Both an ordinary repeat and recovery with the old channels map restored
	// must respect a later explicit database choice of tool rewriting=false.
	_, err = SaveChannelEgress(f.ctx, f.db, defaultChannel, objects.ChannelEgressSettings{
		Config: testConfig(objects.ChannelEgressConfig{OMPToolNameRewrite: false}),
	}, nil)
	require.NoError(t, err)
	beforeRepeat := settingsStoreRaw(t, f, withoutLegacy.ID)
	legacyBeforeRepeat := settingsStoreRaw(t, f, legacyChannel.ID)
	require.NoError(t, MigrateLegacyChannels(f.ctx, f.db))
	require.Equal(t, beforeRepeat, settingsStoreRaw(t, f, withoutLegacy.ID))
	settingsStoreRestart(t, f, disk)
	require.NoError(t, MigrateLegacyChannels(f.ctx, f.db))
	require.Equal(t, beforeRepeat, settingsStoreRaw(t, f, withoutLegacy.ID))
	require.Equal(t, legacyBeforeRepeat, settingsStoreRaw(t, f, legacyChannel.ID))
	require.False(t, ChannelConfigFor(restLoadedChannel(t, f, withoutLegacy.ID)).OMPToolNameRewrite)
	assertIdentityUnchanged()
}

func TestMigrateLegacyChannelsFailureRetainsDiskAndRollsBackSettings(t *testing.T) {
	f := restSetup(t)
	ch := restCreateChannel(t, f, "migration rollback", objects.ChannelCredentials{APIKey: "key"})
	settingsStoreSeedRaw(t, f, ch.ID, `{"future":{"keep":true},"headerOverrideOperations":[],"bodyOverrideOperations":[]}`)
	beforeSettings := settingsStoreRaw(t, f, ch.ID)
	legacy := fmt.Sprintf(`{
		"%d":{"config":{"persona":"none"},"bindings":{"%s":17}},
		"%d":{"config":{"persona":"headers"},"bindings":{}}
	}`, ch.ID, CredentialID("key"), ch.ID+1000)
	diskPath := filepath.Join(filepath.Dir(f.stateDir), "axo.json")
	disk, err := os.ReadFile(diskPath)
	require.NoError(t, err)
	disk, err = sjson.SetRawBytes(disk, "channels", []byte(legacy))
	require.NoError(t, err)
	settingsStoreRestart(t, f, disk)

	// The missing row is discovered after existing rows have been patched.
	err = MigrateLegacyChannels(f.ctx, f.db)
	require.ErrorContains(t, err, "has no database row")
	afterDisk, err := os.ReadFile(diskPath)
	require.NoError(t, err)
	require.Equal(t, disk, afterDisk)
	require.Equal(t, beforeSettings, settingsStoreRaw(t, f, ch.ID))
	store, err := activeStore()
	require.NoError(t, err)
	require.JSONEq(t, legacy, string(store.legacyChannels()))
	store.mu.RLock()
	migrated := store.state.EgressSettingsMigrated
	store.mu.RUnlock()
	require.False(t, migrated)
}

func TestSaveChannelEgressRejectsInvalidChangesAtomically(t *testing.T) {
	f := restSetup(t)
	account := restCreateAccount(t, f, "atomic exit", "http://127.0.0.1:10081")
	ch := restCreateChannel(t, f, "atomic settings", objects.ChannelCredentials{APIKeys: []string{"enabled-key", "disabled-key"}})
	_, err := f.db.Channel.UpdateOneID(ch.ID).SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "disabled-key"}}).Save(f.ctx)
	require.NoError(t, err)
	ch = settingsStoreSeedRaw(t, f, ch.ID, `{
		"future":{"nested":[1,false,null]},
		"headerOverrideOperations":[{"op":"set","path":"X-Existing","value":"keep"}],
		"bodyOverrideOperations":[{"op":"set","path":"temperature","value":"0.25"}]
	}`)
	bindings := []objects.ChannelEgressBinding{
		{CredentialID: CredentialID("enabled-key"), AccountID: account.ID},
		{CredentialID: CredentialID("disabled-key"), AccountID: account.ID},
	}
	ch, err = SaveChannelEgress(f.ctx, f.db, ch, objects.ChannelEgressSettings{
		Config: testConfig(objects.ChannelEgressConfig{Persona: "headers", Isolation: "strict"}),
		Bindings: bindings,
	}, nil)
	require.NoError(t, err)
	before := settingsStoreRaw(t, f, ch.ID)

	for _, test := range []struct {
		name string
		config objects.ChannelEgressConfig
		bindings []objects.ChannelEgressBinding
		wantError string
	}{
		{
			name: "bad profile",
			config: testConfig(objects.ChannelEgressConfig{Persona: "claude-code", ProfileID: "missing-profile", Gate: "ag", Isolation: "strict"}),
			bindings: bindings,
			wantError: "profile_id",
		},
		{
			name: "strict binding missing for disabled key",
			config: testConfig(objects.ChannelEgressConfig{Persona: "headers", Gate: "ag", Isolation: "strict"}),
			bindings: bindings[:1],
			wantError: "including disabled credentials",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			headers := []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "X-Rejected", Value: "must not persist"}}
			updated, err := SaveChannelEgress(f.ctx, f.db, restLoadedChannel(t, f, ch.ID), objects.ChannelEgressSettings{
				Config: test.config, Bindings: test.bindings,
			}, &headers)
			require.ErrorContains(t, err, test.wantError)
			require.Nil(t, updated)
			require.Equal(t, before, settingsStoreRaw(t, f, ch.ID), "rejected config, bindings and headers must leave the entire raw settings value untouched")
		})
	}
}

func TestSaveChannelEgressHeadersStrictUsesAccountProxyAndReplacesOnlyHeaders(t *testing.T) {
	f := restSetup(t)
	const privateProxy = "http://alice:secret@127.0.0.1:10081"
	account := restCreateAccount(t, f, "headers exit", privateProxy)
	require.Equal(t, "http://127.0.0.1:10081", account.ProxyURL)
	ch := restCreateChannel(t, f, "headers strict", objects.ChannelCredentials{APIKey: "key"})
	const original = `{
		"future":{"large":9007199254740993,"array":[]},
		"overrideHeaders":[{"key":"User-Agent","value":"legacy-agent"}],
		"headerOverrideOperations":[{"op":"set","path":"User-Agent","value":"old-agent"}],
		"overrideParameters":"{\"temperature\":0.75}",
		"bodyOverrideOperations":[{"op":"set","path":"temperature","value":"0.25"}]
	}`
	ch = settingsStoreSeedRaw(t, f, ch.ID, original)
	headers := []objects.OverrideOperation{}
	updated, err := SaveChannelEgress(f.ctx, f.db, ch, objects.ChannelEgressSettings{
		Config: testConfig(objects.ChannelEgressConfig{Persona: "headers", ProfileID: "synthetic-claude", Isolation: "strict"}),
		Bindings: []objects.ChannelEgressBinding{{CredentialID: CredentialID("key"), AccountID: account.ID}},
	}, &headers)
	require.NoError(t, err)
	require.NotNil(t, updated.Settings.HeaderOverrideOperations)
	require.Empty(t, updated.Settings.HeaderOverrideOperations)
	fields := settingsStoreObject(t, settingsStoreRaw(t, f, ch.ID))
	originalFields := settingsStoreObject(t, original)
	require.Len(t, fields, len(originalFields)+1)
	require.Equal(t, "[]", string(fields["headerOverrideOperations"]))
	for key, value := range originalFields {
		if key != "headerOverrideOperations" {
			require.JSONEq(t, string(value), string(fields[key]), key)
		}
	}
	view := restChannelView(updated, nil)
	require.Zero(t, view.HeaderOverrideCount)
	require.Equal(t, 1, view.BodyOverrideCount)
	require.True(t, Protected(updated))
	resolved, source, display, err := ResolveEgressConfig(EgressTarget{
		Channel: updated, CredentialRef: "key",
		ChannelProxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled},
	})
	require.NoError(t, err)
	require.Equal(t, "none", resolved.Persona)
	require.Equal(t, account.ID, resolved.AccountID)
	require.True(t, resolved.ProxyURL == privateProxy, "strict transport must retain the account's authentication")
	require.Equal(t, ProxySourceAccount, source)
	require.NotContains(t, display, "secret")
	require.Empty(t, resolved.ProfileID, "headers must not select a TLS persona profile")
	require.Empty(t, resolved.Namespace)
}

func TestSaveChannelEgressPrunesUnchangedBindingsAndExplicitEmptyRebindsAll(t *testing.T) {
	f := restSetup(t)
	originalAccount := restCreateAccount(t, f, "original owner", "http://127.0.0.1:10081")
	defaultAccount := restCreateAccount(t, f, "new default owner", "http://127.0.0.1:10082")
	for _, mode := range []string{"nil", "equal reordered"} {
		t.Run(mode, func(t *testing.T) {
			ch := restCreateChannel(t, f, mode, objects.ChannelCredentials{APIKeys: []string{"keep-key", "removed-key", "disabled-key"}})
			ch = settingsStoreSeedRaw(t, f, ch.ID, `{"future":{"keep":true},"bodyOverrideOperations":[]}`)
			config := testConfig(objects.ChannelEgressConfig{})
			ch, err := SaveChannelEgress(f.ctx, f.db, ch, objects.ChannelEgressSettings{
				Config: config,
				Bindings: []objects.ChannelEgressBinding{
					{CredentialID: CredentialID("keep-key"), AccountID: originalAccount.ID},
					{CredentialID: CredentialID("removed-key"), AccountID: originalAccount.ID},
					{CredentialID: CredentialID("disabled-key"), AccountID: originalAccount.ID},
				},
			}, nil)
			require.NoError(t, err)
			ch, err = f.db.Channel.UpdateOneID(ch.ID).
				SetCredentials(objects.ChannelCredentials{APIKeys: []string{"keep-key", "new-key", "disabled-key"}}).
				SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "disabled-key"}}).Save(f.ctx)
			require.NoError(t, err)
			var bindings []objects.ChannelEgressBinding
			if mode == "equal reordered" {
				prior := ch.Settings.AxoEgress.Bindings
				bindings = []objects.ChannelEgressBinding{prior[2], prior[1], prior[0]}
			}
			ch, err = SaveChannelEgress(f.ctx, f.db, ch, objects.ChannelEgressSettings{
				Config: config, Bindings: bindings, DefaultAccountID: defaultAccount.ID,
			}, nil)
			require.NoError(t, err)
			require.ElementsMatch(t, []objects.ChannelEgressBinding{
				{CredentialID: CredentialID("keep-key"), AccountID: originalAccount.ID},
				{CredentialID: CredentialID("disabled-key"), AccountID: originalAccount.ID},
				{CredentialID: CredentialID("new-key"), AccountID: defaultAccount.ID},
			}, ch.Settings.AxoEgress.Bindings)
			require.Zero(t, ch.Settings.AxoEgress.DefaultAccountID)

			ch, err = SaveChannelEgress(f.ctx, f.db, ch, objects.ChannelEgressSettings{
				Config: config, Bindings: []objects.ChannelEgressBinding{}, DefaultAccountID: defaultAccount.ID,
			}, nil)
			require.NoError(t, err)
			require.ElementsMatch(t, []objects.ChannelEgressBinding{
				{CredentialID: CredentialID("keep-key"), AccountID: defaultAccount.ID},
				{CredentialID: CredentialID("disabled-key"), AccountID: defaultAccount.ID},
				{CredentialID: CredentialID("new-key"), AccountID: defaultAccount.ID},
			}, ch.Settings.AxoEgress.Bindings)
			require.Zero(t, ch.Settings.AxoEgress.DefaultAccountID)
			fields := settingsStoreObject(t, settingsStoreRaw(t, f, ch.ID))
			require.JSONEq(t, `{"keep":true}`, string(fields["future"]))
			require.Equal(t, "[]", string(fields["bodyOverrideOperations"]))
			require.NotContains(t, settingsStoreObject(t, string(fields["axoEgress"])), "default_account_id")
		})
	}
}
