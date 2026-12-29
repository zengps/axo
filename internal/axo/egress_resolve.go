package axo

import (
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/llm/httpclient"
)

// PersonaIsolation values. An empty value means standard.
const (
	IsolationStandard = "standard"
	IsolationStrict   = "strict"
)

// EgressTarget describes one round's channel/credential identity. CredentialRef is
// the live credential (an actual API key, or objects.OAuthCredentialRef for OAuth
// channels); it is hashed into the registry slot so a replaced key never inherits
// the previous key's pool, TLS session or identity.
type EgressTarget struct {
	// Channel is the live channel snapshot selected for this round. All axo
	// settings, including bindings, are read from its saved Settings.
	Channel *ent.Channel
	// CredentialRef must be the credential actually selected for this round.
	CredentialRef  string
	CredentialName string
	// ChannelProxy is the channel's configured proxy; nil means the installation
	// default, which is the environment proxy.
	ChannelProxy *httpclient.ProxyConfig
	// TargetURL is the resolved upstream URL of this round, used to classify the
	// effective exit for environment/direct.
	TargetURL string
	// Fallback is the host client used when the channel needs no account exit.
	Fallback *httpclient.HttpClient
}

// Protected follows the saved channel even when the runtime is unavailable:
// configured strict/persona requests must fail closed, never bypass the exit.
func Protected(ch *ent.Channel) bool {
	return needsAccount(ChannelConfigFor(ch))
}

// needsAccount reports whether a channel must resolve an account-bound exit.
// headers is a plain transport persona: it changes headers only.
func needsAccount(config objects.ChannelEgressConfig) bool {
	objects.NormalizeChannelEgressConfig(&config)
	return config.Persona == "claude-code" || config.Persona == "codex-cli" || config.Isolation == IsolationStrict
}

// transportPersona maps a configured persona to the transport persona. headers
// keeps the host transport and only applies header operations, so it never
// selects a claude-code/codex-cli profile.
func transportPersona(config objects.ChannelEgressConfig) string {
	if config.Persona == "headers" {
		return "none"
	}
	if config.Persona == "" {
		return "none"
	}
	return config.Persona
}

// ProxySource labels where a round's effective exit came from.
const (
	ProxySourceAccount      = "account"
	ProxySourceChannel      = "channel"
	ProxySourceEnvironment  = "environment"
	ProxySourceDirect       = "direct"
	ProxySourceUnconfigured = "unconfigured"
)

// ResolveEgressConfig resolves the account-bound transport configuration for one
// channel credential. Every failure is local; a strict channel without an account
// exit never falls back to the channel, environment or direct path.
//
// proxySource reports the effective exit for display, and proxyDisplay is that
// exit with its credentials redacted.
func ResolveEgressConfig(target EgressTarget) (registry.Config, string, string, error) {
	channelName := ""
	if target.Channel != nil {
		channelName = target.Channel.Name
	}
	config := registry.Config{
		KeyID:   CredentialID(target.CredentialRef),
		KeyName: target.CredentialName,
	}
	if target.Channel != nil {
		config.ChannelID = target.Channel.ID
		config.ChannelName = target.Channel.Name
	}
	if target.Channel == nil {
		return config, ProxySourceUnconfigured, "", errors.New("axo egress requires a channel snapshot")
	}
	s, err := activeStore()
	if err != nil {
		return config, ProxySourceUnconfigured, "", err
	}
	settings := ChannelConfigFor(target.Channel)
	responsesURL, err := runtimeResponsesURL(target.Channel, settings)
	if err != nil {
		return config, ProxySourceUnconfigured, "", err
	}
	// The retry engine selected this real credential; a stale binding or a
	// test override must not resurrect a disabled/replaced key.
	if responsesURL != "" && !slices.Contains(target.Channel.Credentials.GetEnabledAPIKeys(target.Channel.DisabledAPIKeys), target.CredentialRef) {
		return config, ProxySourceUnconfigured, "", errors.New("standard HTTPS requires the currently enabled, bound API credential")
	}
	accountID, bound := channelAccountID(target.Channel, config.KeyID)
	s.mu.RLock()
	catalog := s.catalog
	account, hasAccount := s.state.Accounts[accountID]
	s.mu.RUnlock()

	config.Persona = transportPersona(settings)
	config.Gate = settings.Gate
	config.Auth = settings.Auth
	config.Instructions = settings.Instructions

	if responsesURL != "" {
		if err := validateConfig(config.ChannelID, settings, catalog); err != nil {
			return config, ProxySourceUnconfigured, "", err
		}
		if !bound || !hasAccount || account.CodexNamespace == "" {
			return config, ProxySourceUnconfigured, "", errors.New("standard HTTPS credential has no bound account identity")
		}
		config.AccountID, config.Namespace = account.ID, account.CodexNamespace
		config.StandardResponsesURL = responsesURL
		source := ProxySourceAccount
		if settings.Isolation == IsolationStrict {
			if err := localAccountExitScope().validateTransport(account.ProxyURL); err != nil {
				return config, ProxySourceUnconfigured, "", err
			}
			config.ProxyURL = account.ProxyURL
		} else {
			config.ProxyURL, err = standardResponsesProxy(target.Channel)
			if err != nil {
				return config, ProxySourceUnconfigured, "", err
			}
			source = ProxySourceChannel
		}
		return config, source, registry.RedactProxy(config.ProxyURL), nil
	}
	strict := settings.Isolation == IsolationStrict
	persona := config.Persona != "none"

	switch {
	case strict:
		if strings.TrimSpace(target.CredentialRef) == "" || !bound || !hasAccount {
			return config, ProxySourceUnconfigured, "", fmt.Errorf("strict channel %q credential is not bound to an account", channelName)
		}
		if err := localAccountExitScope().validateTransport(account.ProxyURL); err != nil {
			return config, ProxySourceUnconfigured, "", err
		}
		config.ProxyURL = account.ProxyURL
		proxySource := ProxySourceAccount
		config.AccountID = account.ID
		if persona {
			if err := fillPersona(&config, settings, account, catalog); err != nil {
				return config, ProxySourceUnconfigured, "", fmt.Errorf("channel %q: %w", channelName, err)
			}
		}
		return config, proxySource, registry.RedactProxy(config.ProxyURL), nil
	case persona:
		if !bound || !hasAccount {
			return config, ProxySourceUnconfigured, "", fmt.Errorf("channel %q credential is not bound to an account", channelName)
		}
		proxyURL, source := standardProxyURL(target.ChannelProxy, target.TargetURL)
		config.ProxyURL = proxyURL
		config.AccountID = account.ID
		if err := fillPersona(&config, settings, account, catalog); err != nil {
			return config, ProxySourceUnconfigured, "", fmt.Errorf("channel %q: %w", channelName, err)
		}
		return config, source, registry.RedactProxy(config.ProxyURL), nil
	default:
		return config, ProxySourceUnconfigured, "", fmt.Errorf("channel %q needs no account exit", channelName)
	}
}

