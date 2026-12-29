package biz

import (
	"context"
	"encoding/json"
	"path/filepath"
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
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/privacy"
	"github.com/looplj/axonhub/internal/ent/system"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
)

func TestManagedChannelIDsFailClosed(t *testing.T) {
	t.Setenv("AXO_MANAGED_RECIPIENTS", "1")
	db := enttest.NewEntClient(t, "sqlite3", "file:managed-recipient-contract?mode=memory&cache=shared")
	t.Cleanup(func() { _ = db.Close() })
	setup := authz.WithTestBypass(context.Background())
	const boundProject, otherProject = 12, 123
	id := uuid.NewString()
	key := &ent.APIKey{ProjectID: boundProject, ManagedRecipientID: &id, Type: apikey.TypeUser, Status: apikey.StatusEnabled}
	ctx := contexts.WithProjectID(contexts.WithAPIKey(context.Background(), key), otherProject)
	put := func(record managedRecipientRecord) *ent.System {
		value, err := json.Marshal(record)
		require.NoError(t, err)
		return db.System.Create().SetKey(managedRecipientProjectPrefix(record.ProjectID)+record.ID).SetValue(string(value)).SaveX(setup)
	}
	assertIDs := func(key *ent.APIKey, want []int, restricted bool, wantErr error) {
		t.Helper()
		ids, gotRestricted, err := ManagedChannelIDs(ctx, db, key)
		require.ErrorIs(t, err, wantErr)
		require.Equal(t, restricted, gotRestricted)
		require.Equal(t, want, ids)
	}

	// Even the same identifier in a different project cannot satisfy this binding.
	put(managedRecipientRecord{ProjectID: otherProject, ID: id, Name: "Other", ChannelIDs: []int{9}, Enabled: true, Revision: 1})
	assertIDs(key, nil, true, ErrManagedRecipientUnavailable)
	row := put(managedRecipientRecord{ProjectID: boundProject, ID: id, Name: "Allowed", ChannelIDs: []int{2, 5}, Enabled: true, Revision: 1})
	assertIDs(key, []int{2, 5}, true, nil)
	projectID, ok := contexts.GetProjectID(ctx)
	require.True(t, ok)
	require.Equal(t, otherProject, projectID)
	_, err := db.System.Query().Where(system.KeyEQ(row.Key)).Only(ctx)
	require.ErrorIs(t, err, privacy.Deny, "the one-row read must not widen the caller's scope")

	setValue := func(value string) {
		t.Helper()
		_, err := db.System.UpdateOneID(row.ID).SetValue(value).Save(setup)
		require.NoError(t, err)
	}
	setValue(strings.Replace(row.Value, `"channel_ids":[2,5]`, `"channel_ids":[]`, 1))
	assertIDs(key, []int{}, true, nil)
	setValue(strings.Replace(row.Value, `"enabled":true`, `"enabled":false`, 1))
	assertIDs(key, nil, true, ErrManagedRecipientUnavailable)
	for _, invalid := range []string{
		"{broken", strings.Replace(row.Value, `"project_id":12`, `"project_id":123`, 1),
		strings.Replace(row.Value, `"channel_ids":[2,5],`, "", 1),
		strings.Replace(row.Value, `"channel_ids":[2,5]`, `"channel_ids":null`, 1),
		strings.Replace(row.Value, `"channel_ids":[2,5]`, `"channel_ids":[2,2]`, 1),
		strings.Replace(row.Value, `"enabled":true`, `"enabled":false,"enabled":true`, 1),
	} {
		setValue(invalid)
		assertIDs(key, nil, true, ErrManagedRecipientDirectory)
	}
	setValue(row.Value)
	t.Setenv("AXO_MANAGED_RECIPIENTS", "0")
	assertIDs(key, nil, true, ErrManagedRecipientUnavailable)
	t.Setenv("AXO_MANAGED_RECIPIENTS", "1")
	require.NoError(t, db.System.DeleteOneID(row.ID).Exec(setup))
	assertIDs(key, nil, true, ErrManagedRecipientUnavailable)
	assertIDs(&ent.APIKey{ProjectID: boundProject, ManagedRecipientID: lo.ToPtr("")}, nil, true, ErrManagedRecipientUnavailable)

	// No client at all: regular and anonymous key paths don't need the directory.
	for _, ordinary := range []*ent.APIKey{nil, {ProjectID: boundProject, RecipientLabel: &id}} {
		ids, restricted, err := ManagedChannelIDs(ctx, nil, ordinary)
		require.NoError(t, err)
		require.Nil(t, ids)
		require.False(t, restricted)
	}
}

