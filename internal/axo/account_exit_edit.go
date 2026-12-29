package axo

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

// A saved potential reference, not a claim that the credential still exists
// or can be used. Archived and disabled channels retain their references.
type accountExitChannelReference struct {
	ChannelID    int
	CredentialID string
	Status       channel.Status
	Archived     bool
	Strict       bool
}

type accountExitChannelScope struct {
	ID               int
	Status           channel.Status
	Config           []byte
	Bindings         []byte
	DefaultAccountID []byte `sql:"default_account_id"`
	Malformed        bool
}

var (
	errAccountExitUnavailable = errors.New("account exit editing is unavailable")
	errAccountExitScope       = errors.New("account exit scope has changed or is not exclusively bound to the requested strict channel")
	errAccountExitNotFound    = errors.New("account or channel not found")
	errAccountExitSave        = errors.New("could not save account exit")
)

// LockAccountExitSQLite takes SQLite's writer reservation without changing a
// row. Call on the same transaction before inspecting or changing bindings. A
// read transaction alone cannot exclude a new binding in SQLite WAL mode.
func LockAccountExitSQLite(ctx context.Context, tx *ent.Tx) error {
	if tx == nil {
		return errAccountExitUnavailable
	}
	drv := tx.Client().Driver()
	if drv.Dialect() != dialect.SQLite {
		return errAccountExitUnavailable
	}
	return drv.Exec(ctx, "UPDATE "+channel.Table+" SET "+channel.FieldID+" = "+channel.FieldID+" WHERE 0", []any{}, nil)
}

// Retain JSON types in the projection. SQLite's json_extract alone would turn
// a malformed string containing an array into something that looks like an array.
func accountExitJSON(column string, path ...string) sql.Querier {
	return sql.ExprFunc(func(b *sql.Builder) {
		if b.Dialect() == dialect.SQLite {
			b.Ident(column).WriteString(" -> ").Arg("$." + strings.Join(path, "."))
			return
		}
		b.Join(sqljson.ValuePath(column, sqljson.Path(path...)))
	})
}

// Ent decodes field names case-insensitively and accepts duplicate object
// fields; SQLite paths do neither. Fail closed rather than let a noncanonical
// setting hide a reference from the ownership check. Only key names are read
// by this guard, not the other settings or credentials.
func accountExitSQLiteObject(b *sql.Builder, expr string, fields ...string) {
	b.WriteString("COALESCE(json_type(").WriteString(expr).WriteString("), 'null') NOT IN ('object', 'null') OR EXISTS (SELECT 1 FROM json_each(").WriteString(expr).WriteString(") WHERE replace(lower(key), 'ſ', 's') IN (")
	for i, field := range fields {
		if i != 0 {
			b.Comma()
		}
		b.Arg(strings.ToLower(field))
	}
	b.WriteString(") GROUP BY replace(lower(key), 'ſ', 's') HAVING count(*) <> 1 OR min(key) NOT IN (")
	for i, field := range fields {
		if i != 0 {
			b.Comma()
		}
		b.Arg(field)
	}
	b.WriteString("))")
}

func accountExitScopeColumns(s *sql.Selector) {
	settings := s.C(channel.FieldSettings)
	s.AppendSelectExprAs(accountExitJSON(settings, "axoEgress", "config"), "config").
		AppendSelectExprAs(accountExitJSON(settings, "axoEgress", "bindings"), "bindings").
		AppendSelectExprAs(accountExitJSON(settings, "axoEgress", "default_account_id"), "default_account_id")
	if s.Dialect() == dialect.SQLite {
		s.AppendSelectExprAs(sql.ExprFunc(func(b *sql.Builder) {
			accountExitSQLiteObject(b, channel.FieldSettings, "axoEgress")
			b.WriteString(" OR ")
			accountExitSQLiteObject(b, "settings -> '$.axoEgress'", "config", "bindings", "default_account_id")
		}), "malformed")
	}
}

