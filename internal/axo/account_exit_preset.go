package axo

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/system"
	"github.com/looplj/axonhub/internal/ent/user"
)

// This private record is never a response type. Only the selected instance's
// single non-deleted System row is read, on the caller's transaction/client.
const proxyPresetsKey = "system_proxy_presets"

type savedExitPreset struct{ Name, URL, Username, Password string }

var (
	errExitPresetCatalog   = errors.New("account exit preset directory unavailable")
	errExitPresetInvalid   = errors.New("select a valid non-scoped, credential-free proxy preset URL")
	errExitPresetMissing   = errors.New("account exit preset does not exist in this instance")
	errExitPresetAmbiguous = errors.New("account exit preset is ambiguous in this instance")
	errStrictExitInvalid   = errors.New("strict isolation requires a valid explicit proxy on the bound account; strict never falls back")
	errStrictExitReserved  = errors.New("strict account exit is reserved for ordinary or scoped traffic; strict never falls back")
)

func savedExitPresets(ctx context.Context, db *ent.Client) ([]savedExitPreset, error) {
	owner, ok := contexts.GetUser(ctx)
	if !ok || owner == nil || !owner.IsOwner || owner.Status != user.StatusActivated || owner.DeletedAt != 0 {
		return nil, errors.New("an activated system owner is required to select an account exit")
	}
	if db == nil {
		return nil, errExitPresetCatalog
	}
	row, err := db.System.Query().Where(system.KeyEQ(proxyPresetsKey), system.DeletedAtEQ(0)).Select(system.FieldValue).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errExitPresetCatalog
	}
	var entries []savedExitPreset
	if json.Unmarshal([]byte(row.Value), &entries) != nil {
		return nil, errExitPresetCatalog
	}
	return entries, nil
}

// No DNS lookup, dialing, URL normalization for matching, or substitution of
// credentials from the caller. Numeric host aliases must not bypass port scope.
func parseAccountExitEndpoint(raw string) (*url.URL, bool) {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return nil, false
	}
	u, err := parseRESTProxy(raw)
	if err != nil || u.RawPath != "" || strings.Contains(raw, "\\") {
		return nil, false
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if strings.HasPrefix(u.Host, "[") && !ip.Is6() || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() || ip.Unmap().IsLinkLocalUnicast() {
			return nil, false
		}
	} else if strings.HasPrefix(u.Host, "[") || !probeDNSHost(strings.ToLower(host)) {
		return nil, false
	}
	return u, true
}

type accountExitScope struct {
	ordinary map[int]bool // membership, regardless of whether its ordinary controller is currently online
	shared   bool
	invalid  bool
}

// Host registrations are immutable during this instance's lifetime. The hot
// dispatch path must not parse environment variables, read the DB or dial DNS.
var localAccountExitScope = sync.OnceValue(func() accountExitScope {
	if runtime.GOOS != "linux" {
		return accountExitScope{}
	}
	ports, ok := registeredExitPorts(os.Getenv("AXO_MANAGED_EXIT_PORTS"), os.Getenv("AXO_SCOPED_EXIT_PORTS"))
	return accountExitScope{ordinary: ports, shared: os.Getenv("AXO_SHARED_EXIT_ENABLED") == "1", invalid: !ok}
})

// StrictExitScopeRestricted tells a full-settings save whether even unchanged
// strict bindings must be checked against this host's ordinary-only listeners.
func StrictExitScopeRestricted() bool {
	scope := localAccountExitScope()
	return scope.invalid || scope.shared || len(scope.ordinary) > 0
}

func (scope accountExitScope) allows(u *url.URL) bool {
	if scope.invalid {
		return false
	}
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		switch u.Scheme {
		case "http":
			port = 80
		case "https":
			port = 443
		default:
			port = 1080
		}
	}
	_, ordinary := scope.ordinary[port]
	if !ordinary && !(scope.shared && port == sharedExitPort) {
		return true
	}
	// A DNS name on a reserved local port might resolve back to this host.
	// Do not dial or infer the host from its name to discover whether it does.
	ip, err := netip.ParseAddr(u.Hostname())
	return err == nil && !ip.Unmap().IsLoopback()
}

