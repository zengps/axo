package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/system"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
)

const (
	// SystemKeyProxyPresets is the key used to store proxy preset configurations.
	// The value is JSON-encoded []ProxyPreset.
	SystemKeyProxyPresets = "system_proxy_presets"
)

// ProxyPreset represents a proxy configuration preset.
type ProxyPreset struct {
	Name     string `json:"name,omitempty"`
	URL      string `json:"url"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// Read the instance's own row, never a system-value cache shared between callers
// or deployments. The caller's Ent context also selects the active transaction.
func (s *SystemService) proxyPresetRow(ctx context.Context) (*ent.System, error) {
	row, err := s.entFromContext(ctx).System.Query().Where(system.KeyEQ(SystemKeyProxyPresets)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get proxy presets: %w", err)
	}
	return row, nil
}

func decodeProxyPresets(row *ent.System) ([]ProxyPreset, error) {
	if row == nil {
		return []ProxyPreset{}, nil
	}
	var presets []ProxyPreset
	if err := json.Unmarshal([]byte(row.Value), &presets); err != nil {
		return nil, fmt.Errorf("failed to unmarshal proxy presets: %w", err)
	}
	return presets, nil
}

// ProxyPresets retrieves all presets from this instance under System's read policy.
func (s *SystemService) ProxyPresets(ctx context.Context) ([]ProxyPreset, error) {
	row, err := s.proxyPresetRow(ctx)
	if err != nil {
		return nil, err
	}
	return decodeProxyPresets(row)
}

// SaveProxyPreset keeps the legacy full upsert by exact URL when neither option is set.
// The management form only edits name/address; it never supplies authentication.
func (s *SystemService) SaveProxyPreset(ctx context.Context, preset ProxyPreset, originalURL *string, createOnly bool) error {
	return s.changeProxyPresets(ctx, func(presets []ProxyPreset) ([]ProxyPreset, error) {
		if createOnly && originalURL != nil {
			return nil, xerrors.ValidationError("createOnly and originalURL are mutually exclusive")
		}
		if createOnly || originalURL != nil {
			if preset.Username != "" || preset.Password != "" {
				return nil, xerrors.ValidationError("preset management does not accept credentials")
			}
			if (originalURL == nil || preset.URL != *originalURL) && !validProxyPresetEndpoint(preset.URL) {
				return nil, xerrors.ValidationError("expected a proxy endpoint URL without credentials, path, query or fragment")
			}
		}

		key := preset.URL
		if originalURL != nil {
			key = *originalURL
		}
		index := -1
		occupied := false
		for i, p := range presets {
			if p.URL == key {
				if index != -1 {
					return nil, xerrors.AlreadyExistsError("proxy preset URL")
				}
				index = i
			} else if p.URL == preset.URL {
				occupied = true
			}
		}
		if originalURL != nil && index == -1 {
			return nil, xerrors.NotFoundError("original proxy preset")
		}
		if occupied || (createOnly && index != -1) {
			return nil, xerrors.AlreadyExistsError("proxy preset URL")
		}
		if index == -1 {
			return append(presets, preset), nil
		}
		if originalURL != nil && preset.URL == *originalURL {
			presets[index].Name = preset.Name
		} else {
			presets[index] = preset
		}
		return presets, nil
	})
}

// Only applies to newly entered management endpoints. Existing URL identities
// (including legacy spellings) remain usable for name edits and deletion.
func validProxyPresetEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return false
	}
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.Is6() {
			return false
		}
	} else if strings.Contains(u.Hostname(), ":") {
		return false // An IPv6 literal must be bracketed; never guess at a second port.
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		return err == nil && n > 0
	}
	return true
}

// DeleteProxyPreset removes a preset by exact URL. Missing entries are idempotent.
func (s *SystemService) DeleteProxyPreset(ctx context.Context, url string) error {
	return s.changeProxyPresets(ctx, func(presets []ProxyPreset) ([]ProxyPreset, error) {
		return slices.DeleteFunc(presets, func(p ProxyPreset) bool { return p.URL == url }), nil
	})
}

func (s *SystemService) changeProxyPresets(ctx context.Context, change func([]ProxyPreset) ([]ProxyPreset, error)) error {
	if !scopes.UserHasScope(ctx, scopes.ScopeWriteSettings) {
		return xerrors.ForbiddenError("permission denied: requires write_settings scope")
	}
	// A system settings writer need not be a reader. Authorize just the internal
	// snapshot by that write scope, never return it or elevate the actual mutation.
	row, err := authz.RunWithScopeDecision(ctx, scopes.ScopeWriteSettings, s.proxyPresetRow)
	if err != nil {
		return err
	}
	presets, err := decodeProxyPresets(row)
	if err != nil {
		return err
	}
	next, err := change(presets)
	if err != nil || (row == nil && len(next) == 0) {
		return err
	}
	encoded, err := json.Marshal(next) //nolint:gosec // G117: existing preset credentials belong in this instance's settings row.
	if err != nil {
		return fmt.Errorf("failed to marshal proxy presets: %w", err)
	}
	value := string(encoded)
	db := s.entFromContext(ctx).System
	if row == nil {
		// Unique key: a concurrent first writer must not be overwritten by an upsert.
		err := db.Create().SetKey(SystemKeyProxyPresets).SetValue(value).Exec(ctx)
		if !ent.IsConstraintError(err) {
			return err
		}
	} else {
		if value == row.Value {
			return nil
		}
		n, err := db.Update().Where(system.IDEQ(row.ID), system.KeyEQ(SystemKeyProxyPresets), system.DeletedAtEQ(0),
			system.UpdatedAtEQ(row.UpdatedAt), system.ValueEQ(row.Value)).SetValue(value).Save(ctx)
		if err != nil || n == 1 {
			return err
		}
	}
	return fmt.Errorf("proxy presets changed concurrently; refresh before retrying")
}