func decodeAccountExitJSON(raw []byte, dst any) bool {
	return len(raw) == 0 || json.Unmarshal(raw, dst) == nil
}

// GET and PUT share this saved reference scan. An archived row can still be
// restored; an explicitly soft-deleted row is no longer a saved channel.
func scanAccountExitReferences(ctx context.Context, db *ent.Client, targetID int, used profileUsage) (map[int][]accountExitChannelReference, accountExitChannelScope, error) {
	var target accountExitChannelScope
	if db == nil {
		return nil, target, errAccountExitUnavailable
	}
	var rows []accountExitChannelScope
	if err := db.Channel.Query().Where(channel.DeletedAtEQ(0)).Select(channel.FieldID, channel.FieldStatus).
		Modify(accountExitScopeColumns).Scan(ctx, &rows); err != nil {
		return nil, target, errAccountExitUnavailable
	}
	refs := make(map[int][]accountExitChannelReference)
	for _, row := range rows {
		var config objects.ChannelEgressConfig
		var bindings []objects.ChannelEgressBinding
		var defaultID int
		if row.Malformed || !decodeAccountExitJSON(row.Config, &config) || !decodeAccountExitJSON(row.Bindings, &bindings) ||
			!decodeAccountExitJSON(row.DefaultAccountID, &defaultID) || defaultID != 0 {
			return nil, target, errAccountExitScope
		}
		if row.ID == targetID {
			target = row
		}
		if used != nil && row.Status != channel.StatusArchived {
			used.add(config)
		}
		for _, binding := range bindings {
			if binding.AccountID <= 0 {
				continue
			}
			refs[binding.AccountID] = append(refs[binding.AccountID], accountExitChannelReference{
				ChannelID: row.ID, CredentialID: binding.CredentialID, Status: row.Status,
				Archived: row.Status == channel.StatusArchived, Strict: config.Isolation == IsolationStrict,
			})
		}
	}
	return refs, target, nil
}

