package biz

import (
	"context"
	"slices"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/project"
)

type managedRouteDenied struct{}

func (managedRouteDenied) Error() string        { return "Channel access is not available for this API key" }
func (managedRouteDenied) NonRetryable() bool   { return true }
func (managedRouteDenied) LocalAdmission() bool { return true }

// ErrManagedRouteDenied is a terminal local authorization refusal, not an upstream failure.
var ErrManagedRouteDenied error = managedRouteDenied{}

// ManagedRoutingScope separates configured authorization from availability.
// The key and project profiles and channel tags belong to the same read snapshot.
// Callers may wait on ChannelIDs, but only LiveChannelIDs may be dispatched.
type ManagedRoutingScope struct {
	Key            *ent.APIKey
	ChannelIDs     []int
	LiveChannelIDs []int
}

// LoadManagedRoutingScope revalidates the authenticated identity without
// modifying a shared HTTP/WebSocket context or a cached API key. Ordinary keys
// do not open a transaction or query the managed directory.
func LoadManagedRoutingScope(ctx context.Context, db *ent.Client, key *ent.APIKey) (*ManagedRoutingScope, error) {
	return loadManagedRoutingScope(ctx, db, key, 0, "")
}

func loadManagedRoutingScope(ctx context.Context, db *ent.Client, key *ent.APIKey, channelID int, group string) (*ManagedRoutingScope, error) {
	if key == nil || key.ManagedRecipientID == nil {
		return nil, nil
	}
	if !ManagedRecipientAccessEnabled() || db == nil || key.ID <= 0 || key.ProjectID <= 0 || !validManagedRecipientID(*key.ManagedRecipientID) {
		return nil, ErrManagedRouteDenied
	}
	if id, ok := contexts.GetProjectID(ctx); ok && id != key.ProjectID {
		return nil, ErrManagedRouteDenied
	}
	// Tx always reads the primary, including with a read-replica router.
	// SQLite gives us a read snapshot. On other dialects hold shared locks
	// on the policy rows through the final channel read (also under READ COMMITTED).
	tx, err := db.Tx(ctx)
	if err != nil {
		return nil, ErrManagedRouteDenied
	}
	defer tx.Rollback()
	readDB := tx.Client()
	lock := func(s *sql.Selector) {
		if db.Driver().Dialect() != dialect.SQLite {
			s.ForShare()
		}
	}
	// Read only this identity. Do not propagate the bypass to channel queries.
	identityCtx := authz.WithSystemBypass(ctx, "managed routing: read current authorization snapshot")
	proj, err := readDB.Project.Query().Where(project.IDEQ(key.ProjectID), project.StatusEQ(project.StatusActive), project.DeletedAtEQ(0)).
		Modify(lock).Only(identityCtx)
	if err != nil {
		return nil, ErrManagedRouteDenied
	}
	current, err := readDB.APIKey.Query().Where(
		apikey.IDEQ(key.ID), apikey.KeyEQ(key.Key), apikey.ProjectIDEQ(key.ProjectID),
		apikey.ManagedRecipientIDEQ(*key.ManagedRecipientID), apikey.TypeEQ(apikey.TypeUser),
		apikey.StatusEQ(apikey.StatusEnabled), apikey.DeletedAtEQ(0),
	).Modify(lock).Only(identityCtx)
	if err != nil {
		return nil, ErrManagedRouteDenied
	}
	current.Edges.Project = proj
	_, recipient, err := readManagedRecipient(identityCtx, readDB, key.ProjectID, *key.ManagedRecipientID, lock)
	if err != nil || !recipient.Enabled {
		return nil, ErrManagedRouteDenied
	}
	scope := &ManagedRoutingScope{Key: current}
	ids := recipient.ChannelIDs
	keyProfile, projectProfile := current.GetActiveProfile(), proj.GetActiveProfile()
	// A named but unresolved profile or an invalid tag mode must not turn a
	// damaged managed configuration into unrestricted access.
	if current.Profiles != nil && current.Profiles.ActiveProfile != "" && keyProfile == nil ||
		proj.Profiles != nil && proj.Profiles.ActiveProfile != "" && projectProfile == nil ||
		keyProfile != nil && !keyProfile.ChannelTagsMatchMode.IsValid() || projectProfile != nil && !projectProfile.ChannelTagsMatchMode.IsValid() {
		return nil, ErrManagedRouteDenied
	}
	if len(ids) > 0 && (channelID == 0 || slices.Contains(ids, channelID)) {
		if channelID != 0 {
			ids = []int{channelID}
		}
		query := readDB.Channel.Query().Where(channel.IDIn(ids...), channel.DeletedAtEQ(0)).Order(ent.Asc(channel.FieldID))
		fields := []string{channel.FieldID, channel.FieldStatus, channel.FieldTags}
		if group != "" {
			fields = append(fields, channel.FieldSettings)
		}
		rows, err := query.Select(fields...).All(ctx)
		if err != nil {
			return nil, ErrManagedRouteDenied
		}
		for _, row := range rows {
			if keyProfile != nil && (len(keyProfile.ChannelIDs) > 0 && !slices.Contains(keyProfile.ChannelIDs, row.ID) || !keyProfile.MatchChannelTags(row.Tags)) {
				continue
			}
			if projectProfile != nil && (len(projectProfile.ChannelIDs) > 0 && !slices.Contains(projectProfile.ChannelIDs, row.ID) || !projectProfile.MatchChannelTags(row.Tags)) {
				continue
			}
			scope.ChannelIDs = append(scope.ChannelIDs, row.ID)
			if row.Status == channel.StatusEnabled && (group == "" || row.Settings.RoutingParticipationEnabled(group)) {
				scope.LiveChannelIDs = append(scope.LiveChannelIDs, row.ID)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, ErrManagedRouteDenied
	}
	current.Unwrap()
	current.Edges.Project.Unwrap()
	return scope, nil
}

// ManagedLiveChannelIDs combines configured authorization with current channel
// liveness; an empty managed result is never an unrestricted selector.
func ManagedLiveChannelIDs(ctx context.Context, db *ent.Client, key *ent.APIKey) ([]int, bool, error) {
	scope, err := LoadManagedRoutingScope(ctx, db, key)
	if err != nil {
		return nil, true, err
	}
	if scope == nil {
		return nil, false, nil
	}
	return scope.LiveChannelIDs, true, nil
}

// CheckManagedChannel is for an already selected route at dispatch time. It
// does not query the directory or database for ordinary keys.
func CheckManagedChannel(ctx context.Context, db *ent.Client, key *ent.APIKey, channelID int) error {
	current, err := ManagedChannelScope(ctx, db, key, channelID, "")
	if err != nil || current == nil {
		return err
	}
	if len(current.LiveChannelIDs) == 0 {
		return ErrManagedRouteDenied
	}
	return nil
}

// ManagedChannelScope checks one already selected channel.
// An authorized route that no longer participates in the mapped group is also
// offline for this turn. Existing async task reads pass no group.
// An unauthorized ID is a terminal error, never a temporary outage.
func ManagedChannelScope(ctx context.Context, db *ent.Client, key *ent.APIKey, channelID int, group string) (*ManagedRoutingScope, error) {
	scope, err := loadManagedRoutingScope(ctx, db, key, channelID, group)
	if err != nil || scope == nil {
		return nil, err
	}
	if channelID <= 0 || len(scope.ChannelIDs) == 0 {
		return nil, ErrManagedRouteDenied
	}
	return scope, nil
}
