package gql

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gqlclient "github.com/99designs/gqlgen/client"
	"github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/axo"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestChannelAccountExitPresetGraphQL(t *testing.T) {
	axo.Shutdown()
	root := t.TempDir()
	require.NoError(t, axo.Initialize(filepath.Join(root, "egress")))
	t.Cleanup(axo.Shutdown)
	db := enttest.NewEntClient(t, "sqlite3", ":memory:")
	t.Cleanup(func() { _ = db.Close() })
	channels := biz.NewChannelServiceForTest(db)
	t.Cleanup(channels.Stop)
	handler := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: channels}).Graphql
	as := func(isOwner bool) *gqlclient.Client {
		return gqlclient.New(handler, func(r *gqlclient.Request) {
			u := &ent.User{ID: 7, IsOwner: isOwner, Status: user.StatusActivated, Scopes: []string{"read_channels", "write_channels"}}
			r.HTTP = r.HTTP.WithContext(contexts.WithUser(authz.NewUserContext(r.HTTP.Context(), u.ID), u))
		})
	}
	owner, channelEditor := as(true), as(false)
	seed := authz.WithTestBypass(t.Context())
	const chosen, other, ordinary = "http://127.0.0.1:10981", "http://127.0.0.1:10982", "http://127.0.0.1:10983"
	const username, password = "synthetic-account-user", "synthetic@private:password"
	presets := []biz.ProxyPreset{{Name: "one", URL: chosen, Username: username, Password: password}, {Name: "two", URL: other}}
	encoded, err := json.Marshal(presets)
	require.NoError(t, err)
	catalog := db.System.Create().SetKey(biz.SystemKeyProxyPresets).SetValue(string(encoded)).SaveX(seed)

	const fields = `{id settings{proxy{url} axoEgress{bindings{credentialID accountID}}}}`
	const create = `mutation($i:CreateChannelInput!){ch:createChannel(input:$i)` + fields + `}`
	const update = `mutation($id:ID!,$i:UpdateChannelInput!){ch:updateChannel(id:$id,input:$i)` + fields + `}`
	const duplicate = `mutation($id:ID!,$i:CreateChannelInput!){ch:duplicateChannel(sourceID:$id,input:$i)` + fields + `}`
	type wireChannel struct {
		ID       string
		Settings struct {
			Proxy     *struct{ URL string }
			AxoEgress *struct {
				Bindings []struct {
					CredentialID string
					AccountID    int
				}
			}
		}
	}
	post := func(cli *gqlclient.Client, mutation string, input map[string]any, id string) (wireChannel, error) {
		args := []gqlclient.Option{gqlclient.Var("i", input)}
		if id != "" {
			args = append(args, gqlclient.Var("id", id))
		}
		var data struct{ Ch wireChannel }
		err := cli.Post(mutation, &data, args...)
		return data.Ch, err
	}
	egress := func(isolation string, ref any) map[string]any {
		e := map[string]any{"config": map[string]any{
			"persona": "none", "profileID": "", "gate": "basic", "auth": "x-api-key", "instructions": "top", "isolation": isolation,
			"ompHistoryCompatibility": false, "ompToolNameRewrite": false, "headerTemplateID": "",
		}}
		if ref != nil {
			e["accountExitPresetURL"] = ref
		}
		return e
	}
	input := func(name string, e map[string]any) map[string]any {
		return map[string]any{
			"type": "openai", "name": name,
			"credentials":     map[string]any{"apiKeys": []string{"fixture-one", "fixture-two"}},
			"supportedModels": []string{}, "defaultTestModel": "",
			"settings": map[string]any{"proxy": map[string]any{"type": "url", "url": ordinary}, "axoEgress": e},
		}
	}
	changes := func(e map[string]any) map[string]any {
		return map[string]any{"settings": map[string]any{"axoEgress": e}}
	}
	accountState := func() string {
		b, err := os.ReadFile(filepath.Join(root, "axo.json"))
		require.NoError(t, err)
		return string(b)
	}

	// An ordinary form resending its all-default block requires no owner.
	plain, err := post(channelEditor, create, input("ordinary", egress("standard", nil)), "")
	require.NoError(t, err)
	require.NotNil(t, plain.Settings.AxoEgress)
	require.Empty(t, plain.Settings.AxoEgress.Bindings)
	before := accountState()
	// Disabled keys are still target identities and must be bound on edit.
	plainRow := db.Channel.Query().Where(channel.NameEQ("ordinary")).OnlyX(seed)
	db.Channel.UpdateOneID(plainRow.ID).SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "fixture-two"}}).SaveX(seed)
	for _, tc := range []struct {
		cli    *gqlclient.Client
		config map[string]any
		want   string
	}{
		{channelEditor, egress("strict", chosen), "activated system owner"},
		{owner, egress("standard", chosen), "strict isolation"},
		{owner, egress("strict", ""), "valid non-scoped"},
		{owner, egress("strict", "http://do-not-echo:test@localhost:10981"), "valid non-scoped"},
		{owner, egress("strict", "https://localhost:10981"), "does not exist"},
	} {
		_, err := post(tc.cli, create, input("no orphan", tc.config), "")
		require.ErrorContains(t, err, tc.want)
		require.NotContains(t, err.Error(), "do-not-echo")
	}
	// Failure after preparing an automatic account (not just rejected lookup).
	bad := input("late validation", egress("strict", chosen))
	bad["settings"].(map[string]any)["headerOverrideOperations"] = []map[string]any{{"op": "set", "path": "", "value": "x"}}
	_, err = post(owner, create, bad, "")
	require.ErrorContains(t, err, "empty path")
	// The real GraphQL Transactioner must undo the first mutation even when
	// its channel and staged account succeeded and a later field fails.
	var rolledBack map[string]any
	err = owner.Post(`mutation($i:CreateChannelInput!){first:createChannel(input:$i){id} second:createChannel(input:$i){id}}`, &rolledBack, gqlclient.Var("i", input("same transaction", egress("strict", chosen))))
	require.Error(t, err)
	require.True(t, before == accountState())
	// Refuse a failed account-store publish without leaving a channel, a
	// transaction lock or an in-memory-only account. No permission-bit or
	// OS-specific failure injection: a directory cannot be replaced by a file.
	path := filepath.Join(root, "axo.json")
	require.NoError(t, os.Rename(path, path+".original"))
	require.NoError(t, os.Mkdir(path, 0700))
	_, err = post(owner, create, input("cannot publish account", egress("strict", chosen)), "")
	require.ErrorContains(t, err, "could not save automatic channel accounts")
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Rename(path+".original", path))
	require.True(t, before == accountState())
	require.Equal(t, 1, db.Channel.Query().CountX(seed))

	strict, err := post(owner, create, input("strict", egress("strict", chosen)), "")
	require.NoError(t, err)
	require.Equal(t, ordinary, strict.Settings.Proxy.URL)
	require.Len(t, strict.Settings.AxoEgress.Bindings, 2)
	identity := strict.Settings.AxoEgress.Bindings[0].AccountID
	require.Positive(t, identity)
	var digests []string
	for _, b := range strict.Settings.AxoEgress.Bindings {
		require.Equal(t, identity, b.AccountID)
		digests = append(digests, b.CredentialID)
	}
	require.ElementsMatch(t, []string{axo.CredentialID("fixture-one"), axo.CredentialID("fixture-two")}, digests)
	var raw []string
	require.NoError(t, db.Channel.Query().Where(channel.NameEQ("strict")).Select(channel.FieldSettings).Scan(seed, &raw))
	require.Len(t, raw, 1)
	for _, v := range []string{"accountExitPresetURL", chosen, username, "synthetic@private"} {
		require.False(t, strings.Contains(raw[0], v), "input reference or private proxy leaked into the channel")
	}
	var unreadable map[string]any
	err = owner.Post(`query($id:ID!){node(id:$id){... on Channel{settings{axoEgress{accountExitPresetURL}}}}}`, &unreadable, gqlclient.Var("id", strict.ID))
	require.ErrorContains(t, err, "Cannot query field")
	require.False(t, strings.Contains(accountState(), "accountExitPresetURL"))

	// Ordinary -> strict also binds both keys, but does not overwrite its normal proxy.
	switchOn, err := post(owner, update, changes(egress("strict", chosen)), plain.ID)
	require.NoError(t, err)
	require.Len(t, switchOn.Settings.AxoEgress.Bindings, 2)
	require.Equal(t, switchOn.Settings.AxoEgress.Bindings[0].AccountID, switchOn.Settings.AxoEgress.Bindings[1].AccountID)
	require.NotEqual(t, identity, switchOn.Settings.AxoEgress.Bindings[0].AccountID)
	require.Equal(t, ordinary, switchOn.Settings.Proxy.URL)
	// Explicit defaults cover only previously unbound credentials. Using the
	// selector cannot silently assign a different identity even at the same exit.
	swap := egress("strict", chosen)
	swap["bindings"] = []map[string]any{
		{"credentialID": axo.CredentialID("fixture-one"), "accountID": switchOn.Settings.AxoEgress.Bindings[0].AccountID},
		{"credentialID": axo.CredentialID("fixture-two"), "accountID": identity},
	}
	_, err = post(owner, update, changes(swap), strict.ID)
	require.ErrorContains(t, err, "cannot replace a bound identity")

	frozen := accountState()
	defaultOnly := egress("strict", nil)
	defaultOnly["defaultAccountID"] = identity
	count := db.Channel.Query().CountX(seed)
	for _, creds := range []map[string]any{{}, {"gcp": map[string]any{"region": "fixture", "projectID": "project", "jsonData": "{}"}}} {
		for _, selection := range []map[string]any{defaultOnly, egress("strict", chosen)} {
			candidate := input("no credential identity", selection)
			candidate["type"], candidate["credentials"] = "gemini_vertex", creds
			_, err := post(owner, create, candidate, "")
			require.ErrorContains(t, err, "bindable channel credential")
		}
		edit := changes(defaultOnly)
		edit["credentials"] = creds
		_, err := post(owner, update, edit, strict.ID)
		require.ErrorContains(t, err, "bindable channel credential")
	}
	require.Equal(t, count, db.Channel.Query().CountX(seed))
	require.True(t, frozen == accountState())
	_, err = post(owner, create, input("strict", egress("strict", other)), "")
	require.Error(t, err)
	for _, tc := range []struct {
		m     string
		input map[string]any
	}{
		{update, changes(egress("strict", other))},
		{duplicate, input("wrong retained exit", egress("strict", other))},
	} {
		_, err := post(owner, tc.m, tc.input, strict.ID)
		require.ErrorContains(t, err, "different exit")
	}
	_, err = post(channelEditor, update, changes(egress("strict", chosen)), strict.ID)
	require.ErrorContains(t, err, "activated system owner")
	check, err := post(owner, update, changes(egress("strict", chosen)), strict.ID)
	require.NoError(t, err)
	require.Equal(t, strict.Settings.AxoEgress, check.Settings.AxoEgress)
	copy, err := post(owner, duplicate, input("reuse both keys", egress("strict", chosen)), strict.ID)
	require.NoError(t, err)
	require.Equal(t, strict.Settings.AxoEgress, copy.Settings.AxoEgress)
	require.True(t, frozen == accountState(), "retaining bindings rewrote an account")

	// An explicitly independent duplicate does not change the source identity.
	fresh := egress("strict", other)
	fresh["bindings"] = []any{}
	separate, err := post(owner, duplicate, input("separate copy", fresh), strict.ID)
	require.NoError(t, err)
	require.NotEqual(t, identity, separate.Settings.AxoEgress.Bindings[0].AccountID)
	require.Equal(t, 2, len(separate.Settings.AxoEgress.Bindings))

	// Exact URL match alone is not a match to a bound *transport* after private
	// preset authentication rotates. Validation fails, it never rewrites the account.
	presets[0].Password = "new-directory-only"
	encoded, err = json.Marshal(presets)
	require.NoError(t, err)
	db.System.UpdateOneID(catalog.ID).SetValue(string(encoded)).SaveX(seed)
	frozen = accountState()
	_, err = post(owner, update, changes(egress("strict", chosen)), strict.ID)
	require.ErrorContains(t, err, "different exit")
	require.True(t, frozen == accountState())
	// Pre-selector clients need not read the directory to keep their binding.
	legacy, err := post(channelEditor, update, changes(egress("strict", nil)), strict.ID)
	require.NoError(t, err)
	require.Equal(t, strict.Settings.AxoEgress, legacy.Settings.AxoEgress)
	// Ordinary JSON config sync cannot import the mutation-only input.
	var imported objects.ChannelEgressSettings
	require.NoError(t, json.Unmarshal([]byte(`{"accountExitPresetURL":"ignored"}`), &imported))
	require.Nil(t, imported.AccountExitPresetURL)
}

func TestAccountExitPresetGraphQLDebugRedaction(t *testing.T) {
	doc, err := parser.ParseQuery(&ast.Source{Input: `mutation UnrelatedName($custom:String!){...Hidden} fragment Hidden on Mutation{... on Mutation{x:updateChannel(id:"id",input:{settings:{axoEgress:{accountExitPresetURL:$custom}}}){id}}}`})
	require.NoError(t, err)
	op := &graphql.OperationContext{Doc: doc, Operation: doc.Operations[0], Variables: map[string]any{"custom": "http://do-not-log@host"}}
	require.Equal(t, "<redacted>", graphqlDebugVariables(op))
}