func accountExitRevision(salt []byte, account storedAccount, refs []accountExitChannelReference) string {
	ordered := slices.Clone(refs)
	slices.SortFunc(ordered, func(a, b accountExitChannelReference) int {
		return cmp.Or(cmp.Compare(a.ChannelID, b.ChannelID), cmp.Compare(a.CredentialID, b.CredentialID), cmp.Compare(a.Status, b.Status))
	})
	mac := hmac.New(sha256.New, salt)
	var size [binary.MaxVarintLen64]byte
	writeInt := func(value int) { _, _ = mac.Write(binary.AppendUvarint(size[:0], uint64(value))) }
	writeString := func(value string) {
		writeInt(len(value))
		_, _ = mac.Write([]byte(value))
	}
	writeString("axo/account-exit/v1")
	writeInt(account.ID)
	for _, value := range [...]string{account.ClaudeNamespace, account.CodexNamespace, account.Name, account.Site, account.DisplayGroup, account.Remark, account.ProxyURL} {
		writeString(value)
	}
	writeInt(len(ordered))
	for _, ref := range ordered {
		writeInt(ref.ChannelID)
		writeString(ref.CredentialID)
		writeString(string(ref.Status))
		if ref.Strict {
			writeInt(1)
		} else {
			writeInt(0)
		}
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// Exact membership is checked only on the single requested channel. OAuth's
// current access token is not projected; like the runtime, use its stable ref.
func accountExitCredentialIDs(ctx context.Context, db *ent.Client, channelID int) (map[string]bool, error) {
	var rows []struct {
		ID        int
		APIKey    []byte `sql:"api_key"`
		APIKeys   []byte `sql:"api_keys"`
		OAuth     bool
		Malformed bool
	}
	err := db.Channel.Query().Where(channel.IDEQ(channelID), channel.DeletedAtEQ(0)).Select(channel.FieldID).
		Modify(func(s *sql.Selector) {
			credentials := s.C(channel.FieldCredentials)
			const oauth = "json_type(credentials, '$.oauth.access_token') = 'text' AND json_extract(credentials, '$.oauth.access_token') <> ''"
			for _, key := range []struct{ name, alias string }{{"apiKey", "api_key"}, {"apiKeys", "api_keys"}} {
				s.AppendSelectExprAs(sql.ExprFunc(func(b *sql.Builder) {
					b.WriteString("CASE WHEN ").WriteString(oauth).WriteString(" THEN NULL ELSE ").
						Join(accountExitJSON(credentials, key.name)).WriteString(" END")
				}), key.alias)
			}
			s.AppendSelectExprAs(sql.Expr("CASE WHEN "+oauth+" THEN 1 ELSE 0 END"), "oauth").
				AppendSelectExprAs(sql.ExprFunc(func(b *sql.Builder) {
					accountExitSQLiteObject(b, channel.FieldCredentials, "apiKey", "apiKeys", "oauth")
					b.WriteString(" OR ")
					accountExitSQLiteObject(b, "credentials -> '$.oauth'", "access_token")
					b.WriteString(" OR COALESCE(json_type(credentials, '$.oauth.access_token'), 'null') NOT IN ('null', 'text')")
				}), "malformed")
		}).Scan(ctx, &rows)
	if err != nil {
		return nil, errAccountExitUnavailable
	}
	if len(rows) != 1 || rows[0].Malformed {
		return nil, errAccountExitScope
	}
	row := rows[0]
	if row.OAuth {
		return map[string]bool{CredentialID(objects.OAuthCredentialRef): true}, nil
	}
	var c objects.ChannelCredentials
	if !decodeAccountExitJSON(row.APIKey, &c.APIKey) || !decodeAccountExitJSON(row.APIKeys, &c.APIKeys) {
		return nil, errAccountExitScope
	}
	return restCredentialIDs(&ent.Channel{Credentials: c}), nil
}

type accountExitPresetInput struct {
	ChannelID        int    `json:"channelID"`
	ExpectedRevision string `json:"expectedRevision"`
	PresetURL        string `json:"presetURL"`
	Confirmed        bool   `json:"confirmed"`
}

func (api restAPI) setAccountExitPreset(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id, ok := restID(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
	var input accountExitPresetInput
	if !restDecode(c, &input) {
		return
	}
	if input.ChannelID < 1 || !validCredentialID(input.ExpectedRevision) || input.PresetURL == "" || !input.Confirmed {
		c.JSON(http.StatusBadRequest, gin.H{"error": "a channel, current revision, exit preset and explicit confirmation are required"})
		return
	}
	s := restStore(c)
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), restDBTimeout)
	defer cancel()
	err := api.changeAccountExitPreset(ctx, s, id, input)
	if err == nil {
		c.Status(http.StatusNoContent)
		return
	}
	status := http.StatusServiceUnavailable
	message := "account exit editing is unavailable"
	switch {
	case errors.Is(err, errAccountExitNotFound):
		status, message = http.StatusNotFound, "account or channel not found"
	case errors.Is(err, errAccountExitScope):
		status, message = http.StatusConflict, "account exit scope has changed or is not exclusively bound to the requested strict channel"
	case errors.Is(err, errExitPresetInvalid), errors.Is(err, errExitPresetMissing), errors.Is(err, errExitPresetAmbiguous):
		status, message = http.StatusBadRequest, "select a valid exit preset from this instance"
	case errors.Is(err, errAccountExitSave):
		status, message = http.StatusInternalServerError, "could not save account exit"
	}
	c.JSON(status, gin.H{"error": message})
}

func (api restAPI) changeAccountExitPreset(ctx context.Context, s *runtimeStore, id int, input accountExitPresetInput) error {
	if api.client == nil || api.client.Driver().Dialect() != dialect.SQLite {
		return errAccountExitUnavailable
	}
	// Before the commit point, let the request deadline cancel even a blocked
	// Begin. Once file replacement starts, a client disconnect must not release
	// the DB writer reservation in the middle of the file commit.
	txCtx, cancelTx := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelTx()
	stopRollback := context.AfterFunc(ctx, cancelTx)
	defer stopRollback()
	tx, err := api.client.Tx(txCtx)
	if err != nil {
		return errAccountExitUnavailable
	}
	// No business SQL is written. Rollback only releases the reservation; it
	// cannot turn a successfully published file change into a failed edit.
	defer tx.Rollback()
	if err := LockAccountExitSQLite(ctx, tx); err != nil {
		return errAccountExitUnavailable
	}
	db := tx.Client()
	index, target, err := scanAccountExitReferences(ctx, db, input.ChannelID, nil)
	if err != nil {
		return err
	}
	if target.ID == 0 {
		return errAccountExitNotFound
	}
	// The channel editor changes one existing, plain-client route. Verify the
	// saved channel, not just the frontend's previously reviewed state.
	var config objects.ChannelEgressConfig
	if !decodeAccountExitJSON(target.Config, &config) || config.Isolation != IsolationStrict || (config.Persona != "" && config.Persona != "none") {
		return errAccountExitScope
	}
	refs := index[id]
	if len(refs) == 0 || (target.Status != channel.StatusEnabled && target.Status != channel.StatusDisabled) ||
		slices.ContainsFunc(refs, func(ref accountExitChannelReference) bool { return ref.ChannelID != target.ID || !ref.Strict }) {
		return errAccountExitScope
	}
	actual, err := accountExitCredentialIDs(ctx, db, target.ID)
	if err != nil {
		return err
	}
	var bindings []objects.ChannelEgressBinding
	if !decodeAccountExitJSON(target.Bindings, &bindings) || len(actual) == 0 || len(bindings) != len(actual) {
		return errAccountExitScope
	}
	for _, binding := range bindings {
		if !actual[binding.CredentialID] || binding.AccountID != id {
			return errAccountExitScope
		}
		delete(actual, binding.CredentialID)
	}
	proxy, err := resolveAccountExitPreset(ctx, db, input.PresetURL)
	if err != nil {
		return err
	}

	// Lock order matches binding writers: database first, then the account file
	// store. Neither the DB scope nor the account can now change before rename.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(s.salt) == 0 {
		return errAccountExitUnavailable
	}
	account, ok := s.state.Accounts[id]
	if !ok {
		return errAccountExitNotFound
	}
	revision := accountExitRevision(s.salt, account, refs)
	if !hmac.Equal([]byte(input.ExpectedRevision), []byte(revision)) {
		return errAccountExitScope
	}
	if !stopRollback() || ctx.Err() != nil {
		return errAccountExitUnavailable
	}
	return s.saveAccountExitLocked(account, proxy)
}

