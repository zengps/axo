package axo

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
)

func normalizeAccount(account *Account) error {
	account.Name = strings.TrimSpace(account.Name)
	account.Site = strings.TrimSpace(account.Site)
	account.DisplayGroup = strings.TrimSpace(account.DisplayGroup)
	account.ProxyURL = strings.TrimSpace(account.ProxyURL)
	account.Remark = strings.TrimSpace(account.Remark)
	if account.Name == "" {
		return errors.New("account name is required")
	}
	if account.ProxyURL != "" {
		return restValidateProxy(account.ProxyURL)
	}
	return nil
}

// Proxy validation must precede construction of a client: malformed explicit
// exits must never become an environment-proxy or direct fallback.
func restValidateProxy(raw string) error {
	_, err := parseRESTProxy(raw)
	return err
}

func parseRESTProxy(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" || parsed.Hostname() == "" {
		return nil, errors.New("proxy_url must be an absolute proxy URL")
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errors.New("proxy_url scheme must be http, https, socks5 or socks5h")
	}
	if (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.ForceQuery || strings.Contains(raw, "#") {
		return nil, errors.New("proxy_url must not contain a path, query or fragment")
	}
	host := parsed.Hostname()
	if strings.HasPrefix(parsed.Host, "[") {
		if zone := strings.LastIndexByte(host, '%'); zone >= 0 {
			host = host[:zone]
		}
		if net.ParseIP(host) == nil {
			return nil, errors.New("proxy_url has an invalid IP address")
		}
	} else if strings.Contains(host, ":") {
		return nil, errors.New("proxy_url IPv6 addresses must be bracketed")
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, errors.New("proxy_url has an invalid port")
		}
	} else if strings.HasSuffix(parsed.Host, ":") {
		return nil, errors.New("proxy_url has an empty port")
	}
	return parsed, nil
}

func validateConfig(channelID int, config objects.ChannelEgressConfig, catalog *profiles.Catalog) error {
	objects.NormalizeChannelEgressConfig(&config)
	switch config.Persona {
	case "none", "headers", profiles.FamilyClaudeCode, profiles.FamilyCodexCLI:
	default:
		return errors.New("persona must be none, headers, claude-code or codex-cli")
	}
	switch config.Gate {
	case "basic", "any", "ag", "cc":
	default:
		return errors.New("gate must be basic, any, ag or cc")
	}
	switch config.Auth {
	case "x-api-key", "bearer":
	default:
		return errors.New("auth must be x-api-key or bearer")
	}
	switch config.Instructions {
	case "top", "fold":
	default:
		return errors.New("instructions must be top or fold")
	}
	switch config.Isolation {
	case "standard", "strict":
	default:
		return errors.New("isolation must be standard or strict")
	}
	if config.Persona == "none" || config.Persona == "headers" {
		if config.ProfileID == "" { return nil }
		if catalog == nil { return errors.New("axo profile catalog is not loaded") }
		if _, ok := catalog.Get(config.ProfileID); !ok { return errors.New("profile_id must select an available profile") }
		return nil
	}
	// A selected ordinary API route needs no default capture. An explicit
	// profile ID remains validated and saved for the Windows client contract.
	if config.Persona == profiles.FamilyCodexCLI && config.ProfileID == "" {
		if selected, _ := registry.StandardHTTPSSelected(channelID); selected {
			return nil
		}
	}
	if catalog == nil { return errors.New("axo profile catalog is not loaded") }
	entry, ok := catalog.Get(config.ProfileID)
	if config.ProfileID == "" { entry, ok = catalog.Default(config.Persona) }
	if !ok { return errors.New("profile_id must select an available profile or a configured family default") }
	if entry.Family != config.Persona {
		return errors.New("profile_id does not match the selected persona family")
	}
	return nil
}

// CheckEgressRuntime validates availability without constructing a backend.
// Configuration registration is deliberately independent of this runtime gate.
func CheckEgressRuntime(ch *ent.Channel) error {
	_, err := runtimeResponsesURL(ch, ChannelConfigFor(ch))
	return err
}

