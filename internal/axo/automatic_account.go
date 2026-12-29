package axo

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

func (s *runtimeStore) reserveAccountIDLocked() int {
	if s.nextAccountID < s.state.NextAccountID {
		s.nextAccountID = s.state.NextAccountID
	}
	id := s.nextAccountID
	s.nextAccountID++
	return id
}

// PrepareChannelAccount fills only explicitly eligible new credentials. Existing
// bindings, including an explicit unbind on edit, are not inferred from names.
// The caller owns the Ent transaction; no account becomes durable on rollback.
func PrepareChannelAccount(ctx context.Context, channelID int, name, baseURL string, credentials objects.ChannelCredentials, prior []objects.ChannelEgressBinding, input objects.ChannelEgressSettings, newRefs []string, proxy *httpclient.ProxyConfig) (objects.ChannelEgressSettings, error) {
	var selectedExit string
	if ref := input.AccountExitPresetURL; ref != nil {
		input.AccountExitPresetURL = nil
		if input.Config.Isolation != IsolationStrict {
			return input, errors.New("an account exit preset requires strict isolation")
		}
		tx := ent.TxFromContext(ctx)
		if tx == nil {
			return input, errors.New("account exit selection requires a channel transaction")
		}
		if err := ValidateStrictCredentialRefs(credentials); err != nil {
			return input, err
		}
		// Serialize the binding decision with the explicit account-exit editor.
		// Other dialects have no account edit endpoint; the existing channel
		// transaction still selects their own catalog and validates the account.
		if tx.Client().Driver().Dialect() == dialect.SQLite {
			if err := LockAccountExitSQLite(ctx, tx); err != nil {
				return input, errors.New("account exit changed concurrently; refresh before retrying")
			}
		}
		var err error
		selectedExit, err = resolveAccountExitPreset(ctx, tx.Client(), *ref)
		if err != nil {
			return input, err
		}
	}
	s, err := activeStore()
	if err != nil {
		return input, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return input, ErrNotInitialized
	}
	tx := ent.TxFromContext(ctx)
	accounts := s.state.Accounts
	if len(s.accountTransactions[tx]) > 0 {
		accounts = cloneState(s.state).Accounts
		for _, account := range s.accountTransactions[tx] {
			accounts[account.ID] = account
		}
	}
	objects.NormalizeChannelEgressConfig(&input.Config)
	if selectedExit != "" && (len(prior) != 0 || input.DefaultAccountID != 0 || slices.ContainsFunc(input.Bindings, func(b objects.ChannelEgressBinding) bool { return b.AccountID != 0 })) {
		// The selector is not an account editor. Require complete, unchanged
		// retained bindings and the same real transport (including credentials).
		result, err := normalizeEgressSettings(channelID, credentials, prior, input, accounts, s.catalog)
		if err != nil {
			return input, err
		}
		old := make(map[string]int, len(prior))
		for _, binding := range prior {
			old[binding.CredentialID] = binding.AccountID
		}
		for _, binding := range result.Bindings {
			if previous := old[binding.CredentialID]; previous != 0 && previous != binding.AccountID {
				return input, errors.New("account exit selection cannot replace a bound identity")
			}
			if !sameAccountExit(accounts[binding.AccountID].ProxyURL, selectedExit) {
				return input, errors.New("bound account has a different exit; use the separate account exit editor")
			}
		}
		return result, nil
	}
	if !needsAccount(input.Config) || input.DefaultAccountID != 0 || len(newRefs) == 0 {
		return normalizeEgressSettings(channelID, credentials, prior, input, accounts, s.catalog)
	}
	actual := restCredentialIDs(&ent.Channel{Credentials: credentials})
	bindings := append([]objects.ChannelEgressBinding{}, input.Bindings...)
	if input.Bindings == nil || sameBindings(input.Bindings, prior) {
		bindings = bindings[:0]
		for _, b := range prior {
			if actual[b.CredentialID] {
				bindings = append(bindings, b)
			}
		}
	}
	bound := make(map[string]bool, len(bindings))
	for _, b := range bindings {
		bound[b.CredentialID] = b.AccountID > 0
	}
	missing := make([]string, 0, len(newRefs))
	for _, ref := range newRefs {
		if ref == "" {
			continue
		}
		id := CredentialID(ref)
		if actual[id] && !bound[id] {
			missing = append(missing, id)
			bound[id] = true
		}
	}
	if len(missing) == 0 {
		return normalizeEgressSettings(channelID, credentials, prior, input, accounts, s.catalog)
	}
	if tx == nil {
		return input, errors.New("automatic channel account requires a database transaction")
	}
	account := Account{Name: name}
	if parsed, err := url.Parse(baseURL); err == nil {
		account.Site = parsed.Hostname()
	}
	if selectedExit != "" {
		account.ProxyURL = selectedExit
	} else if proxy != nil && proxy.Type == httpclient.ProxyTypeURL {
		account.ProxyURL = proxyConfigURL(proxy)
	}
	if input.Config.Isolation == "strict" && account.ProxyURL == "" {
		return input, errors.New("strict isolation requires a valid explicit channel proxy or an explicitly selected account")
	}
	if err := normalizeAccount(&account); err != nil {
		return input, err
	}
	claude, err := uuid.NewRandom()
	if err != nil {
		return input, err
	}
	codex, err := uuid.NewRandom()
	if err != nil {
		return input, err
	}
	account.ID = s.reserveAccountIDLocked()
	created := storedAccount{Account: account, ClaudeNamespace: claude.String(), CodexNamespace: codex.String()}
	projected := make(map[int]storedAccount, len(accounts)+1)
	for id, a := range accounts {
		projected[id] = a
	}
	projected[created.ID] = created
	for _, id := range missing {
		// An unbound entry in a create payload is replaced, never duplicated.
		found := false
		for i := range bindings {
			if bindings[i].CredentialID == id {
				bindings[i].AccountID = created.ID
				found = true
			}
		}
		if !found {
			bindings = append(bindings, objects.ChannelEgressBinding{CredentialID: id, AccountID: created.ID})
		}
	}
	input.Bindings = bindings
	normalized, err := normalizeEgressSettings(channelID, credentials, nil, input, projected, s.catalog)
	if err != nil {
		return input, err
	}
	if s.accountTransactions == nil {
		s.accountTransactions = make(map[*ent.Tx][]storedAccount)
	}
	if _, registered := s.accountTransactions[tx]; !registered {
		s.accountTransactions[tx] = nil
		tx.OnCommit(s.commitAccounts)
		tx.OnRollback(func(next ent.Rollbacker) ent.Rollbacker {
			return ent.RollbackFunc(func(ctx context.Context, tx *ent.Tx) error {
				s.mu.Lock()
				delete(s.accountTransactions, tx)
				s.mu.Unlock()
				return next.Rollback(ctx, tx)
			})
		})
	}
	s.accountTransactions[tx] = append(s.accountTransactions[tx], created)
	return normalized, nil
}

