package biz

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/system"
	"github.com/looplj/axonhub/internal/ent/user"
)

const (
	// ManagedRecipientSystemPrefix reserves these non-settings rows in systems.
	ManagedRecipientSystemPrefix = "axo.managed_recipients.v1/"
	maxManagedRecipientChannels  = 512
	maxManagedRecipientRecord    = 16 << 10
)

var (
	ErrManagedRecipientAuthentication = errors.New("authentication required")
	ErrManagedRecipientForbidden      = errors.New("managed recipients require an active system owner")
	ErrManagedRecipientProject        = errors.New("an active project must be selected")
	ErrManagedRecipientInput          = errors.New("invalid managed recipient input")
	ErrManagedRecipientChannels       = errors.New("channel selection contains unavailable channels")
	ErrManagedRecipientUnavailable    = errors.New("managed recipient unavailable")
	ErrManagedRecipientConflict       = errors.New("managed recipient changed; reload and try again")
	ErrManagedRecipientDirectory      = errors.New("managed recipient directory unavailable")
)

// ManagedRecipientAccessEnabled does not alter the meaning of existing managed
// bindings when switched off: managed keys remain restricted and fail closed.
func ManagedRecipientAccessEnabled() bool { return os.Getenv("AXO_MANAGED_RECIPIENTS") == "1" }

// ManagedChannelIDs resolves configuration, not live availability. Callers must
// intersect these IDs with their normally eligible channels, never use a nil or
// empty selection as a wildcard. An ordinary key doesn't touch this directory.
func ManagedChannelIDs(ctx context.Context, db *ent.Client, key *ent.APIKey) ([]int, bool, error) {
	if key == nil || key.ManagedRecipientID == nil {
		return nil, false, nil
	}
	if !ManagedRecipientAccessEnabled() || db == nil || key.ProjectID <= 0 || !validManagedRecipientID(*key.ManagedRecipientID) {
		return nil, true, ErrManagedRecipientUnavailable
	}

	// Only the exact nonsecret row is allowed, without extending the caller's
	// scope or passing a privileged context back to any consumer.
	bypassCtx := authz.WithSystemBypass(ctx, "managed recipient: read authenticated key's directory row")
	_, record, err := readManagedRecipient(bypassCtx, db, key.ProjectID, *key.ManagedRecipientID)
	if err != nil {
		return nil, true, err
	}
	if !record.Enabled {
		return nil, true, ErrManagedRecipientUnavailable
	}
	return record.ChannelIDs, true, nil
}

type ManagedRecipientKeyMetadata struct {
	ID     int           `json:"id"`
	Name   string        `json:"name"`
	Status apikey.Status `json:"status"`
}

type ManagedRecipientChannelMetadata struct {
	ID     int            `json:"id"`
	Name   string         `json:"name"`
	Status channel.Status `json:"status"`
}

type ManagedRecipientMetadata struct {
	ID         string                        `json:"id"`
	Name       string                        `json:"name"`
	ChannelIDs []int                         `json:"channel_ids"`
	Enabled    bool                          `json:"enabled"`
	Revision   string                        `json:"revision"`
	Keys       []ManagedRecipientKeyMetadata `json:"keys"`
}

type ManagedRecipientDirectory struct {
	Recipients []ManagedRecipientMetadata        `json:"recipients"`
	Channels   []ManagedRecipientChannelMetadata `json:"channels"`
}

type IssuedManagedRecipientKey struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Key  string `json:"key"`
}

