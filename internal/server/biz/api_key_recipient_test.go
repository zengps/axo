package biz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
)

func TestAPIKeyRecipientAssignmentAuthorization(t *testing.T) {
	for _, tt := range []struct {
		name    string
		creator *ent.User
		keyType apikey.Type
		allowed bool
	}{
		{"system owner project key", &ent.User{IsOwner: true, Status: user.StatusActivated}, apikey.TypeUser, true},
		{"system owner service account", &ent.User{IsOwner: true, Status: user.StatusActivated}, apikey.TypeServiceAccount, true},
		{"personal key", &ent.User{IsOwner: true, Status: user.StatusActivated}, apikey.TypePersonal, false},
		{"noauth key", &ent.User{IsOwner: true, Status: user.StatusActivated}, apikey.TypeNoauth, false},
		{"project owner is not system owner", &ent.User{Status: user.StatusActivated}, apikey.TypeUser, false},
		{"deactivated owner", &ent.User{IsOwner: true, Status: user.StatusDeactivated}, apikey.TypeUser, false},
		{"deleted owner", &ent.User{IsOwner: true, Status: user.StatusActivated, DeletedAt: 1}, apikey.TypeUser, false},
		{"missing creator", nil, apikey.TypeUser, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			label, err := recipientLabelForAPIKey(tt.creator, lo.ToPtr("  人员-001  "), tt.keyType)
			if !tt.allowed {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, lo.ToPtr("人员-001"), label)
			}
			label, err = recipientLabelForAPIKey(tt.creator, lo.ToPtr("  "), tt.keyType)
			require.NoError(t, err)
			require.Nil(t, label)
		})
	}
}

func TestAPIKeyRecipientCreationAndPreservation(t *testing.T) {
	svc, db := setupTestAPIKeyService(t, xcache.Config{Mode: xcache.ModeMemory})
	defer db.Close()
	defer svc.Stop()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	creator, err := db.User.Create().SetEmail("recipient-owner@example.com").SetPassword("test").
		SetIsOwner(true).SetStatus(user.StatusActivated).Save(ctx)
	require.NoError(t, err)
	project, err := db.Project.Create().SetName("Recipient project").Save(ctx)
	require.NoError(t, err)
	ctx = contexts.WithUser(ctx, creator)

	key, err := svc.CreateAPIKey(ctx, ent.CreateAPIKeyInput{
		Name: "Assigned", ProjectID: project.ID, RecipientLabel: lo.ToPtr("  人员-001  "),
	})
	require.NoError(t, err)
	require.Equal(t, creator.ID, key.UserID)
	require.Equal(t, lo.ToPtr("人员-001"), key.RecipientLabel)
	for _, disallowed := range []*ent.User{
		{ID: creator.ID, Status: user.StatusActivated},
		{ID: creator.ID, IsOwner: true, Status: user.StatusDeactivated},
		{ID: creator.ID, IsOwner: true, Status: user.StatusActivated, DeletedAt: 1},
	} {
		// WithUser updates a mutable request container. Give each denied
		// caller its own request instead of overwriting the owner's context.
		deniedCtx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
		_, err := svc.CreateAPIKey(contexts.WithUser(deniedCtx, disallowed), ent.CreateAPIKeyInput{
			Name: "Forbidden", ProjectID: project.ID, RecipientLabel: lo.ToPtr("another-person"),
		})
		require.ErrorContains(t, err, "only an active system owner")
	}
	_, err = svc.CreateAPIKey(ctx, ent.CreateAPIKeyInput{
		Name: "Personal", ProjectID: project.ID, Type: lo.ToPtr(apikey.TypePersonal), RecipientLabel: key.RecipientLabel,
	})
	require.ErrorContains(t, err, "only supported for project and service account")

	updated, err := svc.UpdateAPIKey(ctx, key.ID, ent.UpdateAPIKeyInput{Name: lo.ToPtr("Renamed")}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, key.RecipientLabel, updated.RecipientLabel)
	rotated, err := svc.RotateAPIKey(ctx, key.ID)
	require.NoError(t, err)
	require.NotEqual(t, key.Key, rotated.Key)
	require.Equal(t, key.RecipientLabel, rotated.RecipientLabel)
	require.Equal(t, creator.ID, rotated.UserID)

	for _, label := range []*string{nil, lo.ToPtr(" ")} {
		key, err := svc.CreateAPIKey(ctx, ent.CreateAPIKeyInput{
			Name: "Unassigned" + lo.FromPtr(label), ProjectID: project.ID, RecipientLabel: label,
		})
		require.NoError(t, err)
		require.Nil(t, key.RecipientLabel)
	}

	serviceKey, err := svc.CreateAPIKey(ctx, ent.CreateAPIKeyInput{
		Name: "Service account", ProjectID: project.ID, Type: lo.ToPtr(apikey.TypeServiceAccount), RecipientLabel: key.RecipientLabel,
	})
	require.NoError(t, err)
	require.Empty(t, serviceKey.Scopes)
	derived, err := svc.CreateLLMAPIKey(ctx, serviceKey, "Client-created")
	require.NoError(t, err)
	require.Equal(t, serviceKey.RecipientLabel, derived.RecipientLabel)
	require.Equal(t, creator.ID, derived.UserID)

	for _, clear := range []bool{false, true} {
		update := db.APIKey.UpdateOneID(key.ID)
		if clear {
			update.Mutation().ClearRecipientLabel()
		} else {
			update.Mutation().SetRecipientLabel("different-person")
		}
		_, err = update.Save(ctx)
		require.ErrorContains(t, err, "immutable")
	}
	bulk := db.APIKey.Update().Where(apikey.IDEQ(key.ID))
	bulk.Mutation().ClearRecipientLabel()
	_, err = bulk.Save(ctx)
	require.ErrorContains(t, err, "immutable")
}

