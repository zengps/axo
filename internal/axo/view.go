package axo

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"sort"
	"time"
	"github.com/looplj/axonhub/internal/axobench"
	"github.com/looplj/axonhub/internal/egress"
	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

// TransportView contains the final runtime route and identity summary. Raw event/session data and registry configuration stay private.
type TransportView struct {
	Stack           string           `json:"stack"`
	Generation      uint64           `json:"generation"`
	ChannelID       int              `json:"channel_id"`
	ChannelName     string           `json:"channel_name"`
	Retired         bool             `json:"retired"`
	Kind            string           `json:"kind"`
	Profile         string           `json:"profile,omitempty"`
	AccountID       int              `json:"account_id,omitempty"`
	Proxy           string           `json:"proxy"`
	InstallationID  string           `json:"installation_id,omitempty"`
	Session         string           `json:"session,omitempty"`
	Sent            int64            `json:"sent"`
	Recorded        int              `json:"recorded"`
	Sessions        int              `json:"sessions"`
	Failed          int64            `json:"failed"`
	AvgDurationMS   *float64         `json:"avg_duration_ms,omitempty"`
	AvgFirstTokenMS *float64         `json:"avg_first_token_ms,omitempty"`
	LatestAt        *time.Time       `json:"latest_at,omitempty"`
	LatestStatus    int              `json:"latest_status,omitempty"`
	LatestOutcome   string           `json:"latest_outcome,omitempty"`
	InFlight        int              `json:"in_flight"`
	Closed          bool             `json:"closed"`
	Pool            egress.PoolStats `json:"pool"`
}
type CredentialView struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	Enabled        bool   `json:"enabled"`
	AccountID      int    `json:"account_id"`
	EffectiveProxy string `json:"effective_proxy"`
	ProxySource    string `json:"proxy_source"`
}

type ChannelView struct {
	ID                  int                         `json:"id"`
	Name                string                      `json:"name"`
	Type                string                      `json:"type"`
	APIFormats          []string                    `json:"api_formats,omitempty"`
	NativeTurnRecoveryAvailable bool               `json:"native_turn_recovery_available"`
	Enabled             bool                        `json:"enabled"`
	Models              []string                    `json:"models"`
	Credentials         []CredentialView            `json:"credentials"`
	Config              objects.ChannelEgressConfig `json:"config"`
	RuntimeBackend string `json:"runtime_backend,omitempty"`
	UserAgent           string                      `json:"user_agent,omitempty"`
	UserAgentSource     string                      `json:"user_agent_source,omitempty"`
	HeaderOverrideCount int                         `json:"header_override_count"`
	BodyOverrideCount   int                         `json:"body_override_count"`
}

// The stored row omits false for pre-upgrade compatibility. A current admin
// GET must still carry the explicit choice, including when the choice is off.
func (v ChannelView) MarshalJSON() ([]byte, error) {
	type plain ChannelView
	type configView struct {
		objects.ChannelEgressConfig
		NativeTurnRecovery bool `json:"native_turn_recovery"`
	}
	return json.Marshal(struct {
		plain
		Config configView `json:"config"`
	}{plain(v), configView{v.Config, v.Config.NativeTurnRecovery}})
}

type ProfileView struct {
	ID                        string   `json:"id"`
	Family                    string   `json:"family"`
	Source                    string   `json:"source,omitempty"`
	IsDefault                 bool     `json:"is_default,omitempty"`
	ChannelCount              int      `json:"channel_count,omitempty"`
	UserAgent                 string   `json:"user_agent,omitempty"`
	TLSStack                  string   `json:"tls_stack,omitempty"`
	TLSConfig                 string   `json:"tls_config,omitempty"`
	TLSALPN                   []string `json:"tls_alpn"`
	TemplateJA3               string   `json:"template_ja3,omitempty"`
	TemplateJA4               string   `json:"template_ja4,omitempty"`
	TemplateJA3String         string   `json:"template_ja3_string,omitempty"`
	TemplateFingerprintSource string   `json:"template_fingerprint_source,omitempty"`
	ObservedJA3               string   `json:"observed_ja3,omitempty"`
	ObservedJA4               string   `json:"observed_ja4,omitempty"`
	ObservedJA3String         string   `json:"observed_ja3_string,omitempty"`
	ObservedALPN              []string `json:"observed_alpn"`
	ObservedSource            string   `json:"observed_source,omitempty"`
	ObservedError             string   `json:"observed_error,omitempty"`
	HeaderOrder               []string `json:"header_order"`
	HeaderOrderSource         string   `json:"header_order_source,omitempty"`
	Error                     string   `json:"error,omitempty"`
}