func (s *runtimeStore) commitAccounts(next ent.Committer) ent.Committer {
	return ent.CommitFunc(func(ctx context.Context, tx *ent.Tx) error {
		s.mu.Lock()
		pending := s.accountTransactions[tx]
		candidate := cloneState(s.state)
		for _, a := range pending {
			candidate.Accounts[a.ID] = a
			if candidate.NextAccountID <= a.ID {
				candidate.NextAccountID = a.ID + 1
			}
		}
		err := s.saveLocked(candidate)
		s.mu.Unlock()
		if err != nil {
			// The GraphQL transactioner does not roll back after a failed
			// Commit. Here the database commit has not even been called: release
			// its writer lock and discard this transaction's staged accounts.
			return errors.Join(errors.New("could not save automatic channel accounts"), tx.Rollback())
		}
		// Later commit callbacks can read the store; do not hold its mutex while
		// committing the DB. On failure, remove only this transaction's accounts.
		err = next.Commit(ctx, tx)
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.accountTransactions, tx)
		if err == nil {
			return nil
		}
		undo := cloneState(s.state)
		for _, a := range pending {
			if current, ok := undo.Accounts[a.ID]; ok && current.ClaudeNamespace == a.ClaudeNamespace && current.CodexNamespace == a.CodexNamespace {
				delete(undo.Accounts, a.ID)
			}
		}
		if restoreErr := s.saveLocked(undo); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("remove rolled-back channel accounts: %w", restoreErr))
		}
		return err
	})
}

// NewCredentialRefs never treats a replaced key as the same station identity.
func NewCredentialRefs(before, after objects.ChannelCredentials) []string {
	known := make(map[string]struct{})
	for _, ref := range before.GetAllCredentialRefs() {
		known[ref] = struct{}{}
	}
	var refs []string
	for _, ref := range after.GetAllCredentialRefs() {
		if _, exists := known[ref]; !exists && strings.TrimSpace(ref) != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}