func TestAPIKeyRecipientEdit(t *testing.T) {
	svc, db := setupTestAPIKeyService(t, xcache.Config{Mode: xcache.ModeMemory})
	defer db.Close()
	defer svc.Stop()
	setup := authz.WithTestBypass(t.Context())
	owner := db.User.Create().SetEmail("owner@example.invalid").SetPassword("fixture").SetIsOwner(true).SaveX(setup)
	project := db.Project.Create().SetName("notes").SaveX(setup)
	session := func() context.Context {
		return contexts.WithProjectID(contexts.WithUser(authz.NewUserContext(t.Context(), owner.ID), owner), project.ID)
	}
	ctx := session()
	profiles := &objects.APIKeyProfiles{ActiveProfile: "A", Profiles: []objects.APIKeyProfile{
		{Name: "A", TemplateID: lo.ToPtr(7), TemplateName: "Linked", ChannelIDs: []int{2, 8}, ChannelTags: []string{"trusted"}},
		{Name: "B", ModelIDs: []string{"restricted"}, ModelMappings: []objects.ModelMapping{{From: "alias", To: "restricted"}}},
	}}
	for _, kind := range []apikey.Type{apikey.TypeUser, apikey.TypeServiceAccount} {
		k := db.APIKey.Create().SetName(string(kind)).SetKey("fixture-" + string(kind)).SetType(kind).SetUser(owner).
			SetProject(project).SetAllowedIps([]string{"127.0.0.1/32"}).SetProfiles(profiles).SaveX(setup)
		note := ent.UpdateAPIKeyInput{RecipientLabel: lo.ToPtr("  小李  ")}
		first, err := svc.UpdateAPIKey(ctx, k.ID, note, &objects.APIKeyProfiles{ActiveProfile: "B"}, &k.UpdatedAt)
		require.NoError(t, err)
		require.True(t, first.UpdatedAt.After(k.UpdatedAt))
		require.Equal(t, lo.ToPtr("小李"), first.RecipientLabel)
		require.Equal(t, "B", first.Profiles.ActiveProfile)
		require.Equal(t, k.Profiles.Profiles, first.Profiles.Profiles)
		require.Equal(t, k.Scopes, first.Scopes)
		require.Equal(t, k.AllowedIps, first.AllowedIps)
		require.Equal(t, k.Key, first.Key)
		change := ent.UpdateAPIKeyInput{Name: lo.ToPtr("new-" + k.Name), RecipientLabel: lo.ToPtr("小王")}
		_, err = svc.UpdateAPIKey(ctx, k.ID, change, &objects.APIKeyProfiles{ActiveProfile: "unknown"}, &first.UpdatedAt)
		require.ErrorContains(t, err, "does not exist")
		_, err = svc.UpdateAPIKey(ctx, k.ID, change, nil, &k.UpdatedAt)
		require.ErrorContains(t, err, "reopen")
		stored := db.APIKey.GetX(setup, k.ID)
		require.Equal(t, k.Name, stored.Name)
		require.Equal(t, first.RecipientLabel, stored.RecipientLabel)
		second, err := svc.UpdateAPIKey(ctx, k.ID, change, nil, &first.UpdatedAt)
		require.NoError(t, err)
		require.Equal(t, change.RecipientLabel, second.RecipientLabel)
		for _, denied := range []context.Context{
			contexts.WithProjectID(session(), project.ID+1),
			contexts.WithAPIKey(session(), k),
			contexts.WithProjectID(contexts.WithUser(authz.WithTestBypass(t.Context()), owner), project.ID),
			contexts.WithUser(session(), &ent.User{ID: owner.ID, Status: user.StatusActivated}),
		} {
			for _, input := range []ent.UpdateAPIKeyInput{note, {ClearRecipientLabel: true}} {
				_, err := svc.UpdateAPIKey(denied, k.ID, input, nil, &second.UpdatedAt)
				require.Error(t, err)
			}
		}
		for _, input := range []ent.UpdateAPIKeyInput{{RecipientLabel: lo.ToPtr("a\nb")}, {RecipientLabel: lo.ToPtr(strings.Repeat("人", 65))}, {RecipientLabel: lo.ToPtr("both"), ClearRecipientLabel: true}} {
			_, err := svc.UpdateAPIKey(ctx, k.ID, input, nil, &second.UpdatedAt)
			require.Error(t, err)
		}
		cleared, err := svc.UpdateAPIKey(ctx, k.ID, ent.UpdateAPIKeyInput{RecipientLabel: lo.ToPtr("  ")}, nil, &second.UpdatedAt)
		require.NoError(t, err)
		require.Nil(t, cleared.RecipientLabel)
		require.Equal(t, first.Profiles, cleared.Profiles)
	}
	for _, kind := range []apikey.Type{apikey.TypePersonal, apikey.TypeNoauth, apikey.TypeUser} {
		create := db.APIKey.Create().SetUser(owner).SetProject(project).SetType(kind).SetName("guard-" + string(kind)).SetKey("guard-" + string(kind))
		if kind == apikey.TypeUser {
			create.SetManagedRecipientID(uuid.NewString()).SetRecipientLabel("managed")
		}
		k := create.SaveX(setup)
		_, err := svc.UpdateAPIKey(ctx, k.ID, ent.UpdateAPIKeyInput{RecipientLabel: lo.ToPtr("new")}, nil, &k.UpdatedAt)
		require.Error(t, err)
		_, err = db.APIKey.UpdateOneID(k.ID).SetRecipientLabel("new").Save(ctx)
		require.Error(t, err)
		require.Equal(t, k.RecipientLabel, db.APIKey.GetX(setup, k.ID).RecipientLabel)
	}
}