// AccountView adds read-only display data without changing account write inputs.
type AccountView struct {
	Account
	Identity AccountIdentityView `json:"identity"`
}

type AccountIdentityView struct {
	ClaudeDeviceID      string `json:"claude_device_id"`
	CodexInstallationID string `json:"codex_installation_id"`
	ClaudeNamespace     string `json:"claude_namespace"`
	CodexNamespace      string `json:"codex_namespace"`
	Error               string `json:"error,omitempty"`
}

type StateView struct {
	Accounts []AccountView `json:"accounts"`
	Channels []ChannelView `json:"channels"`
	Profiles []ProfileView `json:"profiles"`
	LocalCLI map[string]string `json:"local_cli,omitempty"`
}

type APIKeyProfileView struct {
	ID            int    `json:"id"`
	Name          string `json:"name"`
	ClientProfile string `json:"client_profile"`
}

type CheckView struct {
	Severity        string `json:"severity"`
	Code            string `json:"code"`
	Message         string `json:"message"`
	ChannelName     string `json:"channel_name,omitempty"`
	CredentialLabel string `json:"credential_label,omitempty"`
}

type StatusView struct {
	Transports []TransportView `json:"transports"`
	Checks     []CheckView     `json:"checks"`
}

func restChannelView(ch *ent.Channel, accounts map[int]storedAccount) ChannelView {
	config := ChannelConfigFor(ch)
	bindings := channelBindings(ch)
	view := ChannelView{ID: ch.ID, Name: ch.Name, Type: string(ch.Type),
		Enabled: ch.Status == channel.StatusEnabled,
		Models:  append([]string{}, ch.SupportedModels...), Credentials: []CredentialView{}, Config: config}
	view.NativeTurnRecoveryAvailable = NativeTurnRecoveryAvailable(ch)
	if UsesStandardResponsesHTTPS(ch) {
		if err := CheckEgressRuntime(ch); err == nil {
			view.RuntimeBackend = registry.StandardHTTPS
		} else {
			view.RuntimeBackend = "unavailable"
		}
	} else if config.Persona == "codex-cli" {
		if err := CheckEgressRuntime(ch); err != nil {
			view.RuntimeBackend = "unavailable"
		}
	}
	if settings := ch.Settings; settings != nil {
		headerOperations := settings.HeaderOverrideOperations
		if headerOperations == nil {
			headerOperations = objects.HeaderEntriesToOverrideOperations(settings.OverrideHeaders)
		}
		view.HeaderOverrideCount = len(headerOperations)
		if settings.BodyOverrideOperations != nil {
			view.BodyOverrideCount = len(settings.BodyOverrideOperations)
		} else if bodyOperations, err := objects.ParseOverrideOperations(settings.OverrideParameters); err == nil {
			view.BodyOverrideCount = len(bodyOperations)
		}
	}
	enabled := make(map[string]bool)
	for _, ref := range ch.Credentials.GetEnabledCredentialRefs(ch.DisabledAPIKeys) {
		enabled[CredentialID(ref)] = true
	}
	seen := make(map[string]bool)
	for _, ref := range ch.Credentials.GetAllCredentialRefs() {
		if ref == "" {
			continue
		}
		id := CredentialID(ref)
		if seen[id] {
			continue
		}
		seen[id] = true
		label := fmt.Sprintf("Key %d", len(view.Credentials)+1)
		if ref == objects.OAuthCredentialRef {
			label = "OAuth"
		}
		accountID := bindings[id]
		account := accounts[accountID]
		proxy, source := restEffectiveProxy(ch, config, account)
		view.Credentials = append(view.Credentials, CredentialView{
			ID: id, Label: label, Enabled: enabled[id], AccountID: accountID,
			EffectiveProxy: proxy, ProxySource: source,
		})
	}
	return view
}