type managedRecipientRecord struct {
	ProjectID  int    `json:"project_id"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	ChannelIDs []int  `json:"channel_ids"`
	Enabled    bool   `json:"enabled"`
	Revision   uint64 `json:"revision"`
}

func (r managedRecipientRecord) metadata() ManagedRecipientMetadata {
	return ManagedRecipientMetadata{
		ID: r.ID, Name: r.Name, ChannelIDs: r.ChannelIDs, Enabled: r.Enabled,
		Revision: strconv.FormatUint(r.Revision, 10), Keys: []ManagedRecipientKeyMetadata{},
	}
}

func validManagedRecipientID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.Version() == 4 && parsed.Variant() == uuid.RFC4122 && parsed.String() == id
}

func managedRecipientProjectPrefix(projectID int) string {
	return ManagedRecipientSystemPrefix + strconv.Itoa(projectID) + "/"
}

func parseManagedRecipient(row *ent.System, projectID int, id string) (managedRecipientRecord, error) {
	var r managedRecipientRecord
	if row.Key != managedRecipientProjectPrefix(projectID)+id || !validManagedRecipientID(id) ||
		len(row.Value) > maxManagedRecipientRecord || json.Unmarshal([]byte(row.Value), &r) != nil ||
		r.ProjectID != projectID || r.ID != id || r.Revision == 0 ||
		schematype.ValidateRecipientLabel(r.Name) != nil || !validManagedRecipientChannelIDs(r.ChannelIDs) {
		return managedRecipientRecord{}, ErrManagedRecipientDirectory
	}
	// The directory owns its encoding. Reject missing, repeated, unknown or
	// differently typed fields instead of interpreting ambiguous authorization.
	canonical, err := json.Marshal(r)
	if err != nil || string(canonical) != row.Value {
		return managedRecipientRecord{}, ErrManagedRecipientDirectory
	}
	return r, nil
}

func readManagedRecipient(ctx context.Context, db *ent.Client, projectID int, id string, modifiers ...func(*sql.Selector)) (*ent.System, managedRecipientRecord, error) {
	row, err := db.System.Query().
		Where(system.KeyEQ(managedRecipientProjectPrefix(projectID)+id), system.DeletedAtEQ(0)).
		Select(system.FieldID, system.FieldKey, system.FieldValue).Modify(modifiers...).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, managedRecipientRecord{}, ErrManagedRecipientUnavailable
	}
	if err != nil {
		return nil, managedRecipientRecord{}, ErrManagedRecipientDirectory
	}
	record, err := parseManagedRecipient(row, projectID, id)
	return row, record, err
}

func managedRecipientName(name string) (string, error) {
	normalized, err := schematype.NormalizeRecipientLabel(&name)
	if err != nil || normalized == nil {
		return "", ErrManagedRecipientInput
	}
	return *normalized, nil
}

func validManagedRecipientChannelIDs(ids []int) bool {
	if ids == nil || len(ids) > maxManagedRecipientChannels {
		return false
	}
	prev := 0
	for _, id := range ids {
		if id <= prev {
			return false
		}
		prev = id
	}
	return true
}

func normalizeManagedRecipientChannelIDs(input []int) ([]int, error) {
	if input == nil || len(input) > maxManagedRecipientChannels {
		return nil, ErrManagedRecipientInput
	}
	ids := slices.Clone(input)
	slices.Sort(ids)
	if !validManagedRecipientChannelIDs(ids) {
		return nil, ErrManagedRecipientInput
	}
	return ids, nil
}

func validateManagedRecipientChannels(ctx context.Context, db *ent.Client, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	// Channel IDs are instance-wide (Channel has no project edge). Disabled and
	// archived channels may be configured. Lock only the referenced rows until
	// commit so a concurrent deletion can't validate an obsolete selection.
	found, err := db.Channel.Query().Where(channel.IDIn(ids...), channel.DeletedAtEQ(0)).
		Order(ent.Asc(channel.FieldID)).Select(channel.FieldID).Modify(managedRecipientRowLock(ctx, db)).Ints(ctx)
	if err != nil {
		return ErrManagedRecipientDirectory
	}
	if len(found) != len(ids) {
		return ErrManagedRecipientChannels
	}
	return nil
}

// Lock the exact reference until commit on multi-writer databases. On SQLite,
// a stale read transaction cannot be upgraded to a writer (BUSY/LOCKED).
func managedRecipientRowLock(ctx context.Context, db *ent.Client) func(*sql.Selector) {
	lock := ent.TxFromContext(ctx) != nil && db.Driver().Dialect() != dialect.SQLite
	return func(s *sql.Selector) {
		if lock {
			s.ForUpdate()
		}
	}
}

func managedRecipientProject(ctx context.Context, db *ent.Client) (int, error) {
	if !ManagedRecipientAccessEnabled() {
		return 0, ErrManagedRecipientUnavailable
	}
	owner, ok := contexts.GetUser(ctx)
	if !ok {
		return 0, ErrManagedRecipientAuthentication
	}
	if _, hasKey := contexts.GetAPIKey(ctx); hasKey || owner.ID <= 0 || !owner.IsOwner || owner.Status != user.StatusActivated || owner.DeletedAt != 0 {
		return 0, ErrManagedRecipientForbidden
	}
	projectID, ok := contexts.GetProjectID(ctx)
	if !ok || projectID <= 0 {
		return 0, ErrManagedRecipientProject
	}
	// The project row is also this project's API key name lock. Acquire it
	// before a non-locking read can establish a repeatable-read snapshot.
	lock := managedRecipientRowLock(ctx, db)
	projects, err := db.Project.Query().Where(project.IDEQ(projectID), project.StatusEQ(project.StatusActive), project.DeletedAtEQ(0)).
		Select(project.FieldID).Modify(lock).Ints(ctx)
	if err != nil {
		return 0, ErrManagedRecipientDirectory
	}
	if len(projects) != 1 {
		return 0, ErrManagedRecipientProject
	}
	// JWT lookup may use a cached user. Check the current row, not just the
	// authenticated snapshot; keep the owner's privilege stable across a write.
	owners, err := db.User.Query().Where(user.IDEQ(owner.ID), user.IsOwnerEQ(true), user.StatusEQ(user.StatusActivated), user.DeletedAtEQ(0)).
		Select(user.FieldID).Modify(lock).Ints(ctx)
	if err != nil {
		return 0, ErrManagedRecipientDirectory
	}
	if len(owners) != 1 {
		return 0, ErrManagedRecipientForbidden
	}
	return projectID, nil
}

func ListManagedRecipients(ctx context.Context, db *ent.Client) (ManagedRecipientDirectory, error) {
	projectID, err := managedRecipientProject(ctx, db)
	if err != nil {
		return ManagedRecipientDirectory{}, err
	}
	prefix := managedRecipientProjectPrefix(projectID)
	rows, err := db.System.Query().Where(system.KeyHasPrefix(prefix), system.DeletedAtEQ(0)).
		Select(system.FieldKey, system.FieldValue).Order(ent.Asc(system.FieldKey)).All(ctx)
	if err != nil {
		return ManagedRecipientDirectory{}, ErrManagedRecipientDirectory
	}
	view := ManagedRecipientDirectory{Recipients: make([]ManagedRecipientMetadata, 0, len(rows))}
	byID := make(map[string]int, len(rows))
	for _, row := range rows {
		record, err := parseManagedRecipient(row, projectID, strings.TrimPrefix(row.Key, prefix))
		if err != nil {
			return ManagedRecipientDirectory{}, err
		}
		byID[record.ID] = len(view.Recipients)
		view.Recipients = append(view.Recipients, record.metadata())
	}
	if len(rows) > 0 {
		keys, err := db.APIKey.Query().Where(apikey.ProjectIDEQ(projectID), apikey.ManagedRecipientIDNotNil(), apikey.DeletedAtEQ(0)).
			Select(apikey.FieldID, apikey.FieldName, apikey.FieldStatus, apikey.FieldManagedRecipientID).
			Order(ent.Asc(apikey.FieldID)).All(ctx)
		if err != nil {
			return ManagedRecipientDirectory{}, ErrManagedRecipientDirectory
		}
		for _, key := range keys {
			if key.ManagedRecipientID == nil {
				return ManagedRecipientDirectory{}, ErrManagedRecipientDirectory
			}
			if idx, ok := byID[*key.ManagedRecipientID]; ok {
				entry := &view.Recipients[idx]
				entry.Keys = append(entry.Keys, ManagedRecipientKeyMetadata{ID: key.ID, Name: key.Name, Status: key.Status})
			}
		}
	}
	channels, err := db.Channel.Query().Where(channel.DeletedAtEQ(0)).Select(channel.FieldID, channel.FieldName, channel.FieldStatus).
		Order(ent.Asc(channel.FieldName, channel.FieldID)).All(ctx)
	if err != nil {
		return ManagedRecipientDirectory{}, ErrManagedRecipientDirectory
	}
	view.Channels = make([]ManagedRecipientChannelMetadata, 0, len(channels))
	for _, item := range channels {
		view.Channels = append(view.Channels, ManagedRecipientChannelMetadata{ID: item.ID, Name: item.Name, Status: item.Status})
	}
	return view, nil
}

func CreateManagedRecipient(ctx context.Context, db *ent.Client, name string, channelIDs []int) (ManagedRecipientMetadata, error) {
	var record managedRecipientRecord
	err := writeManagedRecipient(ctx, db, func(ctx context.Context, txDB *ent.Client, projectID int) error {
		name, err := managedRecipientName(name)
		if err != nil {
			return err
		}
		ids, err := normalizeManagedRecipientChannelIDs(channelIDs)
		if err != nil {
			return err
		}
		if err := validateManagedRecipientChannels(ctx, txDB, ids); err != nil {
			return err
		}
		id, err := uuid.NewRandom()
		if err != nil {
			return ErrManagedRecipientDirectory
		}
		record = managedRecipientRecord{ProjectID: projectID, ID: id.String(), Name: name, ChannelIDs: ids, Enabled: true, Revision: 1}
		value, err := json.Marshal(record)
		if err != nil {
			return ErrManagedRecipientDirectory
		}
		return txDB.System.Create().SetKey(managedRecipientProjectPrefix(projectID)+record.ID).SetValue(string(value)).Exec(ctx)
	})
	if err != nil {
		return ManagedRecipientMetadata{}, err
	}
	return record.metadata(), nil
}

func UpdateManagedRecipient(ctx context.Context, db *ent.Client, id string, channelIDs []int, enabled bool, revision string) error {
	return writeManagedRecipient(ctx, db, func(ctx context.Context, txDB *ent.Client, projectID int) error {
		version, err := strconv.ParseUint(revision, 10, 64)
		if err != nil || version == 0 || strconv.FormatUint(version, 10) != revision || !validManagedRecipientID(id) {
			return ErrManagedRecipientInput
		}
		ids, err := normalizeManagedRecipientChannelIDs(channelIDs)
		if err != nil {
			return err
		}
		row, record, err := readManagedRecipient(ctx, txDB, projectID, id)
		if err != nil {
			return err
		}
		if record.Revision != version {
			return ErrManagedRecipientConflict
		}
		if err := validateManagedRecipientChannels(ctx, txDB, ids); err != nil {
			return err
		}
		record.ChannelIDs, record.Enabled = ids, enabled
		return advanceManagedRecipient(ctx, txDB, row, record)
	})
}

// Authorize against fresh, locked references in the same transaction as the
// directory write. In particular the project row serializes API key names.
func writeManagedRecipient(ctx context.Context, db *ent.Client, fn func(context.Context, *ent.Client, int) error) error {
	service := AbstractService{db: db}
	err := service.RunInTransaction(ent.NewContext(ctx, db), func(txCtx context.Context) error {
		txDB := service.entFromContext(txCtx)
		projectID, err := managedRecipientProject(txCtx, txDB)
		if err != nil {
			return err
		}
		return fn(txCtx, txDB, projectID)
	})
	// A competing SQLite writer may have won after the authorization snapshot
	// was read. Never retry a stale grant under a new snapshot.
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) && db.Driver().Dialect() == dialect.SQLite {
		switch sqliteErr.Code() & 0xff {
		case 5, 6: // SQLite primary result codes BUSY and LOCKED.
			return ErrManagedRecipientConflict
		}
	}
	return err
}

func advanceManagedRecipient(ctx context.Context, db *ent.Client, row *ent.System, record managedRecipientRecord) error {
	if record.Revision == math.MaxUint64 {
		return ErrManagedRecipientConflict
	}
	record.Revision++
	value, err := json.Marshal(record)
	if err != nil {
		return ErrManagedRecipientDirectory
	}
	// The previous value contains the revision; matching it also prevents
	// overwriting an out-of-band edit with the same revision.
	affected, err := db.System.Update().Where(system.IDEQ(row.ID), system.KeyEQ(row.Key), system.DeletedAtEQ(0), system.ValueEQ(row.Value)).
		SetValue(string(value)).Save(ctx)
	if err != nil {
		return err
	}
	if affected != 1 {
		return ErrManagedRecipientConflict
	}
	return nil
}

// IssueManagedRecipientKey validates and CAS-locks the recipient before writing
// its binding and new key in the same transaction. No secret escapes on rollback.
func IssueManagedRecipientKey(ctx context.Context, db *ent.Client, keys *APIKeyService, id, name string) (IssuedManagedRecipientKey, error) {
	// This entry point owns the commit boundary for one-time disclosure.
	if ent.TxFromContext(ctx) != nil {
		return IssuedManagedRecipientKey{}, ErrManagedRecipientDirectory
	}
	var result IssuedManagedRecipientKey
	err := writeManagedRecipient(ctx, db, func(txCtx context.Context, txDB *ent.Client, projectID int) error {
		name, err := managedRecipientName(name)
		if err != nil || !validManagedRecipientID(id) {
			return ErrManagedRecipientInput
		}
		row, record, err := readManagedRecipient(txCtx, txDB, projectID, id)
		if err != nil {
			return err
		}
		if !record.Enabled || len(record.ChannelIDs) == 0 {
			return ErrManagedRecipientUnavailable
		}
		if err := validateManagedRecipientChannels(txCtx, txDB, record.ChannelIDs); err != nil {
			return err
		}
		if err := advanceManagedRecipient(txCtx, txDB, row, record); err != nil {
			return err
		}
		issueCtx := context.WithValue(txCtx, managedRecipientIssueKey{}, managedRecipientIssue{projectID, id, ent.TxFromContext(txCtx)})
		key, err := keys.CreateManagedRecipientKey(issueCtx, projectID, record.ID, record.Name, name)
		if err != nil {
			return err
		}
		result = IssuedManagedRecipientKey{ID: key.ID, Name: key.Name, Key: key.Key}
		return nil
	})
	if err != nil {
		return IssuedManagedRecipientKey{}, err
	}
	return result, nil
}

type managedRecipientIssueKey struct{}

type managedRecipientIssue struct {
	projectID int
	id        string
	tx        *ent.Tx
}

// The domain insert must not issue against an unguarded or different directory row.
func managedRecipientIssueAuthorized(ctx context.Context, projectID int, id string) bool {
	guard, ok := ctx.Value(managedRecipientIssueKey{}).(managedRecipientIssue)
	return ok && guard.tx != nil && guard.tx == ent.TxFromContext(ctx) && guard.projectID == projectID && guard.id == id
}