func TestManagedKeyLookup(t *testing.T) {
	ordinary, managed, err := ManagedKeyLookup("ordinary-key")
	require.NoError(t, err)
	require.False(t, managed)
	require.Equal(t, "ordinary-key", ordinary)

	wire := ManagedAPIKeyWirePrefix + strings.Repeat("a", 64)
	lookup, managed, err := ManagedKeyLookup(wire)
	require.NoError(t, err)
	require.True(t, managed)
	sum := sha256.Sum256([]byte(wire))
	require.Equal(t, ManagedAPIKeyStoragePrefix+hex.EncodeToString(sum[:]), lookup)
	_, _, err = ManagedKeyLookup(ManagedAPIKeyStoragePrefix + strings.Repeat("a", 64))
	require.ErrorIs(t, err, ErrInvalidAPIKey)
	for _, malformed := range []string{
		ManagedAPIKeyWirePrefix,
		ManagedAPIKeyWirePrefix + strings.Repeat("a", 63),
		ManagedAPIKeyWirePrefix + strings.Repeat("A", 64),
		ManagedAPIKeyWirePrefix + strings.Repeat("z", 64),
	} {
		_, recognized, err := ManagedKeyLookup(malformed)
		require.True(t, recognized)
		require.ErrorIs(t, err, ErrInvalidAPIKey)
	}
}