func restEffectiveProxy(ch *ent.Channel, config objects.ChannelEgressConfig, account storedAccount) (string, string) {
	if config.Isolation == "strict" {
		if account.ID == 0 {
			return "unconfigured", "unconfigured"
		}
		switch localAccountExitScope().validateTransport(account.ProxyURL) {
		case errStrictExitReserved:
			return "scoped_only", "scoped_only"
		case errStrictExitInvalid:
			return "unconfigured", "unconfigured"
		}
		return registry.RedactProxy(account.ProxyURL), "account"
	}
	if UsesStandardResponsesHTTPS(ch) {
		proxy, err := standardResponsesProxy(ch)
		if err != nil || account.ID == 0 {
			return ProxySourceUnconfigured, ProxySourceUnconfigured
		}
		return registry.RedactProxy(proxy), ProxySourceChannel
	}
	var proxy *httpclient.ProxyConfig
	if ch.Settings != nil {
		proxy = ch.Settings.Proxy
	}
	if proxy != nil {
		switch proxy.Type {
		case httpclient.ProxyTypeDisabled:
			return "direct", "direct"
		case httpclient.ProxyTypeURL:
			if restValidateProxy(proxy.URL) != nil {
				return "unconfigured", "unconfigured"
			}
			// Separate proxy authentication fields must be masked too.
			display := registry.RedactProxy(proxy.URL)
			if proxy.Username != "" || proxy.Password != "" {
				return registry.RedactProxy(proxyConfigURL(proxy)), "channel"
			}
			return display, "channel"
		case httpclient.ProxyTypeEnvironment:
		default:
			return "unconfigured", "unconfigured"
		}
	}
	request, err := http.NewRequest(http.MethodGet, ch.BaseURL, nil)
	if err != nil {
		return "unconfigured", "environment"
	}
	resolved, err := http.ProxyFromEnvironment(request)
	if err != nil {
		return "unconfigured", "environment"
	}
	if resolved == nil {
		return "direct", "environment"
	}
	return registry.RedactProxy(resolved.String()), "environment"
}

func (s *runtimeStore) restStateView(channels []*ent.Channel) StateView {
	s.mu.RLock()
	accounts := maps.Clone(s.state.Accounts)
	catalog, stateDir, profileSamples := s.catalog, s.stateDir, s.profileSamples
	s.mu.RUnlock()
	view := StateView{Accounts: make([]AccountView, 0, len(accounts)), Channels: make([]ChannelView, 0, len(channels)), Profiles: []ProfileView{}}
	for _, account := range accounts {
		view.Accounts = append(view.Accounts, AccountView{Account: publicAccount(account.Account), Identity: AccountIdentityView{ClaudeNamespace: account.ClaudeNamespace, CodexNamespace: account.CodexNamespace}})
	}
	view.LocalCLI = axobench.InstalledVersions()
	used := make(profileUsage)
	for _, ch := range channels {
		item := restChannelView(ch, accounts)
		used.add(item.Config)
		view.Channels = append(view.Channels, item)
	}
	// Capture reads happen after the configuration snapshot, outside its lock.
	readAccountIdentities(stateDir, view.Accounts)
	sort.Slice(view.Accounts, func(i, j int) bool { return view.Accounts[i].ID < view.Accounts[j].ID })
	profileByID := make(map[string]ProfileView)
	defaults := make(map[string]string)
	for _, profile := range used.visible(catalog.List()) {
		item := s.readCachedProfileView(profile)
		item.ChannelCount = used.count(profile)
		if sample, ok := profileSamples[profile.ID]; ok {
			setProfileObservation(&item, sample)
		}
		view.Profiles = append(view.Profiles, item)
		profileByID[item.ID] = item
		if item.IsDefault {
			defaults[item.Family] = item.ID
		}
	}
	for i, ch := range channels {
		item := &view.Channels[i]
		if item.RuntimeBackend != "" {
			// No captured/overridden client identity on this route. net/http
			// selects its own UA at send time (HTTP/1 or negotiated HTTP/2).
			item.UserAgentSource = item.RuntimeBackend
			continue
		}
		if item.Config.Persona == "claude-code" || item.Config.Persona == "codex-cli" {
			id := item.Config.ProfileID
			if id == "" {
				id = defaults[item.Config.Persona]
			}
			item.UserAgent, item.UserAgentSource = profileByID[id].UserAgent, "profile"
		} else {
			item.UserAgent, item.UserAgentSource = plainChannelAgent(ch)
		}
	}
	return view
}

func shortRuntimeID(value string) string {
	if len(value) <= 12 {
		return value
	}
	return value[:12] + "…"
}

func latestTransportEvent(events []egress.Event) (egress.Event, bool) {
	var latest egress.Event
	found := false
	for _, event := range events {
		if !found || event.At.After(latest.At) {
			latest, found = event, true
		}
	}
	return latest, found
}