// Empty URL means the existing backend, not permission to use a shared client.
func runtimeResponsesURL(ch *ent.Channel, config objects.ChannelEgressConfig) (string, error) {
	if config.Persona != profiles.FamilyCodexCLI {
		return "", nil
	}
	selected, err := registry.StandardHTTPSSelected(ch.ID)
	if err != nil {
		return "", err
	}
	if selected {
		return standardResponsesURL(ch, config)
	}
	if s, err := activeStore(); err == nil {
		s.mu.RLock()
		catalog := s.catalog
		s.mu.RUnlock()
		if entry, err := personaProfile(catalog, config.Persona, config.ProfileID); err == nil && entry.Transport == profiles.TransportUTLS {
			if strings.TrimSpace(entry.ClientHelloHex) == "" {
				return "", fmt.Errorf("codex-cli uTLS profile %q has no ClientHello", entry.ID)
			}
			return "", nil
		}
	}
	if err := registry.CheckPersonaPlatform(config.Persona); err != nil {
		return "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	return "", registry.CheckPersonaRuntime(config.Persona, filepath.Join(filepath.Dir(executable), "codex_xport.exe"))
}

// ValidateChannelEgressRuntime is the local admission gate for enabling a saved
// channel. Legal inactive configurations retain their profile and real bindings.
func ValidateChannelEgressRuntime(ch *ent.Channel) error {
	if ch == nil || ch.Settings == nil || ch.Settings.AxoEgress == nil {
		return nil
	}
	egress := *ch.Settings.AxoEgress
	if _, err := NormalizeEgressSettings(ch.ID, ch.Credentials, egress.Bindings, egress); err != nil {
		return err
	}
	return CheckEgressRuntime(ch)
}

func validCredentialID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, character := range id {
		if !(character >= '0' && character <= '9') && !(character >= 'a' && character <= 'f') {
			return false
		}
	}
	return true
}


func restCredentialIDs(ch *ent.Channel) map[string]bool {
	ids := make(map[string]bool)
	for _, ref := range ch.Credentials.GetAllCredentialRefs() {
		if ref != "" {
			ids[CredentialID(ref)] = true
		}
	}
	return ids
}

// ValidateStrictCredentialRefs excludes transports without a bindable identity
// (e.g. a GCP service account). A default account is not a credential binding.
func ValidateStrictCredentialRefs(credentials objects.ChannelCredentials) error {
	refs := credentials.GetAllCredentialRefs()
	if len(refs) == 0 {
		return errors.New("strict isolation requires at least one bindable channel credential")
	}
	for _, ref := range refs {
		if strings.TrimSpace(ref) == "" {
			return errors.New("strict isolation requires non-empty credential identities")
		}
	}
	return nil
}

// Bindings are scoped to (channel ID, exact credential digest), not a key's
// ordinal or name. An account may be shared by any number of keys and channels.
func restValidateBindings(ch *ent.Channel, config objects.ChannelEgressConfig, input []objects.ChannelEgressBinding, accounts map[int]storedAccount) (map[string]int, error) {
	if config.Isolation == IsolationStrict {
		if err := ValidateStrictCredentialRefs(ch.Credentials); err != nil {
			return nil, err
		}
	}
	actual := restCredentialIDs(ch)
	seen := make(map[string]bool, len(input))
	bindings := make(map[string]int, len(input))
	for _, binding := range input {
		if !validCredentialID(binding.CredentialID) || !actual[binding.CredentialID] {
			return nil, errors.New("binding credential_id is not a current credential of this channel")
		}
		if seen[binding.CredentialID] {
			return nil, errors.New("a credential may have only one binding in a channel")
		}
		seen[binding.CredentialID] = true
		if binding.AccountID == 0 {
			continue // Explicit unbinding, as sent by the channel editor.
		}
		account, ok := accounts[binding.AccountID]
		if !ok {
			return nil, errors.New("binding account_id does not exist")
		}
		if config.Isolation == IsolationStrict {
			if err := localAccountExitScope().validateTransport(account.ProxyURL); err != nil {
				return nil, err
			}
		}
		bindings[binding.CredentialID] = binding.AccountID
	}
	if needsAccount(config) {
		for id := range actual {
			if bindings[id] == 0 {
				return nil, errors.New("persona and strict channels require every credential, including disabled credentials, to be bound")
			}
		}
	}
	return bindings, nil
}