// No directory membership requirement on the real account transport: older
// installations may have private, explicitly configured account exits.
func (scope accountExitScope) validateTransport(raw string) error {
	// Existing accounts use the runtime's original explicit-proxy grammar;
	// selection from a preset additionally requires a safe public identifier.
	u, err := parseRESTProxy(raw)
	if err != nil {
		return errStrictExitInvalid
	}
	if !scope.allows(u) {
		return errStrictExitReserved
	}
	return nil
}

// Both the directory and the mutation use this test. A hidden or unsafe row
// cannot be forced by manually typing its stored string in a mutation.
func (scope accountExitScope) selectable(raw string) bool {
	if len(raw) > 4096 {
		return false
	}
	u, ok := parseAccountExitEndpoint(raw)
	return ok && u.User == nil && scope.allows(u)
}

func resolveAccountExitPreset(ctx context.Context, db *ent.Client, raw string) (string, error) {
	if !localAccountExitScope().selectable(raw) {
		return "", errExitPresetInvalid
	}
	entries, err := savedExitPresets(ctx, db)
	if err != nil {
		return "", err
	}
	var match *savedExitPreset
	for i := range entries {
		if entries[i].URL == raw {
			if match != nil {
				return "", errExitPresetAmbiguous
			}
			match = &entries[i]
		}
	}
	if match == nil {
		return "", errExitPresetMissing
	}
	if match.Username == "" && match.Password == "" {
		return raw, nil
	}
	// Insert escaped userinfo only after validating an absolute, credential-
	// free endpoint. Preserve the exact scheme/authority spelling of the row.
	scheme, authority, _ := strings.Cut(raw, "://")
	return scheme + "://" + url.UserPassword(match.Username, match.Password).String() + "@" + authority, nil
}

// The retained account must match both the exact public endpoint and the
// decoded private authentication. Do not identify an exit by display address.
func sameAccountExit(existing, selected string) bool {
	a, ok := parseAccountExitEndpoint(existing)
	b, selectedOK := parseAccountExitEndpoint(selected)
	if !ok || !selectedOK || accountExitWithoutAuth(existing) != accountExitWithoutAuth(selected) {
		return false
	}
	if a.User == nil || b.User == nil {
		return a.User == b.User
	}
	ap, aHasPassword := a.User.Password()
	bp, bHasPassword := b.User.Password()
	return a.User.Username() == b.User.Username() && aHasPassword == bHasPassword && ap == bp
}

// Legacy account readers need an editable endpoint, not a password mask that
// they might re-submit as authentication. The stored account is never mutated.
func publicAccount(a Account) Account {
	if u, err := parseRESTProxy(a.ProxyURL); err == nil {
		if u.User != nil {
			a.ProxyURL = accountExitWithoutAuth(a.ProxyURL)
		}
	} else {
		a.ProxyURL = ""
	}
	return a
}

// Only call after parseRESTProxy verified the path (empty or "/"), query and
// fragment. Everything up to the final '@' in the authority is private.
func accountExitWithoutAuth(raw string) string {
	if i := strings.LastIndexByte(raw, '@'); i >= 0 {
		scheme, _, _ := strings.Cut(raw, "://")
		return scheme + "://" + raw[i+1:]
	}
	return raw
}

// Legacy labels sometimes contain pasted credential URLs. Render only short
// human labels (not URLs, userinfo, queries, control chars or the row's auth).
func exitOptionLabel(value, fallback, username, password string) string {
	s := strings.TrimSpace(value)
	if s == "" || utf8.RuneCountInString(s) > 96 || username != "" && strings.Contains(s, username) || password != "" && strings.Contains(s, password) {
		return fallback
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{"bearer ", "basic ", "sk-", "ghp_", "github_pat_", "eyj"} {
		if strings.HasPrefix(lower, prefix) {
			return fallback
		}
	}
	for _, r := range s {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || strings.ContainsRune(" -_.·()（）", r)) {
			return fallback
		}
	}
	return s
}