func (s *runtimeStore) restStatusView(channels []*ent.Channel) StatusView {
	view := StatusView{Transports: []TransportView{}, Checks: []CheckView{}}
	s.mu.RLock()
	accounts := maps.Clone(s.state.Accounts)
	catalog, reg, auxReg := s.catalog, s.registry, s.auxRegistry
	s.mu.RUnlock()
	for _, ch := range channels {
		config := ChannelConfigFor(ch)
		configuredBindings := channelBindings(ch)
		severity := "error"
		if ch.Status != channel.StatusEnabled {
			severity = "warning"
		}
		if err := validateConfig(ch.ID, config, catalog); err != nil {
			view.Checks = append(view.Checks, CheckView{Severity: severity, Code: "profile_or_config_invalid", Message: err.Error(), ChannelName: ch.Name})
		} else if err := CheckEgressRuntime(ch); err != nil {
			view.Checks = append(view.Checks, CheckView{Severity: severity, Code: "runtime_backend_unavailable", Message: err.Error(), ChannelName: ch.Name})
		}
		bindings := make([]objects.ChannelEgressBinding, 0, len(configuredBindings))
		actual := restCredentialIDs(ch)
		for digest, accountID := range configuredBindings {
			if actual[digest] {
				bindings = append(bindings, objects.ChannelEgressBinding{CredentialID: digest, AccountID: accountID})
			}
		}
		if _, err := restValidateBindings(ch, config, bindings, accounts); err != nil {
			view.Checks = append(view.Checks, CheckView{Severity: severity, Code: "binding_invalid", Message: err.Error(), ChannelName: ch.Name})
		}
		if len(actual) == 0 && needsAccount(config) {
			view.Checks = append(view.Checks, CheckView{Severity: severity, Code: "credentials_missing", Message: "No configured credentials", ChannelName: ch.Name})
		}
		for _, credential := range restChannelView(ch, accounts).Credentials {
			if credential.ProxySource == "unconfigured" {
				view.Checks = append(view.Checks, CheckView{Severity: severity, Code: "exit_unconfigured", Message: "No valid effective exit", ChannelName: ch.Name, CredentialLabel: credential.Label})
			}
			if credential.ProxySource == "scoped_only" {
				view.Checks = append(view.Checks, CheckView{Severity: severity, Code: "scoped_only", Message: "Ordinary HTTPS listener is not an account-bound transport", ChannelName: ch.Name, CredentialLabel: credential.Label})
			}
		}
	}
	if len(view.Checks) == 0 {
		view.Checks = append(view.Checks, CheckView{Severity: "ok", Code: "configuration_ok", Message: "No local configuration errors; no upstream or exit requests were sent"})
	}
	registries := []struct {
		name     string
		registry *registry.Registry
	}{{"inference", reg}, {"auxiliary", auxReg}}
	entries := make([]struct {
		stack string
		entry registry.Entry
	}, 0)
	for _, stack := range registries {
		if stack.registry == nil {
			continue
		}
		for _, entry := range stack.registry.Status() {
			entries = append(entries, struct {
				stack string
				entry registry.Entry
			}{stack.name, entry})
		}
	}
	for _, item := range entries {
		entry, status := item.entry, item.entry.Status
		latest, hasLatest := latestTransportEvent(status.Recent)
		transport := TransportView{
			Stack: item.stack, Generation: entry.Generation, ChannelID: entry.ChannelID, ChannelName: entry.ChannelName,
			Retired: entry.Retired, Kind: status.Kind, Profile: status.Profile, AccountID: status.AccountID,
			Proxy: registry.RedactProxy(status.Proxy), Sent: status.Runtime.Finished + int64(status.InFlight),
			Recorded: status.Runtime.Recorded, Sessions: status.Runtime.Sessions, Failed: status.Runtime.Failed,
			AvgDurationMS: status.Runtime.AvgDurationMS, AvgFirstTokenMS: status.Runtime.AvgFirstTokenMS,
			InFlight: status.InFlight, Closed: status.Closed, Pool: status.Pool,
		}
		if hasLatest {
			if latest.Status > 0 {
				transport.Session = shortRuntimeID(latest.Session)
				transport.InstallationID = shortRuntimeID(latest.InstallationID)
			}
			transport.LatestAt = &latest.At
			transport.LatestStatus = latest.Status
			transport.LatestOutcome = latest.Outcome
		}
		view.Transports = append(view.Transports, transport)
	}
	return view
}