// NormalizeEgressSettings validates the complete prospective credential set,
// including disabled credentials. DefaultAccountID never survives persistence.
func NormalizeEgressSettings(channelID int, credentials objects.ChannelCredentials, prior []objects.ChannelEgressBinding, input objects.ChannelEgressSettings) (objects.ChannelEgressSettings, error) {
	objects.NormalizeChannelEgressConfig(&input.Config)
	s, err := activeStore()
	if err != nil { return input, err }
	s.mu.RLock()
	defer s.mu.RUnlock()
	return normalizeEgressSettings(channelID, credentials, prior, input, s.state.Accounts, s.catalog)
}

func normalizeEgressSettings(channelID int, credentials objects.ChannelCredentials, prior []objects.ChannelEgressBinding, input objects.ChannelEgressSettings, accounts map[int]storedAccount, catalog *profiles.Catalog) (objects.ChannelEgressSettings, error) {
	if input.AccountExitPresetURL != nil {
		return input, errors.New("an account exit preset must be resolved by a channel mutation")
	}
	objects.NormalizeChannelEgressConfig(&input.Config)
	if err := validateConfig(channelID, input.Config, catalog); err != nil { return input, err }
	ch := &ent.Channel{Credentials: credentials}
	bindings := append([]objects.ChannelEgressBinding{}, input.Bindings...)
	if input.Bindings == nil || sameBindings(input.Bindings, prior) {
		bindings = bindings[:0]
		actual := restCredentialIDs(ch)
		for _, binding := range prior {
			if actual[binding.CredentialID] { bindings = append(bindings, binding) }
		}
	}
	if input.DefaultAccountID != 0 {
		if _, ok := accounts[input.DefaultAccountID]; !ok { return input, errors.New("default_account_id does not exist") }
		seen := make(map[string]bool, len(bindings))
		for _, binding := range bindings { seen[binding.CredentialID] = true }
		for id := range restCredentialIDs(ch) {
			if !seen[id] { bindings = append(bindings, objects.ChannelEgressBinding{CredentialID: id, AccountID: input.DefaultAccountID}) }
		}
	}
	validated, err := restValidateBindings(ch, input.Config, bindings, accounts)
	if err != nil { return input, err }
	input.Bindings = make([]objects.ChannelEgressBinding, 0, len(validated))
	for id, account := range validated { input.Bindings = append(input.Bindings, objects.ChannelEgressBinding{CredentialID: id, AccountID: account}) }
	sort.Slice(input.Bindings, func(i, j int) bool { return input.Bindings[i].CredentialID < input.Bindings[j].CredentialID })
	input.DefaultAccountID = 0
	return input, nil
}

func sameBindings(a, b []objects.ChannelEgressBinding) bool {
	if len(a) != len(b) { return false }
	seen := make(map[string]int, len(a))
	for _, binding := range a {
		if _, exists := seen[binding.CredentialID]; exists { return false }
		seen[binding.CredentialID] = binding.AccountID
	}
	for _, binding := range b {
		account, ok := seen[binding.CredentialID]
		if !ok || account != binding.AccountID { return false }
		delete(seen, binding.CredentialID)
	}
	return len(seen) == 0
}

func channelBindings(ch *ent.Channel) map[string]int {
	bindings := make(map[string]int)
	if ch == nil || ch.Settings == nil || ch.Settings.AxoEgress == nil { return bindings }
	for _, binding := range ch.Settings.AxoEgress.Bindings { bindings[binding.CredentialID] = binding.AccountID }
	return bindings
}

// Per-attempt lookup does not allocate a second binding map.
func channelAccountID(ch *ent.Channel, credentialID string) (int, bool) {
	if ch != nil && ch.Settings != nil && ch.Settings.AxoEgress != nil {
		for _, binding := range ch.Settings.AxoEgress.Bindings {
			if binding.CredentialID == credentialID { return binding.AccountID, true }
		}
	}
	return 0, false
}