// Patching just proxy_url keeps unknown fields in this and every other account
// record. Publish only after replacing the file, with no fallible step after it.
func (s *runtimeStore) saveAccountExitLocked(account storedAccount, proxy string) error {
	checkDisk := func() error {
		disk, err := os.ReadFile(s.path)
		if errors.Is(err, os.ErrNotExist) || (err == nil && !bytes.Equal(disk, s.raw)) {
			return errAccountExitScope
		}
		if err != nil {
			return errAccountExitSave
		}
		return nil
	}
	if proxy == account.ProxyURL {
		return checkDisk()
	}
	key := "accounts." + strconv.Itoa(account.ID)
	stored := gjson.GetBytes(s.raw, key)
	var before storedAccount
	if !stored.IsObject() || json.Unmarshal([]byte(stored.Raw), &before) != nil || before != account {
		return errAccountExitSave
	}
	data, err := sjson.SetBytes(s.raw, key+".proxy_url", proxy)
	if err != nil {
		return errAccountExitSave
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".axo-*.tmp")
	if err != nil {
		return errAccountExitSave
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return errAccountExitSave
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return errAccountExitSave
	}
	if err := f.Close(); err != nil {
		return errAccountExitSave
	}
	if err := checkDisk(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return errAccountExitSave
	}
	account.ProxyURL = proxy
	s.state.Accounts[account.ID] = account
	s.raw = data
	return nil
}