func TestManagedRecipientCASRejectsStaleSnapshot(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:managed-recipient-cas?mode=memory&cache=shared")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithTestBypass(context.Background())
	record := managedRecipientRecord{
		ProjectID: 1, ID: uuid.NewString(), Name: "Friend", ChannelIDs: []int{1, 2}, Enabled: true, Revision: 1,
	}
	value, err := json.Marshal(record)
	require.NoError(t, err)
	row := db.System.Create().SetKey(managedRecipientProjectPrefix(record.ProjectID)+record.ID).SetValue(string(value)).SaveX(ctx)
	staleRow, staleRecord, err := readManagedRecipient(ctx, db, record.ProjectID, record.ID)
	require.NoError(t, err)

	// Both callers observed the same revision. After disable wins, a stale
	// issue CAS must fail before the issuer can insert a key.
	record.Enabled = false
	require.NoError(t, advanceManagedRecipient(ctx, db, row, record))
	require.ErrorIs(t, advanceManagedRecipient(ctx, db, staleRow, staleRecord), ErrManagedRecipientConflict)
	_, current, err := readManagedRecipient(ctx, db, record.ProjectID, record.ID)
	require.NoError(t, err)
	require.False(t, current.Enabled)
	require.Equal(t, uint64(2), current.Revision)
}

func TestManagedRecipientConcurrentRevocation(t *testing.T) {
	t.Setenv("AXO_MANAGED_RECIPIENTS", "1")
	// Independent connections to a private WAL fixture. Interleave a committed
	// revocation immediately before the original transaction's first write.
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "recipients.db")) + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(500)"
	db := enttest.NewEntClient(t, "sqlite3", dsn)
	t.Cleanup(func() { _ = db.Close() })
	writer, err := ent.Open("sqlite3", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	setup := authz.WithTestBypass(t.Context())
	p := db.Project.Create().SetName("Local fixture").SaveX(setup)
	owner := db.User.Create().SetIsOwner(true).SetEmail("owner@example.invalid").SetPassword("fixture").SaveX(setup)
	c := db.Channel.Create().SetType(channel.TypeOpenai).SetName("Local fixture").SetCredentials(objects.ChannelCredentials{}).
		SetSupportedModels([]string{"fixture"}).SetDefaultTestModel("fixture").SaveX(setup)
	ctx := contexts.WithProjectID(contexts.WithUser(t.Context(), owner), p.ID)
	ids := []int{c.ID}
	r, err := CreateManagedRecipient(ctx, db, "Friend", ids)
	require.NoError(t, err)

	var beforeWrite func()
	db.System.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			require.NotNil(t, ent.TxFromContext(ctx))
			if beforeWrite != nil {
				action := beforeWrite
				beforeWrite = nil
				action()
			}
			return next.Mutate(ctx, m)
		})
	})
	keys := NewAPIKeyService(APIKeyServiceParams{Ent: db, KeyPrefix: "local"})
	t.Cleanup(keys.Stop)
	beforeWrite = func() { require.NoError(t, UpdateManagedRecipient(ctx, writer, r.ID, ids, false, r.Revision)) }
	issued, err := IssueManagedRecipientKey(ctx, db, keys, r.ID, "Never committed")
	require.ErrorIs(t, err, ErrManagedRecipientConflict)
	require.Zero(t, issued)
	require.Zero(t, db.APIKey.Query().CountX(setup))

	revokeOwner := func() { writer.User.UpdateOneID(owner.ID).SetStatus(user.StatusDeactivated).SaveX(setup) }
	beforeWrite = revokeOwner
	err = UpdateManagedRecipient(ctx, db, r.ID, ids, true, "2")
	require.ErrorIs(t, err, ErrManagedRecipientConflict)
	_, current, err := readManagedRecipient(setup, db, p.ID, r.ID)
	require.NoError(t, err)
	require.False(t, current.Enabled)
	require.Equal(t, uint64(2), current.Revision)

	writer.User.UpdateOneID(owner.ID).SetStatus(user.StatusActivated).SaveX(setup)
	beforeWrite = revokeOwner
	_, err = CreateManagedRecipient(ctx, db, "Not authorized", ids)
	require.ErrorIs(t, err, ErrManagedRecipientConflict)
	require.Equal(t, 1, db.System.Query().Where(system.KeyHasPrefix(managedRecipientProjectPrefix(p.ID))).CountX(setup))
}
