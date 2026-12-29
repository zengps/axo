package backup

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestBackupAPIKeyRecipientRoundTrip(t *testing.T) {
	db, svc, ctx := setupBackupTest(t)
	defer db.Close()
	owner, ok := contexts.GetUser(ctx)
	require.True(t, ok)
	owner, err := db.User.UpdateOne(owner).SetStatus(user.StatusActivated).Save(ctx)
	require.NoError(t, err)
	ctx = contexts.WithUser(ctx, owner)
	project := createBackupTestProject(t, db, ctx, "Recipients", "Recipient backup")
	key, err := db.APIKey.Create().SetName("Assigned").SetKey("local-recipient-fixture").
		SetProjectID(project.ID).SetUserID(owner.ID).SetRecipientLabel("人员-001").Save(ctx)
	require.NoError(t, err)
	data, err := svc.Backup(ctx, BackupOptions{IncludeAPIKeys: true})
	require.NoError(t, err)
	var saved BackupData
	require.NoError(t, json.Unmarshal(data, &saved))
	require.Len(t, saved.APIKeys, 1)
	require.Equal(t, key.RecipientLabel, saved.APIKeys[0].RecipientLabel)

	// A new key restored from this backup retains the label and uses the
	// restoring administrator as its creator, never a synthetic recipient user.
	saved.APIKeys[0].Key = "local-recipient-restored"
	saved.APIKeys[0].Name = "Restored"
	data, err = json.Marshal(saved)
	require.NoError(t, err)
	require.NoError(t, svc.Restore(ctx, data, RestoreOptions{
		IncludeAPIKeys: true, APIKeyConflictStrategy: ConflictStrategyOverwrite,
	}))
	restored, err := db.APIKey.Query().Where(apikey.KeyEQ("local-recipient-restored")).Only(ctx)
	require.NoError(t, err)
	require.Equal(t, key.RecipientLabel, restored.RecipientLabel)
	require.Equal(t, owner.ID, restored.UserID)
}

func TestBackupAPIKeyRecipientOverwriteNeverTransfers(t *testing.T) {
	for _, label := range []*string{nil, lo.ToPtr("original-person")} {
		t.Run("existing="+lo.FromPtr(label), func(t *testing.T) {
			db, svc, ctx := setupBackupTest(t)
			defer db.Close()
			owner, ok := contexts.GetUser(ctx)
			require.True(t, ok)
			project := createBackupTestProject(t, db, ctx, "Recipients", "Recipient backup")
			key, err := db.APIKey.Create().SetName("Original").SetKey("local-recipient-conflict").
				SetProjectID(project.ID).SetUserID(owner.ID).SetNillableRecipientLabel(label).Save(ctx)
			require.NoError(t, err)
			for _, incoming := range []*string{lo.ToPtr("another-person"), nil} {
				data, err := json.Marshal(BackupData{
					Version: BackupVersion,
					APIKeys: []*BackupAPIKey{{APIKey: ent.APIKey{
						Key: key.Key, Name: "Updated", Type: key.Type, Status: key.Status,
						Scopes: key.Scopes, Profiles: key.Profiles, RecipientLabel: incoming,
					}, ProjectName: project.Name}},
				})
				require.NoError(t, err)
				require.NoError(t, svc.Restore(ctx, data, RestoreOptions{
					IncludeAPIKeys: true, APIKeyConflictStrategy: ConflictStrategyOverwrite,
				}))
				got, err := db.APIKey.Get(ctx, key.ID)
				require.NoError(t, err)
				require.Equal(t, label, got.RecipientLabel)
				require.Equal(t, key.UserID, got.UserID)
			}
			if label != nil {
				data, err := json.Marshal(BackupData{
					Version: BackupVersion,
					APIKeys: []*BackupAPIKey{{APIKey: ent.APIKey{
						Key: key.Key, Name: key.Name, Type: apikey.TypePersonal, Status: key.Status,
					}, ProjectName: project.Name}},
				})
				require.NoError(t, err)
				err = svc.Restore(ctx, data, RestoreOptions{IncludeAPIKeys: true, APIKeyConflictStrategy: ConflictStrategyOverwrite})
				require.ErrorContains(t, err, "cannot change an assigned API key")
			}
		})
	}
}

