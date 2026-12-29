package axo

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/egress/registry"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
)

// UsesStandardResponsesHTTPS reports selection, not runtime eligibility, channel
// status or provider authorization. In particular this does not enable a channel.
func UsesStandardResponsesHTTPS(ch *ent.Channel) bool {
	if ch == nil || ChannelConfigFor(ch).Persona != profiles.FamilyCodexCLI {
		return false
	}
	selected, _ := registry.StandardHTTPSSelected(ch.ID)
	return selected
}

// standardResponsesURL admits only the ordinary bearer-key HTTP transformer.
// In particular the Codex/Fenno adapters and ChatGPT OAuth backend are not
// Responses API accounts. A coincidentally compatible request is not consent.
func standardResponsesURL(ch *ent.Channel, config objects.ChannelEgressConfig) (string, error) {
	if config.Gate != "basic" || config.HeaderTemplateID != "" {
		return "", errors.New("standard HTTPS cannot satisfy a special client gate or header template; the Windows SChannel client contract remains separate")
	}
	if config.Auth != "bearer" {
		return "", errors.New("standard HTTPS requires bearer authentication for the ordinary Responses API")
	}
	creds := &ch.Credentials
	if ch.Type != channel.TypeOpenaiResponses || creds.IsOAuth() || creds.OAuth != nil || creds.Azure != nil || creds.GCP != nil {
		return "", errors.New("standard HTTPS requires an ordinary openai_responses API-key channel, not OAuth or a dedicated-client provider")
	}
	keys := creds.GetAllAPIKeys()
	if len(keys) == 0 {
		return "", errors.New("standard HTTPS requires a bindable Responses API key")
	}
	for _, key := range keys {
		if strings.TrimSpace(key) == "" || key == objects.OAuthCredentialRef || strings.HasPrefix(strings.TrimSpace(key), "{") {
			return "", errors.New("standard HTTPS requires ordinary Responses API keys, not client credentials")
		}
	}
	// Existing Windows profiles sometimes supply the four client-identity
	// headers below. They are explicitly NOT part of this backend; its sender
	// builds only API headers. Do not silently ignore arbitrary other headers
	// (e.g. mandatory cookie, custom auth or session routing) to make it work.
	if ch.Settings != nil {
		ops := ch.Settings.HeaderOverrideOperations
		if ops == nil {
			ops = objects.HeaderEntriesToOverrideOperations(ch.Settings.OverrideHeaders)
		}
		for _, op := range ops {
			if op.Op == objects.OverrideOpSet || op.Op == objects.OverrideOpDelete {
				switch http.CanonicalHeaderKey(op.Path) {
				case "User-Agent", "Originator", "X-Codex-Beta-Features", "X-Openai-Internal-Codex-Responses-Lite", "Content-Type", "Accept", "Openai-Organization", "Openai-Project":
					continue
				}
			}
			return "", errors.New("standard HTTPS does not support this channel's custom authorization, routing or client header operations")
		}
	}
	if config.Isolation == IsolationStandard {
		if _, err := standardResponsesProxy(ch); err != nil {
			return "", err
		}
	} else if config.Isolation != IsolationStrict {
		return "", errors.New("invalid isolation for standard HTTPS")
	}
	return canonicalResponsesURL(ch)
}

// Select the saved exit, not the environment, a proxy override from a panel
// test, or a different credential's account. Strict uses the account proxy in
// the resolver; ordinary isolation historically takes the channel's own proxy.
func standardResponsesProxy(ch *ent.Channel) (string, error) {
	if ch.Settings != nil && ch.Settings.Proxy != nil && ch.Settings.Proxy.Type == httpclient.ProxyTypeURL {
		raw := proxyConfigURL(ch.Settings.Proxy)
		if restValidateProxy(raw) == nil {
			return raw, nil
		}
	}
	return "", errors.New("standard HTTPS requires an explicit fixed channel proxy; environment, test override and direct routes are not eligible")
}

// Only the public API root and its single, same-resource HTTP declaration.
// An alternate base/path spelling is fine if the real transformer's output is
// exactly the same URL. No raw URL escape, userinfo, query or client backend.
func canonicalResponsesURL(ch *ent.Channel) (string, error) {
	const suffix = "/v1/responses"
	badRoute := errors.New("standard HTTPS requires a verified HTTPS API origin and its /v1/responses HTTP endpoint; custom authorities, client backends and WebSocket are not supported")
	origin := func(base string) (*url.URL, bool) {
		u, err := url.Parse(base)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(base, "?#\\%") || strings.HasSuffix(u.Host, ":") {
			return nil, false
		}
		if port := u.Port(); port != "" {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 {
				return nil, false
			}
		}
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if host == "chatgpt.com" || strings.HasSuffix(host, ".chatgpt.com") || host == "chat.openai.com" {
			return nil, false
		}
		switch u.Path {
		case "", "/", "/v1", "/v1/":
			return u, true
		default:
			return nil, false
		}
	}
	u, ok := origin(ch.BaseURL)
	if !ok || len(ch.Endpoints) > 1 {
		return "", badRoute
	}
	want := "https://" + u.Host + suffix
	if transformer.NormalizeBaseURL(ch.BaseURL, "v1")+"/responses" != want {
		return "", badRoute
	}
	if len(ch.Endpoints) != 0 {
		ep := ch.Endpoints[0]
		if ep.APIFormat != string(llm.APIFormatOpenAIResponse) || (ep.Transport != "" && ep.Transport != objects.ChannelEndpointTransportHTTP) {
			return "", badRoute
		}
		base := ep.BaseURL
		if base == "" {
			base = ch.BaseURL
		}
		if _, ok := origin(base); !ok {
			return "", badRoute
		}
		actual := transformer.NormalizeBaseURL(base, "v1") + "/responses"
		if ep.Path != "" {
			actual = transformer.NormalizeBaseURL(base, "") + ep.Path
		}
		if actual != want {
			return "", badRoute
		}
	}
	return want, nil
}
