package axo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
)

// MigrateLegacyChannels is a one-way, restartable cutover. Existing DB values
// always win, even after a previous run committed but could not clean the file.
// Every pre-cutover DB channel gets explicit legacy OMP tool compatibility.
func MigrateLegacyChannels(ctx context.Context, client *ent.Client) error {
	s, err := activeStore()
	if err != nil { return err }
	if client == nil { return errors.New("axo channel migration requires a database") }
	s.mu.RLock()
	done := s.state.EgressSettingsMigrated
	s.mu.RUnlock()
	raw := s.legacyChannels()
	if done && len(raw) == 0 { return nil }
	var legacy map[int]struct {
		Config objects.ChannelEgressConfig `json:"config"`
		Bindings map[string]int `json:"bindings"`
	}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &legacy); err != nil { return fmt.Errorf("decode legacy channel settings: %w", err) }
	}
	ctx = authz.WithSystemBypass(ctx, "axo-channel-settings-migration")
	tx, err := client.Tx(ctx)
	if err != nil { return err }
	defer tx.Rollback()
	db := tx.Client()
	channels, err := db.Channel.Query().All(ctx)
	if err != nil { return err }
	seen := make(map[int]bool, len(channels))
	expected := make(map[int]*objects.ChannelEgressSettings, len(channels))
	for _, ch := range channels {
		seen[ch.ID] = true
		if ch.Settings != nil && ch.Settings.AxoEgress != nil {
			expected[ch.ID] = ch.Settings.AxoEgress
			continue
		}
		old := legacy[ch.ID]
		egress := objects.ChannelEgressSettings{Config: old.Config, Bindings: make([]objects.ChannelEgressBinding, 0, len(old.Bindings))}
		objects.NormalizeChannelEgressConfig(&egress.Config)
		egress.Config.OMPToolNameRewrite = true
		for digest, account := range old.Bindings {
			// Migration copies identities exactly, including stale bindings. The
			// status view diagnoses them; migration must not silently prune data.
			if !validCredentialID(digest) { return fmt.Errorf("legacy channel %d has an invalid credential digest", ch.ID) }
			egress.Bindings = append(egress.Bindings, objects.ChannelEgressBinding{CredentialID: digest, AccountID: account})
		}
		sort.Slice(egress.Bindings, func(i, j int) bool { return egress.Bindings[i].CredentialID < egress.Bindings[j].CredentialID })
		if err := patchChannelEgress(ctx, db, ch, egress, nil); err != nil { return fmt.Errorf("migrate channel %d: %w", ch.ID, err) }
		stored, err := db.Channel.Get(ctx, ch.ID)
		if err != nil { return err }
		if stored.Settings == nil || !reflect.DeepEqual(stored.Settings.AxoEgress, &egress) { return fmt.Errorf("channel %d egress migration readback mismatch", ch.ID) }
		expected[ch.ID] = &egress
	}
	for id := range legacy {
		if !seen[id] { return fmt.Errorf("legacy channel %d has no database row; refusing to discard its settings", id) }
	}
	if err := tx.Commit(); err != nil { return err }
	// A new master transaction verifies committed data, not just the mutation's
	// returned node or a lagging read replica, before removing recovery input.
	verify, err := client.Tx(ctx)
	if err != nil { return err }
	defer verify.Rollback()
	for _, ch := range channels {
		stored, err := verify.Client().Channel.Get(ctx, ch.ID)
		if err != nil { return err }
		if stored.Settings == nil || !reflect.DeepEqual(stored.Settings.AxoEgress, expected[ch.ID]) { return fmt.Errorf("channel %d egress migration commit readback mismatch", ch.ID) }
	}
	if err := verify.Commit(); err != nil { return err }
	return s.clearLegacyChannels()
}
