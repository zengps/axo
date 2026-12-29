package axo

import (
	"errors"
	"net"
	"net/url"
	"path"
	"strings"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer"
)

// NativeTurnRecoveryAvailable reports a saved route declaration, not a promise by
// the upstream. Dispatch must still verify the actual selected model and resource.
func NativeTurnRecoveryAvailable(ch *ent.Channel) bool {
	if ch == nil || ch.Credentials.OAuth != nil || ch.Credentials.IsOAuth() || (ch.Credentials.APIKey == "" && len(ch.Credentials.APIKeys) == 0) {
		return false
	}
	switch ch.Type {
	case channel.TypeCodex, channel.TypeFenno, channel.TypeXaiSubscription, channel.TypeGithubCopilot, channel.TypeAntigravity, channel.TypeOpencodeGo, channel.TypeOpencodeGoAnthropic:
		return false // OAuth, subscription or session-bound transformer
	}
	// The plain built-in Responses adapters; all others need an explicit
	// Responses endpoint as well as the explicit compact endpoint.
	var generation, compact objects.ChannelEndpoint
	var generations, compactions int
	for _, ep := range ch.Endpoints {
		switch ep.APIFormat {
		case string(llm.APIFormatOpenAIResponse):
			generation, generations = ep, generations+1
		case string(llm.APIFormatOpenAIResponseCompact):
			compact, compactions = ep, compactions+1
		}
	}
	if compactions != 1 || generations > 1 {
		return false
	}
	if generations == 0 {
		switch ch.Type {
		case channel.TypeOpenaiResponses, channel.TypeXaiResponses, channel.TypeNanogptResponses, channel.TypeZenmuxResponses, channel.TypeXai:
		default:
			return false
		}
	}
	root := func(ep objects.ChannelEndpoint) string {
		if ep.Path != "" || (ep.Transport != "" && ep.Transport != objects.ChannelEndpointTransportHTTP) {
			return ""
		}
		base := ep.BaseURL
		if base == "" {
			base = ch.BaseURL
		}
		if base == "" || strings.ContainsAny(base, "?#\\%") {
			return ""
		}
		// Use the same versioned base as the native Responses transformer.
		base = transformer.NormalizeBaseURL(base, "v1")
		u, err := url.Parse(base)
		if err != nil || u.Hostname() == "" || u.User != nil || path.Clean(u.Path) != u.Path || !strings.HasSuffix(u.Path, "/v1") ||
			(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) || DuduAdmissionApplies(ch, base) {
			return ""
		}
		return base
	}
	gen := root(generation)
	return gen != "" && gen == root(compact)
}

// ResolveNativeTurnRecovery consumes a mutation-only choice. Checking a new
// enable never prevents retaining or explicitly disabling a saved preference.
func ResolveNativeTurnRecovery(config *objects.ChannelEgressConfig, prior bool, route *ent.Channel) error {
	choice := config.NativeTurnRecoveryInput
	config.NativeTurnRecoveryInput = nil
	config.NativeTurnRecovery = prior
	if choice == nil {
		return nil
	}
	config.NativeTurnRecovery = *choice
	// OMP can compact its own journal without an upstream Compact call. This
	// does not authorize the gateway to replay a protected channel's request.
	if *choice && !prior && (route == nil || route.Type != channel.TypeOpenaiResponses) && (needsAccount(*config) || !NativeTurnRecoveryAvailable(route)) {
		return errors.New("turn recovery requires an OpenAI Responses channel or a matching HTTP Compact endpoint")
	}
	return nil
}