func TestOrdinaryAPIKeyPrefixReservations(t *testing.T) {
	for _, prefix := range []string{managedAPIKeyPrefix, ManagedAPIKeyWirePrefix + "team", ManagedAPIKeyStoragePrefix, ManagedAPIKeyStoragePrefix + "team", " " + managedAPIKeyPrefix} {
		key, err := GenerateAPIKey(prefix)
		require.ErrorContains(t, err, "reserved managed key namespace")
		require.Empty(t, key)
	}
	key, err := GenerateAPIKey(managedAPIKeyPrefix + "0")
	require.NoError(t, err)
	lookup, managed, err := ManagedKeyLookup(key)
	require.NoError(t, err)
	require.False(t, managed)
	require.Equal(t, key, lookup)
}

func TestReservedPrefixPreservesExistingAPIKeys(t *testing.T) {
	svc, db := setupTestAPIKeyService(t, xcache.Config{Mode: xcache.ModeMemory})
	defer db.Close()
	defer svc.Stop()
	setup := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	owner := db.User.Create().SetEmail("prefix-owner@example.invalid").SetPassword("fixture").SetIsOwner(true).SaveX(setup)
	proj := db.Project.Create().SetName("Prefix fixture").SaveX(setup)
	account := db.APIKey.Create().SetProject(proj).SetUser(owner).SetName("Fixture account").SetKey("ordinary-fixture").
		SetType(apikey.TypeServiceAccount).SetScopes([]string{string(scopes.ScopeWriteAPIKeys)}).SaveX(setup)
	ownerCtx := contexts.WithProjectID(contexts.WithUser(ent.NewContext(t.Context(), db), owner), proj.ID)
	accountCtx := contexts.WithProjectID(contexts.WithAPIKey(ent.NewContext(t.Context(), db), account), proj.ID)

	svc.keyPrefix = managedAPIKeyPrefix
	_, err := svc.CreateAPIKey(ownerCtx, ent.CreateAPIKeyInput{Name: "New", ProjectID: proj.ID})
	require.ErrorContains(t, err, "reserved managed key namespace")
	_, err = svc.CreateLLMAPIKey(accountCtx, account, "Derived")
	require.ErrorContains(t, err, "reserved managed key namespace")
	_, err = svc.RotateAPIKey(ownerCtx, account.ID)
	require.ErrorContains(t, err, "reserved managed key namespace")
	require.Equal(t, 1, db.APIKey.Query().CountX(ownerCtx))
	require.Equal(t, account.Key, db.APIKey.GetX(ownerCtx, account.ID).Key)
}