func TestBackupAPIKeyRecipientLegacyAndValidation(t *testing.T) {
	db, svc, ctx := setupBackupTest(t)
	defer db.Close()
	owner, ok := contexts.GetUser(ctx)
	require.True(t, ok)
	owner, err := db.User.UpdateOne(owner).SetStatus(user.StatusActivated).Save(ctx)
	require.NoError(t, err)
	ctx = contexts.WithUser(ctx, owner)
	project := createBackupTestProject(t, db, ctx, "Recipients", "Recipient backup")
	for i, tt := range []struct {
		label *string
		kind  apikey.Type
		bad   bool
	}{
		{nil, apikey.TypeUser, false}, // Old backups omit recipient_label entirely.
		{lo.ToPtr("  "), apikey.TypeUser, false},
		{lo.ToPtr("  人员-001  "), apikey.TypeServiceAccount, false},
		{lo.ToPtr("bad\nlabel"), apikey.TypeUser, true},
		{lo.ToPtr("assigned-personal"), apikey.TypePersonal, true},
	} {
		key := "local-recipient-validation-" + string(rune('a'+i))
		data, err := json.Marshal(BackupData{
			Version: BackupVersionV4,
			APIKeys: []*BackupAPIKey{{APIKey: ent.APIKey{
				Key: key, Name: key, Type: tt.kind, Status: apikey.StatusEnabled, RecipientLabel: tt.label,
			}, ProjectName: project.Name}},
		})
		require.NoError(t, err)
		err = svc.Restore(ctx, data, RestoreOptions{IncludeAPIKeys: true, APIKeyConflictStrategy: ConflictStrategyOverwrite})
		if tt.bad {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		got, err := db.APIKey.Query().Where(apikey.KeyEQ(key)).Only(ctx)
		require.NoError(t, err)
		if i < 2 {
			require.Nil(t, got.RecipientLabel)
		} else {
			require.Equal(t, lo.ToPtr("人员-001"), got.RecipientLabel)
		}
	}
}

func TestPortableBackupExcludesManagedKeys(t *testing.T) {
	db, svc, ctx := setupBackupTest(t)
	defer db.Close()
	owner, ok := contexts.GetUser(ctx)
	require.True(t, ok)
	project := createBackupTestProject(t, db, ctx, "Managed project", "Portable backup")
	ch := createBackupTestChannel(t, db, ctx, "Usage channel", channel.TypeOpenai)
	id := uuid.NewString()
	storage := biz.ManagedAPIKeyStoragePrefix + strings.Repeat("a", 64)
	managed, err := db.APIKey.Create().SetName("Managed").SetKey(storage).
		SetProjectID(project.ID).SetUserID(owner.ID).SetManagedRecipientID(id).Save(ctx)
	require.NoError(t, err)
	_, _ = createBackupTestUsage(t, db, ctx, project, ch, managed)
	ordinary := createBackupTestAPIKey(t, db, ctx, owner, project, "Ordinary", "ordinary-local-key")
	_, _ = createBackupTestUsage(t, db, ctx, project, ch, ordinary)
	directory := biz.ManagedRecipientSystemPrefix + "fixture"
	_, err = db.System.Create().SetKey(directory).SetValue(`{"enabled":true}`).Save(ctx)
	require.NoError(t, err)

	data, err := svc.Backup(ctx, BackupOptions{IncludeAPIKeys: true, IncludeRequestLogs: true, IncludeUsageStats: true, IncludeSystemConfigs: true})
	require.NoError(t, err)
	require.NotContains(t, string(data), storage)
	require.NotContains(t, string(data), id)
	require.NotContains(t, string(data), directory)
	var saved BackupData
	require.NoError(t, json.Unmarshal(data, &saved))
	require.Len(t, saved.APIKeys, 1)
	require.Equal(t, ordinary.Key, saved.APIKeys[0].Key)
	require.Len(t, saved.UsageRequests, 2)
	require.Empty(t, saved.UsageRequests[0].APIKeyKey)
	require.Equal(t, ordinary.Key, saved.UsageRequests[1].APIKeyKey)
	require.Len(t, saved.UsageLogs, 2)
	require.Empty(t, saved.UsageLogs[0].APIKeyKey)
	require.Equal(t, ordinary.Key, saved.UsageLogs[1].APIKeyKey)
}

func TestPortableRestoreRefusesManagedKeys(t *testing.T) {
	db, svc, ctx := setupBackupTest(t)
	defer db.Close()
	owner, ok := contexts.GetUser(ctx)
	require.True(t, ok)
	project := createBackupTestProject(t, db, ctx, "Managed project", "Portable restore")
	id := uuid.NewString()
	// A legacy-shaped value on a bound row must also be protected from overwrite.
	bound, err := db.APIKey.Create().SetName("Bound").SetKey("legacy-shaped-bound-key").
		SetProjectID(project.ID).SetUserID(owner.ID).SetManagedRecipientID(id).Save(ctx)
	require.NoError(t, err)
	for _, tt := range []struct {
		key     string
		binding *string
	}{
		{key: "explicit-binding", binding: &id},
		{key: biz.ManagedAPIKeyStoragePrefix + strings.Repeat("b", 64)},
		{key: biz.ManagedAPIKeyWirePrefix + strings.Repeat("a", 64)},
		{key: bound.Key},
	} {
		data, err := json.Marshal(BackupData{Version: BackupVersion, APIKeys: []*BackupAPIKey{{
			APIKey: ent.APIKey{Key: tt.key, Name: "Imported", Type: apikey.TypeServiceAccount, Status: apikey.StatusEnabled},
			ProjectName: project.Name, ManagedRecipientID: tt.binding,
		}}})
		require.NoError(t, err)
		err = svc.Restore(ctx, data, RestoreOptions{IncludeAPIKeys: true, APIKeyConflictStrategy: ConflictStrategyOverwrite})
		require.ErrorContains(t, err, "managed API keys cannot be")
	}
	got, err := db.APIKey.Query().Only(ctx)
	require.NoError(t, err)
	require.Equal(t, bound.Name, got.Name)
	require.Equal(t, bound.Type, got.Type)
	require.Equal(t, &id, got.ManagedRecipientID)
}