func fillPersona(config *registry.Config, settings objects.ChannelEgressConfig, account storedAccount, catalog *profiles.Catalog) error {
	switch config.Persona {
	case "claude-code":
		if account.ClaudeNamespace == "" {
			return fmt.Errorf("account %q has no Claude namespace", account.Name)
		}
		config.Namespace = account.ClaudeNamespace
	case "codex-cli":
		if account.CodexNamespace == "" {
			return fmt.Errorf("account %q has no Codex namespace", account.Name)
		}
		config.Namespace = account.CodexNamespace
	default:
		return fmt.Errorf("unsupported persona %q", config.Persona)
	}
	entry, err := personaProfile(catalog, config.Persona, settings.ProfileID)
	if err != nil {
		return err
	}
	config.Transport = entry.Transport
	config.ProfileID = entry.ID
	config.CapturePath = entry.Capture
	config.ClientHelloHex = entry.ClientHelloHex
	config.ALPN = entry.ALPN
	config.Overrides = entry.Overrides
	return nil
}

func personaProfile(catalog *profiles.Catalog, family, id string) (profiles.Entry, error) {
	if catalog == nil {
		return profiles.Entry{}, errors.New("axo profile catalog is not loaded")
	}
	if id == "" {
		entry, ok := catalog.Default(family)
		if !ok {
			return entry, fmt.Errorf("no default %s profile is registered", family)
		}
		return entry, nil
	}
	entry, ok := catalog.Get(id)
	if !ok || entry.Family != family {
		return entry, fmt.Errorf("profile %q is not a registered %s profile", id, family)
	}
	return entry, nil
}

// standardProxyURL resolves the standard-isolation exit: the channel proxy when
// configured, otherwise the installation default, which is the environment proxy.
func standardProxyURL(channelProxy *httpclient.ProxyConfig, targetURL string) (string, string) {
	if channelProxy != nil {
		switch channelProxy.Type {
		case httpclient.ProxyTypeDisabled:
			return "", ProxySourceDirect
		case httpclient.ProxyTypeURL:
			return proxyConfigURL(channelProxy), ProxySourceChannel
		default:
			return environmentProxyURL(targetURL), ProxySourceEnvironment
		}
	}
	return environmentProxyURL(targetURL), ProxySourceEnvironment
}

func proxyConfigURL(config *httpclient.ProxyConfig) string {
	raw := strings.TrimSpace(config.URL)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if config.Username != "" || config.Password != "" {
		parsed.User = url.UserPassword(config.Username, config.Password)
	}
	return parsed.String()
}

// environmentProxyURL resolves the installation-default environment proxy for the
// target authority. An unset proxy resolves to the direct path.
func environmentProxyURL(targetURL string) string {
	if strings.TrimSpace(targetURL) == "" {
		return ""
	}
	request, err := http.NewRequest(http.MethodGet, targetURL, nil)
	if err != nil {
		return ""
	}
	proxyURL, err := http.ProxyFromEnvironment(request)
	if err != nil || proxyURL == nil {
		return ""
	}
	return proxyURL.String()
}