func TestManagedRecipientKeyIssueStorageAndMutation(t *testing.T) {
	t.Setenv("AXO_MANAGED_RECIPIENTS", "1")
	svc, db := setupTestAPIKeyService(t, xcache.Config{Mode: xcache.ModeMemory})
	defer db.Close()
	defer svc.Stop()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	owner, err := db.User.Create().SetEmail("managed-owner@example.com").SetPassword("test").
		SetIsOwner(true).SetStatus(user.StatusActivated).Save(ctx)
	require.NoError(t, err)
	project, err := db.Project.Create().SetName("Managed recipient project").Save(ctx)
	require.NoError(t, err)
	ch, err := db.Channel.Create().SetType(channel.TypeOpenai).SetName("Managed channel").
		SetStatus(channel.StatusEnabled).
		SetBaseURL("https://api.example.com").SetCredentials(objects.ChannelCredentials{APIKey: "fixture-secret"}).
		SetSupportedModels([]string{"gpt-4"}).SetDefaultTestModel("gpt-4").Save(ctx)
	require.NoError(t, err)
	ctx = contexts.WithProjectID(contexts.WithUser(ctx, owner), project.ID)
	recipient, err := CreateManagedRecipient(ctx, db, "Friend-001", []int{ch.ID})
	require.NoError(t, err)
	_, err = svc.CreateManagedRecipientKey(ctx, project.ID, recipient.ID, recipient.Name, "Unguarded")
	require.ErrorIs(t, err, ErrManagedRecipientUnavailable)
	issued, err := IssueManagedRecipientKey(ctx, db, svc, recipient.ID, "Laptop")
	require.NoError(t, err)
	duplicate, err := IssueManagedRecipientKey(ctx, db, svc, recipient.ID, "Laptop")
	require.ErrorContains(t, err, "already exists")
	require.Empty(t, duplicate.Key)
	require.True(t, strings.HasPrefix(issued.Key, ManagedAPIKeyWirePrefix))
	lookup, isManaged, err := ManagedKeyLookup(issued.Key)
	require.NoError(t, err)
	require.True(t, isManaged)
	stored, err := db.APIKey.Get(ctx, issued.ID)
	require.NoError(t, err)
	require.Equal(t, lookup, stored.Key)
	require.Equal(t, &recipient.ID, stored.ManagedRecipientID)
	require.NotEqual(t, issued.Key, stored.Key)
	require.Equal(t, apikey.TypeUser, stored.Type)
	require.Equal(t, []string{string(scopes.ScopeReadChannels), string(scopes.ScopeWriteRequests)}, stored.Scopes)
	require.Equal(t, owner.ID, stored.UserID)
	require.Equal(t, lo.ToPtr("Friend-001"), stored.RecipientLabel)

	loaded, err := svc.GetAPIKey(ctx, issued.Key)
	require.NoError(t, err)
	require.Equal(t, stored.ID, loaded.ID)
	require.Equal(t, &recipient.ID, loaded.ManagedRecipientID)
	require.Equal(t, stored.Key, loaded.Key)
	_, err = svc.GetAPIKey(ctx, stored.Key)
	require.ErrorIs(t, err, ErrInvalidAPIKey)
	_, err = svc.RotateAPIKey(ctx, stored.ID)
	require.ErrorContains(t, err, "cannot be rotated")
	_, err = svc.CreateLLMAPIKey(ctx, stored, "Child key")
	require.ErrorIs(t, err, ErrManagedRecipientForbidden)
	keyCtx := contexts.WithAPIKey(contexts.WithUser(authz.WithTestBypass(context.Background()), owner), stored)
	_, err = svc.CreateAPIKey(keyCtx, ent.CreateAPIKeyInput{Name: "Generic key", ProjectID: project.ID})
	require.ErrorIs(t, err, ErrManagedRecipientForbidden)

	updated, err := svc.UpdateAPIKey(ctx, stored.ID, ent.UpdateAPIKeyInput{Name: lo.ToPtr("Managed renamed")}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, stored.ManagedRecipientID, updated.ManagedRecipientID)
	for _, clear := range []bool{false, true} {
		update := db.APIKey.UpdateOneID(stored.ID)
		if clear {
			update.Mutation().ClearManagedRecipientID()
		} else {
			update.Mutation().SetManagedRecipientID(uuid.NewString())
		}
		_, err = update.Save(ctx)
		require.ErrorContains(t, err, "managed recipient is immutable")
	}
	bulk := db.APIKey.Update().Where(apikey.IDEQ(stored.ID))
	bulk.Mutation().ClearManagedRecipientID()
	_, err = bulk.Save(ctx)
	require.ErrorContains(t, err, "managed recipient is immutable")
	normal, err := svc.CreateAPIKey(ctx, ent.CreateAPIKeyInput{Name: "Ordinary", ProjectID: project.ID})
	require.NoError(t, err)
	require.Nil(t, normal.ManagedRecipientID)
	rotated, err := svc.RotateAPIKey(ctx, normal.ID)
	require.NoError(t, err)
	require.NotEqual(t, normal.Key, rotated.Key)
	require.Nil(t, rotated.ManagedRecipientID)
}
